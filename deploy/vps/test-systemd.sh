#!/usr/bin/env bash
# Many helpers here are only called through check() and traps.
# shellcheck disable=SC2317,SC2329
set -euo pipefail

# End-to-end tests of install.sh on a DISPOSABLE Ubuntu 26.04 machine. Uses a SQLite backend and
# made-up settings. Installs Caddy from its apt repository (needs internet access), and removes
# everything it installed when it ends, pass or fail. Takes roughly 35 minutes.
#
# Build the server on your own computer (match the machine's architecture):
#   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags '-X main.version=vps-test' \
#     -o stream-cab-server ./cmd/server
# Copy this directory and that binary to the machine, then:
#   sudo bash test-systemd.sh --disposable-machine ./stream-cab-server vps-test

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
HOST="stream-cab-test.internal"
OTHER_HOST="stream-cab-other.internal"
CADDY_ROOT_CA="/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt"
OPT_DIR="/opt/stream-cab"

refuse() {
  echo "REFUSING TO RUN: $1" >&2
  exit 1
}

[[ $# -eq 3 && "$1" == "--disposable-machine" ]] ||
  refuse "usage: test-systemd.sh --disposable-machine SERVER_BINARY VERSION"
[[ -f "$2" ]] || refuse "server binary not found: $2"
BINARY="$(realpath "$2")"
VERSION="$3"

[[ "$(id -u)" == "0" ]] || refuse "run as root."
[[ -d /run/systemd/system ]] || refuse "systemd is not running."
# shellcheck source=/dev/null
[[ "$(. /etc/os-release && echo "${ID}-${VERSION_ID}")" == "ubuntu-26.04" ]] || refuse "this is not Ubuntu 26.04."
[[ ! -e /etc/stream-cab/gcp.json ]] || refuse "/etc/stream-cab/gcp.json exists."
for path in /etc/stream-cab /opt/stream-cab /etc/systemd/system/stream-cab.service /var/lib/stream-cab \
  /etc/systemd/system/caddy.service.d \
  /var/lib/private/stream-cab /var/lib/stream-cab-install /var/log/stream-cab /etc/caddy /var/lib/caddy \
  /etc/apt/sources.list.d/caddy-stable.list /usr/share/keyrings/caddy-stable-archive-keyring.gpg \
  /etc/apt/apt.conf.d/52stream-cab-caddy; do
  [[ ! -e "${path}" ]] || refuse "${path} exists; this looks like a real install."
done
! command -v caddy >/dev/null || refuse "Caddy is already installed."
! id caddy >/dev/null 2>&1 || refuse "a caddy user already exists."
for port in 80 443 8080; do
  [[ -z "$(ss -ltnH "sport = :${port}")" ]] || refuse "port ${port} is in use."
done

installed_packages() {
  dpkg-query -W -f='${db:Status-Abbrev} ${binary:Package}\n' | awk '$1 == "ii" {print $2}' | sort
}

WORK="$(mktemp -d)"
installed_packages >"${WORK}/packages.before"
DROP_PID=""

cleanup() {
  local status=$?
  trap '' HUP INT TERM
  set +e
  echo "==> Cleaning up..."
  [[ -z "${DROP_PID}" ]] || kill -- "-${DROP_PID}" 2>/dev/null
  systemctl stop 'stream-cab-install-*.service' 2>/dev/null
  systemctl disable --now stream-cab caddy 2>/dev/null
  # One test makes this file immutable.
  [[ ! -f /etc/systemd/system/stream-cab.service ]] || chattr -i /etc/systemd/system/stream-cab.service
  rm -f /etc/systemd/system/stream-cab.service /etc/systemd/system/stream-cab.service.new
  rm -rf /etc/systemd/system/caddy.service.d /run/stream-cab-stage-*
  installed_packages >"${WORK}/packages.after"
  local added
  added="$(comm -13 "${WORK}/packages.before" "${WORK}/packages.after")"
  if [[ -n "${added}" ]]; then
    # shellcheck disable=SC2086
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 purge -y ${added} >"${WORK}/purge.log" 2>&1 ||
      { echo "WARN: package removal failed:" && tail -n 20 "${WORK}/purge.log"; }
  fi
  rm -rf /etc/stream-cab /opt/stream-cab /var/lib/stream-cab /var/lib/private/stream-cab \
    /var/lib/stream-cab-install /var/log/stream-cab /etc/caddy /var/lib/caddy /run/stream-cab-install.lock
  rm -f /etc/apt/sources.list.d/caddy-stable.list /usr/share/keyrings/caddy-stable-archive-keyring.gpg \
    /etc/apt/apt.conf.d/52stream-cab-caddy
  userdel caddy 2>/dev/null
  groupdel caddy 2>/dev/null
  systemctl daemon-reload
  systemctl reset-failed 'stream-cab*' 2>/dev/null
  apt-get update >/dev/null 2>&1
  rm -rf "${WORK}"
  if ((status == 0)); then echo "ALL TESTS PASSED"; else echo "TESTS FAILED (exit ${status})"; fi
  exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

check() { # description, command...
  local name="$1"
  shift
  if "$@"; then
    echo "PASS  ${name}"
  else
    echo "FAIL  ${name}"
    exit 1
  fi
}
absent() { [[ ! -e "$1" && ! -L "$1" ]]; }
not() { ! "$@"; }

install -d "${WORK}/scripts"
cp "${SCRIPT_DIR}/install.sh" "${SCRIPT_DIR}/stream-cab.service" "${SCRIPT_DIR}/Caddyfile.template" "${WORK}/scripts/"
KEY_HEX="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
install -d -m 0700 /etc/stream-cab
(umask 077 && echo '{}' >/etc/stream-cab/gcp.json)

make_env() { # path, store backend
  (
    umask 077
    cat >"$1" <<EOF
STORE_BACKEND=$2
PUBLIC_BASE_URL=https://${HOST}
GOOGLE_CLIENT_ID=test-client-id
GOOGLE_CLIENT_SECRET=test-client-secret
ENCRYPTION_KEY_HEX=${KEY_HEX}
R2_ACCOUNT_ID=test-account
R2_ACCESS_KEY_ID=test-access-key
R2_SECRET_ACCESS_KEY=test-secret-key
${ENV_EXTRA}
EOF
  )
}
ENV_EXTRA=""

# True if the last deploy printed this text.
logged() { grep -qF -- "$1" "${WORK}/deploy.log"; }
no_stage_dirs() { ! compgen -G '/run/stream-cab-stage-*' >/dev/null; }

# Runs install.sh and checks its exit code.
deploy() { # expected-status description host tls binary backend [extra arguments...]
  local want="$1" name="$2" host="$3" tls="$4" binary="$5" backend="$6" got=0
  shift 6
  echo
  echo "--- ${name}"
  make_env "${WORK}/staged.env" "${backend}"
  bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${host}" --tls "${tls}" \
    --binary "${binary}" --env "${WORK}/staged.env" "$@" >"${WORK}/deploy.log" 2>&1 || got=$?
  cat "${WORK}/deploy.log"
  check "${name}: exit ${want} (got ${got})" test "${got}" -eq "${want}"
  check "${name}: staged env file removed" absent "${WORK}/staged.env"
  if ((want != 75)); then
    check "${name}: no private stage directory left" no_stage_dirs
  fi
}

# A server that stays up on 8080 and reports these versions, locally and through Caddy.
write_stub() { # path, local version, public version
  cat >"$1" <<EOF
#!/usr/bin/env python3
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        local = self.headers.get("Host", "").startswith("127.0.0.1")
        health = {"version": "$2" if local else "$3", "oauth_configured": True, "r2_configured": True}
        body = json.dumps(health, separators=(",", ":")).encode()
        self.send_response(200 if self.path == "/healthz" else 404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

ThreadingHTTPServer(("", 8080), Handler).serve_forever()
EOF
}

check_first_install_undone() { # description
  check "$1: service inactive" test "$(systemctl show -p ActiveState --value stream-cab)" == "inactive"
  check "$1: no main process" test "$(systemctl show -p MainPID --value stream-cab)" == "0"
  check "$1: nothing listens on 8080" test -z "$(ss -ltnH 'sport = :8080')"
  check "$1: not wanted at boot" absent /etc/systemd/system/multi-user.target.wants/stream-cab.service
  check "$1: no unit left" absent /etc/systemd/system/stream-cab.service
  check "$1: no current symlink" absent "${OPT_DIR}/current"
  check "$1: no env file left" absent /etc/stream-cab/server.env
  check "$1: no pending install" absent /var/lib/stream-cab-install/pending
}

wait_for_line() { # file, text
  for _ in $(seq 120); do
    grep -qF -- "$2" "$1" && return 0
    sleep 1
  done
  return 1
}

# Kills the whole install unit while it waits for a server that never becomes healthy.
interrupt_install() { # description, server binary, log line to wait for, tls, [extra arguments...]
  local name="$1" binary="$2" line="$3" tls="$4"
  shift 4
  echo
  echo "--- ${name}"
  make_env "${WORK}/kill.env" bogus
  setsid bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${HOST}" --tls "${tls}" \
    --binary "${binary}" --env "${WORK}/kill.env" "$@" >"${WORK}/kill.log" 2>&1 &
  DROP_PID=$!
  check "${name}: reached '${line}'" wait_for_line "${WORK}/kill.log" "${line}"
  systemctl kill --signal=SIGKILL 'stream-cab-install-*.service'
  wait "${DROP_PID}" || true
  DROP_PID=""
  check "${name}: 'pending' left behind" test -s /var/lib/stream-cab-install/pending
  check "${name}: staged env file removed" absent "${WORK}/kill.env"
  check "${name}: no private stage directory left" no_stage_dirs
}

healthy() { # host ca-file
  curl -fsS --noproxy '*' --max-time 10 --resolve "$1:443:127.0.0.1" --cacert "$2" "https://$1/healthz" |
    grep -qF "\"version\":\"${VERSION}\""
}

snapshot() {
  readlink "${OPT_DIR}/current"
  sha256sum /etc/stream-cab/server.env /etc/systemd/system/stream-cab.service /etc/caddy/Caddyfile
}

check_restored() { # description
  check "$1: same release, env file, unit and Caddyfile" test "$(snapshot)" == "${BEFORE}"
  check "$1: service active" systemctl is-active --quiet stream-cab
  check "$1: healthy through Caddy" healthy "${HOST}" "${CADDY_ROOT_CA}"
}

release_count() { find "${OPT_DIR}/releases" -mindepth 1 -maxdepth 1 | wc -l; }

# True if the installed caddy version (marked *** by apt) is offered by the Cloudsmith repository.
caddy_from_cloudsmith() {
  LC_ALL=C apt-cache policy caddy | awk '
    /^ \*\*\* / { installed = 1; next }
    installed && /^        / {
      if (index($2, "https://dl.cloudsmith.io/public/caddy/stable/") == 1) found = 1
      next
    }
    { installed = 0 }
    END { exit !found }'
}

install_ubuntu_caddy() {
  if ! { apt-get -o DPkg::Lock::Timeout=300 update --error-on=any &&
    DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 install -y caddy; } >"${WORK}/apt.log" 2>&1; then
    tail -n 20 "${WORK}/apt.log"
    return 1
  fi
}

# --- Refusals and first install ------------------------------------------------------------

deploy 1 "acme with an unresolvable host" no-such-host.invalid acme "${BINARY}" sqlite
check "acme refusal says why" logged "does not resolve yet"
check "acme refusal changed nothing" absent /opt/stream-cab
check "acme refusal did not install Caddy" not command -v caddy

# The first install that gets as far as Caddy must replace this package.
check "installed Ubuntu's caddy package" install_ubuntu_caddy
check "Ubuntu's caddy is not from Cloudsmith" not caddy_from_cloudsmith

deploy 3 "failed first install (bad STORE_BACKEND)" "${HOST}" internal "${BINARY}" bogus
check "service stopped" not systemctl is-active --quiet stream-cab
check "service not enabled" not systemctl is-enabled --quiet stream-cab
check "no unit left" absent /etc/systemd/system/stream-cab.service
check "no current symlink" absent "${OPT_DIR}/current"
check "no env file left" absent /etc/stream-cab/server.env
check "releases directory exists" test -d "${OPT_DIR}/releases"
check "failed release removed" test "$(release_count)" -eq 0
check "Ubuntu's caddy was replaced" caddy_from_cloudsmith

# The crash case above stops by itself; this server keeps running until rollback stops it.
write_stub "${WORK}/stub-server" wrong wrong
deploy 3 "failed first install (running server, wrong version)" "${HOST}" internal "${WORK}/stub-server" sqlite
check_first_install_undone "running stub"

interrupt_install "interrupted first install" "${WORK}/stub-server" 'Waiting for the server' internal
deploy 3 "failed redeploy after an interrupted first install" "${HOST}" internal "${WORK}/stub-server" sqlite
check "interrupted first install was detected" logged "An earlier install was interrupted"
check_first_install_undone "interrupted first install"

deploy 0 "successful first install" "${HOST}" internal "${BINARY}" sqlite
FIRST="$(readlink "${OPT_DIR}/current")"
check "service active" systemctl is-active --quiet stream-cab
check "service enabled" systemctl is-enabled --quiet stream-cab
check "env file is root 0600" test "$(stat -c '%U %a' /etc/stream-cab/server.env)" == "root 600"
check "healthy through Caddy" healthy "${HOST}" "${CADDY_ROOT_CA}"
check "Caddy came from its own repository" grep -q 'dl.cloudsmith.io' <(apt-cache policy caddy)
check "the installed Caddy version is Cloudsmith's" caddy_from_cloudsmith
check "unattended-upgrades covers Caddy" grep -q 'site=dl.cloudsmith.io' <(apt-config dump)

# --- Tunnel upgrade through Caddy ----------------------------------------------------------

echo
echo "--- tunnel upgrade"
export TUNNEL_TOKEN="test-cab-token-${KEY_HEX:0:24}"
python3 -I - <<'EOF'
import hashlib, os, sqlite3, time

db = sqlite3.connect("/var/lib/stream-cab/cloud.db", timeout=10)
now = int(time.time())
db.execute(
    "INSERT INTO cabs (id, name, tunnel_enabled, daemon_token_hash, created_at, updated_at)"
    " VALUES ('test-cab', 'Test cab', 1, ?, ?, ?)",
    (hashlib.sha256(os.environ["TUNNEL_TOKEN"].encode()).hexdigest(), now, now),
)
db.commit()
EOF
cat >"${WORK}/tunnel.py" <<'EOF'
import base64, os, socket, ssl, struct, sys

host, ca_file = sys.argv[1], sys.argv[2]
context = ssl.create_default_context(cafile=ca_file)
context.set_alpn_protocols(["http/1.1"])
conn = context.wrap_socket(socket.create_connection(("127.0.0.1", 443), timeout=15), server_hostname=host)
conn.sendall((
    "GET /daemon/v1/tunnel HTTP/1.1\r\n"
    f"Host: {host}\r\n"
    "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n"
    f"Sec-WebSocket-Key: {base64.b64encode(os.urandom(16)).decode()}\r\n"
    f"Authorization: Bearer {os.environ['TUNNEL_TOKEN']}\r\n\r\n"
).encode())
stream = conn.makefile("rb")
status = stream.readline().decode().strip()
if not status.startswith("HTTP/1.1 101"):
    sys.exit(f"expected 101, got: {status}")
while stream.readline() not in (b"\r\n", b""):
    pass

def read_frame():
    head = stream.read(2)
    if len(head) < 2:
        sys.exit("tunnel closed early")
    length = head[1] & 0x7F
    if length == 126:
        length = struct.unpack(">H", stream.read(2))[0]
    elif length == 127:
        length = struct.unpack(">Q", stream.read(8))[0]
    return head[0] & 0x0F, stream.read(length)

# Server to client: the hub opens HTTP/2 over the tunnel.
received = b""
while b"PRI * HTTP/2.0" not in received:
    received += read_frame()[1]
# Client to server and back: a masked WebSocket ping must be answered.
mask, payload = os.urandom(4), b"probe"
conn.sendall(bytes([0x89, 0x80 | len(payload)]) + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(payload)))
while read_frame() != (0x0A, payload):
    pass
EOF
check "tunnel upgrade and two-way traffic through Caddy" python3 -I "${WORK}/tunnel.py" "${HOST}" "${CADDY_ROOT_CA}"

# --- Second install and rollbacks ----------------------------------------------------------

sleep 1
SINCE="$(date '+%Y-%m-%d %H:%M:%S')"
deploy 0 "second successful install" "${HOST}" internal "${BINARY}" sqlite
SECOND="$(readlink "${OPT_DIR}/current")"
check "a new release directory is current" test "${SECOND}" != "${FIRST}"
check "unchanged config did not reload Caddy" not grep -q 'Reloaded' <(journalctl -u caddy --since "${SINCE}" --no-pager)

# Shows that the check above can see a reload at all.
sleep 1
SINCE="$(date '+%Y-%m-%d %H:%M:%S')"
deploy 0 "install with a changed config" "${OTHER_HOST}" internal "${BINARY}" sqlite
check "changed config reloaded Caddy" grep -q 'Reloaded' <(journalctl -u caddy --since "${SINCE}" --no-pager)
deploy 0 "back to the first host" "${HOST}" internal "${BINARY}" sqlite

BEFORE="$(snapshot)"
deploy 3 "rollback after a bad env value" "${HOST}" internal "${BINARY}" bogus
check_restored "bad env value"

# Healthy on 8080 but wrong through Caddy, so the failure happens after the Caddyfile was swapped.
write_stub "${WORK}/stub-server" "${VERSION}" wrong
deploy 3 "rollback after the Caddy check fails" "${OTHER_HOST}" internal "${WORK}/stub-server" sqlite
check_restored "Caddy check failure"

# A marker in the staged unit shows that the old unit is restored and loaded again.
sed -i 's/^\[Service\]$/[Service]\nEnvironment=STREAM_CAB_ROLLBACK_MARKER=1/' "${WORK}/scripts/stream-cab.service"
check "marker added to the staged unit" grep -q STREAM_CAB_ROLLBACK_MARKER "${WORK}/scripts/stream-cab.service"
deploy 3 "rollback of a changed unit" "${HOST}" internal "${BINARY}" bogus
check_restored "changed unit"
check "systemd no longer has the marker" not grep -q STREAM_CAB_ROLLBACK_MARKER \
  <(systemctl show -p Environment stream-cab)
cp "${SCRIPT_DIR}/stream-cab.service" "${WORK}/scripts/"

# --- Caddy cannot reload -------------------------------------------------------------------

BEFORE="$(snapshot)"
PREVIOUS="$(readlink "${OPT_DIR}/current")"
install -d /etc/systemd/system/caddy.service.d
printf '[Service]\nExecReload=\nExecReload=/bin/false\n' >/etc/systemd/system/caddy.service.d/fail-reload.conf
systemctl daemon-reload
ENV_EXTRA="STREAM_CAB_TEST_EXTRA=1"
deploy 4 "Caddy reload fails, also during rollback" "${OTHER_HOST}" internal "${BINARY}" sqlite
ENV_EXTRA=""
check "reload failure is reported" logged "Caddy could not be reloaded with the restored config"
check "Caddy is marked for a reload" test -f /var/lib/stream-cab-install/caddy-reload
check_restored "failed Caddy reload"
check "previous release is the running one" test \
  "$(readlink "/proc/$(systemctl show -p MainPID --value stream-cab)/exe")" == "${PREVIOUS}/server"
check "no pending install left" absent /var/lib/stream-cab-install/pending
rm /etc/systemd/system/caddy.service.d/fail-reload.conf
rmdir /etc/systemd/system/caddy.service.d
systemctl daemon-reload
sleep 1
SINCE="$(date '+%Y-%m-%d %H:%M:%S')"
deploy 0 "install once Caddy works again" "${HOST}" internal "${BINARY}" sqlite
check "the reload mark is gone" absent /var/lib/stream-cab-install/caddy-reload
check "that install reloaded Caddy" grep -q 'Reloaded' <(journalctl -u caddy --since "${SINCE}" --no-pager)
check "healthy once Caddy works again" healthy "${HOST}" "${CADDY_ROOT_CA}"

# --- Interrupted and unreadable recovery state ---------------------------------------------

BEFORE="$(snapshot)"
interrupt_install "interrupted update" "${BINARY}" 'Waiting for the server' internal
check "interrupted update left the new files live" test "$(snapshot)" != "${BEFORE}"
deploy 3 "failed redeploy after an interrupted update" "${HOST}" internal "${BINARY}" bogus
check "interrupted update was detected" logged "An earlier install was interrupted"
check_restored "interrupted update"
check "no pending install left" absent /var/lib/stream-cab-install/pending

for bad in "" /var/lib/stream-cab-install/backup-missing; do
  echo "${bad}" >/var/lib/stream-cab-install/pending
  deploy 4 "unusable 'pending' (${bad:-empty})" "${HOST}" internal "${BINARY}" sqlite
  check "unusable 'pending' is explained" logged "does not name a complete backup"
  check_restored "unusable 'pending'"
  rm /var/lib/stream-cab-install/pending
done

# Backups that a restore must not trust. Their saved files differ from the live ones.
BAD_BACKUP="/var/lib/stream-cab-install/backup-incomplete"
for bad in "no 'end' line" "listed file missing"; do
  install -d -m 0700 "${BAD_BACKUP}"
  echo '# stale' >"${BAD_BACKUP}/stream-cab.service"
  printf 'present %s\n' /etc/systemd/system/stream-cab.service >"${BAD_BACKUP}/manifest"
  if [[ "${bad}" == "listed file missing" ]]; then
    printf 'present %s\nend\n' /etc/stream-cab/server.env >>"${BAD_BACKUP}/manifest"
  fi
  echo "${BAD_BACKUP}" >/var/lib/stream-cab-install/pending
  deploy 4 "incomplete backup (${bad})" "${HOST}" internal "${BINARY}" sqlite
  check "incomplete backup (${bad}) is explained" logged "does not name a complete backup"
  check_restored "incomplete backup (${bad})"
  rm /var/lib/stream-cab-install/pending
  rm -r "${BAD_BACKUP}"
done

# --- Staged paths that point at live files --------------------------------------------------

echo
echo "--- symlinked --env"
ln -s /etc/stream-cab/server.env "${WORK}/link.env"
status=0
bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${HOST}" --tls internal \
  --binary "${BINARY}" --env "${WORK}/link.env" >"${WORK}/deploy.log" 2>&1 || status=$?
check "symlinked --env: exit 2 (got ${status})" test "${status}" -eq 2
check "symlinked --env is explained" logged "not symlinks"
check_restored "symlinked --env"
rm "${WORK}/link.env"

# --- Dropped session and the install lock --------------------------------------------------

echo
echo "--- dropped session"
make_env "${WORK}/drop.env" bogus
setsid bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${HOST}" --tls internal \
  --binary "${BINARY}" --env "${WORK}/drop.env" >"${WORK}/drop.log" 2>&1 &
DROP_PID=$!
for _ in $(seq 60); do
  grep -q 'Waiting for the server' "${WORK}/drop.log" && break
  sleep 1
done
check "first install reached the health wait" grep -q 'Waiting for the server' "${WORK}/drop.log"
deploy 75 "concurrent install is refused" "${HOST}" internal "${BINARY}" sqlite
check "concurrent install is explained" logged "Another install is running."
DROP_LOG="$(sed -n 's/.*; log: //p' "${WORK}/drop.log")"
kill -HUP -- "-${DROP_PID}"
wait "${DROP_PID}" || true
DROP_PID=""
install_running() { [[ -n "$(systemctl list-units --no-legend --state=active,activating,deactivating 'stream-cab-install-*')" ]]; }
check "install keeps running after its caller is gone" install_running
for _ in $(seq 150); do
  install_running || break
  sleep 2
done
check "detached install finished" not install_running
check "detached install rolled back" grep -q 'Restored and verified' "${DROP_LOG}"
check "dropped session: staged env file removed" absent "${WORK}/drop.env"
check "dropped session: no private stage directory left" no_stage_dirs
check_restored "dropped session"

# --- An app file cannot be restored --------------------------------------------------------

# The unit file is made immutable after activation. Its content is the same in both releases, so
# the previous release can still run; the env file, symlink and Caddyfile must still be restored.
echo
echo "--- app file restore fails"
BEFORE="$(snapshot)"
PREVIOUS="$(readlink "${OPT_DIR}/current")"
write_stub "${WORK}/stub-server" "${VERSION}" wrong
make_env "${WORK}/stuck.env" sqlite
setsid bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${OTHER_HOST}" --tls internal \
  --binary "${WORK}/stub-server" --env "${WORK}/stuck.env" >"${WORK}/deploy.log" 2>&1 &
DROP_PID=$!
check "stuck unit: reached the public check" wait_for_line "${WORK}/deploy.log" "through Caddy..."
chattr +i /etc/systemd/system/stream-cab.service
status=0
wait "${DROP_PID}" || status=$?
DROP_PID=""
cat "${WORK}/deploy.log"
check "stuck unit: exit 4 (got ${status})" test "${status}" -eq 4
check "stuck unit: restore failure is reported" logged "Could not restore every file"
check "stuck unit: 'pending' kept" test -s /var/lib/stream-cab-install/pending
check "stuck unit: backup kept" test -d "$(cat /var/lib/stream-cab-install/pending)"
check_restored "stuck unit"
check "stuck unit: previous release is the running one" test \
  "$(readlink "/proc/$(systemctl show -p MainPID --value stream-cab)/exe")" == "${PREVIOUS}/server"
check "stuck unit: staged env file removed" absent "${WORK}/stuck.env"
chattr -i /etc/systemd/system/stream-cab.service
deploy 0 "install once the unit can be written" "${HOST}" internal "${BINARY}" sqlite
check "the kept backup was restored first" logged "An earlier install was interrupted"
check "no pending install left" absent /var/lib/stream-cab-install/pending

# --- Pruning -------------------------------------------------------------------------------

deploy 0 "third successful install" "${HOST}" internal "${BINARY}" sqlite
PREVIOUS="$(readlink "${OPT_DIR}/current")"
deploy 0 "fourth successful install" "${HOST}" internal "${BINARY}" sqlite
check "three releases kept" test "$(release_count)" -eq 3
check "current release kept" test -d "$(readlink "${OPT_DIR}/current")"
check "previous release kept" test -d "${PREVIOUS}"
check "oldest release pruned" absent "${FIRST}"

# --- TLS mode 'file' -----------------------------------------------------------------------

install -d /etc/caddy/certs
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj '/CN=Test CA' \
  -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign' \
  -keyout "${WORK}/ca.key" -out "${WORK}/ca.pem" 2>/dev/null
CERT_DIR="/etc/caddy/certs"
make_cert() { # host, openssl validity arguments...
  local host="$1"
  shift
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=${host}" \
    -keyout "${CERT_DIR}/stream-cab.key" -out "${WORK}/leaf.csr" 2>/dev/null
  chmod 600 "${CERT_DIR}/stream-cab.key"
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\n' "${host}" >"${WORK}/leaf.ext"
  openssl x509 -req -in "${WORK}/leaf.csr" -CA "${WORK}/ca.pem" -CAkey "${WORK}/ca.key" -CAcreateserial \
    -extfile "${WORK}/leaf.ext" -out "${CERT_DIR}/stream-cab.crt" "$@" 2>/dev/null
}

BEFORE="$(snapshot)"
make_cert "${OTHER_HOST}" -days 1
deploy 1 "certificate for another host" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check "wrong host is explained" logged "is expired, not for ${HOST}, or not trusted"
check "OpenSSL reports the hostname" logged "hostname mismatch"
check_restored "wrong host"
make_cert "${HOST}" -not_before 20200101000000Z -not_after 20200102000000Z
deploy 1 "expired certificate" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check "expiry is explained" logged "is expired, not for ${HOST}, or not trusted"
check "OpenSSL reports the expiry" logged "certificate has expired"
check_restored "expired certificate"
make_cert "${HOST}" -days 1
deploy 1 "private issuer without --ca-file" "${HOST}" file "${BINARY}" sqlite
check "unknown issuer is explained" logged "private issuer: pass --ca-file"
check "OpenSSL reports the issuer" logged "unable to get local issuer certificate"
check_restored "unknown issuer"
deploy 0 "TLS from files" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check "healthy with the file certificate" healthy "${HOST}" "${WORK}/ca.pem"
check "key is readable only by caddy" test "$(stat -c '%U %a' /etc/caddy/certs/stream-cab.key)" == "caddy 400"

fingerprint() { openssl x509 -noout -fingerprint -sha256 "$@"; }
served() {
  openssl s_client -connect 127.0.0.1:443 -servername "${HOST}" </dev/null 2>/dev/null | fingerprint
}
live_pair() { sha256sum /etc/caddy/certs/stream-cab.crt /etc/caddy/certs/stream-cab.key; }
# --- Refused command lines -----------------------------------------------------------------

live_files() {
  sha256sum /etc/stream-cab/server.env /etc/caddy/certs/stream-cab.crt /etc/caddy/certs/stream-cab.key
}

refused() { # description, expected message, install.sh arguments...
  local name="$1" message="$2" status=0 intact
  shift 2
  echo
  echo "--- ${name}"
  intact="$(live_files)"
  bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${HOST}" --tls file \
    --binary "${BINARY}" "$@" >"${WORK}/deploy.log" 2>&1 || status=$?
  cat "${WORK}/deploy.log"
  check "${name}: exit 2 (got ${status})" test "${status}" -eq 2
  check "${name}: explained" logged "${message}"
  check "${name}: live files intact" test "$(live_files)" == "${intact}"
}

refused "live --env" "is inside a live directory" --env /etc/stream-cab/server.env
ln -s /etc/stream-cab "${WORK}/etc-link"
refused "--env through a symlinked directory" "is inside a live directory" --env "${WORK}/etc-link/server.env"
rm "${WORK}/etc-link"
make_env "${WORK}/staged.env" sqlite
# --cert is a file outside the live directories, so that the refusal is about the key.
refused "live --key" "/etc/caddy/certs/stream-cab.key is inside a live directory" --env "${WORK}/staged.env" \
  --cert "${WORK}/ca.pem" --key /etc/caddy/certs/stream-cab.key
check "live --key: staged env file removed" absent "${WORK}/staged.env"
make_env "${WORK}/staged.env" sqlite
(umask 077 && echo secret >"${WORK}/staged.key")
refused "unknown flag" "Usage: install.sh" --env "${WORK}/staged.env" --key "${WORK}/staged.key" --bogus x
check "unknown flag: staged env file removed" absent "${WORK}/staged.env"
check "unknown flag: staged key removed" absent "${WORK}/staged.key"

# --- Staged certificates -------------------------------------------------------------------

no_new_pair() { absent /etc/caddy/certs/stream-cab.crt.new && absent /etc/caddy/certs/stream-cab.key.new; }
CERT_DIR="${WORK}/certs"
install -d -m 0700 "${CERT_DIR}"
STAGED=(--ca-file "${WORK}/ca.pem" --cert "${CERT_DIR}/stream-cab.crt" --key "${CERT_DIR}/stream-cab.key")

make_cert "${HOST}" -days 2
RENEWED="$(fingerprint -in "${CERT_DIR}/stream-cab.crt")"
check "the renewed certificate differs from the served one" test "$(served)" != "${RENEWED}"
deploy 0 "renewed certificate" "${HOST}" file "${BINARY}" sqlite "${STAGED[@]}"
check "renewed certificate is served" test "$(served)" == "${RENEWED}"
check "installed key is readable only by caddy" test "$(stat -c '%U %a' /etc/caddy/certs/stream-cab.key)" == "caddy 400"
check "staged key removed after success" absent "${CERT_DIR}/stream-cab.key"
check "no .new certificate or key after success" no_new_pair

BEFORE="$(snapshot)"
PAIR="$(live_pair)"
make_cert "${HOST}" -days 2
write_stub "${WORK}/stub-server" "${VERSION}" wrong
deploy 3 "failed install with another certificate" "${HOST}" file "${WORK}/stub-server" sqlite "${STAGED[@]}"
check_restored_file() {
  check "$1: same release, env file, unit and Caddyfile" test "$(snapshot)" == "${BEFORE}"
  check "$1: old certificate and key" test "$(live_pair)" == "${PAIR}"
  check "$1: old certificate is served" test "$(served)" == "${RENEWED}"
  check "$1: healthy through Caddy" healthy "${HOST}" "${WORK}/ca.pem"
}
check_restored_file "failed certificate swap"
check "staged key removed after failure" absent "${CERT_DIR}/stream-cab.key"
check "no .new certificate or key after rollback" no_new_pair

make_cert "${HOST}" -days 2
exec 8>/run/stream-cab-install.lock
flock 8
deploy 75 "locked install with a staged certificate" "${HOST}" file "${BINARY}" sqlite "${STAGED[@]}"
exec 8>&-
check "staged key removed after exit 75" absent "${CERT_DIR}/stream-cab.key"
check "no private stage directory left after exit 75" no_stage_dirs
check_restored_file "exit 75"

# A config that fails 'caddy validate' after the staged pair was put beside the live one.
BEFORE="$(snapshot)"
make_cert "${HOST}" -days 2
sed -i 's/reverse_proxy /no_such_directive /' "${WORK}/scripts/Caddyfile.template"
check "staged template is broken" grep -q no_such_directive "${WORK}/scripts/Caddyfile.template"
deploy 1 "caddy validate fails with a staged certificate" "${HOST}" file "${BINARY}" sqlite "${STAGED[@]}"
cp "${SCRIPT_DIR}/Caddyfile.template" "${WORK}/scripts/"
check "validate failure is explained" logged "no_such_directive"
check_restored_file "validate failure"
check "staged key removed after a validate failure" absent "${CERT_DIR}/stream-cab.key"
check "no .new certificate or key after a validate failure" no_new_pair

# Killed with the new pair live. The live key is then replaced by one that matches no certificate:
# the next install, without --cert and --key, can only pass its checks if it restores first.
make_cert "${HOST}" -days 2
NEW="$(fingerprint -in "${CERT_DIR}/stream-cab.crt")"
write_stub "${WORK}/stub-server" "${VERSION}" wrong
interrupt_install "interrupted certificate swap" "${WORK}/stub-server" 'through Caddy...' file "${STAGED[@]}"
check "the new certificate is live" test "$(fingerprint -in /etc/caddy/certs/stream-cab.crt)" == "${NEW}"
check "the new pair replaced the old one" test "$(live_pair)" != "${PAIR}"
check "the new certificate is served" test "$(served)" == "${NEW}"
openssl genpkey -algorithm ec -pkeyopt ec_paramgen_curve:prime256v1 -out "${WORK}/unrelated.key" 2>/dev/null
cp "${WORK}/unrelated.key" /etc/caddy/certs/stream-cab.key
deploy 0 "redeploy after an interrupted certificate swap" "${HOST}" file "${BINARY}" sqlite \
  --ca-file "${WORK}/ca.pem"
check "interrupted swap was detected" logged "An earlier install was interrupted"
check "old certificate and key restored" test "$(live_pair)" == "${PAIR}"
check "old certificate is served again" test "$(served)" == "${RENEWED}"
check "healthy after recovery" healthy "${HOST}" "${WORK}/ca.pem"
check "no pending install left after recovery" absent /var/lib/stream-cab-install/pending
check "no .new certificate or key after recovery" no_new_pair
