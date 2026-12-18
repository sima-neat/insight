#!/usr/bin/env bash
# Smoke-test an installed Insight: the package, then the running service.
#
#   scripts/smoke-test-installed.sh --venv DIR [--port N] [--out DIR]
#       Checks the package installed in the virtualenv DIR, starts its neat-insight on port N
#       (19900 by default), checks the service, and stops it.
#   scripts/smoke-test-installed.sh --url URL [--venv DIR] [--out DIR]
#       Checks a service that already runs at URL, such as https://127.0.0.1:9900 in the
#       Neat SDK container; with --venv, checks that virtualenv's package first.
#
# The service checks: /api/health says ok, GET / serves the web UI, /api/openapi.yaml is the
# spec and /api/openapi.json answers 404 (how Palette Code tells Insight Next from Insight).
# What the service answered, and its log when this script starts it, go to --out (a new
# temporary directory by default). Insight serves HTTPS only; starting it needs mkcert on PATH.
# Vulcan CI (.github/workflows/vulcan-ci.yml) runs this on every published build.
set -euo pipefail

venv=""
url=""
port=19900
out=""

usage() {
  sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-0}"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --venv) venv="${2:?--venv needs a directory}"; shift 2 ;;
    --url) url="${2:?--url needs a URL}"; shift 2 ;;
    --port) port="${2:?--port needs a number}"; shift 2 ;;
    --out) out="${2:?--out needs a directory}"; shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage 2 ;;
  esac
done

if [[ -z "${venv}" && -z "${url}" ]]; then
  echo "give --venv, --url or both" >&2
  usage 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
out="${out:-$(mktemp -d "${TMPDIR:-/tmp}/insight-smoke.XXXXXX")}"
mkdir -p "${out}"
echo "smoke output: ${out}"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

python="python3"
if [[ -n "${venv}" ]]; then
  [[ -x "${venv}/bin/python" ]] || fail "no Python in ${venv}/bin"
  python="${venv}/bin/python"
  "${python}" "${script_dir}/smoke-check-package.py"
fi

app_pid=""
log="${out}/neat-insight.log"

cleanup() {
  if [[ -n "${app_pid}" ]] && kill -0 "${app_pid}" 2>/dev/null; then
    kill "${app_pid}" || true
    wait "${app_pid}" || true
  fi
}
trap cleanup EXIT

if [[ -z "${url}" ]]; then
  command -v mkcert >/dev/null || fail "mkcert is not on PATH; Insight needs it to make its certificate"
  url="https://127.0.0.1:${port}"
  "${venv}/bin/neat-insight" --port "${port}" > "${log}" 2>&1 &
  app_pid=$!
  echo "started neat-insight (pid ${app_pid}) on ${url}"
fi
url="${url%/}"

# Wait for /api/health: 90 s for a service this script started, 10 s for one already running.
tries=10
[[ -n "${app_pid}" ]] && tries=90
ready=0
for attempt in $(seq 1 "${tries}"); do
  if curl -ksf "${url}/api/health" > "${out}/health.json"; then
    ready=1
    break
  fi
  if [[ -n "${app_pid}" ]] && ! kill -0 "${app_pid}" 2>/dev/null; then
    cat "${log}" >&2 || true
    fail "neat-insight exited before it answered /api/health"
  fi
  if (( attempt % 10 == 0 )); then
    echo "waiting for ${url}/api/health (${attempt}/${tries})..."
  fi
  sleep 1
done
if [[ "${ready}" != "1" ]]; then
  [[ -n "${app_pid}" ]] && { cat "${log}" >&2 || true; }
  fail "${url}/api/health did not answer within ${tries} seconds"
fi

"${python}" - "${out}/health.json" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as f:
    payload = json.load(f)
if payload.get("status") != "ok" or payload.get("service") != "neat-insight":
    sys.exit(f"FAIL: /api/health answered {payload}")
print("health ok")
PY

# The web UI is embedded in the server; a build without it only warns, so look for it.
# curl sends no Origin header, so Insight's refusal of cross-origin writes does not apply.
curl -ksf "${url}/" > "${out}/index.html" || fail "GET / failed"
grep -q "<app-root" "${out}/index.html" || fail "GET / did not serve the web UI"
echo "web UI ok"

curl -ksf "${url}/api/openapi.yaml" > "${out}/openapi.yaml" || fail "GET /api/openapi.yaml failed"
grep -q "^openapi:" "${out}/openapi.yaml" || fail "/api/openapi.yaml is not an OpenAPI document"
echo "openapi.yaml ok"

status="$(curl -ks -o /dev/null -w '%{http_code}' "${url}/api/openapi.json")"
[[ "${status}" == "404" ]] || fail "/api/openapi.json answered ${status}, expected 404 from Insight Next"
echo "openapi.json 404 ok"

echo "smoke test passed: ${url}"
