#!/usr/bin/env bash
# Secrets pass through this script, so tracing and auto-export are switched off first.
set +xva
set -euo pipefail
export LC_ALL=C
umask 077

# Builds one release of cmd/server, uploads it to the VPS and runs install.sh there.
# Run as `mise run vps:deploy`. Runs on macOS (bash 3.2); SSH commands run on Ubuntu as root.
# Never touches DNS, Cloudflare or Cloud Run.
#
# Environment: HUB_VPS_HOST (required), HUB_VPS_TLS_MODE=internal|file|acme (required, no default),
# HUB_VPS_CERT_FILE + HUB_VPS_KEY_FILE (file mode only, together), and the HUB_* values
# configured in fnox.toml. Optional: HUB_ENCRYPTION_KEY_HEX (skips Secret Manager),
# HUB_VPS_VERIFY_GCP_KEY=1 (verifies the server's Google key in IAM via gcloud),
# HUB_VPS_BINARY (prebuilt Linux amd64 cmd/server binary, skips web + Go build), and
# HUB_VPS_VERSION (overrides the version from git describe).
#
# Exit codes: 0 installed; 1 failed here before install.sh ran (a Google key installed by this run
# stays on the server); 1 2 3 4 75 passed through from install.sh; 5 installed but the check from
# this computer failed; 255 SSH lost, or the install killed on the server, while install.sh ran.
# Signals HUP, INT, PIPE and TERM exit 129, 130, 141 and 143.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
START_DIR="${PWD}"

LIVE_KEY="/etc/stream-cab/gcp.json"
ENC_SECRET="stream-cab-encryption-key"

LOCAL_TMP=""
REMOTE_STAGE=""
STAGE_STATE="removable" # or "unknown", "running", "interrupted": all keep the staging directory
KEY_PENDING=0           # 1 while a new Google key may exist that is neither installed nor dealt with
KEY_TEMP=""             # the key's temporary file on the server, or a pattern until its name is known
NEW_KEY_ID=""
KEY_ID_RE='^[0-9a-f]+$' # used with =~, which matches the whole string, not line by line
STOPPED=0               # 1 once a signal is ending the script
CLEANUP_LOG=""          # messages of a failed cleanup; never holds a secret

die() {
  echo "ERROR: $1" >&2
  exit "${2:-1}"
}

remote() { # command; stdin is passed to it
  # shellcheck disable=SC2029 # the command is built on this computer on purpose
  ssh "${SSH_OPTS[@]}" "root@${VPS_HOST}" "$1"
}

key_commands() { # key ID
  echo "  Check:  mise x -- gcloud iam service-accounts keys list --iam-account=${SA_EMAIL} --project=${PROJECT_ID}" >&2
  echo "  Delete: mise x -- gcloud iam service-accounts keys delete ${1:-KEY_ID} --iam-account=${SA_EMAIL} --project=${PROJECT_ID}" >&2
}

log_command() {
  echo "  Log:   ssh root@${VPS_HOST} 'tail -n 50 \"\$(ls -t /var/log/stream-cab/install-*.log | head -n 1)\"'"
}

# shellcheck disable=SC2317,SC2329 # only called from the EXIT trap
print_install_status_commands() {
  case "${STAGE_STATE}" in
    running)
      echo "An install unit is running on the server; it should finish or roll back by itself." >&2
      echo "${REMOTE_STAGE} was NOT removed because the install may still be using it." >&2
      ;;
    interrupted)
      echo "No install is running, but one was interrupted. The next deploy will try to undo it; if it cannot, it will say how to repair it by hand." >&2
      echo "${REMOTE_STAGE} was NOT removed." >&2
      ;;
    *)
      echo "The install may still be running or may have finished; its state is not known." >&2
      echo "${REMOTE_STAGE} was NOT removed because the install may still be using it." >&2
      ;;
  esac
  log_command >&2
  cat >&2 <<EOF
  State: ssh root@${VPS_HOST} 'systemctl list-units "stream-cab-install-*"; systemctl status stream-cab caddy --no-pager; readlink /opt/stream-cab/current'
Once no stream-cab-install unit is running: ssh root@${VPS_HOST} 'rm -rf ${REMOTE_STAGE}'
EOF
}

# For a temporary file that cannot hold a key that anyone needs.
remove_key_temp() {
  remote "rm -f -- ${KEY_TEMP}" ||
    echo "WARN: Could not remove the temporary key file: ssh root@${VPS_HOST} 'rm -f ${KEY_TEMP}'" >&2
  KEY_TEMP=""
}

