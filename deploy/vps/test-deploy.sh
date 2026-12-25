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
R2_KEY_ID="r2-key-id-SECRETVALUE"
R2_SECRET="r2-secret-SECRETVALUE"
SECRETS=(-e "${ENC_KEY}" -e "client secret #1" -e "${R2_KEY_ID}" -e "${R2_SECRET}" -e PRIVATEKEYMATERIAL -e TLSKEYMATERIAL)

# ---------------------------------------------------------------------------
# Stubs
# ---------------------------------------------------------------------------

stub() { # directory name, body on stdin
  { echo '#!/bin/bash'; echo 'set -u'; cat; } >"$1/$2"
  chmod +x "$1/$2"
}
record='printf "%s" "$(basename "$0")" >>"$CASE/argv.log"; printf " %s" "$@" >>"$CASE/argv.log"; echo >>"$CASE/argv.log"'

stub "${STUBS}" git <<EOF
exec "${GIT}" "\$@"
EOF
stub "${STUBS}" python3 <<EOF
exec "${PYTHON}" "\$@"
EOF

stub "${STUBS}" pnpm <<EOF
${record}
[ -z "\${PNPM_FAIL:-}" ] || exit 1
rm -f internal/webui/dist/.gitkeep
echo built >internal/webui/dist/index.html
EOF

stub "${STUBS}" go <<EOF
${record}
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
    sleep "\${CREATE_DELAY:-0}"
    printf 'abc123 \n' >>"\$CASE/keys"
    printf '{"type":"service_account","project_id":"test-project","private_key_id":"abc123","private_key":"PRIVATEKEYMATERIAL","client_email":"%s"}\n' \\
      "\${NEW_KEY_EMAIL:-stream-cab-vps@test-project.iam.gserviceaccount.com}" || exit 1
    echo "created key [abc123] of type [json] as [-] for [stream-cab-vps@test-project.iam.gserviceaccount.com]" >&2
    ;;
  "iam service-accounts keys list --iam-account=stream-cab-vps@test-project.iam.gserviceaccount.com --project=test-project --managed-by=user "*)
    cat "\$CASE/keys"
    ;;
  "iam service-accounts keys delete "*" --iam-account=stream-cab-vps@test-project.iam.gserviceaccount.com --project=test-project --quiet")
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
# exit 255); SSH_DEAD (after a failed or dropped command, nothing else gets through).
stub "${STUBS}" ssh <<EOF
${record}
opts=""
while [ "\$1" = -o ]; do opts="\$opts \$2"; shift 2; done
for o in BatchMode=yes StrictHostKeyChecking=yes ConnectTimeout= ServerAliveInterval=; do
  case "\$opts" in *"\$o"*) ;; *) echo "BAD ssh without \$o" >>"\$CASE/bad.log" ;; esac
done
case "\$1" in root@*) ;; *) echo "BAD ssh not as root" >>"\$CASE/bad.log" ;; esac
command="\$2"
original="\$2"
[ -z "\${SSH_UNREACHABLE:-}" ] && [ ! -e "\$CASE/dead" ] || exit 255
drop() { [ -z "\${SSH_DEAD:-}" ] || : >"\$CASE/dead"; exit 255; }
if [ -n "\${SSH_FAIL:-}" ]; then case "\$command" in *"\$SSH_FAIL"*) drop ;; esac; fi
S="\$CASE/server"
status=0
case "\$command" in
  "bash '/root/"*"/install.sh'"*)
    eval "set -- \${command#bash }"
    script="\$1"; shift
    [ -f "\$S\$script" ] || echo "BAD install.sh was not uploaded" >>"\$CASE/bad.log"
    printf '%s\n' "\$@" >"\$CASE/install.args"
    for secret in "\$FAKE_ENC_KEY" "\$R2_SECRET_ACCESS_KEY" PRIVATEKEYMATERIAL TLSKEYMATERIAL; do
      if grep -rqF -- "\$secret" "\$CASE/tmp" "\$CASE/repo"; then echo "BAD secret on local disk" >>"\$CASE/bad.log"; fi
    done
    while [ \$# -gt 1 ]; do
      case "\$1" in
        --env) cp "\$S\$2" "\$CASE/server.env.seen"; "${PYTHON}" -c 'import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "\$S\$2" >"\$CASE/env.mode"; rm "\$S\$2" ;;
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
    output="\$(PATH="${REMOTE_STUBS}:\$PATH" /bin/bash -c "\$command")" || status=\$?
    [ -z "\$output" ] || printf '%s\n' "\${output//\$S/}"
    ;;
