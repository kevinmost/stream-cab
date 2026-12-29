#!/usr/bin/env bash
set -euo pipefail

# Tests deploy-vps.sh against stub ssh, scp, gcloud, pnpm, go and curl commands, in a throwaway git
# repository. Nothing here reaches a server, Google or fnox: the script under test runs with an
# empty environment plus fake values. The ssh stub runs the remote commands against a fake server
# directory; install.sh itself is simulated.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/test-deploy.XXXXXX")"
WORK="$(cd "${WORK}" && pwd -P)"
trap 'rm -rf "${WORK}"' EXIT

STUBS="${WORK}/stubs"
REMOTE_STUBS="${WORK}/remote-stubs"
TEMPLATE="${WORK}/template"
mkdir -p "${STUBS}" "${REMOTE_STUBS}" "${TEMPLATE}/deploy/vps" "${TEMPLATE}/internal/webui/dist"

PYTHON="$(python3 -c 'import sys; print(sys.executable)')"
GIT="$(command -v git)"

ENC_KEY="00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
CLIENT_SECRET="client secret #1 \"q\" 'a' \\b \\\\ \$HOME \`x\` é€ "
SECRETS=(-e "${ENC_KEY}" -e "client secret #1" -e PRIVATEKEYMATERIAL -e TLSKEYMATERIAL)

# ---------------------------------------------------------------------------
# Stubs
# ---------------------------------------------------------------------------

stub() { # directory name, body on stdin
  { echo '#!/bin/bash'; echo 'set -u'; cat; } >"$1/$2"
  chmod +x "$1/$2"
}
# shellcheck disable=SC2016 # expanded when a stub runs
record='printf "%s" "$(basename "$0")" >>"$CASE/argv.log"; printf " %s" "$@" >>"$CASE/argv.log"; echo >>"$CASE/argv.log"'

stub "${STUBS}" git <<EOF
exec "${GIT}" "\$@"
EOF
stub "${STUBS}" python3 <<EOF
exec "${PYTHON}" "\$@"
EOF

# NO_CLEANUP_LOG: the script cannot create its file for cleanup messages.
stub "${STUBS}" mktemp <<'EOF'
if [ -n "${NO_CLEANUP_LOG:-}" ]; then
  case "$*" in *stream-cab-cleanup*) exit 1 ;; esac
fi
exec /usr/bin/mktemp "$@"
EOF

stub "${STUBS}" pnpm <<EOF
${record}
[ -z "\${PNPM_FAIL:-}" ] || exit 1
rm -f internal/webui/dist/.gitkeep
echo built >internal/webui/dist/index.html
EOF

stub "${STUBS}" go <<EOF
${record}
[ -z "\${GO_FAIL:-}" ] || exit 1
echo "go-env CGO_ENABLED=\${CGO_ENABLED:-} GOOS=\${GOOS:-} GOARCH=\${GOARCH:-}" >>"\$CASE/argv.log"
while [ \$# -gt 0 ]; do
  if [ "\$1" = -o ]; then echo binary >"\$2"; fi
  shift
done
EOF

stub "${STUBS}" curl <<EOF
${record}
[ -z "\${CURL_FAIL:-}" ] || { echo "curl: (7) Failed to connect" >&2; exit 7; }
printf '{"ok":true,"version":"%s"}\n' "\${CURL_VERSION:-\$("${GIT}" -C "\$CASE/repo" rev-parse --short HEAD)}"
EOF

# A stub stops here, once per case, until the driver below has signalled it or closed the output.
# Like ssh, the 'ssh' flavour exits 255 on a signal; gcloud dies from it. The alarm ends a hung test.
cat >"${WORK}/block.py" <<'EOF'
import os, signal, sys, time

for number in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
    signal.signal(number, (lambda *_: os._exit(255)) if sys.argv[1] == "ssh" else signal.SIG_DFL)
signal.alarm(20)
case = os.environ["CASE"]
if not os.path.exists(case + "/ready"):
    open(case + "/ready", "w").close()
    while not os.path.exists(case + "/go"):
        time.sleep(0.02)
EOF

# driver.py SIGNAL|- CLOSE(0|1) COMMAND...: runs the command in its own session, waits until a stub
# blocks, then closes the command's output and/or signals the whole session, as a terminal would.
cat >"${WORK}/driver.py" <<'EOF'
import os, signal, subprocess, sys, time

name, close, command = sys.argv[1], sys.argv[2] == "1", sys.argv[3:]
case = os.environ["CASE"]

def reset():
    for number in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM, signal.SIGPIPE):
        signal.signal(number, signal.SIG_DFL)

process = subprocess.Popen(command, stdin=subprocess.DEVNULL, start_new_session=True, preexec_fn=reset,
                           stdout=subprocess.PIPE if close else None, stderr=subprocess.STDOUT if close else None)

def give_up(message):
    os.killpg(process.pid, signal.SIGKILL)
    print("driver: " + message)
    sys.exit(99)

deadline = time.time() + 20
while not os.path.exists(case + "/ready"):
    if process.poll() is not None:
        print("driver: the script ended before reaching the blocking point")
        sys.exit(99)
    if time.time() > deadline:
        give_up("never reached the blocking point")
    time.sleep(0.02)
if close:
    process.stdout.close()
if name != "-":
    os.killpg(process.pid, getattr(signal, "SIG" + name))
open(case + "/go", "w").close()
try:
    status = process.wait(20)
except subprocess.TimeoutExpired:
    give_up("the script did not end")
sys.exit(status if status >= 0 else 128 - status)
EOF
block="\"${PYTHON}\" \"${WORK}/block.py\""

# check_stdin.sh NAME: records that NAME ran, or reports that it could not read its stdin.
cat >"${WORK}/check_stdin.sh" <<'EOF'
if cat >/dev/null 2>&1; then
  echo "$1" >>"$CASE/stdin.log"
else
  echo "BAD unreadable stdin: $1" >>"$CASE/bad.log"
fi
EOF
check_stdin="/bin/bash \"${WORK}/check_stdin.sh\""

