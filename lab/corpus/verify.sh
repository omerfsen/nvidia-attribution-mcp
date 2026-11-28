#!/usr/bin/env bash
# Check testdata/lab against testdata/lab/SOURCES: SOURCES lists exactly LAB_CORPUS_FILES files, every
# listed path is a regular file (not a symlink) that hashes to its upstream blob, and nothing else is
# present apart from ./SOURCES and ./README.md at the top. Needs no upstream clone and no network.
set -euo pipefail
export LC_ALL=C
here=$(cd "$(dirname "$0")" && pwd)
out=$(cd "$here/../../testdata/lab" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/../service/pin.env"

grep -qx "# commit $UPSTREAM_COMMIT" "$out/SOURCES" || { echo "verify: SOURCES is not for $UPSTREAM_COMMIT" >&2; exit 1; }

bad=0 n=0
while read -r blob up local; do
	n=$((n + 1))
	if [ -L "$out/$local" ] || [ ! -f "$out/$local" ]; then
		echo "verify: $local is missing or not a regular file ($up)" >&2
		bad=$((bad + 1))
		continue
	fi
	# --no-filters: hash the bytes on disk, whatever the caller's autocrlf or attributes say.
	got=$(git hash-object --no-filters "$out/$local")
	if [ "$got" != "$blob" ]; then
		echo "verify: $local is $got, want $blob ($up)" >&2
		bad=$((bad + 1))
	fi
done < <(grep -v '^#' "$out/SOURCES")

if [ "$n" -ne "$LAB_CORPUS_FILES" ]; then
	echo "verify: SOURCES lists $n files, want $LAB_CORPUS_FILES" >&2
	bad=$((bad + 1))
fi

# Everything that is not a directory, at any depth; only the two top-level files are exempt, by path.
extra=$(comm -13 \
	<(grep -v '^#' "$out/SOURCES" | awk '{print $3}' | sort) \
	<(cd "$out" && find . ! -type d ! -path ./SOURCES ! -path ./README.md | sed 's|^\./||' | sort))
if [ -n "$extra" ]; then
	echo "verify: files not in SOURCES:" >&2
	echo "$extra" >&2
	bad=$((bad + 1))
fi

[ "$bad" -eq 0 ] || exit 1
echo "verify: $n files in testdata/lab match their upstream blobs at $UPSTREAM_COMMIT"