esac
if [ -n "\${SSH_DROP:-}" ]; then case "\$original" in *"\$SSH_DROP"*) drop ;; esac; fi
exit "\$status"
EOF

stub "${STUBS}" scp <<EOF
${record}
[ -z "\${SCP_FAIL:-}" ] || exit 1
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
for tool in systemctl systemd-run journalctl flock openssl realpath apt-get runuser getent ip; do
  stub "${REMOTE_STUBS}" "${tool}" </dev/null
done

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
  env -i PATH="${STUBS}:/usr/bin:/bin" HOME="${CASE}/home" TMPDIR="${CASE}/tmp" CASE="${CASE}" \
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
    GOOGLE_APPLICATION_CREDENTIALS=/nonexistent FAKE_ENC_KEY="${ENC_KEY}" \
    HUB_VPS_HOST=vps.test.invalid HUB_GCP_PROJECT_ID=test-project HUB_BASE_URL=https://cab.test.invalid/ \
    HUB_CONTACT_EMAIL=ops@test.invalid HUB_GOOGLE_CLIENT_ID=client-id \
    HUB_GOOGLE_CLIENT_SECRET="${CLIENT_SECRET}" R2_ACCOUNT_ID=account \
    R2_ACCESS_KEY_ID="${R2_KEY_ID}" R2_SECRET_ACCESS_KEY="${R2_SECRET}" \
    "$@" /bin/bash "${CASE}/repo/deploy/vps/deploy-vps.sh" >"${CASE}/out" 2>&1 </dev/null || STATUS=$?
  check_invariants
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
  [[ -z "$(ls -A "${CASE}/tmp")" ]] || fail "local temporary files left behind"
  ! grep -Eq 'gcloud (run|beta run|dns|domains)|secrets (create|versions add)|cloudflare|dns' "${CASE}/argv.log" ||
    fail "forbidden gcloud or DNS call"
  grep -q '^ffff0000 ' "${CASE}/keys" || fail "deleted a key it did not create"
  grep -qF 'DNS was not changed.' "${CASE}/out" || fail "did not say that DNS was not changed"
}

status_is() { [[ "${STATUS}" == "$1" ]] || fail "exit ${STATUS}, expected $1"; }
says() { grep -qF -- "$1" "${CASE}/out" || fail "output lacks: $1"; }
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

# ---------------------------------------------------------------------------
# Inputs
# ---------------------------------------------------------------------------

for var in HUB_VPS_HOST HUB_GCP_PROJECT_ID HUB_BASE_URL HUB_CONTACT_EMAIL HUB_GOOGLE_CLIENT_ID \
  HUB_GOOGLE_CLIENT_SECRET R2_ACCOUNT_ID R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY; do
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
bad_input "not a valid project ID" "HUB_GCP_PROJECT_ID=a'b"
: >"${WORK}/c.pem"
bad_input "together" HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/c.pem"
bad_input "together" HUB_VPS_TLS_MODE=file "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "only apply to" "HUB_VPS_CERT_FILE=${WORK}/c.pem" "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "not a readable file" HUB_VPS_TLS_MODE=file "HUB_VPS_CERT_FILE=${WORK}/none" "HUB_VPS_KEY_FILE=${WORK}/c.pem"
bad_input "control character" "HUB_GOOGLE_CLIENT_SECRET=a
b"
bad_input "control character" "R2_SECRET_ACCESS_KEY=a$(printf '\t')b"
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
env_is R2_ACCOUNT_ID account
env_is R2_BUCKET stream-cab-previews
env_is R2_ACCESS_KEY_ID "${R2_KEY_ID}"
env_is R2_SECRET_ACCESS_KEY "${R2_SECRET}"
env_is ENCRYPTION_KEY_HEX "${ENC_KEY}"
[[ "$(wc -l <"${CASE}/server.env.seen" | tr -d ' ')" == 12 ]] || fail "env file does not have 12 lines"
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
says "Nothing was deleted"
not_called 'keys delete'
not_installed

