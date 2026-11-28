#!/usr/bin/env bash
# Build the lab Service image from the verified upstream tree. Run it alone on a shared build machine.
# Writes lab/service/.work/build.json: the image's manifest and config digests, base digests, platform,
# duration.
#
# --provenance=false: with a provenance attestation the local image is an index whose digest changes on
# every build (the attestation is fresh each time), even when every layer comes from the cache. Without
# it the image ID is the platform manifest digest, which a cached rebuild reproduces.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
src="$here/.work/src"
meta="$here/.work/build-metadata.json"
log="$here/.work/build.log"

"$here/fetch.sh"

rm -f "$meta" "$log"
start=$(date +%s)
nice -n 19 docker build \
	--pull=false \
	--provenance=false \
	--metadata-file "$meta" \
	--progress=plain \
	-f "$here/Dockerfile" \
	--build-arg "PYTHON_IMAGE=$PYTHON_IMAGE" \
	--build-arg "UV_IMAGE=$UV_IMAGE" \
	--build-arg "UPSTREAM_COMMIT=$UPSTREAM_COMMIT" \
	-t "$LAB_IMAGE" \
	"$src" 2>&1 | tee "$log"
end=$(date +%s)

id=$(docker image inspect --format '{{.Id}}' "$LAB_IMAGE")
manifest=$(jq -r '."containerimage.digest"' "$meta")
# The metadata file has no config digest; BuildKit prints it once in the export step.
config=$(sed -n 's/.*exporting config \(sha256:[0-9a-f]\{64\}\).*/\1/p' "$log" | tail -n 1)
[ -n "$config" ] || { echo "build: no config digest in $log" >&2; exit 1; }
[ "$id" = "$manifest" ] || { echo "build: image id $id is not the manifest digest $manifest" >&2; exit 1; }
platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$LAB_IMAGE")
size=$(docker image inspect --format '{{.Size}}' "$LAB_IMAGE")
jq -n --arg image "$LAB_IMAGE" --arg manifest "$manifest" --arg config "$config" --arg platform "$platform" \
	--argjson size "$size" --arg commit "$UPSTREAM_COMMIT" --arg tree "$UPSTREAM_TREE" \
	--arg python "$PYTHON_IMAGE" --arg uv "$UV_IMAGE" --argjson secs $((end - start)) '{
  image: $image, image_id: $manifest, manifest_digest: $manifest, config_digest: $config,
  platform: $platform, size_bytes: $size, upstream_commit: $commit, upstream_tree: $tree,
  python_image: $python, uv_image: $uv, build_seconds: $secs
}' >"$here/.work/build.json"
cat "$here/.work/build.json"
