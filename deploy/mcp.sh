#!/usr/bin/env bash
# The permission manifest of nvidia-attribution-mcp: the one way its image is meant to run, and
# the exact line `make e2e-image` runs. An MCP client starts this script as the server's command;
# it speaks MCP on stdin and stdout, and passes any arguments (-d, --version) to the server.
#
#   ATTRIBUTION_DEPLOY_LOG_ROOT           required: the log root on this machine (absolute), mounted
#                                         read-only at /logs
#   ATTRIBUTION_DEPLOY_SERVICE_CONTAINER  the Service's container (deploy/service.sh), default
#                                         attribution-svc. The server joins its network namespace
#                                         and reaches it on 127.0.0.1:8000, the only address there
#   ATTRIBUTION_DEPLOY_IMAGE              the server's image, default the release in server.json;
#                                         deploy by digest (...@sha256:...) once there is one
#
# Identity: uid 65532 (the server refuses root), a read-only root file system, every capability
# dropped, no new privileges, 384 MiB, one CPU, 64 processes. No credential, no device, no other
# mount, and no network but the Service's loopback: that namespace has no other interface when
# the Service runs as deploy/service.sh starts it (--network=none).
#
# Service calls this server can make, and nothing else (pkg/svcclient refuses any other request;
# TestTheManifestListsTheSixRoutes checks this list against the code):
#   route: GET /v2/healthz
#   route: GET /openapi.json
#   route: POST /v2/attributor
#   route: POST /v2/attributor/{att_id}/observation
#   route: GET /v2/attributor/{att_id}/attribution
#   route: DELETE /v2/attributor/{att_id}
set -euo pipefail

root=${ATTRIBUTION_DEPLOY_LOG_ROOT:-}
service=${ATTRIBUTION_DEPLOY_SERVICE_CONTAINER:-attribution-svc}
image=${ATTRIBUTION_DEPLOY_IMAGE:-docker.io/omerfsen/nvidia-attribution-mcp:0.1.0}

# A comma or newline would change the --mount option's meaning.
if [[ $root != /* || $root == *[,$'\n']* ]]; then
	echo "mcp.sh: set ATTRIBUTION_DEPLOY_LOG_ROOT to the log root's absolute path (no commas)" >&2
	exit 2
fi
if [[ ! $service =~ ^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$ ]]; then
	echo "mcp.sh: ATTRIBUTION_DEPLOY_SERVICE_CONTAINER is not a container name" >&2
	exit 2
fi

# The server's own limits pass through when they are set here; nothing else in this
# environment reaches the container.
tunables=()
for name in ATTRIBUTION_MCP_GPUS_PER_NODE ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS \
	ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS ATTRIBUTION_MCP_CALL_TIMEOUT_SECONDS \
	ATTRIBUTION_MCP_MAX_FILE_MIB ATTRIBUTION_MCP_MAX_JOB_MIB ATTRIBUTION_MCP_CACHE_MIB; do
	if [[ -n ${!name+set} ]]; then tunables+=(-e "$name"); fi
done

# exec: a signal to this script reaches the docker client, which passes it to the server.
exec docker run --rm -i \
	--network=container:"$service" \
	--user=65532:65532 \
	--read-only=true \
	--cap-drop=ALL \
	--security-opt=no-new-privileges \
	--memory=384m \
	--cpus=1 \
	--pids-limit=64 \
	--mount=type=bind,src="$root",dst=/logs,readonly \
	-e ATTRIBUTION_MCP_SERVICE_URL=http://127.0.0.1:8000 \
	-e ATTRIBUTION_MCP_SERVICE_UID=10001 \
	${tunables[@]+"${tunables[@]}"} \
	"$image" "$@"
