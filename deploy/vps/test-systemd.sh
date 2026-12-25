#!/usr/bin/env bash
# Many helpers here are only called through check() and traps.
# shellcheck disable=SC2317,SC2329
set -euo pipefail

# End-to-end tests of install.sh on a DISPOSABLE Ubuntu 26.04 machine. Uses a SQLite backend and
# made-up settings. Installs Caddy from its apt repository (needs internet access), and removes
# everything it installed when it ends, pass or fail. Takes roughly 10 minutes.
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
  rm -f /etc/systemd/system/stream-cab.service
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
EOF
  )
}

# Runs install.sh and checks its exit code.
deploy() { # expected-status description host tls binary backend [extra arguments...]
  local want="$1" name="$2" host="$3" tls="$4" binary="$5" backend="$6" got=0
  shift 6
  echo
  echo "--- ${name}"
  make_env "${WORK}/staged.env" "${backend}"
  bash "${WORK}/scripts/install.sh" --version "${VERSION}" --host "${host}" --tls "${tls}" \
    --binary "${binary}" --env "${WORK}/staged.env" "$@" || got=$?
  check "${name}: exit ${want} (got ${got})" test "${got}" -eq "${want}"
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

# --- Refusals and first install ------------------------------------------------------------

deploy 1 "acme with an unresolvable host" no-such-host.invalid acme "${BINARY}" sqlite
check "acme refusal changed nothing" absent /opt/stream-cab
check "acme refusal did not install Caddy" not command -v caddy

deploy 3 "failed first install (bad STORE_BACKEND)" "${HOST}" internal "${BINARY}" bogus
check "service stopped" not systemctl is-active --quiet stream-cab
check "service not enabled" not systemctl is-enabled --quiet stream-cab
check "no unit left" absent /etc/systemd/system/stream-cab.service
check "no current symlink" absent "${OPT_DIR}/current"
check "no env file left" absent /etc/stream-cab/server.env
check "failed release removed" test "$(release_count)" -eq 0

deploy 0 "successful first install" "${HOST}" internal "${BINARY}" sqlite
FIRST="$(readlink "${OPT_DIR}/current")"
check "service active" systemctl is-active --quiet stream-cab
check "service enabled" systemctl is-enabled --quiet stream-cab
check "env file is root 0600" test "$(stat -c '%U %a' /etc/stream-cab/server.env)" == "root 600"
check "staged env file removed" absent "${WORK}/staged.env"
check "healthy through Caddy" healthy "${HOST}" "${CADDY_ROOT_CA}"
check "Caddy came from its own repository" grep -q 'dl.cloudsmith.io' <(apt-cache policy caddy)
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

BEFORE="$(snapshot)"
deploy 3 "rollback after a bad env value" "${HOST}" internal "${BINARY}" bogus
check_restored "bad env value"

# Healthy on 8080 but wrong through Caddy, so the failure happens after the Caddyfile was swapped.
cat >"${WORK}/stub-server" <<EOF
#!/usr/bin/env python3
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        local = self.headers.get("Host", "").startswith("127.0.0.1")
        health = {"version": "${VERSION}" if local else "wrong", "oauth_configured": True, "r2_configured": True}
        body = json.dumps(health, separators=(",", ":")).encode()
        self.send_response(200 if self.path == "/healthz" else 404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

ThreadingHTTPServer(("", 8080), Handler).serve_forever()
EOF
deploy 3 "rollback after the Caddy check fails" "${OTHER_HOST}" internal "${WORK}/stub-server" sqlite
check_restored "Caddy check failure"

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
check_restored "dropped session"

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
make_cert() { # host, openssl validity arguments...
  local host="$1"
  shift
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=${host}" \
    -keyout /etc/caddy/certs/stream-cab.key -out "${WORK}/leaf.csr" 2>/dev/null
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\n' "${host}" >"${WORK}/leaf.ext"
  openssl x509 -req -in "${WORK}/leaf.csr" -CA "${WORK}/ca.pem" -CAkey "${WORK}/ca.key" -CAcreateserial \
    -extfile "${WORK}/leaf.ext" -out /etc/caddy/certs/stream-cab.crt "$@" 2>/dev/null
}

BEFORE="$(snapshot)"
make_cert "${OTHER_HOST}" -days 1
deploy 1 "certificate for another host" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check_restored "wrong host"
make_cert "${HOST}" -not_before 20200101000000Z -not_after 20200102000000Z
deploy 1 "expired certificate" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check_restored "expired certificate"
make_cert "${HOST}" -days 1
deploy 1 "private issuer without --ca-file" "${HOST}" file "${BINARY}" sqlite
check_restored "unknown issuer"
deploy 0 "TLS from files" "${HOST}" file "${BINARY}" sqlite --ca-file "${WORK}/ca.pem"
check "healthy with the file certificate" healthy "${HOST}" "${WORK}/ca.pem"
check "key is readable only by caddy" test "$(stat -c '%U %a' /etc/caddy/certs/stream-cab.key)" == "caddy 400"