stub "${STUBS}" gcloud <<EOF
${record}
[ -z "\${GOOGLE_APPLICATION_CREDENTIALS:-}" ] || echo "BAD gcloud got GOOGLE_APPLICATION_CREDENTIALS" >>"\$CASE/bad.log"
[ "\${CLOUDSDK_CORE_DISABLE_FILE_LOGGING:-}" = true ] || echo "BAD gcloud file logging is on" >>"\$CASE/bad.log"
case "\$*" in
  "secrets versions access latest --secret=stream-cab-encryption-key --project=test-project")
    [ -z "\${GCLOUD_SECRET_FAIL:-}" ] || { echo "ERROR: PERMISSION_DENIED" >&2; exit 1; }
    printf '%s' "\$FAKE_ENC_KEY"
    ;;
  "iam service-accounts keys create - --iam-account=stream-cab-vps@test-project.iam.gserviceaccount.com --project=test-project")
    if [ -n "\${ORG_POLICY:-}" ]; then
      printf 'ERROR: FAILED_PRECONDITION: Key creation is not allowed on this service account.\n  type: constraints/iam.disableServiceAccountKeyCreation\n' >&2
      exit 1
    fi
    [ -z "\${CREATE_FAIL:-}" ] || { echo "ERROR: deadline exceeded" >&2; exit 1; }
    if [ "\${BLOCK_GCLOUD:-}" = create-none ]; then
      [ -z "\${SSH_DEAD:-}" ] || : >"\$CASE/dead"
      $block gcloud || exit 1
    fi
    sleep "\${CREATE_DELAY:-0}"
    # Another deploy installs a key while this one is being created.
    if [ -n "\${LIVE_KEY_RACE:-}" ]; then
      mkdir -p "\$CASE/server/etc/stream-cab"
      printf '%s\n' "\$LIVE_KEY_RACE" >"\$CASE/server/etc/stream-cab/gcp.json"
      cp "\$CASE/server/etc/stream-cab/gcp.json" "\$CASE/live.expected"
    fi
    printf 'abc123 \n' >>"\$CASE/keys"
    printf '{"type":"service_account","project_id":"test-project","private_key_id":"abc123","private_key":"PRIVATEKEYMATERIAL","client_email":"%s"}\n' \\
      "\${NEW_KEY_EMAIL:-stream-cab-vps@test-project.iam.gserviceaccount.com}" || exit 1
    case "\${BLOCK_GCLOUD:-}" in
      create-early | create-late)
        # So that the server's temporary file holds the key when the signal arrives.
        for _ in {1..500}; do
          grep -q client_email "\$CASE"/server/etc/stream-cab/.gcp.json.* 2>/dev/null && break
          sleep 0.02
        done
        ;;
    esac
    [ "\${BLOCK_GCLOUD:-}" != create-early ] || $block gcloud || exit 1
    echo "created key [abc123] of type [json] as [-] for [stream-cab-vps@test-project.iam.gserviceaccount.com]" >&2
    [ "\${BLOCK_GCLOUD:-}" != create-late ] || $block gcloud || exit 1
    ;;
  "iam service-accounts keys list --iam-account=stream-cab-vps@test-project.iam.gserviceaccount.com --project=test-project --managed-by=user --format=value(name.basename(),disabled)")
    [ -z "\${KEYS_LIST_FAIL:-}" ] || { echo "ERROR: PERMISSION_DENIED" >&2; exit 1; }
    cat "\$CASE/keys"
    ;;
  "iam service-accounts keys delete "*" --iam-account=stream-cab-vps@test-project.iam.gserviceaccount.com --project=test-project --quiet")
    [ -z "\${CHECK_STDIN:-}" ] || $check_stdin 'key deletion'
    [ "\${BLOCK_GCLOUD:-}" != delete ] || $block gcloud || exit 1
    [ -z "\${DELETE_FAIL:-}" ] || exit 1
    grep -v "^\$5 " "\$CASE/keys" >"\$CASE/keys.new"
    mv "\$CASE/keys.new" "\$CASE/keys"
    ;;
  *)
    echo "BAD unexpected gcloud call: \$*" >>"\$CASE/bad.log"
    exit 99
    ;;
esac
EOF

# Knobs: SSH_UNREACHABLE; SSH_FAIL (matching command does not run, exit 255); SSH_DROP (runs, then
# exit 255); SSH_DEAD (after a failed or dropped command, a signal to a blocked one, or a signal
# during gcloud's create-none, nothing else gets through); BLOCK_SSH (a matching command blocks,
# after running unless BLOCK_WHEN=before); LIVE_EXTRA (another line in the reply to the check of a
# new key); CHECK_STDIN (the cleanup's server commands, and 'keys delete' in gcloud, record whether
# their stdin can be read). Remote commands start with umask 022, as root's do.
stub "${STUBS}" ssh <<EOF
trap 'exit 255' HUP INT TERM
${record}
opts=""
while [ "\$1" = -o ]; do opts="\$opts \$2"; shift 2; done
for o in BatchMode=yes StrictHostKeyChecking=yes ConnectTimeout= ServerAliveInterval=; do
  case "\$opts" in *"\$o"*) ;; *) echo "BAD ssh without \$o" >>"\$CASE/bad.log" ;; esac
done
case "\$1" in root@*) ;; *) echo "BAD ssh not as root" >>"\$CASE/bad.log" ;; esac
command="\$2"
original="\$2"
if [ -n "\${CHECK_STDIN:-}" ]; then
  case "\$command" in
    *"printf 'staged '"*) $check_stdin 'staged check' ;;
    "rm -rf -- '/root/"*) $check_stdin 'staging removal' ;;
  esac
fi
[ -z "\${SSH_UNREACHABLE:-}" ] && [ ! -e "\$CASE/dead" ] || exit 255
drop() { [ -z "\${SSH_DEAD:-}" ] || : >"\$CASE/dead"; exit 255; }
if [ -n "\${SSH_FAIL:-}" ]; then case "\$command" in *"\$SSH_FAIL"*) drop ;; esac; fi
S="\$CASE/server"
status=0
output=""
pause() { # before or after
  [ -n "\${BLOCK_SSH:-}" ] && [ "\${BLOCK_WHEN:-after}" = "\$1" ] || return 0
  case "\$original" in *"\$BLOCK_SSH"*) ;; *) return 0 ;; esac
  trap drop HUP INT TERM
  $block ssh || drop
}
pause before
case "\$command" in
  "bash '/root/"*"/install.sh'"*)
    eval "set -- \${command#bash }"
    script="\$1"; shift
    [ -f "\$S\$script" ] || echo "BAD install.sh was not uploaded" >>"\$CASE/bad.log"
    printf '%s\n' "\$@" >"\$CASE/install.args"
    staged="\$S\${script%/*}"
    [ "\$(cat "\$staged/server")" = binary ] || echo "BAD the uploaded binary differs" >>"\$CASE/bad.log"
    for file in install.sh stream-cab.service Caddyfile.template; do
      cmp -s "\$staged/\$file" "\$CASE/repo/deploy/vps/\$file" || echo "BAD uploaded \$file differs" >>"\$CASE/bad.log"
    done
    for secret in "\$FAKE_ENC_KEY" PRIVATEKEYMATERIAL TLSKEYMATERIAL; do
      if grep -rqF -- "\$secret" "\$CASE/tmp" "\$CASE/repo"; then echo "BAD secret on local disk" >>"\$CASE/bad.log"; fi
    done
    while [ \$# -gt 1 ]; do
      case "\$1" in
        --env) cp "\$S\$2" "\$CASE/server.env.seen"; "${PYTHON}" -c 'import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "\$S\$2" >"\$CASE/env.mode"; rm "\$S\$2" ;;
        --cert) cp "\$S\$2" "\$CASE/tls.crt.seen" ;;
        --key) cp "\$S\$2" "\$CASE/tls.key.seen"; "${PYTHON}" -c 'import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "\$S\$2" >"\$CASE/key.mode"; rm "\$S\$2" ;;
      esac
      shift 2
    done
    status="\${INSTALL_RC:-0}"
    ;;
  *)
    command="\${command//\/etc\//\$S/etc/}"
    command="\${command//\/root\//\$S/root/}"
    command="\${command//\/run\/systemd/\$S/run/systemd}"
    command="\${command//\/var\/lib\//\$S/var/lib/}"
    output="\$(umask 022; PATH="${REMOTE_STUBS}:\$PATH" /bin/bash -c "\$command")" || status=\$?
    ;;
esac
pause after
if [ -n "\${LIVE_EXTRA:-}" ]; then
  case "\$original" in *"printf 'staged '"*) output="\$output"\$'\\n'"\$LIVE_EXTRA" ;; esac
fi
[ -z "\$output" ] || printf '%s\n' "\${output//\$S/}"
if [ -n "\${SSH_DROP:-}" ]; then case "\$original" in *"\$SSH_DROP"*) drop ;; esac; fi
exit "\$status"
EOF

stub "${STUBS}" scp <<EOF
${record}
[ -z "\${SCP_FAIL:-}" ] || exit 1
[ -z "\${BLOCK_SCP:-}" ] || $block ssh || exit 255
for o in BatchMode=yes StrictHostKeyChecking=yes ConnectTimeout= ServerAliveInterval=; do
  case " \$* " in *" -o \$o"*) ;; *) echo "BAD scp without \$o" >>"\$CASE/bad.log" ;; esac
