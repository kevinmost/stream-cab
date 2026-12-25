#!/usr/bin/env bash
set -euo pipefail

# Installs one staged Stream Cab server release on an Ubuntu VPS. Runs on the server as root.
# This is the only script that changes the live env file, unit, 'current' symlink and Caddyfile.
# The work runs in its own systemd unit, so a dropped SSH session does not interrupt it.
#
# Exit codes:
#   0   installed and healthy
#   1   refused or failed before the live install was changed
#   2   bad arguments
#   3   install failed; previous release restored and healthy (first install: service stopped)
#   4   install failed and the rollback could not be completed or verified
#   75  another install is running

SELF="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
SCRIPT_DIR="$(dirname "${SELF}")"

APP="stream-cab"
ETC_DIR="/etc/stream-cab"
ENV_LIVE="${ETC_DIR}/server.env"
GCP_KEY="${ETC_DIR}/gcp.json"
UNIT_LIVE="/etc/systemd/system/${APP}.service"
OPT_DIR="/opt/stream-cab"
RELEASES="${OPT_DIR}/releases"
CURRENT="${OPT_DIR}/current"
STATE_DIR="/var/lib/stream-cab-install"
PENDING="${STATE_DIR}/pending"
LOG_DIR="/var/log/stream-cab"
LOCK_FILE="/run/stream-cab-install.lock"
CADDY_LIVE="/etc/caddy/Caddyfile"
CADDY_CERT="/etc/caddy/certs/${APP}.crt"
CADDY_KEY="/etc/caddy/certs/${APP}.key"
CADDY_ROOT_CA="/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt"
CADDY_KEYRING="/usr/share/keyrings/caddy-stable-archive-keyring.gpg"
CADDY_SOURCE="/etc/apt/sources.list.d/caddy-stable.list"
CADDY_REPO="https://dl.cloudsmith.io/public/caddy/stable"
UPGRADES_CONF="/etc/apt/apt.conf.d/52stream-cab-caddy"
KEEP_RELEASES=3
HEALTH_TIMEOUT=120

VERSION=""
HOST=""
TLS_MODE=""
BINARY=""
ENV_SRC=""
CA_FILE=""

RELEASE=""
BACKUP=""
SWAPPED=0
LAST_FAILURE=""

usage() {
  cat >&2 <<EOF
Usage: install.sh --version V --host PUBLIC_HOST --tls internal|file|acme \\
                  --binary STAGED_SERVER --env STAGED_ENV [--ca-file STAGED_CA]
       install.sh --render-caddyfile --host PUBLIC_HOST --tls internal|file|acme
EOF
  exit 2
}

die() {
  echo "ERROR: $1" >&2
  exit "${2:-1}"
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    [[ $# -ge 2 ]] || usage
    case "$1" in
      --version) VERSION="$2" ;;
      --host) HOST="$2" ;;
      --tls) TLS_MODE="$2" ;;
      --binary) BINARY="$2" ;;
      --env) ENV_SRC="$2" ;;
      --ca-file) CA_FILE="$2" ;;
      *) usage ;;
    esac
    shift 2
  done
}

check_host_and_tls() {
  local label='[a-z0-9]([a-z0-9-]*[a-z0-9])?'
  [[ "${HOST}" =~ ^${label}(\.${label})+$ ]] || die "--host must be a lowercase DNS name." 2
  case "${TLS_MODE}" in
    internal | file | acme) ;;
    *) die "--tls must be internal, file or acme." 2 ;;
  esac
}

render_caddyfile() {
  local text tls_line=""
  case "${TLS_MODE}" in
    internal) tls_line="tls internal" ;;
    file) tls_line="tls ${CADDY_CERT} ${CADDY_KEY}" ;;
  esac
  text="$(<"${SCRIPT_DIR}/Caddyfile.template")"
  text="${text//'{{HOST}}'/${HOST}}"
  text="${text//'{{TLS}}'/${tls_line}}"
  printf '%s\n' "${text}"
}