# The output can close during cleanup, for example when the script writes to a pipe whose reader
# has ended or its terminal is closed.
# Bash 3.2 keeps the text of a failed builtin write and adds it to later command substitutions, so
# this shell then writes only to a file, and only children write to the terminal (fd 3).
# shellcheck disable=SC2317,SC2329 # only called from the EXIT trap
start_cleanup_log() { # exit status
  local prefix="${TMPDIR:-/tmp}/stream-cab-cleanup." made suffix
  exec 3>&2
  if made="$(mktemp "${prefix}XXXXXX")"; then
    # Unwritten text may already surround the name.
    suffix="${made##*"${prefix}"}"
    CLEANUP_LOG="${prefix}${suffix%%[!A-Za-z0-9]*}"
    exec >>"${CLEANUP_LOG}" 2>&1
    # This first write also moves any unwritten text into the file.
    echo "==> Cleaning up after exit status $1."
  fi
  # An unreachable server can keep the terminal silent for a while.
  (
    if ((STOPPED == 0)); then
      echo "Cleaning up..."
    else
      echo "Stopped. Cleaning up: please wait, and do not press Ctrl-C again."
      [[ -z "${CLEANUP_LOG}" ]] || echo "Cleanup messages go to ${CLEANUP_LOG} and are shown here at the end."
    fi
  ) >&3 2>/dev/null
}

# After a signal the file is kept, because the terminal may be gone although the copy succeeded.
# shellcheck disable=SC2317,SC2329 # only called from the EXIT trap
show_cleanup_log() {
  if cat "${CLEANUP_LOG}" >&3 2>/dev/null && ((STOPPED == 0)); then
    rm -f -- "${CLEANUP_LOG}"
  else
    (echo "Cleanup messages were kept in ${CLEANUP_LOG}") >&3 2>/dev/null
  fi
}

# shellcheck disable=SC2317,SC2329 # run by the EXIT trap
finish() {
  local status=$?
  # With PIPE ignored, a write to a closed stdout or stderr fails instead of ending the cleanup.
  trap '' HUP INT TERM PIPE
  trap - EXIT
  # A closed terminal leaves stdin revoked, and Python programs such as gcloud abort on that.
  exec </dev/null
  set +e
  ((status == 0)) || start_cleanup_log "${status}"
  if ((KEY_PENDING == 1)); then
    echo "WARN: Stopped while installing a new Google key." >&2
    if settle_new_key; then
      echo "==> The new Google key (ID ${NEW_KEY_ID}) is installed and was kept." >&2
    fi
  elif [[ -n "${KEY_TEMP}" ]]; then
    remove_key_temp
  fi
  if [[ -n "${REMOTE_STAGE}" ]]; then
    if [[ "${STAGE_STATE}" != "removable" ]]; then
      print_install_status_commands
    elif ! remote "rm -rf -- '${REMOTE_STAGE}'"; then
      echo "WARN: Could not remove ${REMOTE_STAGE} on the server; it may hold secrets. Remove it by hand:" >&2
      echo "  ssh root@${VPS_HOST} 'rm -rf ${REMOTE_STAGE}'" >&2
    fi
  fi
  [[ -z "${LOCAL_TMP}" ]] || rm -rf "${LOCAL_TMP}"
  echo "DNS was not changed. Cloudflare and Cloud Run were not touched."
  [[ -z "${CLEANUP_LOG}" ]] || show_cleanup_log
  exit "${status}"
}
trap finish EXIT
trap 'STOPPED=1; exit 129' HUP
trap 'STOPPED=1; exit 130' INT
trap 'STOPPED=1; exit 141' PIPE
trap 'STOPPED=1; exit 143' TERM

# ---------------------------------------------------------------------------
# Inputs. Messages name variables and never repeat their values.
# ---------------------------------------------------------------------------

require() { # variable name
  [[ -n "${!1:-}" ]] || die "Set $1 (in fnox.toml or the environment)."
}

VPS_HOST="${HUB_VPS_HOST:-}"
require HUB_VPS_HOST
name_re='^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$'
ipv6_re='^[0-9A-Fa-f]*:[0-9A-Fa-f]*:[0-9A-Fa-f:.]*$'
[[ "${VPS_HOST}" =~ ${name_re} || "${VPS_HOST}" =~ ${ipv6_re} ]] ||
  die "HUB_VPS_HOST must be a hostname, IPv4 address or IPv6 address (no user, port or brackets)."

TLS_MODE="${HUB_VPS_TLS_MODE:-}"
case "${TLS_MODE}" in
  internal | file | acme) ;;
  "") die "Set HUB_VPS_TLS_MODE to internal (testing only: browsers reject it), file or acme. It applies to every deploy, so save the one in use." ;;
  *) die "HUB_VPS_TLS_MODE must be internal, file or acme." ;;
esac

