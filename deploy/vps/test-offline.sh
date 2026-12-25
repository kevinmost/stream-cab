#!/usr/bin/env bash
set -euo pipefail

# Checks for the VPS files that change nothing and need no server. Tools that are missing are
# reported as SKIP; a skipped check has not passed.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALL="${SCRIPT_DIR}/install.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

FAILED=0
pass() { echo "PASS  $1"; }
skip() { echo "SKIP  $1"; }
fail() {
  echo "FAIL  $1"
  FAILED=1
}

for file in "${SCRIPT_DIR}"/*.sh; do
  if bash -n "${file}"; then pass "bash -n $(basename "${file}")"; else fail "bash -n $(basename "${file}")"; fi
done

if command -v shellcheck >/dev/null; then
  if shellcheck "${SCRIPT_DIR}"/*.sh; then pass "shellcheck"; else fail "shellcheck"; fi
else
  skip "shellcheck (not installed)"
fi

for mode in internal file acme; do
  out="${WORK}/Caddyfile.${mode}"
  if ! bash "${INSTALL}" --render-caddyfile --host cab.example.com --tls "${mode}" >"${out}"; then
    fail "render ${mode}"
    continue
  fi
  ok=1
  grep -q '^cab\.example\.com {$' "${out}" || ok=0
  grep -q 'reverse_proxy 127\.0\.0\.1:8080' "${out}" || ok=0
  grep -q '{{' "${out}" && ok=0
  grep -Eq '^[[:space:]]*stream_timeout' "${out}" && ok=0
  case "${mode}" in
    internal) grep -q '^[[:space:]]*tls internal$' "${out}" || ok=0 ;;
    file) grep -q '^[[:space:]]*tls /etc/caddy/certs/stream-cab\.crt /etc/caddy/certs/stream-cab\.key$' "${out}" || ok=0 ;;
    acme) grep -Eq '^[[:space:]]*tls ' "${out}" && ok=0 ;;
  esac
  if ((ok == 1)); then pass "render ${mode}"; else fail "render ${mode}"; fi
done

expect_usage_error() { # description, install.sh arguments...
  local name="$1" status=0
  shift
  bash "${INSTALL}" "$@" >/dev/null 2>&1 || status=$?
  if ((status == 2)); then pass "exit 2: ${name}"; else fail "exit 2: ${name} (got ${status})"; fi
}
expect_usage_error "no arguments"
expect_usage_error "bad TLS mode" --render-caddyfile --host cab.example.com --tls none
expect_usage_error "host with Caddy syntax" --render-caddyfile --host 'a.com { respond }' --tls acme
# A refused run deletes its staged secrets, so every staged path points into the scratch directory.
expect_usage_error "version with slash" --version a/b --host cab.example.com --tls internal \
  --binary "${WORK}/x" --env "${WORK}/y"
expect_usage_error "missing option value" --host
expect_usage_error "CA file outside file mode" --version v1 --host cab.example.com --tls acme \
  --binary "${WORK}/x" --env "${WORK}/y" --ca-file "${WORK}/z"
expect_usage_error "unknown flag" --render-caddyfile --host cab.example.com --tls acme --bogus x
expect_usage_error "uppercase host" --render-caddyfile --host Cab.example.com --tls acme
expect_usage_error "single-label host" --render-caddyfile --host cab --tls acme
expect_usage_error "--cert without --key" --version v1 --host cab.example.com --tls file \
  --binary "${WORK}/x" --env "${WORK}/y" --cert "${WORK}/c"
expect_usage_error "--cert outside file mode" --version v1 --host cab.example.com --tls acme \
  --binary "${WORK}/x" --env "${WORK}/y" --cert "${WORK}/c" --key "${WORK}/k"

# A bad command line must still delete the staged secrets, wherever they appear in it.
bad_args() { # description, expected (deleted or kept), install.sh arguments...
  local name="$1" want="$2" status=0 ok=1 file
  shift 2
  (umask 077 && echo secret >"${WORK}/staged.env" && echo secret >"${WORK}/staged.key")
  bash "${INSTALL}" "$@" >/dev/null 2>&1 || status=$?
  ((status == 2)) || ok=0
  for file in "${WORK}/staged.env" "${WORK}/staged.key"; do
    if [[ "${want}" == "deleted" ]]; then
      [[ ! -e "${file}" ]] || ok=0
    else
      [[ -f "${file}" ]] || ok=0
    fi
  done
  if ((ok == 1)); then pass "staged secrets ${want}: ${name}"; else fail "staged secrets ${want}: ${name} (exit ${status})"; fi
}
STAGED=(--env "${WORK}/staged.env" --key "${WORK}/staged.key")
# install.sh needs GNU realpath to tell live paths apart; without it, it deletes nothing.
if realpath -m -- / >/dev/null 2>&1; then
  bad_args "unknown flag after them" deleted "${STAGED[@]}" --bogus x
  bad_args "unknown flag before them" deleted --bogus "${STAGED[@]}"
  bad_args "missing option value" deleted "${STAGED[@]}" --host
  bad_args "--render-caddyfile" kept --render-caddyfile "${STAGED[@]}" --bogus x

  echo secret >"${WORK}/target"
  ln -s "${WORK}/target" "${WORK}/link.env"
  status=0
  bash "${INSTALL}" --env "${WORK}/link.env" --bogus x >/dev/null 2>&1 || status=$?
  if ((status == 2)) && [[ -L "${WORK}/link.env" && -f "${WORK}/target" ]]; then
    pass "bad command line keeps a symlinked --env and its target"
  else
    fail "bad command line keeps a symlinked --env and its target (exit ${status})"
  fi
else
  skip "staged secret deletion on a bad command line (needs GNU realpath)"
fi

if command -v systemd-analyze >/dev/null; then
  # The release binary does not exist here, so point ExecStart at something that does.
  sed 's|^ExecStart=.*|ExecStart=/bin/true|' "${SCRIPT_DIR}/stream-cab.service" >"${WORK}/stream-cab.service"
  if output="$(systemd-analyze verify "${WORK}/stream-cab.service" 2>&1)" && [[ "${output}" != *stream-cab.service* ]]; then
    pass "systemd-analyze verify"
  else
    echo "${output}"
    fail "systemd-analyze verify"
  fi
else
  skip "systemd-analyze verify (not installed)"
fi

if command -v caddy >/dev/null; then
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj /CN=cab.example.com -addext 'subjectAltName=DNS:cab.example.com' \
    -keyout "${WORK}/tls.key" -out "${WORK}/tls.crt" 2>/dev/null
  for mode in internal file acme; do
    sed -e "s|/etc/caddy/certs/stream-cab\.crt|${WORK}/tls.crt|" -e "s|/etc/caddy/certs/stream-cab\.key|${WORK}/tls.key|" \
      "${WORK}/Caddyfile.${mode}" >"${WORK}/validate.${mode}"
    if XDG_DATA_HOME="${WORK}/data" XDG_CONFIG_HOME="${WORK}/config" \
      caddy validate --config "${WORK}/validate.${mode}" --adapter caddyfile >"${WORK}/caddy.log" 2>&1; then
      pass "caddy validate ${mode}"
    else
      cat "${WORK}/caddy.log"
      fail "caddy validate ${mode}"
    fi
  done
else
  skip "caddy validate for internal, file and acme (caddy not installed)"
fi

exit "${FAILED}"
