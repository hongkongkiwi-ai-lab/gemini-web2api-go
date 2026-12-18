#!/usr/bin/env bash
# Build/run gemini-web2api with Apple Container (macOS 26+, Apple silicon).
set -euo pipefail
command -v container >/dev/null || { echo "Apple Container CLI not found (macOS 26+)" >&2; exit 1; }
IMAGE="${IMAGE:-gemini-web2api-go:local}"
if [ "${PULL:-0}" = "1" ]; then
  container image pull --arch arm64 "${IMAGE}"
else
  container build --arch arm64 -t "$IMAGE" -f Dockerfile .
fi
mkdir -p "${APPDATA:-$PWD/data}"
container delete --force gemini-web2api >/dev/null 2>&1 || true
container run --rm -d --name gemini-web2api --arch arm64 \
  -p "${PORT:-8083}:8083" \
  -e ADMIN_TOKEN="${ADMIN_TOKEN:-change-me-in-production}" \
  -e TZ="${TZ:-UTC}" \
  -v "${APPDATA:-$PWD/data}:/data" \
  "$IMAGE"
echo "started gemini-web2api on http://127.0.0.1:${PORT:-8083} (logs: container logs -f gemini-web2api)"
