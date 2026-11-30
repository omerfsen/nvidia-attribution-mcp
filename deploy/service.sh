#!/usr/bin/env bash
# The Attribution Service beside nvidia-attribution-mcp (the design's topology B): no network at
# all, so it listens on 127.0.0.1:8000 inside its own namespace and nowhere else, and the server's
# container (deploy/mcp.sh) joins that namespace. `make e2e-image` runs this line too.
#
#   deploy/service.sh        start it and wait until it answers
#   deploy/service.sh stop   remove it
#
#   ATTRIBUTION_DEPLOY_SERVICE_CONTAINER  its container name, default attribution-svc
#   ATTRIBUTION_DEPLOY_SERVICE_IMAGE      the Service image, default the lab image `make lab-build`
#                                         builds from the pinned upstream commit. It is never pulled
#                                         and never published from this repo
#
# Identity: uid 10001 (ATTRIBUTION_MCP_SERVICE_UID in deploy/mcp.sh must match), a read-only root
# file system with a 64 MiB /tmp, every capability dropped, no new privileges, 2 GiB without
# swap, two CPUs, 256 processes, one uvicorn worker (sessions live in its memory).
set -euo pipefail

name=${ATTRIBUTION_DEPLOY_SERVICE_CONTAINER:-attribution-svc}
image=${ATTRIBUTION_DEPLOY_SERVICE_IMAGE:-nvidia-attribution-mcp-lab/service:2.0.0}

if [[ ! $name =~ ^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$ ]]; then
	echo "service.sh: ATTRIBUTION_DEPLOY_SERVICE_CONTAINER is not a container name" >&2
	exit 2
fi

if [[ ${1:-} == stop ]]; then
	docker rm -f "$name" >/dev/null 2>&1 || true
	echo "service.sh: $name removed"
	exit 0
fi

docker run -d --pull=never --name "$name" \
	--network=none \
	--user=10001:10001 \
	--read-only=true \
	--tmpfs=/tmp:size=64m,mode=1777 \
	--cap-drop=ALL \
	--security-opt=no-new-privileges \
	--memory=2g \
	--memory-swap=2g \
	--cpus=2 \
	--pids-limit=256 \
	-e LOG_LEVEL=INFO \
	"$image" \
	/app/.venv/bin/uvicorn app.main:app --host 127.0.0.1 --port 8000 --workers 1 >/dev/null

# Nothing outside can reach it, so ask from inside, with the Service's own Python.
probe='import urllib.request; urllib.request.urlopen("http://127.0.0.1:8000/v2/healthz", timeout=2).read()'
for _ in $(seq 1 60); do
	if docker exec "$name" /app/.venv/bin/python -c "$probe" >/dev/null 2>&1; then
		echo "service.sh: $name answers on 127.0.0.1:8000 inside its own network namespace"
		exit 0
	fi
	if [[ $(docker inspect -f '{{.State.Running}}' "$name") != true ]]; then
		echo "service.sh: $name exited" >&2
		docker logs --tail 50 "$name" >&2
		exit 1
	fi
	sleep 1
done
echo "service.sh: no answer from $name after 60 s" >&2
docker logs --tail 50 "$name" >&2
exit 1