CERT_FILE="${HUB_VPS_CERT_FILE:-}"
KEY_FILE="${HUB_VPS_KEY_FILE:-}"
if [[ -n "${CERT_FILE}${KEY_FILE}" ]]; then
  [[ -n "${CERT_FILE}" && -n "${KEY_FILE}" ]] || die "Set HUB_VPS_CERT_FILE and HUB_VPS_KEY_FILE together."
  [[ "${TLS_MODE}" == "file" ]] || die "HUB_VPS_CERT_FILE and HUB_VPS_KEY_FILE only apply to HUB_VPS_TLS_MODE=file."
  [[ "${CERT_FILE}" == /* ]] || CERT_FILE="${START_DIR}/${CERT_FILE}"
  [[ "${KEY_FILE}" == /* ]] || KEY_FILE="${START_DIR}/${KEY_FILE}"
  [[ -f "${CERT_FILE}" && -r "${CERT_FILE}" ]] || die "HUB_VPS_CERT_FILE is not a readable file."
  [[ -f "${KEY_FILE}" && -r "${KEY_FILE}" ]] || die "HUB_VPS_KEY_FILE is not a readable file."
fi

for name in HUB_GCP_PROJECT_ID HUB_BASE_URL HUB_CONTACT_EMAIL HUB_GOOGLE_CLIENT_ID \
  HUB_GOOGLE_CLIENT_SECRET; do
  require "${name}"
done

PROJECT_ID="${HUB_GCP_PROJECT_ID}"
project_re='^[a-z][a-z0-9-]*$'
[[ "${PROJECT_ID}" =~ ${project_re} ]] || die "HUB_GCP_PROJECT_ID is not a valid project ID."
SA_EMAIL="stream-cab-vps@${PROJECT_ID}.iam.gserviceaccount.com"

# The same host rule as install.sh.
BASE_URL="${HUB_BASE_URL%/}"
label='[a-z0-9]([a-z0-9-]*[a-z0-9])?'
url_re="^https://${label}(\.${label})+\$"
[[ "${BASE_URL}" =~ ${url_re} ]] ||
  die "HUB_BASE_URL must be https://lowercase.host.name with no port or path."
PUBLIC_HOST="${BASE_URL#https://}"

PREBUILT_BINARY="${HUB_VPS_BINARY:-}"
if [[ -n "${PREBUILT_BINARY}" ]]; then
  [[ "${PREBUILT_BINARY}" == /* ]] || PREBUILT_BINARY="${START_DIR}/${PREBUILT_BINARY}"
  [[ -f "${PREBUILT_BINARY}" && -r "${PREBUILT_BINARY}" && -s "${PREBUILT_BINARY}" ]] ||
    die "HUB_VPS_BINARY is not a readable non-empty file."
fi

VERIFY_GCP_KEY="${HUB_VPS_VERIFY_GCP_KEY:-0}"
case "${VERIFY_GCP_KEY}" in
  0 | 1) ;;
  *) die "HUB_VPS_VERIFY_GCP_KEY must be 0 or 1." ;;
esac

hex_re='^[0-9A-Fa-f]{64}$'
if [[ -n "${HUB_ENCRYPTION_KEY_HEX:-}" ]]; then
  [[ "${HUB_ENCRYPTION_KEY_HEX}" =~ ${hex_re} ]] ||
    die "HUB_ENCRYPTION_KEY_HEX is not exactly 64 hex characters."
fi

# One line of systemd EnvironmentFile. Inside double quotes systemd removes a backslash only
# before " \ ` and $, and expands nothing.
env_line() { # name, value
  local value="$2"
  [[ ! "${value}" =~ [[:cntrl:]] ]] || die "The value for $1 contains a newline or other control character."
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  value=${value//\$/\\\$}
  value=${value//\`/\\\`}
  printf '%s="%s"\n' "$1" "${value}"
}

# Everything but the encryption key, so that bad values fail before any work is done.
ENV_CONTENT="$(
  env_line STORE_BACKEND firestore
  env_line GCP_PROJECT_ID "${PROJECT_ID}"
  env_line GITHUB_REPO "${GITHUB_REPO:-kevinmost/stream-cab}"
  env_line PUBLIC_BASE_URL "${BASE_URL}"
  env_line CONTACT_EMAIL "${HUB_CONTACT_EMAIL}"
  env_line GOOGLE_CLIENT_ID "${HUB_GOOGLE_CLIENT_ID}"
  env_line GOOGLE_CLIENT_SECRET "${HUB_GOOGLE_CLIENT_SECRET}"
  # The public demo at /a/demo stays off unless both are set.
  [[ -z "${HUB_DEMO_ASSETS_URL:-}" ]] || env_line DEMO_ASSETS_URL "${HUB_DEMO_ASSETS_URL}"
  [[ -z "${HUB_DEMO_ASSETS_SHA256:-}" ]] || env_line DEMO_ASSETS_SHA256 "${HUB_DEMO_ASSETS_SHA256}"
)"

for tool in git ssh scp curl; do
  command -v "${tool}" >/dev/null || die "${tool} is not installed (run through 'mise run vps:deploy')."
done
if [[ -z "${PREBUILT_BINARY}" ]]; then
  for tool in pnpm go; do
    command -v "${tool}" >/dev/null || die "${tool} is not installed (run through 'mise run vps:deploy')."
  done
fi

require_gcloud() {
  command -v gcloud >/dev/null ||
    die "gcloud is not installed (run through 'mise run vps:deploy', or set HUB_ENCRYPTION_KEY_HEX and ensure ${LIVE_KEY} exists on the server)."
}

cd "${REPO_ROOT}"
# Building the web UI deletes the tracked placeholder, so that one deletion is allowed.
changes="$(git status --porcelain --untracked-files=all)" || die "git status failed."
changes="$(printf '%s\n' "${changes}" | grep -vxE '( D|D ) internal/webui/dist/\.gitkeep' || true)"
if [[ -n "${changes}" ]]; then
  printf '%s\n' "${changes}" >&2
  die "The git tree is not clean. Commit or remove these files first."
fi

VERSION="${HUB_VPS_VERSION:-$(git describe --tags --always --match 'v*' 2>/dev/null || git rev-parse --short HEAD 2>/dev/null || echo dev)}"
version_re='^[A-Za-z0-9][A-Za-z0-9._+-]*$'
[[ "${VERSION}" =~ ${version_re} ]] || die "The version from git describe has characters install.sh rejects."

# ---------------------------------------------------------------------------
# Hermetic gcloud, with file and HTTP logging off so that no secret is logged.
# ---------------------------------------------------------------------------

export CLOUDSDK_CONFIG="${CLOUDSDK_CONFIG:-${REPO_ROOT}/.gcloud}"
export CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK="true"
export CLOUDSDK_CORE_DISABLE_FILE_LOGGING="true"
export CLOUDSDK_CORE_LOG_HTTP="false"
unset CLOUDSDK_ACTIVE_CONFIG_NAME \
  CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE \
  CLOUDSDK_CORE_ACCOUNT \
  CLOUDSDK_CORE_PROJECT \
  CLOUDSDK_CORE_QUOTA_PROJECT \
  CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT \
  CLOUDSDK_PYTHON \
  GOOGLE_APPLICATION_CREDENTIALS

if [[ -n "${HUB_ENCRYPTION_KEY_HEX:-}" ]]; then
  enc_key="${HUB_ENCRYPTION_KEY_HEX}"
else
  require_gcloud
  echo "==> Reading the encryption key from Secret Manager..."
  enc_key="$(gcloud secrets versions access latest --secret="${ENC_SECRET}" --project="${PROJECT_ID}")" ||
    die "Cannot read the secret ${ENC_SECRET}. Set HUB_ENCRYPTION_KEY_HEX or sign in ('mise run gcloud:auth'). Create it once in Secret Manager with 64 hex chars (openssl rand -hex 32); this script never creates it."
  [[ "${enc_key}" =~ ${hex_re} ]] || die "The secret ${ENC_SECRET} is not exactly 64 hex characters."
fi
ENV_CONTENT="${ENV_CONTENT}
$(env_line ENCRYPTION_KEY_HEX "${enc_key}")"

# ---------------------------------------------------------------------------
# Build
# ---------------------------------------------------------------------------

LOCAL_TMP="$(mktemp -d "${TMPDIR:-/tmp}/stream-cab-deploy.XXXXXX")"

if [[ -n "${PREBUILT_BINARY}" ]]; then
  echo "==> Using prebuilt cmd/server ${VERSION}..."
  cp "${PREBUILT_BINARY}" "${LOCAL_TMP}/server"
else
  echo "==> Building the web UI..."
  pnpm --dir web run build
  echo "==> Building cmd/server ${VERSION} for linux/amd64..."
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o "${LOCAL_TMP}/server" ./cmd/server
fi

if command -v sha256sum >/dev/null; then
  binary_sum="$(sha256sum "${LOCAL_TMP}/server")"
else
  binary_sum="$(shasum -a 256 "${LOCAL_TMP}/server")"
fi
binary_sum="${binary_sum%% *}"

# ---------------------------------------------------------------------------
# Server checks (read-only)
# ---------------------------------------------------------------------------

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=15
  -o ServerAliveInterval=15 -o ServerAliveCountMax=4)

echo "==> Checking the server..."
# shellcheck disable=SC2016 # expanded on the server
remote 'fail() { echo "$1" >&2; exit 10; }
[ "$(id -u)" = 0 ] || fail "not root"
[ "$(. /etc/os-release && echo "$ID")" = ubuntu ] || fail "not Ubuntu"
[ "$(uname -m)" = x86_64 ] || fail "not x86_64"
[ -d /run/systemd/system ] || fail "systemd is not running"
for c in bash python3 systemctl systemd-run journalctl flock openssl realpath sha256sum mktemp stat apt-get runuser getent ip awk; do
  command -v "$c" >/dev/null 2>&1 || fail "missing command: $c"
done' ||
  die "Cannot use the server over SSH. It needs key login for root, its host key already in known_hosts (connect once by hand to check it), Ubuntu on x86_64 with systemd, and the commands above."

# ---------------------------------------------------------------------------
# Google key
# ---------------------------------------------------------------------------

# Prints private_key_id only if the file is a key for this account and project.
VALIDATE_KEY='import json, re, sys
try:
    key = json.load(open(sys.argv[1]))
    ok = (key["type"] == "service_account" and key["client_email"] == sys.argv[2]
          and key["project_id"] == sys.argv[3] and bool(key["private_key"])
          and re.fullmatch("[0-9a-f]+", key["private_key_id"]) is not None)
    if not ok:
        sys.exit(1)
    print(key["private_key_id"])
except Exception:
    sys.exit(1)'

# Prints private_key_id, or "-". Used to identify a key, not to accept it.
READ_KEY_ID='import json, re, sys
try:
    key_id = json.load(open(sys.argv[1]))["private_key_id"]
    print(key_id if re.fullmatch("[0-9a-f]+", key_id) else "-")
except Exception:
    print("-")'

created_key_id() {
  [[ -f "${LOCAL_TMP}/gcloud.err" ]] || return 0
  sed -n 's/^created key \[\([0-9a-f]\{1,\}\)\] .*/\1/p' "${LOCAL_TMP}/gcloud.err" | head -n 1
}

key_recovery() { # reason
  cat >&2 <<EOF
ERROR: $1
       ${LIVE_KEY} was not changed and is never replaced automatically. To recover:
         1. Look at it: ssh root@${VPS_HOST} 'ls -l ${LIVE_KEY}'
            Note its key ID: ssh root@${VPS_HOST} 'grep -oE "private_key_id[^0-9a-f]+[0-9a-f]+" ${LIVE_KEY}'
            If no ID is shown, compare the key list (Check below) before and after the deploy.
         2. To replace it, when ready to deploy, move it aside (Google cannot give you this key again):
              ssh root@${VPS_HOST} 'mv -n ${LIVE_KEY} ${LIVE_KEY}.old'
            Repeat step 1: the file must be gone. If it is not, ${LIVE_KEY}.old already
            existed and nothing was moved: do not deploy, and do not overwrite that copy.
         3. At once, run 'mise run vps:deploy' again with the same settings. If it fails and
            ${LIVE_KEY} does not exist, move the old key back, if it is still valid:
              ssh root@${VPS_HOST} 'mv -n ${LIVE_KEY}.old ${LIVE_KEY}'
            If the file does exist, keep it, fix the failure and deploy again.
         4. Only after the deploy succeeds, remove the old copy:
              ssh root@${VPS_HOST} 'rm ${LIVE_KEY}.old'
            Then, if it still exists, delete only the old Google key (ID from step 1, commands below),
            never the ID the new deploy printed.
       More: "VPS Google Key" in docs/self-hosting.md
EOF
  key_commands ""
  exit 1
}

check_existing_key() {
  local key_id keys state status=0
  key_id="$(remote "f=${LIVE_KEY}
[ -f \"\$f\" ] && [ ! -L \"\$f\" ] || { echo 'not a regular file' >&2; exit 10; }
case \"\$(stat -c %u:%a \"\$f\")\" in 0:600 | 0:400) ;; *) echo 'not owned by root with mode 0600' >&2; exit 10 ;; esac
python3 -I -c '${VALIDATE_KEY}' \"\$f\" '${SA_EMAIL}' '${PROJECT_ID}' || { echo 'not valid JSON for this service account and project' >&2; exit 10; }")" ||
    status=$?
  ((status != 255)) ||
    die "SSH returned status 255 while checking the server's Google key: the connection failed, or the check was killed on the server."
  ((status == 0)) || key_recovery "The server's Google key failed its checks."

  if [[ "${VERIFY_GCP_KEY}" != "1" ]]; then
    echo "==> The server's Google key (ID ${key_id}) is present (skipping IAM lookup; install.sh verifies Firestore live)."
    return 0
  fi

  require_gcloud
  keys="$(gcloud iam service-accounts keys list --iam-account="${SA_EMAIL}" --project="${PROJECT_ID}" \
    --managed-by=user --format='value(name.basename(),disabled)')" ||
    die "Could not list the keys of ${SA_EMAIL}, so the server's key (ID ${key_id}) is unconfirmed. Fix gcloud access and retry."
  state="$(printf '%s\n' "${keys}" | awk -v id="${key_id}" '$1 == id { print (tolower($2) == "true" ? "disabled" : "active") }')"
  [[ "${state}" == "active" ]] ||
    key_recovery "The server's Google key (ID ${key_id}) is ${state:-not listed} for ${SA_EMAIL}."
  echo "==> The server's Google key (ID ${key_id}) is valid."
}

# For a new key that was not confirmed as installed, after a failure or a signal. Returns 0 if it is
# installed after all. Otherwise deletes it, or says why it was kept, and returns 1. The key stays
# pending until that is done, so that a signal in here runs this again from finish.
settle_new_key() {
  local state staged live
  NEW_KEY_ID="${NEW_KEY_ID:-$(created_key_id)}"
  [[ "${NEW_KEY_ID}" =~ ${KEY_ID_RE} ]] || NEW_KEY_ID=""
  # The temporary file is removed BEFORE the live key is read: an 'ln' still running on the server
  # after a lost session then either shows in the live key or fails.
  if ! state="$(remote "printf 'staged '; python3 -I -c '${READ_KEY_ID}' ${KEY_TEMP}
rm -f -- ${KEY_TEMP} || exit 1
printf 'live '
if [ -e ${LIVE_KEY} ] || [ -L ${LIVE_KEY} ]; then python3 -I -c '${READ_KEY_ID}' ${LIVE_KEY}; else echo absent; fi")"; then
    if [[ -n "${NEW_KEY_ID}" ]]; then
      echo "ERROR: The server could not be checked, so the new Google key (ID ${NEW_KEY_ID}) was KEPT: it may be installed." >&2
      echo "       Compare it with private_key_id in ${LIVE_KEY}; delete it only if they differ." >&2
    else
      echo "ERROR: The server could not be checked and the new key's ID is unknown. No Google key was deleted." >&2
    fi
    echo "       A temporary key file may remain: ssh root@${VPS_HOST} 'rm -f ${KEY_TEMP}'" >&2
    key_commands "${NEW_KEY_ID}"
    KEY_PENDING=0
    KEY_TEMP=""
    return 1
  fi

  staged="$(printf '%s\n' "${state}" | sed -n 's/^staged \([0-9a-f]\{1,\}\)$/\1/p')"
  live="$(printf '%s\n' "${state}" | sed -n -e 's/^live \([0-9a-f]\{1,\}\)$/\1/p' -e 's/^live absent$/absent/p')"
  [[ "${staged}" =~ ${KEY_ID_RE} ]] || staged=""
  NEW_KEY_ID="${NEW_KEY_ID:-${staged}}"
  # The key is deleted only when the live value is clearly 'absent' or another key's ID.
  if [[ -z "${NEW_KEY_ID}" ]]; then
    echo "ERROR: Cannot tell whether a new Google key was created, or its ID. No Google key was deleted." >&2
    echo "       Look for a key created just now:" >&2
    key_commands ""
  elif [[ "${live}" == "${NEW_KEY_ID}" ]]; then
    KEY_PENDING=0
    KEY_TEMP=""
    return 0
  elif [[ "${live}" != "absent" && ! "${live}" =~ ${KEY_ID_RE} ]]; then
    echo "ERROR: ${LIVE_KEY} exists but its key ID cannot be read, so the new Google key (ID ${NEW_KEY_ID}) was KEPT." >&2
    echo "       Compare it with private_key_id in ${LIVE_KEY}; delete it only if they differ." >&2
    echo "       The temporary key file ${KEY_TEMP} was removed." >&2
    key_commands "${NEW_KEY_ID}"
  elif gcloud iam service-accounts keys delete "${NEW_KEY_ID}" --iam-account="${SA_EMAIL}" \
    --project="${PROJECT_ID}" --quiet; then
    echo "ERROR: Installing the new Google key failed. The new key (ID ${NEW_KEY_ID}) was deleted." >&2
  else
    echo "ERROR: Installing the new Google key failed, and so did deleting it (ID ${NEW_KEY_ID})." >&2
    echo "       The key may already be gone: the Check command below shows it." >&2
    key_commands "${NEW_KEY_ID}"
  fi
  KEY_PENDING=0
  KEY_TEMP=""
  return 1
}

install_new_key() {
  local temp temp_re token pipe
  require_gcloud
  # The name carries a token chosen here, so that the file can be removed even if a signal arrives
  # before the server has answered with the whole name.
  token="$$-${RANDOM}${RANDOM}"
  KEY_TEMP="/etc/stream-cab/.gcp.json.${token}.*"
  temp="$(remote "umask 077 && install -d -m 0700 /etc/stream-cab && mktemp /etc/stream-cab/.gcp.json.${token}.XXXXXXXXXX")" ||
    die "Could not prepare a file for the Google key on the server. No key was created."
  temp_re="^/etc/stream-cab/\\.gcp\\.json\\.${token}\\.[A-Za-z0-9]+\$"
  [[ "${temp}" =~ ${temp_re} ]] || die "The server returned an unexpected temporary file name. No key was created."
  KEY_TEMP="${temp}"

  echo "==> Creating a Google key for ${SA_EMAIL} and streaming it to the server..."
  KEY_PENDING=1
  set +e
  # Output '-' is stdout. The final cat drains the pipe if ssh exits early, so that gcloud still
  # reports the ID of the key it created.
  gcloud iam service-accounts keys create - --iam-account="${SA_EMAIL}" --project="${PROJECT_ID}" \
    2>"${LOCAL_TMP}/gcloud.err" | (
    rc=0
    remote "umask 077 && cat > '${temp}'" || rc=$?
    cat >/dev/null
    exit "${rc}"
  )
  pipe=("${PIPESTATUS[@]}")
  set -e
  NEW_KEY_ID="$(created_key_id)"
  cat "${LOCAL_TMP}/gcloud.err" >&2

  if ((pipe[0] != 0)) && grep -qE 'disableServiceAccountKeyCreation|Key creation is not allowed' "${LOCAL_TMP}/gcloud.err"; then
    KEY_PENDING=0
    remove_key_temp
    die "Organization policy iam.disableServiceAccountKeyCreation blocks key creation in ${PROJECT_ID}. No key was created. An Organization Policy Administrator must allow it for this project, then run this again."
  fi
  if ((pipe[0] != 0)); then
    echo "ERROR: gcloud reported an error while creating the key. Does ${SA_EMAIL} exist? To create it:" >&2
    echo "  mise x -- gcloud iam service-accounts create stream-cab-vps --project=${PROJECT_ID}" >&2
    echo "  mise x -- gcloud projects add-iam-policy-binding ${PROJECT_ID} --member=serviceAccount:${SA_EMAIL} --role=roles/datastore.user --condition=None" >&2
  fi

  if ((pipe[0] == 0 && pipe[1] == 0)); then
    local installed
    # ln is atomic like a rename, but never overwrites a key that appeared meanwhile.
    if installed="$(remote "id=\"\$(python3 -I -c '${VALIDATE_KEY}' '${temp}' '${SA_EMAIL}' '${PROJECT_ID}')\" &&
ln '${temp}' ${LIVE_KEY} && rm -f -- '${temp}' && echo \"\$id\"")"; then
      KEY_PENDING=0
      KEY_TEMP=""
      echo "==> Installed Google key ID ${installed} at ${LIVE_KEY}."
      return 0
    fi
    echo "ERROR: Installing the new key on the server did not report success." >&2
  fi
  settle_new_key || exit 1
  echo "==> The new Google key (ID ${NEW_KEY_ID}) is installed despite the error; continuing."
}

