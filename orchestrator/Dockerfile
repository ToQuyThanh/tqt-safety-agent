# Orchestrator image: the Go binary + the openshell CLI, plus the tools it shells out
# to (git for --repo clones, GNU tar to unpack untrusted sandbox streams).

FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/orchestrator ./cmd/orchestrator

FROM debian:bookworm-20261027-slim

ARG OPENSHELL_VERSION=0.1.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates git tar \
 && rm -rf /var/lib/apt/lists/* \
 && case "${TARGETARCH:-amd64}" in amd64) a=x86_64 ;; arm64) a=aarch64 ;; *) echo "unsupported arch" >&2; exit 1 ;; esac \
 && curl -fsSL -o /tmp/os.tgz "https://github.com/NVIDIA/OpenShell/releases/download/v${OPENSHELL_VERSION}/openshell-${a}-unknown-linux-musl.tar.gz" \
 && tar -xzf /tmp/os.tgz -C /usr/local/bin openshell \
 && rm /tmp/os.tgz \
 && openshell --version

COPY --from=build /out/orchestrator /usr/local/bin/orchestrator
WORKDIR /app
ENTRYPOINT ["orchestrator"]
CMD ["serve"]
