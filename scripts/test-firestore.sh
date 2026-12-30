#!/usr/bin/env bash
# Runs the database tests on SQLite and on Google's Firestore emulator, which needs Java 25 or later.
# It uses no Google account and no real data. Extra arguments go to `go test`.
set -euo pipefail
cd "$(dirname "$0")/.."

# To update, copy the version and SHA-256 from src/emulator/downloadableEmulatorInfo.json in
# github.com/firebase/firebase-tools.
VERSION="1.23.0"
SHA256="05fc86a1b77fd2c2cb145b54a23755a48fdd990699aff2916b8d560bff55867a"

name="cloud-firestore-emulator-v${VERSION}.jar"
cache="${XDG_CACHE_HOME:-${HOME}/.cache}/stream-cab"
jar="${cache}/${name}"
work="$(mktemp -d)"
emulator=""
cleanup() {
  if [ -n "${emulator}" ]; then
    kill "${emulator}" 2>/dev/null || true
    wait "${emulator}" 2>/dev/null || true
  fi
  rm -rf "${work}"
}
trap cleanup EXIT

is_expected() { echo "${SHA256}  $1" | shasum -a 256 -c - >/dev/null 2>&1; }

if ! is_expected "${jar}"; then
  echo "==> Downloading the Firestore emulator ${VERSION} (140 MB)"
  curl -fsSL --retry 3 -o "${work}/${name}" "https://storage.googleapis.com/firebase-preview-drop/emulator/${name}"
  if ! is_expected "${work}/${name}"; then
    echo "ERROR: the downloaded emulator does not match its SHA-256." >&2
    exit 1
  fi
  mkdir -p "${cache}"
  mv "${work}/${name}" "${jar}"
fi

port="$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
java -jar "${jar}" --host 127.0.0.1 --port "${port}" >"${work}/emulator.log" 2>&1 &
emulator=$!

ready=""
for _ in $(seq 1 120); do
  if curl -fs -m 2 -o /dev/null "http://127.0.0.1:${port}/"; then
    ready=1
    break
  fi
  kill -0 "${emulator}" 2>/dev/null || break
  sleep 0.5
done
if [ -z "${ready}" ]; then
  echo "ERROR: the Firestore emulator did not start:" >&2
  cat "${work}/emulator.log" >&2
  exit 1
fi

FIRESTORE_EMULATOR_HOST="127.0.0.1:${port}" go test -race -count=1 "$@" ./internal/cloudstore