key_state="$(remote "if [ -e ${LIVE_KEY} ] || [ -L ${LIVE_KEY} ]; then echo present; else echo absent; fi")" ||
  die "Could not check for a Google key on the server."
case "${key_state}" in
  present) check_existing_key ;;
  absent) install_new_key ;;
  *) die "Unexpected answer while checking for a Google key on the server." ;;
esac

# ---------------------------------------------------------------------------
# Upload. install.sh deletes the --env and --key files, so it only ever gets these copies.
# ---------------------------------------------------------------------------

echo "==> Uploading the release..."
stage="$(remote 'mktemp -d /root/stream-cab-deploy.XXXXXXXXXX')" || die "Could not create a staging directory."
stage_re='^/root/stream-cab-deploy\.[A-Za-z0-9]+$'
[[ "${stage}" =~ ${stage_re} ]] || die "The server returned an unexpected staging directory name."
REMOTE_STAGE="${stage}"

printf '%s\n' "${ENV_CONTENT}" | remote "umask 077 && cat > '${REMOTE_STAGE}/server.env'" ||
  die "Uploading the env file failed."

scp_host="${VPS_HOST}"
[[ "${VPS_HOST}" != *:* ]] || scp_host="[${VPS_HOST}]"
scp -q "${SSH_OPTS[@]}" "${LOCAL_TMP}/server" "${SCRIPT_DIR}/install.sh" \
  "${SCRIPT_DIR}/stream-cab.service" "${SCRIPT_DIR}/Caddyfile.template" \
  "root@${scp_host}:${REMOTE_STAGE}/" || die "Uploading the release failed."

