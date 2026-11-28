#!/usr/bin/env bash
# Stage the upstream sample corpus into testdata/lab from the verified tree in lab/service/.work/src,
# and write testdata/lab/SOURCES: one line per file, "<git blob> <upstream path> <local path>".
#
#   blueprint/docs/sample-data/static/**    -> testdata/lab/sample-data/   (logs, sample-jobs.json, representative-jobs.json)
#   blueprint/examples/static/configs/*.toml -> testdata/lab/configs/       (the 118 job configs; lab/gencorpus reads them)
#   blueprint/LICENSE (the license closest to the corpus) -> testdata/lab/LICENSE
#
# The empty out/.gitkeep is left out. verify.sh checks every staged file against SOURCES.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
# shellcheck source=lab/service/pin.env
. "$repo/lab/service/pin.env"
"$repo/lab/service/fetch.sh" >/dev/null
src="$repo/lab/service/.work/src"
out="$repo/testdata/lab"

map() { # upstream-prefix local-prefix
	(cd "$src" && find "$1" -type f ! -path '*/out/.gitkeep' | LC_ALL=C sort) | while IFS= read -r p; do
		printf '%s\t%s\n' "$p" "$2${p#"$1"}"
	done
}

list=$(mktemp)
trap 'rm -f "$list"' EXIT
{
	map blueprint/docs/sample-data/static/ sample-data/
	map blueprint/examples/static/configs/ configs/
	printf '%s\t%s\n' blueprint/LICENSE LICENSE
} >"$list"

rm -rf "$out/sample-data" "$out/configs" "$out/LICENSE"
{
	echo "# Upstream sample corpus staged for the e2e tests. Do not edit these files: re-run make lab-corpus."
	echo "# upstream $UPSTREAM_URL"
	echo "# commit $UPSTREAM_COMMIT"
	echo "# tree $UPSTREAM_TREE"
	echo "# tags $UPSTREAM_TAGS"
	echo "# columns: git-blob-sha1 upstream-path local-path (relative to testdata/lab)"
	while IFS=$'\t' read -r up local; do
		mkdir -p "$out/$(dirname "$local")"
		cp "$src/$up" "$out/$local"
		chmod 0644 "$out/$local"
		printf '%s %s %s\n' "$(git hash-object --no-filters "$src/$up")" "$up" "$local"
	done <"$list"
} >"$out/SOURCES"

"$here/verify.sh"
