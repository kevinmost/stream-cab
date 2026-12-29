#!/usr/bin/env bash
# check_local, check_public, rollback, finish and cleanup_staged are reached only through
# wait_for and traps, which shellcheck cannot follow.
# shellcheck disable=SC2317,SC2329
set -euo pipefail

# Installs one staged Stream Cab server release on an Ubuntu VPS. Runs on the server as root.
# This is the only script that changes the live env file, unit, 'current' symlink, Caddyfile and
# certificate. The work runs in its own systemd unit, so a dropped SSH session does not interrupt it.
#
# install.sh --version V --host H --tls internal|file|acme --binary B --env E
#            [--ca-file CA] [--cert CRT --key KEY]        (--ca-file, --cert, --key: file mode only)
#
# --env and --key are secrets: mode 0600 regular files (the key owned by root), outside the live
# directories. They are consumed: moved to a private directory in /run and deleted however the run
# ends. --cert is copied. Omit --cert and --key together to keep the live certificate and key.
#
# An install cut short by a power loss or a kill is not repaired at boot. The next install restores
# the files it backed up before it does anything else.
#
# Exit codes:
#   0   installed and healthy
#   1   refused or failed before the live install was changed
#   2   bad arguments
#   3   install failed; previous release restored and healthy (first install: service stopped)
#   4   install failed and the rollback could not be completed or verified (this includes a Caddy
#       that could not be reloaded), or an interrupted install could not be undone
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
# Present while Caddy may be running something other than the files on disk.
RELOAD_MARK="${STATE_DIR}/caddy-reload"
STAGE_PREFIX="/run/${APP}-stage-"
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
JOURNALD_CONF="/etc/systemd/journald.conf.d/stream-cab.conf"
CADDY_DROPIN="/etc/systemd/system/caddy.service.d/stream-cab-hardening.conf"
KEEP_RELEASES=3
HEALTH_TIMEOUT=120

VERSION=""
HOST=""
TLS_MODE=""
BINARY=""
ENV_SRC=""
CA_FILE=""
CERT_SRC=""
KEY_SRC=""

# Private directory holding this run's staged files, and the launcher's install unit.
STAGE=""
UNIT=""
RELEASE=""
BACKUP=""
SWAPPED=0
LAST_FAILURE=""

usage() {
  cat >&2 <<EOF
Usage: install.sh --version V --host PUBLIC_HOST --tls internal|file|acme \\
                  --binary STAGED_SERVER --env STAGED_ENV [--ca-file STAGED_CA] \\
                  [--cert STAGED_CERT --key STAGED_KEY]
       install.sh --render-caddyfile --host PUBLIC_HOST --tls internal|file|acme
EOF
  exit 2
}

die() {
  echo "ERROR: $1" >&2
  exit "${2:-1}"
}

# Returns non-zero on an unknown option or a missing value.
parse_args() {
  while [[ $# -gt 0 ]]; do
    [[ $# -ge 2 ]] || return 1
    case "$1" in
      --version) VERSION="$2" ;;
      --host) HOST="$2" ;;
      --tls) TLS_MODE="$2" ;;
      --binary) BINARY="$2" ;;
      --env) ENV_SRC="$2" ;;
      --ca-file) CA_FILE="$2" ;;
      --cert) CERT_SRC="$2" ;;
      --key) KEY_SRC="$2" ;;
      *) return 1 ;;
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
# Staged files
# ---------------------------------------------------------------------------