# ---------------------------------------------------------------------------
# Checks that change nothing
# ---------------------------------------------------------------------------

private_to_owner() {
  [[ "$(stat -c '%a' "$1")" =~ ^[0-7]00$ ]]
}

check_certificate() {
  [[ -f "${CADDY_CERT}" && -f "${CADDY_KEY}" ]] ||
    die "TLS mode 'file' needs ${CADDY_CERT} (full chain) and ${CADDY_KEY}."
  local ca_args=()
  [[ -z "${CA_FILE}" ]] || ca_args=(-CAfile "${CA_FILE}")
  # Checks the chain, the expiry date and the host name.
  openssl verify -purpose sslserver ${ca_args[@]+"${ca_args[@]}"} \
    -untrusted "${CADDY_CERT}" -verify_hostname "${HOST}" "${CADDY_CERT}" >/dev/null ||
    die "${CADDY_CERT} is expired, not for ${HOST}, or not trusted (private issuer: pass --ca-file)."
  local cert_pub key_pub
  cert_pub="$(openssl x509 -in "${CADDY_CERT}" -noout -pubkey)"
  key_pub="$(openssl pkey -in "${CADDY_KEY}" -pubout -passin pass: 2>/dev/null)" ||
    die "Cannot read ${CADDY_KEY} (it must not have a passphrase)."
  [[ "${cert_pub}" == "${key_pub}" ]] || die "${CADDY_KEY} does not match ${CADDY_CERT}."
}

check_public_dns() {
  if awk -v host="${HOST}" '
    { sub(/#.*/, ""); for (i = 2; i <= NF; i++) if (tolower($i) == host) found = 1 }
    END { exit !found }' /etc/hosts; then
    die "/etc/hosts overrides ${HOST}; remove that entry so public DNS can be checked."
  fi
  local resolved local_addrs addr
  resolved="$(getent ahosts "${HOST}" | awk '{print $1}' | sort -u)" || true
  [[ -n "${resolved}" ]] || die "${HOST} does not resolve yet; point DNS at this server before using acme."
  local_addrs="$(ip -o addr show scope global | awk '{split($4, a, "/"); print a[1]}')"
  for addr in ${resolved}; do
    grep -qxF -- "${addr}" <<<"${local_addrs}" ||
      die "${HOST} resolves to ${addr}, which is not an address of this server."
  done
}

preflight() {
  [[ -f "${BINARY}" ]] || die "Staged server binary not found: ${BINARY}"
  [[ -f "${ENV_SRC}" ]] || die "Staged env file not found: ${ENV_SRC}"
  private_to_owner "${ENV_SRC}" || die "Staged env file must be mode 0600."
  [[ -f "${GCP_KEY}" ]] || die "${GCP_KEY} is missing."
  if [[ "$(stat -c '%u' "${GCP_KEY}")" != "0" ]] || ! private_to_owner "${GCP_KEY}"; then
    die "${GCP_KEY} must be owned by root with mode 0600."
  fi
  [[ -z "${CA_FILE}" || -f "${CA_FILE}" ]] || die "CA file not found: ${CA_FILE}"
  case "${TLS_MODE}" in
    file) check_certificate ;;
    acme) check_public_dns ;;
  esac
}

# ---------------------------------------------------------------------------
# Live files
# ---------------------------------------------------------------------------

put_file() { # source destination mode
  install -m "$3" -o root -g root "$1" "$2.new"
  mv -f "$2.new" "$2"
}

switch_current() {
  ln -sfn "$1" "${CURRENT}.new"
  mv -Tf "${CURRENT}.new" "${CURRENT}"
}

reload_caddy() {
  # A reload closes open tunnels, so callers only reload after a config change.
  if systemctl is-active --quiet caddy; then
    systemctl reload caddy
  else
    systemctl restart caddy
  fi
}

