#!/usr/bin/env bash
# One-time (idempotent) setup on a fresh Linux host with Docker Engine >= 28.
set -euo pipefail
cd "$(dirname "$0")"

say() { printf '\n==> %s\n' "$*"; }

[ -f .env ] || { cp .env.example .env; echo "Created .env - fill GEMINI_API_KEY, then rerun."; exit 1; }
# shellcheck disable=SC1091
set -a; . ./.env; set +a
[ -n "${GEMINI_API_KEY:-}" ] || { echo "GEMINI_API_KEY is empty in .env"; exit 1; }

set_env() {  # set_env KEY VALUE -> upsert into .env
  if grep -q "^$1=" .env; then sed -i "s#^$1=.*#$1=$2#" .env; else echo "$1=$2" >> .env; fi
}

say "Host checks"
docker version --format 'Docker {{.Server.Version}}'
kernel=$(uname -r); echo "Kernel $kernel (Landlock needs >= 5.13)"

say "Writing host-specific values to .env"
set_env DOCKER_GID "$(stat -c '%g' /var/run/docker.sock)"
set_env HOST_UID "$(id -u)"
set_env HOST_GID "$(id -g)"
mkdir -p results

say "Rendering gateway/gateway.toml (port ${GATEWAY_PORT:-8080})"
sed "s/__GATEWAY_PORT__/${GATEWAY_PORT:-8080}/g" gateway/gateway.toml.tmpl > gateway/gateway.toml

say "Pulling OpenShell images"
docker pull -q ghcr.io/nvidia/openshell/supervisor:0.1.8

say "Building images (orchestrator + sandbox)"
docker compose --profile build build

say "Starting gateway + orchestrator"
docker compose up -d gateway orchestrator

say "Waiting for gateway"
for _ in $(seq 1 30); do
  docker compose exec -T orchestrator openshell status >/dev/null 2>&1 && break
  docker compose exec -T orchestrator sh -c 'openshell gateway add http://gateway:8080 --local --name compose >/dev/null 2>&1; openshell gateway select compose >/dev/null 2>&1' || true
  sleep 2
done

say "Registering Gemini provider"
docker compose exec -T orchestrator python /app/orchestrator.py setup

say "Verifying Gemini 4 model IDs for this key"
resp=$(curl -sS -w '\n%{http_code}' -H "x-goog-api-key: $GEMINI_API_KEY" \
  "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000")
code=${resp##*$'\n'}
if [ "$code" != "200" ]; then
  echo "  Gemini API returned HTTP $code - check GEMINI_API_KEY in .env (then rerun ./bootstrap.sh)"
  exit 1
fi
for m in gemini-4-hydrogen gemini-4-argon gemini-4-carbon; do
  if grep -q "\"models/$m\"" <<<"$resp"; then echo "  OK   $m"; else echo "  MISS $m (not listed for this key)"; fi
done

say "Done. Try:  ./agent run \"Create hello.py that prints hi, then run it\""
