#!/usr/bin/env bash
# Build the lab Service image from the verified upstream tree. Run it alone on a shared build machine.
# Writes lab/service/.work/build.json: the image's manifest and config digests, base digests, platform,
# duration, and which Docker image store built it (on the classic store the manifest digest is the
# config digest: a local image there has no manifest).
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
# Docker's classic image store (the moby exporter: Docker 28 and earlier by default, or 29 kept on
# overlay2) writes the config digest into the metadata file, and there the image ID and
# containerimage.digest are that config digest: a local image has no manifest. The containerd image
# store writes no config digest there; BuildKit prints it once in the export step.
store=classic
config=$(jq -r '."containerimage.config.digest" // empty' "$meta")
if [ -z "$config" ]; then
	store=containerd
	config=$(sed -n 's/.*exporting config \(sha256:[0-9a-f]\{64\}\).*/\1/p' "$log" | tail -n 1)
fi
[ -n "$config" ] || { echo "build: no config digest in $meta or $log" >&2; exit 1; }
[ "$id" = "$manifest" ] || { echo "build: image id $id is not the digest the build reported, $manifest" >&2; exit 1; }
platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$LAB_IMAGE")
size=$(docker image inspect --format '{{.Size}}' "$LAB_IMAGE")
jq -n --arg image "$LAB_IMAGE" --arg manifest "$manifest" --arg config "$config" --arg platform "$platform" \
	--argjson size "$size" --arg commit "$UPSTREAM_COMMIT" --arg tree "$UPSTREAM_TREE" \
	--arg python "$PYTHON_IMAGE" --arg uv "$UV_IMAGE" --argjson secs $((end - start)) --arg store "$store" '{
  image: $image, image_store: $store, image_id: $manifest, manifest_digest: $manifest, config_digest: $config,
  platform: $platform, size_bytes: $size, upstream_commit: $commit, upstream_tree: $tree,
  python_image: $python, uv_image: $uv, build_seconds: $secs
}' >"$here/.work/build.json"
cat "$here/.work/build.json"
