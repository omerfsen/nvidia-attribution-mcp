#!/usr/bin/env bash
# Check testdata/lab against testdata/lab/SOURCES: every listed file hashes to its upstream blob, and no
# other file is present apart from SOURCES and README.md. Needs no upstream clone and no network.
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
	got=$(git hash-object "$out/$local" 2>/dev/null || echo missing)
	if [ "$got" != "$blob" ]; then
		echo "verify: $local is $got, want $blob ($up)" >&2
		bad=$((bad + 1))
	fi
done < <(grep -v '^#' "$out/SOURCES")

extra=$(comm -13 \
	<(grep -v '^#' "$out/SOURCES" | awk '{print $3}' | LC_ALL=C sort) \
	<(cd "$out" && find . -type f ! -name SOURCES ! -name README.md | sed 's|^\./||' | LC_ALL=C sort))
if [ -n "$extra" ]; then
	echo "verify: files not in SOURCES:" >&2
	echo "$extra" >&2
	bad=$((bad + 1))
fi

[ "$bad" -eq 0 ] || exit 1
echo "verify: $n files in testdata/lab match their upstream blobs at $UPSTREAM_COMMIT"