apply_caddy() {
  systemctl enable --quiet caddy
  if cmp -s "$1" "${CADDY_LIVE}"; then
    systemctl start caddy
    return 0
  fi
  put_file "$1" "${CADDY_LIVE}" 0644
  reload_caddy
}

backup_live() {
  BACKUP="$(mktemp -d "${STATE_DIR}/backup-XXXXXX")"
  local file
  for file in "${ENV_LIVE}" "${UNIT_LIVE}" "${CADDY_LIVE}"; do
    if [[ -f "${file}" ]]; then
      cp -a "${file}" "${BACKUP}/$(basename "${file}")"
    fi
  done
  if [[ -L "${CURRENT}" ]]; then
    readlink "${CURRENT}" >"${BACKUP}/current"
  fi
  printf '%s\n' "${BACKUP}" >"${PENDING}.new"
  mv -f "${PENDING}.new" "${PENDING}"
}

previous_release() {
  if [[ -f "${BACKUP}/current" ]]; then
    cat "${BACKUP}/current"
  fi
}

restore_file() { # live path
  local saved
  saved="${BACKUP}/$(basename "$1")"
  if [[ -f "${saved}" ]]; then
    cp -a "${saved}" "$1.new" && mv -f "$1.new" "$1"
  else
    rm -f "$1"
  fi
}

# Puts the backed-up files back. Every step is attempted; returns non-zero if any failed.
restore_live() {
  local failed=0 previous
  [[ -d "${BACKUP}" ]] || return 1
  previous="$(previous_release)"
  if [[ -z "${previous}" && -f "${UNIT_LIVE}" ]]; then
    systemctl disable --now --quiet "${APP}" || failed=1
  fi
  restore_file "${ENV_LIVE}" || failed=1
  restore_file "${UNIT_LIVE}" || failed=1
  if [[ -n "${previous}" ]]; then
    switch_current "${previous}" || failed=1
  else
    rm -f "${CURRENT}" || failed=1
  fi
  systemctl daemon-reload || failed=1
  if [[ -f "${BACKUP}/Caddyfile" ]] && ! cmp -s "${BACKUP}/Caddyfile" "${CADDY_LIVE}"; then
    { restore_file "${CADDY_LIVE}" && reload_caddy; } || failed=1
  fi
  return "${failed}"
}

# ---------------------------------------------------------------------------
# Health checks
# ---------------------------------------------------------------------------

healthz_matches() { # expected version, curl arguments...
  local expected="$1" body
  shift
  body="$(curl -fsS --noproxy '*' --max-time 10 "$@")" || return 1
  printf '%s' "${body}" | python3 -I -c '
import json, sys
health = json.load(sys.stdin)
ok = (health.get("version") == sys.argv[1]
      and health.get("oauth_configured") is True
      and health.get("r2_configured") is True)
sys.exit(0 if ok else 1)' "${expected}"
}

check_local() { # version
  LAST_FAILURE="http://127.0.0.1:8080/healthz did not report the expected version with OAuth and R2 configured"
  healthz_matches "$1" http://127.0.0.1:8080/healthz 2>/dev/null || return 1
  # An unused, valid, non-reserved slug: the server must read the store to answer 404.
  local code
  code="$(curl -sS --noproxy '*' --max-time 10 -o /dev/null -w '%{http_code}' \
    http://127.0.0.1:8080/api/directory/zz-deploy-probe-unused)" || code="000"
  LAST_FAILURE="directory lookup returned HTTP ${code}, expected 404 (500 means Firestore failed)"
  [[ "${code}" == "404" ]]
}

check_public() { # version host tls-mode ca-file
  local ca_args=()
  if [[ "$3" == "internal" ]]; then
    ca_args=(--cacert "${CADDY_ROOT_CA}")
  elif [[ "$3" == "file" && -f "$4" ]]; then
    ca_args=(--cacert "$4")
  fi
  LAST_FAILURE="https://$2/healthz through Caddy did not pass"
  healthz_matches "$1" --resolve "$2:443:127.0.0.1" ${ca_args[@]+"${ca_args[@]}"} "https://$2/healthz" 2>/dev/null
}

