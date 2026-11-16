FROM python:3.13-slim

ARG OPENSHELL_VERSION=0.1.8
ARG TARGETARCH

RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates git \
 && rm -rf /var/lib/apt/lists/* \
 && case "${TARGETARCH:-amd64}" in amd64) a=x86_64 ;; arm64) a=aarch64 ;; *) echo "unsupported arch" >&2; exit 1 ;; esac \
 && curl -fsSL -o /tmp/os.tgz "https://github.com/NVIDIA/OpenShell/releases/download/v${OPENSHELL_VERSION}/openshell-${a}-unknown-linux-musl.tar.gz" \
 && tar -xzf /tmp/os.tgz -C /usr/local/bin openshell \
 && rm /tmp/os.tgz \
 && openshell --version

WORKDIR /app
COPY orchestrator/ /app/
ENTRYPOINT ["python", "-u", "/app/orchestrator.py"]
CMD ["serve"]
