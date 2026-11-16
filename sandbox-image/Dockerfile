# Image the OpenShell gateway launches as a sandbox: Node + pi + basic toolchain.
FROM node:22.20-bookworm-slim

ARG PI_VERSION=1.5.2

RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates curl ripgrep python3 \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g --ignore-scripts "@earendil-works/pi-coding-agent@${PI_VERSION}" \
 && npm cache clean --force

# Non-root user the policy runs the workload as.
RUN useradd -m -u 1500 -s /bin/bash sandbox \
 && mkdir -p /sandbox/work /sandbox/.pi/agent \
 && chown -R sandbox:sandbox /sandbox

COPY --chown=sandbox:sandbox pi-config/models.json   /sandbox/.pi/agent/models.json
COPY --chown=sandbox:sandbox pi-config/settings.json /sandbox/.pi/agent/settings.json
COPY --chown=sandbox:sandbox pi-config/AGENTS.md     /sandbox/.pi/agent/AGENTS.md

ENV PI_CODING_AGENT_DIR=/sandbox/.pi/agent \
    PI_OFFLINE=1 \
    HOME=/sandbox

USER sandbox
WORKDIR /sandbox/work