tls_args=""
if [[ -n "${KEY_FILE}" ]]; then
  # Streamed rather than copied with scp, which would carry over the local file mode.
  remote "umask 077 && cat > '${REMOTE_STAGE}/tls.crt'" <"${CERT_FILE}" || die "Uploading the certificate failed."
  remote "umask 077 && cat > '${REMOTE_STAGE}/tls.key'" <"${KEY_FILE}" || die "Uploading the TLS key failed."
  tls_args="--cert '${REMOTE_STAGE}/tls.crt' --key '${REMOTE_STAGE}/tls.key'"
fi

remote_sum="$(remote "sha256sum '${REMOTE_STAGE}/server'")" || die "Could not verify the uploaded binary."
[[ "${remote_sum%% *}" == "${binary_sum}" ]] || die "Checksum mismatch: the uploaded binary differs from the one built."

# ---------------------------------------------------------------------------
# Install
# ---------------------------------------------------------------------------

echo "==> Running install.sh on the server..."
STAGE_STATE="unknown"
status=0
remote "bash '${REMOTE_STAGE}/install.sh' --version '${VERSION}' --host '${PUBLIC_HOST}' --tls '${TLS_MODE}' --binary '${REMOTE_STAGE}/server' --env '${REMOTE_STAGE}/server.env' ${tls_args}" ||
  status=$?