done
files=()
while [ \$# -gt 1 ]; do
  case "\$1" in
    -o) shift 2 ;;
    -q) shift ;;
    *) files+=("\$1"); shift ;;
  esac
done
dest="\$CASE/server\${1##*:}"
cp "\${files[@]}" "\$dest"
[ -z "\${CORRUPT:-}" ] || echo corrupted >>"\$dest/server"
EOF

# LATE_LN: an 'ln' left over from a lost session completes just before the temporary key is removed.
stub "${REMOTE_STUBS}" rm <<'EOF'
if [ -n "${LATE_LN:-}" ]; then
  case "${3:-}" in
    */.gcp.json.*) [ -f "$3" ] && ln "$3" "${3%/*}/gcp.json" && : >"$CASE/late-ln.ran" ;;
  esac
fi
exec /bin/rm "$@"
EOF
stub "${REMOTE_STUBS}" id <<'EOF'
echo "${REMOTE_UID:-0}"
EOF
stub "${REMOTE_STUBS}" uname <<'EOF'
echo "${REMOTE_ARCH:-x86_64}"
EOF
stub "${REMOTE_STUBS}" stat <<EOF
"${PYTHON}" -c 'import os,sys; print("%s:%o" % (sys.argv[2], os.stat(sys.argv[1]).st_mode & 0o777))' "\$3" "\${REMOTE_OWNER:-0}"
EOF
stub "${REMOTE_STUBS}" sha256sum <<EOF
"${PYTHON}" -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest(), "", sys.argv[1])' "\$1"
EOF
for tool in systemd-run journalctl flock openssl realpath apt-get runuser getent ip; do
  stub "${REMOTE_STUBS}" "${tool}" </dev/null
done
stub "${REMOTE_STUBS}" systemctl <<'EOF'
[ "${1:-}" = list-units ] || exit 0
echo "$*" >>"$CASE/systemctl.log"
[ -z "${UNIT_CHECK_FAIL:-}" ] || exit 1
[ -z "${UNIT_ACTIVE:-}" ] || echo "stream-cab-install-1.service loaded $UNIT_ACTIVE running install"
EOF

# ---------------------------------------------------------------------------
# Throwaway repository
# ---------------------------------------------------------------------------

cp "${SCRIPT_DIR}/deploy-vps.sh" "${SCRIPT_DIR}/install.sh" "${SCRIPT_DIR}/stream-cab.service" \
  "${SCRIPT_DIR}/Caddyfile.template" "${TEMPLATE}/deploy/vps/"
printf '/internal/webui/dist/*\n!/internal/webui/dist/.gitkeep\n' >"${TEMPLATE}/.gitignore"
: >"${TEMPLATE}/internal/webui/dist/.gitkeep"
(
  export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
  cd "${TEMPLATE}"
  "${GIT}" init -q
  "${GIT}" add -A
  "${GIT}" -c user.name=t -c user.email=t@invalid -c commit.gpgsign=false commit -q -m test
)

# ---------------------------------------------------------------------------
# Harness
# ---------------------------------------------------------------------------

FAILED=0
CASES=0
CASE=""
NAME=""
STATUS=0

new_case() { # name
  NAME="$1"
  CASES=$((CASES + 1))
  CASE="${WORK}/case${CASES}"
  mkdir -p "${CASE}/tmp" "${CASE}/home" "${CASE}/server/etc" "${CASE}/server/root" "${CASE}/server/run/systemd/system"
  cp -R "${TEMPLATE}" "${CASE}/repo"
  echo 'ID=ubuntu' >"${CASE}/server/etc/os-release"
  : >"${CASE}/argv.log"
  : >"${CASE}/bad.log"
  # A key that belongs to someone else and must survive every case.
  echo 'ffff0000 ' >"${CASE}/keys"
  DRIVE=()
  FLAGS=()
  STUB_PATH=""
  CLOSED=0
  ETC_MAY_CHANGE=0
  NO_LOG=0
  LOG_KEPT=0
  TLS_ENV=(HUB_VPS_TLS_MODE=internal)
  WRAP=() # a command that changes something and then runs the script
}

# Files, links, modes and contents under the fake /etc; empty directories do not count.
etc_state() {
  (cd "${CASE}/server/etc" && find . ! -type d -exec ls -ln {} \; && find . -type f -exec cksum {} +) | sort
}

server_key() { # json fields override: email, key id, mode
  mkdir -p "${CASE}/server/etc/stream-cab"
  printf '{"type":"service_account","project_id":"test-project","private_key_id":"%s","private_key":"PRIVATEKEYMATERIAL","client_email":"%s"}\n' \
    "${2:-beef01}" "${1:-stream-cab-vps@test-project.iam.gserviceaccount.com}" >"${CASE}/server/etc/stream-cab/gcp.json"
  chmod "${3:-600}" "${CASE}/server/etc/stream-cab/gcp.json"
  echo 'beef01 ' >>"${CASE}/keys"
}

deploy() { # VAR=value overrides
  STATUS=0
  ETC_BEFORE="$(etc_state)"
  env -i PATH="${STUB_PATH:-${STUBS}:/usr/bin:/bin}" HOME="${CASE}/home" TMPDIR="${CASE}/tmp" CASE="${CASE}" \
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
    GOOGLE_APPLICATION_CREDENTIALS=/nonexistent FAKE_ENC_KEY="${ENC_KEY}" \
    HUB_VPS_HOST=vps.test.invalid HUB_GCP_PROJECT_ID=test-project HUB_BASE_URL=https://cab.test.invalid/ \
    HUB_CONTACT_EMAIL=ops@test.invalid HUB_GOOGLE_CLIENT_ID=client-id \
    HUB_GOOGLE_CLIENT_SECRET="${CLIENT_SECRET}" \
    HUB_DEMO_ASSETS_URL=https://demo.test.invalid/demo.zip \
    ${TLS_ENV[@]+"${TLS_ENV[@]}"} \
    "$@" ${DRIVE[@]+"${DRIVE[@]}"} ${WRAP[@]+"${WRAP[@]}"} /bin/bash ${FLAGS[@]+"${FLAGS[@]}"} "${CASE}/repo/deploy/vps/deploy-vps.sh" \
    >"${CASE}/out" 2>&1 </dev/null || STATUS=$?
  check_invariants
}

# Runs deploy, and when a stub blocks, sends the signal (or "-" for none) to the script's session.
# CLOSED=1 also closes the script's output first.
interrupt() { # signal, VAR=value overrides
  DRIVE=("${PYTHON}" "${WORK}/driver.py" "$1" "${CLOSED}")
  shift
  deploy "$@"
}

fail() {
  FAILED=1
  echo "FAIL  ${NAME}: $1"
  sed 's/^/        | /' "${CASE}/out"
}

# Checks that hold for every run.
check_invariants() {
  [[ ! -s "${CASE}/bad.log" ]] || fail "$(cat "${CASE}/bad.log")"
  ! grep -qF "${SECRETS[@]}" "${CASE}/argv.log" || fail "secret in process arguments"
  ! grep -qF "${SECRETS[@]}" "${CASE}/out" || fail "secret in output"
  ! grep -rqF "${SECRETS[@]}" "${CASE}/tmp" "${CASE}/repo" "${CASE}/home" || fail "secret left in a local file"
  check_temp_files
  ! sed -E 's/(stream-cab-deploy|test-deploy)\.[A-Za-z0-9]+/\1.X/g' "${CASE}/argv.log" |
    grep -Eq 'gcloud (run|beta run|dns|domains)|secrets (create|versions add)|cloudflare|dns' ||
    fail "forbidden gcloud or DNS call"
  grep -q '^ffff0000 ' "${CASE}/keys" || fail "deleted a key it did not create"
  ((CLOSED == 1)) || grep -qF 'DNS was not changed.' "${CASE}/out" || fail "did not say that DNS was not changed"
  check_etc
}

