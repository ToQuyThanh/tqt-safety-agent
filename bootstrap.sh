#!/usr/bin/env bash
# One-time (idempotent) setup. Works on Linux (Docker Engine >= 28) and on
# Docker Desktop (macOS, Windows via a WSL2 shell, Linux). Portable bash 3.2+.
set -euo pipefail
cd "$(dirname "$0")"

say() { printf '\n==> %s\n' "$*"; }

[ -f .env ] || { cp .env.example .env; echo "Created .env - fill GOOGLE_CLOUD_API_KEY (Vertex) or GEMINI_API_KEY, then rerun."; exit 1; }
# shellcheck disable=SC1091
set -a; . ./.env; set +a
[ -n "${GOOGLE_CLOUD_API_KEY:-}${GEMINI_API_KEY:-}" ] || {
  echo "No Gemini key in .env: set GOOGLE_CLOUD_API_KEY (Vertex, default) or GEMINI_API_KEY"
  echo "(DEEPSEEK_API_KEY alone is not enough: the main agent defaults to gemini-4-hydrogen)"; exit 1; }

set_env() {  # set_env KEY VALUE -> upsert into .env (no sed -i: GNU/BSD differ)
  awk -v k="$1" -v v="$2" 'BEGIN{done=0} $0 ~ "^"k"=" {print k"="v; done=1; next} {print}
       END{if(!done) print k"="v}' .env > .env.tmp && mv .env.tmp .env
}

say "Host checks"
docker version --format 'Docker {{.Server.Version}} ({{.Server.Os}}/{{.Server.Arch}})'
# The kernel that matters is the Docker engine's (the VM on Docker Desktop), not the host's.
echo "Engine kernel: $(docker info --format '{{.KernelVersion}}') (Landlock needs >= 5.13)"
docker info --format '{{.OperatingSystem}}' | grep -qi 'docker desktop' && echo "Docker Desktop detected"

say "Writing host-specific values to .env"
# Read the socket's owner/mode as containers see it. On Docker Desktop this differs
# from the host file (the socket lives in the VM), so never stat it on the host.
read -r sock_gid sock_mode < <(docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
  busybox:1.37 stat -c '%g %a' /var/run/docker.sock)
echo "docker.sock inside containers: gid=$sock_gid mode=$sock_mode"
set_env DOCKER_GID "$sock_gid"
# Gateway runs as uid 1000 + DOCKER_GID. If that group cannot write the socket
# (some Docker Desktop builds: root-only socket), run the gateway as root inside
# its container instead. It already controls Docker, so this adds no privilege.
if [ $(( ${sock_mode: -2:1} & 2 )) -ne 0 ]; then set_env GATEWAY_UID 1000; else set_env GATEWAY_UID 0; fi
set_env HOST_UID "$(id -u)"
set_env HOST_GID "$(id -g)"
mkdir -p results

say "Rendering gateway/gateway.toml (port ${GATEWAY_PORT:-8080})"
sed "s/__GATEWAY_PORT__/${GATEWAY_PORT:-8080}/g" gateway/gateway.toml.tmpl > gateway/gateway.toml

say "Pulling OpenShell images"
docker pull -q ghcr.io/nvidia/openshell/supervisor:0.1.8

say "Building images (orchestrator + sandbox)"
docker compose --profile build build

say "Building the agent CLI (bin/tqt-agent)"
./scripts/build-agent.sh

say "Starting gateway + orchestrator"
docker compose up -d gateway orchestrator

say "Waiting for gateway"
for _ in $(seq 1 30); do
  docker compose exec -T orchestrator openshell status >/dev/null 2>&1 && break
  docker compose exec -T orchestrator sh -c 'openshell gateway add http://gateway:8080 --local --name compose >/dev/null 2>&1; openshell gateway select compose >/dev/null 2>&1' || true
  sleep 2
done

say "Registering LLM providers (default: ${DEFAULT_PROVIDER:-vertex})"
docker compose exec -T orchestrator orchestrator setup