case "${status}" in
  0 | 2 | 3 | 4 | 75) STAGE_STATE="removable" ;;
esac

# Exit 1 is also what a signalled launcher or a lost systemd-run gives while the install goes on, or
# after its worker was killed part way, so ask the server.
check_failed_install() {
  local state
  # shellcheck disable=SC2016 # expanded on the server
  state="$(remote 'units="$(systemctl list-units --all --no-legend --plain --state=active,activating,deactivating,reloading "stream-cab-install-*")" || exit 1
if [ -n "$units" ]; then echo running
elif [ -e /var/lib/stream-cab-install/pending ] || [ -L /var/lib/stream-cab-install/pending ]; then echo interrupted
else echo idle
fi')" || state="unknown"
  case "${state}" in
    idle)
      STAGE_STATE="removable"
      echo "ERROR: install.sh reported a failure. No install is running now or left interrupted, but the result is not confirmed." >&2
      echo "       Check its log and which release is live:" >&2
      log_command >&2
      echo "  Live:  ssh root@${VPS_HOST} 'readlink /opt/stream-cab/current'" >&2
      exit 1
      ;;
    running)
      STAGE_STATE="running"
      die "install.sh ended with status 1, but an install unit is running on the server."
      ;;
    interrupted)
      STAGE_STATE="interrupted"
      die "install.sh ended with status 1, and an interrupted install is on the server."
      ;;
    *) die "install.sh ended with status 1, and checking whether it is still running failed." ;;
  esac
}

