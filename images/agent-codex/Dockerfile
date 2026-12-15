FROM node:22-bookworm-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends git curl ca-certificates python3 python3-venv python3-pip ripgrep \
 && rm -rf /var/lib/apt/lists/*

# Pin to the stable Codex CLI version tested by forgerun; bump deliberately.
RUN npm install -g @openai/codex@0.177.4 \
 && npm cache clean --force

WORKDIR /work