wait_for() {
  local deadline=$((SECONDS + HEALTH_TIMEOUT))
  until "$@"; do
    if ((SECONDS >= deadline)); then
      return 1
    fi
    sleep 3
  done
}

verify_release() { # release directory
  local version host tls
  version="$(<"$1/VERSION")"
  host="$(<"$1/HOST")"
  tls="$(<"$1/TLS")"
  wait_for check_local "${version}" && wait_for check_public "${version}" "${host}" "${tls}" "$1/ca.pem"
}

rollback() {
  local previous
  previous="$(previous_release)"
  echo "==> Rolling back..." >&2
  if ! restore_live; then
    echo "ERROR: Could not restore every file. Backup kept in ${BACKUP}." >&2
    return 1
  fi
  rm -f "${PENDING}"
  rm -rf "${BACKUP}"
  if [[ -z "${previous}" ]]; then
    if systemctl is-active --quiet "${APP}"; then
      echo "ERROR: ${APP} is still running after a failed first install." >&2
      return 1
    fi
    echo "==> First install failed; ${APP} is stopped and disabled." >&2
    return 0
  fi
  systemctl enable --quiet "${APP}" && systemctl restart "${APP}" || return 1
  if ! verify_release "${previous}"; then
    echo "ERROR: Restored ${previous}, but it is not healthy: ${LAST_FAILURE}." >&2
    return 1
  fi
  echo "==> Restored and verified ${previous}." >&2
}

# A backup still marked pending means an earlier run was killed part way (for example by a reboot).
recover_interrupted() {
  [[ -f "${PENDING}" ]] || return 0
  BACKUP="$(<"${PENDING}")"
  echo "==> An earlier install was interrupted; restoring the files it backed up..." >&2
  restore_live || die "Could not restore from ${BACKUP}. Fix it by hand, then delete ${PENDING}." 4
  if [[ -n "$(previous_release)" ]]; then
    systemctl enable --quiet "${APP}"
    systemctl restart "${APP}"
  fi
  rm -f "${PENDING}"
  rm -rf "${BACKUP}"
  BACKUP=""
}

# ---------------------------------------------------------------------------
# Install steps
# ---------------------------------------------------------------------------

install_caddy() {
  export DEBIAN_FRONTEND=noninteractive
  local apt=(apt-get -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confold)
  if [[ ! -f "${CADDY_KEYRING}" || ! -f "${CADDY_SOURCE}" ]] ||
    ! command -v caddy >/dev/null || ! command -v unattended-upgrade >/dev/null; then
    echo "==> Installing Caddy from its apt repository..."
    "${apt[@]}" update
    "${apt[@]}" install -y curl gnupg ca-certificates unattended-upgrades
    local tmp
    tmp="$(mktemp -d)"
    curl -fsSL --max-time 60 "${CADDY_REPO}/gpg.key" | gpg --batch --dearmor >"${tmp}/caddy.gpg"
    install -m 0644 "${tmp}/caddy.gpg" "${CADDY_KEYRING}"
    rm -rf "${tmp}"
    printf 'deb [signed-by=%s] %s/deb/debian any-version main\n' \
      "${CADDY_KEYRING}" "${CADDY_REPO}" >"${CADDY_SOURCE}"
    "${apt[@]}" update
    "${apt[@]}" install -y caddy
  fi
  cat >"${UPGRADES_CONF}" <<'EOF'
Unattended-Upgrade::Origins-Pattern { "site=dl.cloudsmith.io"; };
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
}