case "${status}" in
  0) ;;
  1) check_failed_install ;;
  2) die "install.sh rejected its arguments and changed nothing. This is a bug in deploy-vps.sh or a version mismatch." 2 ;;
  3) die "The install failed; the previous release was restored and is healthy (on a first install, the service is stopped)." 3 ;;
  4) die "The install failed AND the rollback could not be completed or verified, or an earlier interrupted install could not be undone. The server needs attention now: see its log in /var/log/stream-cab/." 4 ;;
  75) die "Another install is running on the server. install.sh changed nothing; try again when it finishes." 75 ;;
  255) die "install.sh ended with status 255: the SSH connection was lost, or the install was killed on the server." 255 ;;
  *) die "install.sh ended with unexpected status ${status}; it may not have finished." "${status}" ;;
esac
echo "==> Installed ${VERSION} on the server."

# ---------------------------------------------------------------------------
# Check from this computer
# ---------------------------------------------------------------------------

if [[ "${TLS_MODE}" == "internal" ]]; then
  echo "TLS mode 'internal' uses Caddy's own CA: browsers will reject the certificate."
  echo "Skipping the check from this computer."
  exit 0
fi

echo "==> Checking https://${PUBLIC_HOST}/healthz on the VPS from this computer..."
# -q ignores ~/.curlrc, which could turn certificate verification off.
if ! health="$(curl -q -fsS --noproxy '*' --max-time 15 --retry 2 \
  --connect-to "${PUBLIC_HOST}:443:${scp_host}:443" "https://${PUBLIC_HOST}/healthz")"; then
  die "The server is installed, but the check from this computer failed (check the firewall for port 443, the certificate and this computer's network)." 5
fi
[[ "$(printf '%s' "${health}" | tr -d '[:space:]')" == *"\"version\":\"${VERSION}\""* ]] ||
  die "The server is installed and /healthz answered, but it did not report version ${VERSION}." 5
echo "==> ${PUBLIC_HOST} on the VPS answers with version ${VERSION}."