new_case "new key fails validation"
deploy NEW_KEY_EMAIL=other@test-project.iam.gserviceaccount.com
status_is 1
says "The new key (ID abc123) was deleted"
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
says "The new key (ID abc123) was deleted"
new_key_deleted
server_key_absent
no_temp_key

new_case "drop and server unreachable"
deploy "SSH_FAIL=ln '/etc/stream-cab" SSH_DEAD=1
status_is 1
says "new Google key (ID abc123) was KEPT"
says "keys delete abc123"
says "keys list"
new_key_kept
not_installed

new_case "deleting the new key fails"
deploy "SSH_FAIL=ln '/etc/stream-cab" DELETE_FAIL=1
status_is 1
says "so did deleting it (ID abc123)"
says "keys delete abc123"

# ---------------------------------------------------------------------------
# Existing Google key
# ---------------------------------------------------------------------------

new_case "existing valid key"
server_key
deploy
status_is 0
says "(ID beef01) is valid"
not_called 'keys create'
server_key_is beef01

bad_key() { # name, expected message
  deploy
  status_is 1
  says "$1"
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
bad_key "is no longer listed"

new_case "existing key disabled"
server_key
echo 'beef01 True' >"${CASE}/keys.new"
grep -v '^beef01' "${CASE}/keys" >>"${CASE}/keys.new"
mv "${CASE}/keys.new" "${CASE}/keys"
bad_key "is disabled"

# ---------------------------------------------------------------------------
# Upload and install
# ---------------------------------------------------------------------------

for knob in SCP_FAIL=1 "SSH_FAIL=/server.env'"; do
  new_case "upload fails: ${knob}"
  server_key
  deploy "${knob}"
  status_is 1
  says "failed"
  staging_removed
  not_installed
done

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
install_exit 1 "refused or failed before changing"
install_exit 2 "rejected its arguments"
install_exit 3 "previous release was restored"
install_exit 4 "rollback could not be completed"
install_exit 75 "Another install is running"

for knob in INSTALL_RC=255 "SSH_DROP=/install.sh'" INSTALL_RC=137; do
  new_case "install may still be running: ${knob}"
  server_key
  deploy "${knob}"
  [[ "${knob}" == INSTALL_RC=137 ]] && status_is 137 || status_is 255
  says "was NOT removed"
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
cmp -s "${WORK}/tls.crt" "${WORK}/tls.crt.orig" && cmp -s "${WORK}/tls.key" "${WORK}/tls.key.orig" ||
  fail "local certificate or key changed"
[[ "$(cat "${CASE}/key.mode")" == "0o600" ]] || fail "staged TLS key mode is not 0600"
cmp -s "${CASE}/tls.key.seen" "${WORK}/tls.key" || fail "staged TLS key differs"
grep -qx -- '--cert' "${CASE}/install.args" || fail "no --cert"
grep -qx -- '--key' "${CASE}/install.args" || fail "no --key"
staging_removed

new_case "outside check cannot connect"
server_key
deploy HUB_VPS_TLS_MODE=acme CURL_FAIL=1
status_is 5
says "installed but NOT reachable from outside"

new_case "outside check sees another version"
server_key
deploy HUB_VPS_TLS_MODE=acme CURL_VERSION=old
status_is 5
says "did not report version"

if ((FAILED == 0)); then
  echo "PASS  deploy-vps.sh: ${CASES} cases"
fi
exit "${FAILED}"
