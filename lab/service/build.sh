#!/usr/bin/env bash
# Build the lab Service image from the verified upstream tree. Run it alone on a shared build machine.
# Writes lab/service/.work/build.json: image id, base digests, platform, duration.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
src="$here/.work/src"

"$here/fetch.sh"

start=$(date +%s)
nice -n 19 docker build \
	--pull=false \
	-f "$here/Dockerfile" \
	--build-arg "PYTHON_IMAGE=$PYTHON_IMAGE" \
	--build-arg "UV_IMAGE=$UV_IMAGE" \
	--build-arg "UPSTREAM_COMMIT=$UPSTREAM_COMMIT" \
	-t "$LAB_IMAGE" \
	"$src"
end=$(date +%s)

id=$(docker image inspect --format '{{.Id}}' "$LAB_IMAGE")
platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$LAB_IMAGE")
size=$(docker image inspect --format '{{.Size}}' "$LAB_IMAGE")
cat >"$here/.work/build.json" <<EOF
{
  "image": "$LAB_IMAGE",
  "image_id": "$id",
  "platform": "$platform",
  "size_bytes": $size,
  "upstream_commit": "$UPSTREAM_COMMIT",
  "upstream_tree": "$UPSTREAM_TREE",
  "python_image": "$PYTHON_IMAGE",
  "uv_image": "$UV_IMAGE",
  "build_seconds": $((end - start))
}
EOF
cat "$here/.work/build.json"
