#!/bin/sh
# Builds the agent CLI: bin/tqt-agent (bin/tqt-agent.exe with GOOS=windows) from cmd/agent.
# Uses a local Go toolchain when there is one, else the pinned golang image.
set -eu
cd "$(dirname "$0")/.."
GO_IMAGE=golang:1.27.4-bookworm
out=bin/tqt-agent
[ "${GOOS:-}" = windows ] && out=bin/tqt-agent.exe
mkdir -p bin
if command -v go >/dev/null 2>&1; then
  CGO_ENABLED=0 go build -trimpath -o "$out" ./cmd/agent
else
  os=${GOOS:-$(uname -s | tr '[:upper:]' '[:lower:]')}
  arch=${GOARCH:-$(uname -m)}
  case $arch in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; esac
  mkdir -p .cache/go
  docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/src" -w /src -e HOME=/tmp \
    -e GOCACHE=/src/.cache/go/build -e GOMODCACHE=/src/.cache/go/mod -e CGO_ENABLED=0 \
    -e GOOS="$os" -e GOARCH="$arch" "$GO_IMAGE" go build -trimpath -o "$out" ./cmd/agent
fi
echo "built $out" >&2
