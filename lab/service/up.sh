#!/usr/bin/env bash
# Start the lab Service: uid 10001, read-only root, all caps dropped, one uvicorn worker, and reachable
# only through 127.0.0.1:$LAB_PORT on the build machine.
#
# Network: Docker cannot publish a port from --network=none or from an --internal network (tried: the
# port is never bound). So the container gets its own bridge network with IP masquerade off (packets to
# outside addresses get no NAT, so no reply comes back; this is not a firewall block), inter-container
# traffic off, and DNS pointed at nothing. The build machine's own listeners stay reachable from inside
# through the bridge gateway addresses. This is the developer run line, not the design's topology B;
# see docs/build-log.md.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
port=${LAB_PORT_OVERRIDE:-$LAB_PORT}

if ! docker network inspect "$LAB_NETWORK" >/dev/null 2>&1; then
	docker network create \
		-o com.docker.network.bridge.enable_ip_masquerade=false \
		-o com.docker.network.bridge.enable_icc=false \
		"$LAB_NETWORK" >/dev/null
fi

# Only the image lab/service/build.sh made from the pin may run: never pull, and check its revision label.
if ! rev=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$LAB_IMAGE" 2>/dev/null); then
	echo "up: no local image $LAB_IMAGE; run make lab-build" >&2
	exit 1
fi
[ "$rev" = "$UPSTREAM_COMMIT" ] || { echo "up: $LAB_IMAGE is revision '$rev', want $UPSTREAM_COMMIT; run make lab-build" >&2; exit 1; }

docker rm -f "$LAB_CONTAINER" >/dev/null 2>&1 || true
docker run -d --pull=never --name "$LAB_CONTAINER" \
	--network "$LAB_NETWORK" --dns 127.0.0.1 --dns-search . \
	-p "127.0.0.1:$port:8000" \
	--user "$LAB_UID:$LAB_UID" --read-only --tmpfs /tmp:size=64m,mode=1777 \
	--cap-drop=ALL --security-opt=no-new-privileges \
	--memory=2g --memory-swap=2g --cpus=2 --pids-limit=256 \
	-e LOG_LEVEL=INFO \
	"$LAB_IMAGE" \
	/app/.venv/bin/uvicorn app.main:app --host 0.0.0.0 --port 8000 --workers 1 >/dev/null

for _ in $(seq 1 60); do
	if curl -fsS -m 2 "http://127.0.0.1:$port/v2/healthz" >/dev/null 2>&1; then
		echo "up: $LAB_CONTAINER answers on http://127.0.0.1:$port"
		exit 0
	fi
	if [ "$(docker inspect -f '{{.State.Running}}' "$LAB_CONTAINER")" != true ]; then
		echo "up: $LAB_CONTAINER exited" >&2
		docker logs --tail 50 "$LAB_CONTAINER" >&2
		exit 1
	fi
	sleep 1
done
echo "up: no answer on 127.0.0.1:$port after 60 s" >&2
docker logs --tail 50 "$LAB_CONTAINER" >&2
exit 1