# True for anything inside a directory the install or the server owns. A path that cannot be
# resolved counts as live, so that it is never deleted.
is_live_path() {
  local resolved
  resolved="$(realpath -m -- "$1" 2>/dev/null)" || return 0
  case "${resolved}" in
    "${ETC_DIR}"/* | "${OPT_DIR}"/* | /etc/caddy/* | /etc/systemd/*) return 0 ;;
    /var/lib/caddy/* | /var/lib/stream-cab* | /var/lib/private/stream-cab/*) return 0 ;;
    *) return 1 ;;
  esac
}

unit_running() {
  [[ -n "${UNIT}" ]] || return 1
  case "$(systemctl show -p ActiveState --value "${UNIT}" 2>/dev/null)" in
    active | activating | deactivating | reloading) return 0 ;;
    *) return 1 ;;
  esac
}

delete_secret() { # path
  if [[ -n "$1" && -f "$1" && ! -L "$1" ]] && ! is_live_path "$1"; then
    rm -f -- "$1" || echo "WARN: Could not delete $1." >&2
  fi
}

# For a command line that could not be parsed: deletes every file named as --env or --key anywhere
# in it. The launcher leaves stage directories alone, because a running worker may be using them.
delete_secrets_in_args() { # mode, arguments...
  local mode="$1" file
  shift
  while [[ $# -gt 0 ]]; do
    file=""
    case "$1" in
      --env | --key) file="${2:-}" ;;
      --env=* | --key=*) file="${1#*=}" ;;
    esac
    shift
    if [[ "${mode}" == "launch" && "$(realpath -m -- "${file}" 2>/dev/null)" == "${STAGE_PREFIX}"* ]]; then
      continue
    fi
    delete_secret "${file}"
  done
}

# Deletes the staged secrets. The launcher leaves them alone while its worker is still running.
cleanup_staged() {
  unit_running && return 0
  delete_secret "${ENV_SRC}"
  delete_secret "${KEY_SRC}"
  if [[ -n "${STAGE}" ]]; then
    rm -rf -- "${STAGE}" || echo "WARN: Could not delete ${STAGE}." >&2
  fi
  return 0
}

# ---------------------------------------------------------------------------
# Checks that change nothing
# ---------------------------------------------------------------------------

private_to_owner() {
  [[ "$(stat -c '%a' "$1")" =~ ^[0-7]00$ ]]
}

check_certificate() { # certificate, key
  local cert="$1" key="$2"
  [[ -f "${cert}" && -f "${key}" ]] ||
    die "TLS mode 'file' needs --cert and --key, or a live ${CADDY_CERT} (full chain) and ${CADDY_KEY}."
  local ca_args=()
  [[ -z "${CA_FILE}" ]] || ca_args=(-CAfile "${CA_FILE}")
  # Checks the chain, the expiry date and the host name.
  openssl verify -purpose sslserver ${ca_args[@]+"${ca_args[@]}"} \
    -untrusted "${cert}" -verify_hostname "${HOST}" "${cert}" >/dev/null ||
    die "${cert} is expired, not for ${HOST}, or not trusted (private issuer: pass --ca-file)."
  local cert_pub key_pub
  cert_pub="$(openssl x509 -in "${cert}" -noout -pubkey)"
  key_pub="$(openssl pkey -in "${key}" -pubout -passin pass: 2>/dev/null)" ||
    die "Cannot read ${key} (it must not have a passphrase)."
  [[ "${cert_pub}" == "${key_pub}" ]] || die "${key} does not match ${cert}."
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
    file)
      if [[ -z "${KEY_SRC}" ]]; then
        check_certificate "${CADDY_CERT}" "${CADDY_KEY}"
        return
      fi
      if [[ ! -f "${KEY_SRC}" || "$(stat -c '%u' "${KEY_SRC}")" != "0" ]] || ! private_to_owner "${KEY_SRC}"; then
        die "Staged key must be owned by root with mode 0600."
      fi
      check_certificate "${CERT_SRC}" "${KEY_SRC}"
      ;;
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

mark_caddy_stale() {
  : >"${RELOAD_MARK}"
}

# Reloads only if a Caddy file changed since the last successful reload, because a reload closes
# open tunnels.
load_caddy() {
  if [[ ! -f "${RELOAD_MARK}" ]]; then
    systemctl start caddy
    return
  fi
  if systemctl is-active --quiet caddy; then
    systemctl reload caddy || return 1
  else
    systemctl restart caddy || return 1
  fi
  rm -f "${RELOAD_MARK}"
}

apply_caddy() {
  systemctl enable --quiet caddy
  if ! cmp -s "$1" "${CADDY_LIVE}"; then
    mark_caddy_stale
    put_file "$1" "${CADDY_LIVE}" 0644
  fi
  load_caddy
}

# The manifest says which files existed, so that a restore never mistakes a half-written backup
# for "this file was absent".
backup_live() {
  BACKUP="$(mktemp -d "${STATE_DIR}/backup-XXXXXX")"
  local file
  local files=("${ENV_LIVE}" "${UNIT_LIVE}" "${CADDY_LIVE}")
  [[ -z "${KEY_SRC}" ]] || files+=("${CADDY_CERT}" "${CADDY_KEY}")
  for file in "${files[@]}"; do
    if [[ -f "${file}" ]]; then
      cp -a "${file}" "${BACKUP}/$(basename "${file}")"
      printf 'present %s\n' "${file}" >>"${BACKUP}/manifest"
    else
      printf 'absent %s\n' "${file}" >>"${BACKUP}/manifest"
    fi
  done
  if [[ -L "${CURRENT}" ]]; then
    readlink "${CURRENT}" >"${BACKUP}/current"
    echo "current yes" >>"${BACKUP}/manifest"
  fi
  echo "end" >>"${BACKUP}/manifest"
  printf '%s\n' "${BACKUP}" >"${PENDING}.new"
  # The new release and the backup must be on disk before 'pending' points at them.
  sync
  mv -f "${PENDING}.new" "${PENDING}"
  # 'pending' must be on disk before any live file changes.
  sync
}

backup_complete() {
  [[ -f "${BACKUP}/manifest" && "$(tail -n 1 "${BACKUP}/manifest")" == "end" ]] || return 1
  local state path
  while read -r state path; do
    case "${state}" in
      present) [[ -f "${BACKUP}/$(basename "${path}")" ]] || return 1 ;;
      current) [[ -s "${BACKUP}/current" && -x "$(<"${BACKUP}/current")/server" ]] || return 1 ;;
    esac
  done <"${BACKUP}/manifest"
}

# The live files are on disk before 'pending' goes, and 'pending' is gone before the backup is.
discard_backup() {
  sync
  rm -f "${PENDING}"
  sync
  rm -rf "${BACKUP}"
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

# Puts back the server's env file, unit and 'current' symlink. Every step is attempted; returns
# non-zero if any failed. On a first install this also stops and disables the service.
restore_app_files() {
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
  return "${failed}"
}

# Puts back the Caddy files that the backup covers. Reloading is left to load_caddy.
restore_caddy_files() {
  local failed=0 path saved
  for path in "${CADDY_LIVE}" "${CADDY_CERT}" "${CADDY_KEY}"; do
    grep -qE "^(present|absent) ${path}\$" "${BACKUP}/manifest" || continue
    saved="${BACKUP}/$(basename "${path}")"
    if [[ -f "${saved}" ]]; then
      cmp -s "${saved}" "${path}" && continue
    else
      [[ -e "${path}" ]] || continue
    fi
    mark_caddy_stale || failed=1
    restore_file "${path}" || failed=1
  done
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
      and health.get("oauth_configured") is True)
sys.exit(0 if ok else 1)' "${expected}"
}

check_local() { # version
  LAST_FAILURE="http://127.0.0.1:8080/healthz did not report the expected version with OAuth configured"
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

# Returns 0 only if every file is restored, the previous release is healthy (first install: stopped)
# and Caddy loaded the restored config. A failed step does not stop the later ones, except that
# Caddy is not reloaded from partly restored Caddy files. The backup is kept if any restore failed.
rollback() {
  local previous app_files_ok=1 caddy_files_ok=1 app_ok=1 caddy_ok=1
  previous="$(previous_release)"
  echo "==> Rolling back..." >&2
  if [[ ! -d "${BACKUP}" ]]; then
    echo "ERROR: The backup ${BACKUP} is missing; nothing was restored." >&2
    return 1
  fi
  if ! restore_app_files; then
    app_files_ok=0
    echo "ERROR: Could not restore every file. Backup kept in ${BACKUP}." >&2
  fi
  if ! restore_caddy_files; then
    caddy_files_ok=0
    echo "ERROR: Could not restore the Caddy files. Backup kept in ${BACKUP}." >&2
  fi
  if ((app_files_ok == 1 && caddy_files_ok == 1)); then
    discard_backup
  fi

  if [[ -z "${previous}" ]]; then
    # Also cancels a pending automatic restart. The unit may already be gone, which is fine:
    # the is-active check below decides.
    systemctl stop "${APP}" 2>/dev/null || echo "==> systemctl stop ${APP}: nothing to stop." >&2
    if systemctl is-active --quiet "${APP}"; then
      app_ok=0
      echo "ERROR: ${APP} is still running after a failed first install." >&2
    else
      echo "==> First install failed; ${APP} is stopped and disabled." >&2
    fi
  elif ! { systemctl enable --quiet "${APP}" && systemctl restart "${APP}" &&
    wait_for check_local "$(<"${previous}/VERSION")"; }; then
    app_ok=0
    echo "ERROR: Restored ${previous}, but it is not healthy: ${LAST_FAILURE}." >&2
  fi

  ((caddy_files_ok == 1)) || return 1
  if ! load_caddy; then
    caddy_ok=0
    echo "ERROR: Caddy could not be reloaded with the restored config. Check journalctl -u caddy." >&2
  elif [[ -n "${previous}" ]] && ((app_ok == 1)) &&
    ! wait_for check_public "$(<"${previous}/VERSION")" "$(<"${previous}/HOST")" \
      "$(<"${previous}/TLS")" "${previous}/ca.pem"; then
    caddy_ok=0
    echo "ERROR: Restored ${previous}, but it is not healthy: ${LAST_FAILURE}." >&2
  fi
  ((app_files_ok == 1 && app_ok == 1 && caddy_ok == 1)) || return 1
  if [[ -n "${previous}" ]]; then
    echo "==> Restored and verified ${previous}." >&2
  fi
}

# 'pending' means an earlier run was killed part way (for example by a reboot).
recover_interrupted() {
  [[ -f "${PENDING}" ]] || return 0
  BACKUP="$(<"${PENDING}")"
  if [[ "${BACKUP}" != "${STATE_DIR}/backup-"* ]] || ! backup_complete; then
    cat >&2 <<EOF
ERROR: ${PENDING} does not name a complete backup, so an interrupted install cannot be
       undone automatically. No live file was changed. To recover:
       1. Check the server: systemctl status ${APP} caddy; curl http://127.0.0.1:8080/healthz
       2. If it is wrong, repair it by hand from ${STATE_DIR}/backup-* and ${RELEASES}.
       3. Delete ${PENDING} and install again. That install removes the old backups.
EOF
    exit 4
  fi
  echo "==> An earlier install was interrupted; restoring the files it backed up..." >&2
  { restore_app_files && restore_caddy_files; } ||
    die "Could not restore from ${BACKUP}. Fix the cause and install again, or repair by hand and delete ${PENDING}." 4
  if [[ -n "$(previous_release)" ]]; then
    { systemctl enable --quiet "${APP}" && systemctl restart "${APP}"; } ||
      echo "WARN: The restored server did not start; continuing with this install." >&2
  fi
  # A Caddy that is down must not block later installs; the reload mark makes them retry.
  load_caddy || echo "WARN: Caddy could not be reloaded; continuing with this install." >&2
  discard_backup
  BACKUP=""
}

# ---------------------------------------------------------------------------
# Install steps
# ---------------------------------------------------------------------------

# True if the installed caddy version is one that the Cloudsmith repository offers.
caddy_from_repo() {
  LC_ALL=C apt-cache policy caddy | awk -v repo="${CADDY_REPO}/" '
    /^ \*\*\* / { installed = 1; next }
    installed && /^        / { if (index($2, repo) == 1) found = 1; next }
    { installed = 0 }
    END { exit !found }'
}

install_caddy() {
  export DEBIAN_FRONTEND=noninteractive
  local apt=(apt-get -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confold)
  if [[ ! -f "${CADDY_KEYRING}" || ! -f "${CADDY_SOURCE}" ]] ||
    ! command -v caddy >/dev/null || ! command -v unattended-upgrade >/dev/null || ! caddy_from_repo; then
    echo "==> Installing Caddy from its apt repository..."
    # Without --error-on=any a failed download is only a warning, and apt could then pick
    # Ubuntu's older caddy.
    "${apt[@]}" update --error-on=any
    "${apt[@]}" install -y curl gnupg ca-certificates unattended-upgrades
    local tmp
    tmp="$(mktemp -d)"
    curl -fsSL --max-time 60 "${CADDY_REPO}/gpg.key" | gpg --batch --dearmor >"${tmp}/caddy.gpg"
    install -m 0644 "${tmp}/caddy.gpg" "${CADDY_KEYRING}"
    rm -rf "${tmp}"
    printf 'deb [signed-by=%s] %s/deb/debian any-version main\n' \
      "${CADDY_KEYRING}" "${CADDY_REPO}" >"${CADDY_SOURCE}"
    "${apt[@]}" update --error-on=any
    "${apt[@]}" install -y caddy
    caddy_from_repo || die "The installed caddy did not come from ${CADDY_REPO}; check 'apt-cache policy caddy'."
  fi
  cat >"${UPGRADES_CONF}" <<'EOF'
Unattended-Upgrade::Origins-Pattern { "site=dl.cloudsmith.io"; };
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
}

configure_journald() {
  local want="[Journal]
MaxRetentionSec=14day
SystemMaxUse=500M"
  if [[ -f "${JOURNALD_CONF}" ]] && [[ "$(<"${JOURNALD_CONF}")" == "${want}" ]]; then
    return 0
  fi
  install -d -m 0755 "$(dirname "${JOURNALD_CONF}")"
  printf '%s\n' "${want}" >"${JOURNALD_CONF}"
  chmod 0644 "${JOURNALD_CONF}"
  systemctl restart systemd-journald || true
}

configure_caddy_hardening() {
  local want="[Service]
NoNewPrivileges=yes
ProtectSystem=full
ProtectHome=yes
PrivateTmp=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE"
  if [[ -f "${CADDY_DROPIN}" ]] && [[ "$(<"${CADDY_DROPIN}")" == "${want}" ]]; then
    return 0
  fi
  install -d -m 0755 "$(dirname "${CADDY_DROPIN}")"
  printf '%s\n' "${want}" >"${CADDY_DROPIN}"
  chmod 0644 "${CADDY_DROPIN}"
  systemctl daemon-reload || true
  if systemctl is-active --quiet caddy; then
    systemctl restart caddy || true
  fi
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
  local config="${RELEASE}/Caddyfile"
  if [[ "${TLS_MODE}" == "file" ]]; then
    local cert="${CADDY_CERT}"
    install -d -m 0755 "$(dirname "${CADDY_CERT}")"
    if [[ -n "${KEY_SRC}" ]]; then
      # Staged beside the live pair; the swap renames them over it.
      cert="${CADDY_CERT}.new"
      install -m 0644 -o root -g root "${CERT_SRC}" "${CADDY_CERT}.new"
      install -m 0400 -o caddy -g caddy "${KEY_SRC}" "${CADDY_KEY}.new"
    else
      chown root:root "${CADDY_CERT}"
      chmod 0644 "${CADDY_CERT}"
      chown caddy:caddy "${CADDY_KEY}"
      chmod 0400 "${CADDY_KEY}"
    fi
    # A renewed certificate changes this line, which makes Caddy reload it.
    printf '# certificate sha256: %s\n' "$(sha256sum "${cert}" | cut -d' ' -f1)" >>"${RELEASE}/Caddyfile"
    if [[ -n "${KEY_SRC}" ]]; then
      local text
      text="$(<"${RELEASE}/Caddyfile")"
      text="${text//"${CADDY_CERT}"/${CADDY_CERT}.new}"
      text="${text//"${CADDY_KEY}"/${CADDY_KEY}.new}"
      config="${RELEASE}/Caddyfile.validate"
      printf '%s\n' "${text}" >"${config}"
    fi
  fi
  chmod 0644 "${RELEASE}/Caddyfile" "${config}"
  echo "==> Validating the Caddy config..."
  runuser -u caddy -- env -u XDG_DATA_HOME -u XDG_CONFIG_HOME HOME=/var/lib/caddy \
    caddy validate --config "${config}" --adapter caddyfile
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

# True if 'current' or the running server uses this release.
release_in_use() {
  local pid
  [[ "$(readlink "${CURRENT}" 2>/dev/null)" == "$1" ]] && return 0
  pid="$(systemctl show -p MainPID --value "${APP}" 2>/dev/null)"
  [[ -n "${pid}" && "${pid}" != "0" && "$(readlink "/proc/${pid}/exe" 2>/dev/null)" == "$1/"* ]]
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
    if [[ -n "${RELEASE}" ]] && ! release_in_use "${RELEASE}"; then
      rm -rf "${RELEASE}"
    fi
  fi
  rm -f "${CADDY_CERT}.new" "${CADDY_KEY}.new"
  cleanup_staged
  exit "${status}"
}

run_install() {
  umask 022
  export HOME="${HOME:-/root}"
  exec 9>"${LOCK_FILE}"
  flock -n 9 || die "Another install is running." 75
  trap finish EXIT

  # Before preflight: a half-swapped certificate pair would fail its checks.
  recover_interrupted
  preflight
  install -d -m 0700 "${STATE_DIR}" "${ETC_DIR}"
  # 'pending' is gone here, so any backup left is an orphan.
  rm -rf "${STATE_DIR}"/backup-*
  install_caddy
  configure_journald
  configure_caddy_hardening
  prepare_release

  backup_live
  SWAPPED=1
  echo "==> Activating ${RELEASE}..."
  put_file "${ENV_SRC}" "${ENV_LIVE}" 0600
  put_file "${RELEASE}/${APP}.service" "${UNIT_LIVE}" 0644
  if [[ -n "${KEY_SRC}" ]]; then
    mark_caddy_stale
    mv -f "${CADDY_CERT}.new" "${CADDY_CERT}"
    mv -f "${CADDY_KEY}.new" "${CADDY_KEY}"
  fi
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
  discard_backup
  SWAPPED=0
  LAST_FAILURE=""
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

  local id log pid status=0
  id="$(date -u +%Y%m%dT%H%M%SZ)-$$"

  # Each run gets its own copy, so no other run can delete or overwrite the files it is using.
  [[ -f "${ENV_SRC}" ]] || die "Staged env file not found: ${ENV_SRC}"
  [[ -z "${KEY_SRC}" || (-f "${CERT_SRC}" && -f "${KEY_SRC}") ]] || die "Staged certificate or key not found."
  STAGE="$(mktemp -d "${STAGE_PREFIX}XXXXXX")"
  UNIT="${APP}-install-${id}.service"
  mv -- "${ENV_SRC}" "${STAGE}/server.env"
  ENV_SRC="${STAGE}/server.env"
  if [[ -n "${KEY_SRC}" ]]; then
    mv -- "${KEY_SRC}" "${STAGE}/tls.key"
    KEY_SRC="${STAGE}/tls.key"
    cp -- "${CERT_SRC}" "${STAGE}/tls.crt"
    CERT_SRC="${STAGE}/tls.crt"
  fi

  local args=(--version "${VERSION}" --host "${HOST}" --tls "${TLS_MODE}")
  args+=(--binary "$(realpath -m -- "${BINARY}")" --env "${ENV_SRC}")
  if [[ -n "${CA_FILE}" ]]; then
    args+=(--ca-file "$(realpath -m -- "${CA_FILE}")")
  fi
  if [[ -n "${KEY_SRC}" ]]; then
    args+=(--cert "${CERT_SRC}" --key "${KEY_SRC}")
  fi

  install -d -m 0700 "${LOG_DIR}"
  log="${LOG_DIR}/install-${id}.log"
  install -m 0600 /dev/null "${log}"
  echo "==> Running as ${UNIT}; log: ${log}"

  # Output goes to a file, not this session's pipes, so losing the session cannot break the install.
  systemd-run --unit="${UNIT}" --collect --wait --quiet \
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
  if ! parse_args "$@"; then
    [[ "${mode}" == "render" ]] || delete_secrets_in_args "${mode}" "$@"
    usage
  fi
  if [[ "${mode}" == "render" ]]; then
    check_host_and_tls
    render_caddyfile
    return 0
  fi

  # From here on every exit deletes the staged secrets.
  trap cleanup_staged EXIT
  trap 'exit 1' HUP INT TERM
  if [[ "${mode}" == "worker" && "${ENV_SRC}" == "${STAGE_PREFIX}"* ]]; then
    STAGE="$(dirname "${ENV_SRC}")"
  fi

  check_host_and_tls
  [[ -n "${VERSION}" && -n "${BINARY}" && -n "${ENV_SRC}" ]] || usage
  [[ "${VERSION}" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] || die "--version has unsupported characters." 2
  [[ -z "${CA_FILE}" || "${TLS_MODE}" == "file" ]] || die "--ca-file only applies to --tls file." 2
  if [[ -n "${CERT_SRC}${KEY_SRC}" ]]; then
    [[ -n "${CERT_SRC}" && -n "${KEY_SRC}" ]] || die "--cert and --key must be given together." 2
    [[ "${TLS_MODE}" == "file" ]] || die "--cert and --key only apply to --tls file." 2
  fi

  # Staged files are moved or deleted, so none may be a live file, directly or through a link.
  [[ ! -L "${ENV_SRC}" && ! -L "${KEY_SRC}" ]] || die "--env and --key must be regular files, not symlinks." 2
  local staged
  for staged in "${ENV_SRC}" "${CERT_SRC}" "${KEY_SRC}"; do
    if [[ -n "${staged}" ]] && is_live_path "${staged}"; then
      die "${staged} is inside a live directory; pass a staged copy." 2
    fi
  done

  if [[ "${mode}" == "worker" ]]; then
    run_install
  else
    launch
  fi
}

# One line, so bash has read 'exit' before main runs and never reads replaced script text after it.
main "$@"; exit