models="gemini-4-hydrogen gemini-4-argon gemini-4-carbon"
if [ -n "${GOOGLE_CLOUD_API_KEY:-}" ]; then
  say "Verifying Gemini 4 model IDs on Vertex AI (express mode)"
  # Express mode has no model list for API keys; countTokens is free and 404s on unknown IDs.
  # Same URL as pi uses: locations/global when GOOGLE_CLOUD_PROJECT is set.
  vbase=https://aiplatform.googleapis.com/v1
  [ -n "${GOOGLE_CLOUD_PROJECT:-}" ] && vbase="$vbase/projects/$GOOGLE_CLOUD_PROJECT/locations/global"
  for m in $models; do
    code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H "x-goog-api-key: $GOOGLE_CLOUD_API_KEY" \
      -H 'Content-Type: application/json' -d '{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}' \
      "$vbase/publishers/google/models/$m:countTokens") || code=000
    case "$code" in
      200)     echo "  OK   $m" ;;
      401|403) echo "  Vertex AI returned HTTP $code - check GOOGLE_CLOUD_API_KEY (and that the Vertex AI API is enabled)"; exit 1 ;;
      *)       echo "  MISS $m (HTTP $code)"
               [ -n "${GOOGLE_CLOUD_PROJECT:-}" ] || echo "       (set GOOGLE_CLOUD_PROJECT in .env to use locations/global)" ;;
    esac
  done
fi
if [ -n "${GEMINI_API_KEY:-}" ]; then
  say "Verifying Gemini 4 model IDs on AI Studio"
  resp=$(curl -sS -w '\n%{http_code}' -H "x-goog-api-key: $GEMINI_API_KEY" \
    "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000")
  code=${resp##*$'\n'}
  if [ "$code" != "200" ]; then
    echo "  Gemini API returned HTTP $code - check GEMINI_API_KEY in .env (then rerun ./bootstrap.sh)"
    exit 1
  fi
  for m in $models; do
    if grep -q "\"models/$m\"" <<<"$resp"; then echo "  OK   $m"; else echo "  MISS $m (not listed for this key)"; fi
  done
fi
if [ -n "${DEEPSEEK_API_KEY:-}" ]; then
  say "Verifying DeepSeek key (scout subagent, --provider deepseek)"
  code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $DEEPSEEK_API_KEY" \
    https://api.deepseek.com/models) || code=000
  case "$code" in
    200)     echo "  OK   api.deepseek.com (scout subagent uses deepseek/deepseek-flash)" ;;
    401|403) echo "  DeepSeek returned HTTP $code - check DEEPSEEK_API_KEY in .env"; exit 1 ;;
    *)       echo "  WARN DeepSeek returned HTTP $code" ;;
  esac
else
  echo "  (no DEEPSEEK_API_KEY: the scout subagent falls back to the task model)"
fi

# The `tqt-agent` command on PATH (named so it never clashes with other `agent` CLIs): a
# symlink to the ./agent launcher, so it runs from any
# directory (relative --workspace / --input paths are the current dir's) and still
# rebuilds itself after a git pull. AGENT_INSTALL_DIR picks the dir, AGENT_INSTALL=0 skips.
cmd=./agent
if [ "${AGENT_INSTALL:-1}" != 0 ]; then
  bindir=${AGENT_INSTALL_DIR:-$HOME/.local/bin}
  target=$bindir/tqt-agent
  say "Installing the tqt-agent command ($target)"
  mkdir -p "$bindir"
  # Earlier bootstraps installed it as `agent`: drop that link if it is ours.
  if [ -L "$bindir/agent" ] && [ "$(readlink "$bindir/agent")" = "$PWD/agent" ]; then
    rm -f "$bindir/agent" && echo "  removed the old $bindir/agent link (the command is tqt-agent now)"
  fi
  if [ -e "$target" ] && [ ! -L "$target" ]; then
    echo "  $target exists and is not our symlink: left alone (use ./agent, or AGENT_INSTALL_DIR=<dir>)"
  elif [ -L "$target" ] && [ "$(readlink "$target")" != "$PWD/agent" ] && [ "${AGENT_INSTALL_FORCE:-0}" != 1 ]; then
    echo "  $target already links to $(readlink "$target"): left alone (AGENT_INSTALL_FORCE=1 replaces it)"
  else
    ln -sfn "$PWD/agent" "$target"
    echo "  $target -> $PWD/agent"
    cmd=tqt-agent
    case ":$PATH:" in
      *":$bindir:"*)
        found=$(command -v tqt-agent || true)
        if [ -n "$found" ] && [ "$found" != "$target" ]; then
          echo "  warning: 'tqt-agent' on PATH is $found, not $target; put $bindir earlier in PATH"
          cmd=$target
        fi ;;
      *) echo "  $bindir is not on PATH; add to your shell profile (~/.bashrc, ~/.zshrc):"
         echo "    export PATH=\"$bindir:\$PATH\""
         cmd=$target ;;
    esac
  fi
fi

say "Done. From any project folder, try:"
echo "  $cmd run \"Create hello.py that prints hi, then run it\""
echo "  cd ~/code/myapp && $cmd run \"Run the tests and fix failures\" --workspace ."