prepare_release() {
  local name
  install -d -m 0755 "${OPT_DIR}" "${RELEASES}"
  while :; do
    name="${RELEASES}/${VERSION}-$(date -u +%Y%m%dT%H%M%SZ)"
    mkdir -m 0755 "${name}" 2>/dev/null && break
    [[ -e "${name}" ]] || die "Cannot create ${name}"
    sleep 1
  done
  RELEASE="${name}"
  install -m 0755 "${BINARY}" "${RELEASE}/server"
  install -m 0644 "${SCRIPT_DIR}/${APP}.service" "${RELEASE}/${APP}.service"
  printf '%s\n' "${VERSION}" >"${RELEASE}/VERSION"
  printf '%s\n' "${HOST}" >"${RELEASE}/HOST"
  printf '%s\n' "${TLS_MODE}" >"${RELEASE}/TLS"
  if [[ -n "${CA_FILE}" ]]; then
    install -m 0644 "${CA_FILE}" "${RELEASE}/ca.pem"
  fi
  render_caddyfile >"${RELEASE}/Caddyfile"
  if [[ "${TLS_MODE}" == "file" ]]; then
    install -d -m 0755 "$(dirname "${CADDY_CERT}")"
    chown root:root "${CADDY_CERT}"
    chmod 0644 "${CADDY_CERT}"
    chown caddy:caddy "${CADDY_KEY}"
    chmod 0400 "${CADDY_KEY}"
    # A renewed certificate changes this line, which makes Caddy reload it.
    printf '# certificate sha256: %s\n' "$(sha256sum "${CADDY_CERT}" | cut -d' ' -f1)" >>"${RELEASE}/Caddyfile"
  fi
  chmod 0644 "${RELEASE}/Caddyfile"
  echo "==> Validating the Caddy config..."
  runuser -u caddy -- env -u XDG_DATA_HOME -u XDG_CONFIG_HOME HOME=/var/lib/caddy \
    caddy validate --config "${RELEASE}/Caddyfile" --adapter caddyfile
}