# Nothing is left in TMPDIR, except the cleanup messages after a signal (NO_LOG=1: there is no such
# file) or after another failure that could not show them (LOG_KEPT=1). The other checks above also
# search that file for secrets.
check_temp_files() {
  local stopped=0 logs log mode others
  case "${STATUS}" in 129 | 130 | 141 | 143) stopped=1 ;; esac
  others="$(ls -A "${CASE}/tmp")"
  if (((stopped == 1 && NO_LOG == 0) || LOG_KEPT == 1)); then
    logs=("${CASE}"/tmp/stream-cab-cleanup.*)
    log="${logs[0]}"
    [[ ${#logs[@]} == 1 && -f "${log}" ]] || fail "no single message file"
    mode="$("${PYTHON}" -c 'import os,sys; print("%o" % (os.stat(sys.argv[1]).st_mode & 0o7777))' "${log}")" || mode="missing"
    [[ "${mode}" == 600 ]] || fail "message file has mode ${mode}, expected 600"
    if ((CLOSED == 0)); then
      says "please wait, and do not press Ctrl-C again."
      says "Cleanup messages go to ${log} and are shown here at the end."
      says "Cleanup messages were kept in ${log}"
    fi
    others="$(printf '%s\n' "${others}" | grep -v '^stream-cab-cleanup\.' || true)"
  elif ((CLOSED == 0)); then
    never_says "do not press Ctrl-C again"
    never_says "Cleanup messages were kept"
  fi
  [[ -z "${others}" ]] || fail "local temporary files left behind"
}

# Unless install.sh ran, only a new key may change /etc, and only by adding the live key file.
check_etc() {
  if [[ -e "${CASE}/install.args" ]] || ((ETC_MAY_CHANGE == 1)); then return 0; fi
  local after before="${ETC_BEFORE}"
  after="$(etc_state)"
  if grep -qs '"private_key_id":"abc123"' "${CASE}/server/etc/stream-cab/gcp.json"; then
    after="$(printf '%s\n' "${after}" | grep -v 'stream-cab/gcp\.json$' || true)"
    before="$(printf '%s\n' "${before}" | grep -v 'stream-cab/gcp\.json$' || true)"
  fi
  [[ "${after}" == "${before}" ]] || fail "the server's /etc changed"
}

status_is() { [[ "${STATUS}" == "$1" ]] || fail "exit ${STATUS}, expected $1"; }
says() { grep -qF -- "$1" "${CASE}/out" || fail "output lacks: $1"; }
never_says() { ! grep -qF -- "$1" "${CASE}/out" || fail "output has: $1"; }
log_says() { grep -qsF -- "$1" "${CASE}"/tmp/stream-cab-cleanup.* || fail "message file lacks: $1"; }
called() { grep -qF -- "$1" "${CASE}/argv.log" || fail "expected call: $1"; }
not_called() { ! grep -qF -- "$1" "${CASE}/argv.log" || fail "unexpected call: $1"; }
no_server_contact() {
  not_called 'ssh '
  not_called 'scp '
  not_called 'keys create'
}
server_key_absent() { [[ ! -e "${CASE}/server/etc/stream-cab/gcp.json" ]] || fail "a key was installed"; }
server_key_is() {
  grep -q "\"private_key_id\":\"$1\"" "${CASE}/server/etc/stream-cab/gcp.json" 2>/dev/null || fail "server key is not $1"
}
no_temp_key() { [[ -z "$(ls "${CASE}"/server/etc/stream-cab/.gcp.json.* 2>/dev/null)" ]] || fail "temporary key left on server"; }
staging_removed() { [[ -z "$(ls -A "${CASE}/server/root")" ]] || fail "staging directory left on server"; }
staging_kept() { [[ -n "$(ls -A "${CASE}/server/root")" ]] || fail "staging directory was removed"; }
new_key_deleted() {
  called 'keys delete abc123 '
  ! grep -q '^abc123 ' "${CASE}/keys" || fail "new key still exists"
}
new_key_kept() {
  not_called 'keys delete'
  grep -q '^abc123 ' "${CASE}/keys" || fail "new key is gone"
}
not_installed() { [[ ! -e "${CASE}/install.args" ]] || fail "install.sh ran"; }
mode_is() { # path under the fake server, octal mode
  local mode
  mode="$("${PYTHON}" -c 'import os,sys; print("%o" % (os.stat(sys.argv[1]).st_mode & 0o7777))' "${CASE}/server$1")" || mode="missing"
  [[ "${mode}" == "$2" ]] || fail "$1 has mode ${mode}, expected $2"
}
# What is said about an install whose staging directory was kept, by what is known about it.
says_running() {
  says "An install unit is running on the server; it should finish or roll back by itself."
  says "may still be using it"
  never_says "state is not known"
  never_says "No install is running"
}
says_interrupted() {
  says "No install is running, but one was interrupted. The next deploy will try to undo it; if it cannot, it will say how to repair it by hand."
  never_says "will be undone"
  never_says "may still be using"
  never_says "by itself"
  never_says "may still be running"
  never_says "state is not known"
}
says_unknown() {
  says "may still be running or may have finished; its state is not known."
  never_says "by itself"
  never_says "An install unit is running"
  never_says "No install is running"
}

# ---------------------------------------------------------------------------
# Inputs
# ---------------------------------------------------------------------------

for var in HUB_VPS_HOST HUB_GCP_PROJECT_ID HUB_BASE_URL HUB_CONTACT_EMAIL HUB_GOOGLE_CLIENT_ID \
  HUB_GOOGLE_CLIENT_SECRET; do
  new_case "missing ${var}"
  deploy "${var}="
  status_is 1
  says "Set ${var}"
  no_server_contact
done

bad_input() { # message, VAR=value...
  local message="$1"
  shift
  new_case "bad input: $*"
  deploy "$@"
  status_is 1
  says "${message}"
  no_server_contact
  not_called 'go build'
}
for host in -oProxyCommand=x 'root@h' 'a b' 'h;id' '[::1]' 'h/x' 'a:22' "h'x"; do
  bad_input "HUB_VPS_HOST must be" "HUB_VPS_HOST=${host}"
done
for url in http://cab.test.invalid https://cab.test.invalid:8443 https://cab.test.invalid/x \
  https://Cab.test.invalid https://u@cab.test.invalid https://localhost; do
  bad_input "HUB_BASE_URL must be" "HUB_BASE_URL=${url}"
done
bad_input "HUB_VPS_TLS_MODE must be" HUB_VPS_TLS_MODE=none

for mode in unset empty; do
  new_case "HUB_VPS_TLS_MODE ${mode}"
  TLS_ENV=()
  [[ "${mode}" == unset ]] || TLS_ENV=(HUB_VPS_TLS_MODE=)
  deploy
  status_is 1
  says "Set HUB_VPS_TLS_MODE to internal (testing only: browsers reject it), file or acme. It applies to every deploy, so save the one in use."
  no_server_contact
  not_called 'gcloud '
  not_called 'pnpm '
  not_called 'go build'
done
bad_input "not a valid project ID" "HUB_GCP_PROJECT_ID=a'b"
: >"${WORK}/c.pem"
bad_input "together" HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/c.pem"
bad_input "together" HUB_VPS_TLS_MODE=file "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "only apply to" "HUB_VPS_CERT_FILE=${WORK}/c.pem" "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "not a readable file" HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/none" "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "control character" "HUB_GOOGLE_CLIENT_SECRET=a
b"
bad_input "control character" "HUB_GOOGLE_CLIENT_ID=a$(printf '\t')b"
bad_input "control character" "HUB_CONTACT_EMAIL=a$(printf '\r')"

for host in 192.0.2.7 2001:db8::7; do
  new_case "address ${host}"
  deploy "HUB_VPS_HOST=${host}"
  status_is 0
  called "root@${host} "
done
called 'root@[2001:db8::7]:/root/'

# ---------------------------------------------------------------------------
# Tree, encryption key, build
# ---------------------------------------------------------------------------

new_case "modified file"
echo '# x' >>"${CASE}/repo/deploy/vps/stream-cab.service"
deploy
status_is 1
says "git tree is not clean"
no_server_contact

new_case "untracked file"
: >"${CASE}/repo/stray"
deploy
status_is 1
says "?? stray"
no_server_contact

new_case "another deletion"
rm "${CASE}/repo/.gitignore"
deploy
status_is 1
says "git tree is not clean"
no_server_contact

new_case "deleted .gitkeep is allowed"
rm "${CASE}/repo/internal/webui/dist/.gitkeep"
deploy
status_is 0

for bad in "${ENC_KEY}0" "${ENC_KEY%?}" "${ENC_KEY%?}g" ""; do
  new_case "bad encryption key (${#bad} characters)"
  deploy "FAKE_ENC_KEY=${bad}"
  status_is 1
  says "not exactly 64 hex characters"
  no_server_contact
done

new_case "secret unreadable"
deploy GCLOUD_SECRET_FAIL=1
status_is 1
says "Cannot read the secret"
no_server_contact

new_case "web build fails"
deploy PNPM_FAIL=1
status_is 1
no_server_contact

# ---------------------------------------------------------------------------
# Server checks
# ---------------------------------------------------------------------------

for knob in SSH_UNREACHABLE=1 REMOTE_UID=1000 REMOTE_ARCH=aarch64; do
  new_case "server check: ${knob}"
  deploy "${knob}"
  status_is 1
  says "Cannot use the server over SSH"
  not_called 'keys create'
  server_key_absent
done

new_case "server is not Ubuntu"
echo 'ID=debian' >"${CASE}/server/etc/os-release"
deploy
status_is 1
says "not Ubuntu"
not_called 'keys create'

# ---------------------------------------------------------------------------
# New Google key
# ---------------------------------------------------------------------------

new_case "first install"
deploy
status_is 0
says "Installed Google key ID abc123"
says "browsers will reject the certificate"
server_key_is abc123
mode_is /etc/stream-cab/gcp.json 600
mode_is /etc/stream-cab 700
no_temp_key
new_key_kept
staging_removed
not_called 'curl '
called 'pnpm --dir web run build'
called "go build -trimpath -ldflags -s -w -X main.version=$("${GIT}" -C "${CASE}/repo" rev-parse --short HEAD) -o "
called 'go-env CGO_ENABLED=0 GOOS=linux GOARCH=amd64'
[[ "$(tr '\n' ' ' <"${CASE}/install.args")" =~ ^--version\ [0-9a-f]+\ --host\ cab\.test\.invalid\ --tls\ internal\ --binary\ /root/[^\ ]+/server\ --env\ /root/[^\ ]+/server\.env\ $ ]] ||
  fail "wrong install.sh arguments: $(tr '\n' ' ' <"${CASE}/install.args")"
[[ "$(cat "${CASE}/env.mode")" == "0o600" ]] || fail "env file mode is not 0600"

# Undo systemd's double-quote escaping and compare with the originals.
env_value() {
  # shellcheck disable=SC2016 # a literal sed expression
  sed -n "s/^$1=\"\(.*\)\"\$/\1/p" "${CASE}/server.env.seen" | sed 's/\\\(["\\$`]\)/\1/g'
}
env_is() { [[ "$(env_value "$1")" == "$2" ]] || fail "env $1 is wrong"; }
env_is STORE_BACKEND firestore
env_is GCP_PROJECT_ID test-project
env_is GITHUB_REPO kevinmost/stream-cab
env_is PUBLIC_BASE_URL https://cab.test.invalid
env_is CONTACT_EMAIL ops@test.invalid
env_is GOOGLE_CLIENT_ID client-id
env_is GOOGLE_CLIENT_SECRET "${CLIENT_SECRET}"
env_is ENCRYPTION_KEY_HEX "${ENC_KEY}"
env_is DEMO_ASSETS_URL https://demo.test.invalid/demo.zip
! grep -q DEMO_ASSETS_SHA256 "${CASE}/server.env.seen" || fail "an unset demo variable was written"
[[ "$(wc -l <"${CASE}/server.env.seen" | tr -d ' ')" == 9 ]] || fail "env file does not have 9 lines"
# shellcheck disable=SC2016 # the literal text expected in the env file
grep -qF 'GOOGLE_CLIENT_SECRET="client secret #1 \"q\" '"'a'"' \\b \\\\ \$HOME \`x\` é€ "' "${CASE}/server.env.seen" ||
  fail "client secret is not escaped as systemd expects"

new_case "organization policy"
deploy ORG_POLICY=1
status_is 1
says "iam.disableServiceAccountKeyCreation blocks key creation"
says "No key was created"
not_called 'keys delete'
server_key_absent
no_temp_key
not_installed

new_case "key creation fails without a key"
deploy CREATE_FAIL=1
status_is 1
says "No Google key was deleted."
never_says "Nothing was deleted"
says "gcloud reported an error while creating the key"
never_says "could not create the key"
not_called 'keys delete'
not_installed

new_case "new key fails validation"
deploy NEW_KEY_EMAIL=other@test-project.iam.gserviceaccount.com
status_is 1
says "The new key (ID abc123) was deleted"
says "Cleaning up..."                  # said at once, before the cleanup's server commands
says "Cleaning up after exit status 1." # copied from the message file, which is then removed
new_key_deleted
server_key_absent
no_temp_key
not_installed

new_case "upload of the key fails"
deploy "SSH_FAIL=cat > '/etc/stream-cab" CREATE_DELAY=1
status_is 1
says "The new key (ID abc123) was deleted"
new_key_deleted
server_key_absent
no_temp_key

new_case "drop after the key was installed"
deploy "SSH_DROP=ln '/etc/stream-cab"
status_is 0
says "is installed despite the error"
new_key_kept
server_key_is abc123

new_case "drop before the key was installed"
deploy "SSH_FAIL=ln '/etc/stream-cab"
status_is 1
says "Installing the new key on the server did not report success"
says "The new key (ID abc123) was deleted"
new_key_deleted
server_key_absent
no_temp_key

# The key is installed, but the server's reply gives two values for the live key.
new_case "a malformed live key ID keeps the new key"
deploy "SSH_DROP=ln '/etc/stream-cab" "LIVE_EXTRA=live beef01"
status_is 1
says "exists but its key ID cannot be read, so the new Google key (ID abc123) was KEPT"
new_key_kept
server_key_is abc123
no_temp_key
not_installed

new_case "drop and server unreachable"
ETC_MAY_CHANGE=1 # the temporary key cannot be removed
deploy "SSH_FAIL=ln '/etc/stream-cab" SSH_DEAD=1
status_is 1
says "new Google key (ID abc123) was KEPT"
says "could not be checked"
says "keys delete abc123"
says "keys list"
new_key_kept
not_installed

new_case "a leftover ln completes just before the temporary key is removed"
deploy "SSH_FAIL=ln '/etc/stream-cab" LATE_LN=1
status_is 0
[[ -e "${CASE}/late-ln.ran" ]] || fail "the leftover ln did not run"
says "is installed despite the error"
new_key_kept
server_key_is abc123
no_temp_key

says_delete_failed() {
  says "so did deleting it (ID abc123)"
  says "The key may already be gone: the Check command below shows it."
  says "Check:  mise x -- gcloud iam service-accounts keys list"
  says "keys delete abc123"
  never_says "was deleted"
}

new_case "deleting the new key fails"
deploy "SSH_FAIL=ln '/etc/stream-cab" DELETE_FAIL=1
status_is 1
says_delete_failed

# The live key must survive byte for byte; replacing 'ln' with 'mv -f' must fail this.
live_key_survives() {
  cmp -s "${CASE}/live.expected" "${CASE}/server/etc/stream-cab/gcp.json" || fail "the live key was overwritten"
  no_temp_key
  not_installed
}
OTHER_KEY='{"type":"service_account","project_id":"test-project","private_key_id":"cafe01","private_key":"x","client_email":"stream-cab-vps@test-project.iam.gserviceaccount.com"}'

new_case "a key appears while one is created"
ETC_MAY_CHANGE=1
deploy "LIVE_KEY_RACE=${OTHER_KEY}"
status_is 1
says "The new key (ID abc123) was deleted"
new_key_deleted
live_key_survives

new_case "an unreadable key appears while one is created"
ETC_MAY_CHANGE=1
deploy LIVE_KEY_RACE=junk
status_is 1
says "exists but its key ID cannot be read, so the new Google key (ID abc123) was KEPT"
says "delete it only if they differ"
says "The temporary key file /etc/stream-cab/.gcp.json."
new_key_kept
live_key_survives

new_case "upload fails after a new key was installed"
deploy SCP_FAIL=1
status_is 1
says "Uploading the release failed."
new_key_kept
server_key_is abc123
staging_removed

new_case "remote mktemp for the key fails"
deploy "SSH_FAIL=mktemp /etc/"
status_is 1
says "Could not prepare a file for the Google key on the server. No key was created."
not_called 'keys create'
no_temp_key

new_case "bash -x with a new key"
FLAGS=(-x)
deploy
status_is 0

# ---------------------------------------------------------------------------
# Signals
# ---------------------------------------------------------------------------

deleted_after() { # status
  status_is "$1"
  says "The new key (ID abc123) was deleted"
  new_key_deleted
  server_key_absent
  no_temp_key
  not_installed
}
kept_installed_after() { # status
  status_is "$1"
  says "The new Google key (ID abc123) is installed and was kept."
  new_key_kept
  server_key_is abc123
  no_temp_key
  not_installed
}

for signal in INT:130 HUP:129 TERM:143; do
  new_case "${signal%:*} during key creation, before the ID is printed"
  interrupt "${signal%:*}" BLOCK_GCLOUD=create-early
  deleted_after "${signal#*:}"

  new_case "${signal%:*} during ln, after it ran"
  interrupt "${signal%:*}" "BLOCK_SSH=ln '/etc/stream-cab"
  kept_installed_after "${signal#*:}"
done

new_case "INT during key creation, after the ID is printed"
interrupt INT BLOCK_GCLOUD=create-late
deleted_after 130

new_case "INT during key creation, before there is a key"
interrupt INT BLOCK_GCLOUD=create-none
status_is 130
says "Cannot tell whether a new Google key was created, or its ID. No Google key was deleted."
never_says "Nothing was deleted"
says "keys list"
not_called 'keys delete'
no_temp_key
not_installed

new_case "INT before there is a key, then the server is unreachable"
ETC_MAY_CHANGE=1 # the temporary file cannot be removed
interrupt INT BLOCK_GCLOUD=create-none SSH_DEAD=1
status_is 130
says "could not be checked and the new key's ID is unknown. No Google key was deleted."
never_says "Nothing was deleted"
temp_keys=("${CASE}"/server/etc/stream-cab/.gcp.json.*)
[[ -f "${temp_keys[0]}" ]] || fail "no temporary file on the server"
says "rm -f /etc/stream-cab/${temp_keys[0]##*/}'"
not_called 'keys delete'
not_installed

new_case "INT during ln, before it ran"
interrupt INT "BLOCK_SSH=ln '/etc/stream-cab" BLOCK_WHEN=before
deleted_after 130

new_case "INT during ln, then the server is unreachable"
ETC_MAY_CHANGE=1
interrupt INT "BLOCK_SSH=ln '/etc/stream-cab" BLOCK_WHEN=before SSH_DEAD=1
status_is 130
says "new Google key (ID abc123) was KEPT"
says "could not be checked"
says "rm -f /etc/stream-cab/.gcp.json."
new_key_kept

new_case "INT during key deletion"
interrupt INT "SSH_FAIL=ln '/etc/stream-cab" BLOCK_GCLOUD=delete
deleted_after 130

new_case "INT during a key deletion that then fails"
interrupt INT "SSH_FAIL=ln '/etc/stream-cab" BLOCK_GCLOUD=delete DELETE_FAIL=1
status_is 130
says_delete_failed
no_temp_key

for when in before after; do
  new_case "INT during the key's mktemp (${when} it ran)"
  interrupt INT "BLOCK_SSH=mktemp /etc/" "BLOCK_WHEN=${when}"
  status_is 130
  not_called 'keys create'
  no_temp_key
  server_key_absent
done

new_case "INT during install.sh"
server_key
interrupt INT "BLOCK_SSH=/install.sh' --version"
status_is 130
says "was NOT removed"
says_unknown
says "/var/log/stream-cab/install-"
says "systemctl list-units"
staging_kept

new_case "output closed during the upload"
server_key
CLOSED=1
interrupt - BLOCK_SCP=1
status_is 141
staging_removed
not_installed
log_says "DNS was not changed."

# With SIGPIPE ignored, the first write to the closed output fails instead of signalling.
new_case "output closed during the upload, SIGPIPE ignored from the start"
server_key
CLOSED=1
LOG_KEPT=1
WRAP=(/bin/bash -c 'trap "" PIPE; exec "$@"' ignore-pipe)
interrupt - BLOCK_SCP=1
status_is 1
staging_removed
not_installed
log_says "Cleaning up after exit status 1."
log_says "DNS was not changed."

new_case "HUP with output closed during ln"
CLOSED=1
interrupt HUP "BLOCK_SSH=ln '/etc/stream-cab" BLOCK_WHEN=before
status_is 129
new_key_deleted
server_key_absent
no_temp_key
log_says "The new key (ID abc123) was deleted"

# The output can close while the script is still cleaning up, for example when it writes to a pipe
# whose reader has ended or its terminal is closed. Here the key is installed, but the script has not
# heard so.
new_case "INT with output closed during ln, after it ran"
CLOSED=1
interrupt INT "BLOCK_SSH=ln '/etc/stream-cab"
status_is 130
new_key_kept
server_key_is abc123
no_temp_key
log_says "WARN: Stopped while installing a new Google key."
log_says "The new Google key (ID abc123) is installed and was kept."
log_says "DNS was not changed."

new_case "INT with output closed during ln, after it ran, without a message file"
CLOSED=1
NO_LOG=1
interrupt INT "BLOCK_SSH=ln '/etc/stream-cab" NO_CLEANUP_LOG=1
status_is 130
new_key_kept
server_key_is abc123
no_temp_key

# Without the key's ID from gcloud, two 'staged' lines do not name one key, so none is deleted.
new_case "INT before the ID is printed, two staged key IDs in the reply"
interrupt INT BLOCK_GCLOUD=create-early "LIVE_EXTRA=staged beef01"
status_is 130
says "Cannot tell whether a new Google key was created, or its ID. No Google key was deleted."
new_key_kept
server_key_absent
no_temp_key
not_installed

# A closed terminal leaves the script a stdin it cannot read. A write-only stdin stands in for that.
unreadable_stdin=(/bin/bash -c 'exec "$@" 0>/dev/null' unreadable-stdin)
stdin_checked() { grep -qsxF -- "$1" "${CASE}/stdin.log" || fail "no readable stdin seen for: $1"; }

new_case "unreadable stdin, upload fails"
server_key
WRAP=("${unreadable_stdin[@]}")
deploy SCP_FAIL=1 CHECK_STDIN=1
status_is 1
stdin_checked "staging removal"
staging_removed

new_case "unreadable stdin, INT during ln, before it ran"
WRAP=("${unreadable_stdin[@]}")
interrupt INT "BLOCK_SSH=ln '/etc/stream-cab" BLOCK_WHEN=before CHECK_STDIN=1
deleted_after 130
stdin_checked "staged check"
stdin_checked "key deletion"

# ---------------------------------------------------------------------------
# Existing Google key
# ---------------------------------------------------------------------------

new_case "existing valid key"
server_key
deploy
status_is 0
says "(ID beef01) is present"
not_called 'keys list'
not_called 'keys create'
server_key_is beef01

new_case "existing valid key with HUB_VPS_VERIFY_GCP_KEY=1"
server_key
deploy HUB_VPS_VERIFY_GCP_KEY=1
status_is 0
says "(ID beef01) is valid"
called 'keys list'
not_called 'keys create'
server_key_is beef01

bad_key() { # expected message, VAR=value overrides
  local message="$1"
  shift
  deploy "$@"
  status_is 1
  says "${message}"
  says "To recover"
  not_called 'keys create'
  not_called 'keys delete'
  not_installed
}
new_case "existing key malformed"
server_key
echo 'not json PRIVATE' >"${CASE}/server/etc/stream-cab/gcp.json"
bad_key "failed its checks"

new_case "existing key for the wrong account"
server_key other@test-project.iam.gserviceaccount.com
bad_key "failed its checks"

new_case "existing key with a loose mode"
server_key "" "" 644
bad_key "failed its checks"

new_case "existing key revoked"
server_key "" dead99
bad_key "is not listed" HUB_VPS_VERIFY_GCP_KEY=1
never_says "no longer listed"
says "ssh root@vps.test.invalid 'mv -n /etc/stream-cab/gcp.json /etc/stream-cab/gcp.json.old'"
says "ssh root@vps.test.invalid 'mv -n /etc/stream-cab/gcp.json.old /etc/stream-cab/gcp.json'"
says "ssh root@vps.test.invalid 'rm /etc/stream-cab/gcp.json.old'"
never_says "rm /etc/stream-cab/gcp.json'"
key_id_pattern='private_key_id[^0-9a-f]+[0-9a-f]+'
says "ssh root@vps.test.invalid 'grep -oE \"${key_id_pattern}\" /etc/stream-cab/gcp.json'"
never_says "'grep private_key_id"
says "never the ID the new deploy printed."
# The key file here is a single line, so printing whole lines would show the private key.
[[ "$(grep -oE "${key_id_pattern}" "${CASE}/server/etc/stream-cab/gcp.json")" == 'private_key_id":"dead99' ]] ||
  fail "the key ID pattern does not print just the ID"

new_case "existing key disabled"
server_key
echo 'beef01 True' >"${CASE}/keys.new"
grep -v '^beef01' "${CASE}/keys" >>"${CASE}/keys.new"
mv "${CASE}/keys.new" "${CASE}/keys"
bad_key "is disabled" HUB_VPS_VERIFY_GCP_KEY=1

new_case "existing key is a symlink"
server_key
mv "${CASE}/server/etc/stream-cab/gcp.json" "${CASE}/server/etc/stream-cab/real.json"
ln -s real.json "${CASE}/server/etc/stream-cab/gcp.json"
bad_key "failed its checks"
says "not a regular file"

new_case "existing key is a dangling symlink"
mkdir -p "${CASE}/server/etc/stream-cab"
ln -s nowhere "${CASE}/server/etc/stream-cab/gcp.json"
bad_key "failed its checks"
says "not a regular file"

new_case "existing key not owned by root"
server_key
deploy REMOTE_OWNER=1000
status_is 1
says "not owned by root with mode 0600"
says "To recover"
not_called 'keys create'
not_installed

new_case "keys cannot be listed"
server_key
deploy HUB_VPS_VERIFY_GCP_KEY=1 KEYS_LIST_FAIL=1
status_is 1
says "Could not list the keys of stream-cab-vps@test-project.iam.gserviceaccount.com, so the server's key (ID beef01) is unconfirmed."
not_called 'keys create'
not_called 'keys delete'
not_installed

new_case "SSH lost during the existing-key check"
server_key
deploy "SSH_FAIL=python3 -I -c"
status_is 1
says "SSH returned status 255 while checking the server's Google key: the connection failed, or the check was killed on the server."
never_says "Lost the SSH connection"
not_installed

new_case "bash -x with an existing key"
server_key
FLAGS=(-x)
deploy
status_is 0

# ---------------------------------------------------------------------------
# Upload and install
# ---------------------------------------------------------------------------

upload_fails() { # knob, message, VAR=value overrides
  local knob="$1" message="$2"
  shift 2
  new_case "upload fails: ${knob}"
  server_key
  deploy "${knob}" "$@"
  status_is 1
  says "${message}"
  staging_removed
  not_installed
}
upload_fails SCP_FAIL=1 "Uploading the release failed."
upload_fails "SSH_FAIL=/server.env'" "Uploading the env file failed."
upload_fails "SSH_FAIL=mktemp -d /root/" "Could not create a staging directory."
upload_fails "SSH_FAIL=sha256sum '/root/" "Could not verify the uploaded binary."
: >"${WORK}/upload.pem"
tls=(HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/upload.pem" "HUB_VPS_KEY_FILE=${WORK}/upload.pem")
upload_fails "SSH_FAIL=/tls.crt'" "Uploading the certificate failed." "${tls[@]}"
upload_fails "SSH_FAIL=/tls.key'" "Uploading the TLS key failed." "${tls[@]}"

new_case "go build fails"
deploy GO_FAIL=1
status_is 1
no_server_contact

new_case "checksum mismatch"
server_key
deploy CORRUPT=1
status_is 1
says "Checksum mismatch"
staging_removed
not_installed

install_exit() { # status, message
  new_case "install.sh exit $1"
  server_key
  deploy "INSTALL_RC=$1"
  status_is "$1"
  says "$2"
  staging_removed
}
install_exit 1 "install.sh reported a failure. No install is running now or left interrupted, but the result is not confirmed."
says "tail -n 50"
says "/var/log/stream-cab/install-"
says "'readlink /opt/stream-cab/current'"
never_says "The install failed"
never_says "nothing was changed"
never_says "Nothing was changed"
never_says "was NOT removed"
never_says "may still be running"
grep -qxF 'list-units --all --no-legend --plain --state=active,activating,deactivating,reloading stream-cab-install-*' \
  "${CASE}/systemctl.log" || fail "wrong unit check"

kept_after_exit_1() { # name, message, VAR=value
  new_case "install.sh exit 1: $1"
  server_key
  if [[ "$1" == pending ]]; then
    mkdir -p "${CASE}/server/var/lib/stream-cab-install"
    : >"${CASE}/server/var/lib/stream-cab-install/pending"
  fi
  deploy INSTALL_RC=1 ${3+"$3"}
  status_is 1
  says "$2"
  says "was NOT removed"
  says "systemctl list-units"
  staging_kept
}
for state in active activating deactivating; do
  kept_after_exit_1 "${state} unit" "install.sh ended with status 1, but an install unit is running on the server." "UNIT_ACTIVE=${state}"
  says_running
done
kept_after_exit_1 pending "install.sh ended with status 1, and an interrupted install is on the server."
never_says "left an install part way"
says_interrupted
kept_after_exit_1 "check fails" "checking whether it is still running failed" UNIT_CHECK_FAIL=1
says_unknown

says_nothing_changed_by_install() {
  says "$1"
  never_says "nothing was changed"
  never_says "Nothing was changed"
}
rejected="install.sh rejected its arguments and changed nothing."
locked="Another install is running on the server. install.sh changed nothing;"
install_exit 2 "rejected its arguments"
says_nothing_changed_by_install "${rejected}"
install_exit 3 "previous release was restored"
install_exit 4 "rollback could not be completed"
says "or an earlier interrupted install could not be undone."
install_exit 75 "Another install is running"
says_nothing_changed_by_install "${locked}"

# On a first deploy this script has installed a key by then, so something on the server did change.
first_deploy_exit() { # status, message
  new_case "install.sh exit $1 on a first deploy"
  deploy "INSTALL_RC=$1"
  status_is "$1"
  says_nothing_changed_by_install "$2"
  new_key_kept
  server_key_is abc123
  staging_removed
}
first_deploy_exit 2 "${rejected}"
first_deploy_exit 75 "${locked}"

for knob in INSTALL_RC=255 "SSH_DROP=/install.sh'" INSTALL_RC=137; do
  new_case "install may still be running: ${knob}"
  server_key
  deploy "${knob}"
  if [[ "${knob}" == INSTALL_RC=137 ]]; then
    status_is 137
  else
    status_is 255
    says "install.sh ended with status 255: the SSH connection was lost, or the install was killed on the server."
    never_says "The SSH connection was lost while"
  fi
  says "was NOT removed"
  says_unknown
  says "/var/log/stream-cab/install-"
  says "systemctl list-units"
  staging_kept
done

# ---------------------------------------------------------------------------
# TLS files and the outside check
# ---------------------------------------------------------------------------

echo CERTIFICATE >"${WORK}/tls.crt"
echo TLSKEYMATERIAL >"${WORK}/tls.key"
chmod 644 "${WORK}/tls.crt" "${WORK}/tls.key"
cp "${WORK}/tls.crt" "${WORK}/tls.crt.orig"
cp "${WORK}/tls.key" "${WORK}/tls.key.orig"

new_case "file mode with certificate"
server_key
deploy HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/tls.crt" "HUB_VPS_KEY_FILE=${WORK}/tls.key"
status_is 0
says "answers with version"
called 'curl -q -fsS'
called '--connect-to cab.test.invalid:443:vps.test.invalid:443 https://cab.test.invalid/healthz'
not_called ' -k '
not_called '--insecure'
for file in tls.crt tls.key; do
  cmp -s "${WORK}/${file}" "${WORK}/${file}.orig" || fail "local ${file} changed"
done
cmp -s "${CASE}/tls.crt.seen" "${WORK}/tls.crt" || fail "staged certificate differs"
[[ "$(cat "${CASE}/key.mode")" == "0o600" ]] || fail "staged TLS key mode is not 0600"
cmp -s "${CASE}/tls.key.seen" "${WORK}/tls.key" || fail "staged TLS key differs"
grep -qx -- '--cert' "${CASE}/install.args" || fail "no --cert"
grep -qx -- '--key' "${CASE}/install.args" || fail "no --key"
staging_removed

new_case "outside check cannot connect"
server_key
deploy HUB_VPS_TLS_MODE=acme CURL_FAIL=1
status_is 5
says "The server is installed, but the check from this computer failed (check the firewall for port 443, the certificate and this computer's network)."
never_says "NOT reachable"

new_case "outside check sees another version"
server_key
deploy HUB_VPS_TLS_MODE=acme CURL_VERSION=old
status_is 5
says "The server is installed and /healthz answered, but it did not report version $("${GIT}" -C "${CASE}/repo" rev-parse --short HEAD)."
never_says "NOT reachable"

new_case "bad HUB_VPS_VERIFY_GCP_KEY=2"
deploy HUB_VPS_VERIFY_GCP_KEY=2
status_is 1
says "HUB_VPS_VERIFY_GCP_KEY must be 0 or 1."
no_server_contact
not_called 'gcloud '

for bad in "${ENC_KEY}0" "${ENC_KEY%?}" "${ENC_KEY%?}g"; do
  new_case "bad HUB_ENCRYPTION_KEY_HEX (${#bad} characters)"
  deploy "HUB_ENCRYPTION_KEY_HEX=${bad}"
  status_is 1
  says "HUB_ENCRYPTION_KEY_HEX is not exactly 64 hex characters."
  no_server_contact
  not_called 'gcloud '
done

new_case "HUB_ENCRYPTION_KEY_HEX skips Secret Manager"
server_key
deploy "HUB_ENCRYPTION_KEY_HEX=${ENC_KEY}"
status_is 0
not_called 'secrets versions access'
env_is ENCRYPTION_KEY_HEX "${ENC_KEY}"

for knob in missing empty; do
  new_case "HUB_VPS_BINARY ${knob}"
  if [[ "${knob}" == empty ]]; then
    : >"${CASE}/empty-bin"
    bin_path="${CASE}/empty-bin"
  else
    bin_path="${CASE}/no-such-bin"
  fi
  deploy "HUB_VPS_BINARY=${bin_path}"
  status_is 1
  says "HUB_VPS_BINARY is not a readable non-empty file."
  no_server_contact
done

make_nobuild_stubs() {
  local cmd target
  mkdir -p "${CASE}/nobuild"
  for tool in git python3 mktemp ssh scp curl; do
    ln -s "${STUBS}/${tool}" "${CASE}/nobuild/${tool}"
  done
  # Omit /usr/bin and /bin from PATH so preinstalled gcloud/pnpm/go on CI runners are hidden.
  for cmd in awk basename bash cat chmod cksum cmp cp cut date dirname env find grep head id \
    install ln ls mkdir mv readlink rm sed sh sha256sum shasum sleep sort stat tail touch tr uname wc; do
    target="$(command -v "${cmd}" 2>/dev/null || true)"
    [[ -z "${target}" || -e "${CASE}/nobuild/${cmd}" ]] || ln -s "${target}" "${CASE}/nobuild/${cmd}"
  done
}

new_case "prebuilt binary without gcloud, pnpm or go"
server_key
make_nobuild_stubs
STUB_PATH="${CASE}/nobuild"
printf 'binary' >"${CASE}/prebuilt-server"
deploy "HUB_VPS_BINARY=${CASE}/prebuilt-server" HUB_VPS_VERSION=v9.8.7 \
  "HUB_ENCRYPTION_KEY_HEX=${ENC_KEY}" CURL_VERSION=v9.8.7 HUB_VPS_TLS_MODE=acme
status_is 0
says "Using prebuilt cmd/server v9.8.7..."
says "(ID beef01) is present"
says "answers with version v9.8.7"
not_called 'gcloud '
not_called 'pnpm '
not_called 'go '
grep -qxF 'v9.8.7' <(sed -n '/^--version$/{n;p;}' "${CASE}/install.args") || fail "wrong --version in install.args"
env_is ENCRYPTION_KEY_HEX "${ENC_KEY}"

new_case "missing gcloud on first install (no server key)"
make_nobuild_stubs
STUB_PATH="${CASE}/nobuild"
printf 'binary' >"${CASE}/prebuilt-server"
deploy "HUB_VPS_BINARY=${CASE}/prebuilt-server" HUB_VPS_VERSION=v9.8.7 \
  "HUB_ENCRYPTION_KEY_HEX=${ENC_KEY}"
status_is 1
says "gcloud is not installed"
not_called 'mktemp /etc/'
not_called 'keys create'

if ((FAILED == 0)); then
  echo "PASS  deploy-vps.sh: ${CASES} cases"
fi
exit "${FAILED}"
