#!/usr/bin/env bash
# Stop the lab Service and remove its network. Keeps the image.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
docker rm -f "$LAB_CONTAINER" >/dev/null 2>&1 || true
docker network rm "$LAB_NETWORK" >/dev/null 2>&1 || true
echo "down: $LAB_CONTAINER and $LAB_NETWORK removed"