# Keeps the current and previous releases plus the newest other successful ones.
prune_releases() { # previous release
  local previous="$1" current dir kept=1
  current="$(readlink "${CURRENT}")"
  if [[ -n "${previous}" && "${previous}" != "${current}" ]]; then
    kept=2
  fi
  while read -r _ dir; do
    [[ -n "${dir}" && "${dir}" != "${current}" && "${dir}" != "${previous}" ]] || continue
    if [[ -f "${dir}/OK" ]] && ((kept < KEEP_RELEASES)); then
      kept=$((kept + 1))
    else
      rm -rf "${dir}"
    fi
  done < <(for dir in "${RELEASES}"/*; do printf '%s %s\n' "${dir##*-}" "${dir}"; done | sort -r)
}

finish() {
  local status=$?
  trap '' HUP INT TERM PIPE
  trap - EXIT
  set +e
  if ((status != 0)); then
    echo "ERROR: Install failed${LAST_FAILURE:+: ${LAST_FAILURE}}." >&2
    echo "       Server logs: journalctl -u ${APP} -u caddy" >&2
    if ((SWAPPED == 1)); then
      if rollback; then status=3; else status=4; fi
    elif ((status != 4)); then
      status=1
    fi
    if [[ -n "${RELEASE}" && "$(readlink "${CURRENT}" 2>/dev/null)" != "${RELEASE}" ]]; then
      rm -rf "${RELEASE}"
    fi
  fi
  rm -f -- "${ENV_SRC}"
  exit "${status}"
}

run_install() {
  umask 022
  export HOME="${HOME:-/root}"
  exec 9>"${LOCK_FILE}"
  flock -n 9 || die "Another install is running." 75
  trap finish EXIT
  trap 'exit 1' HUP INT TERM

  preflight
  install -d -m 0700 "${STATE_DIR}" "${ETC_DIR}"
  recover_interrupted
  install_caddy
  prepare_release

  backup_live
  SWAPPED=1
  echo "==> Activating ${RELEASE}..."
  put_file "${ENV_SRC}" "${ENV_LIVE}" 0600
  put_file "${RELEASE}/${APP}.service" "${UNIT_LIVE}" 0644
  switch_current "${RELEASE}"
  systemctl daemon-reload
  systemctl enable --quiet "${APP}"
  systemctl restart "${APP}"

  echo "==> Waiting for the server (up to ${HEALTH_TIMEOUT}s)..."
  wait_for check_local "${VERSION}" || exit 1
  echo "==> Applying the Caddy config..."
  LAST_FAILURE="Caddy did not accept the new config"
  apply_caddy "${RELEASE}/Caddyfile"
  echo "==> Checking https://${HOST}/healthz through Caddy..."
  wait_for check_public "${VERSION}" "${HOST}" "${TLS_MODE}" "${RELEASE}/ca.pem" || exit 1

  local previous
  previous="$(previous_release)"
  : >"${RELEASE}/OK"
  rm -f "${PENDING}"
  SWAPPED=0
  LAST_FAILURE=""
  rm -rf "${BACKUP}"
  prune_releases "${previous}" || echo "WARN: Could not prune old releases." >&2
  echo "==> Installed ${VERSION} at ${RELEASE}."
}

# ---------------------------------------------------------------------------
# Entry points
# ---------------------------------------------------------------------------

# Starts the install in its own systemd unit and follows its log.
launch() {
  [[ "$(id -u)" == "0" ]] || die "Run as root."
  [[ -d /run/systemd/system ]] || die "systemd is not running."

  local args=(--version "${VERSION}" --host "${HOST}" --tls "${TLS_MODE}")
  args+=(--binary "$(realpath -m -- "${BINARY}")" --env "$(realpath -m -- "${ENV_SRC}")")
  if [[ -n "${CA_FILE}" ]]; then
    args+=(--ca-file "$(realpath -m -- "${CA_FILE}")")
  fi

  local id log pid status=0
  id="$(date -u +%Y%m%dT%H%M%SZ)-$$"
  install -d -m 0700 "${LOG_DIR}"
  log="${LOG_DIR}/install-${id}.log"
  install -m 0600 /dev/null "${log}"
  echo "==> Running as ${APP}-install-${id}.service; log: ${log}"

  # Output goes to a file, not this session's pipes, so losing the session cannot break the install.
  systemd-run --unit="${APP}-install-${id}" --collect --wait --quiet \
    -p KillMode=mixed -p TimeoutStopSec=600 \
    -p "StandardOutput=append:${log}" -p "StandardError=append:${log}" \
    -- /bin/bash "${SELF}" --worker "${args[@]}" &
  pid=$!
  tail -n +1 -f --pid="${pid}" "${log}" || true
  wait "${pid}" || status=$?
  exit "${status}"
}

main() {
  local mode="launch"
  case "${1:-}" in
    --worker) mode="worker" && shift ;;
    --render-caddyfile) mode="render" && shift ;;
  esac
  parse_args "$@"
  check_host_and_tls
  if [[ "${mode}" == "render" ]]; then
    render_caddyfile
    return 0
  fi

  [[ -n "${VERSION}" && -n "${BINARY}" && -n "${ENV_SRC}" ]] || usage
  [[ "${VERSION}" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] || die "--version has unsupported characters." 2
  [[ -z "${CA_FILE}" || "${TLS_MODE}" == "file" ]] || die "--ca-file only applies to --tls file." 2

  # The staged env file is deleted when the run ends, so it must not be the live one.
  [[ "$(realpath -m -- "${ENV_SRC}")" != "${ETC_DIR}/"* ]] || die "--env must be a staged copy, not a file in ${ETC_DIR}." 2

  if [[ "${mode}" == "worker" ]]; then
    run_install
  else
    launch
  fi
}

# Parsed as a whole before running, so replacing the staged script cannot change a run in progress.
main "$@"
exit
