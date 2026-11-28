#!/usr/bin/env bash
# Fetch the pinned upstream tree into lab/service/.work/src and prove it is that tree.
#
#   ATTRIBUTION_CLONE=<dir>  read the commit from an existing clone with git archive (offline, read-only:
#                            nothing in the clone is written, no refs, no worktree change)
#   otherwise                git init a scratch repo and fetch the one commit by SHA from UPSTREAM_URL
#
# Either way the extracted files are hashed again in a throwaway index and the tree hash must equal
# UPSTREAM_TREE, and the archive's embedded commit id must equal UPSTREAM_COMMIT. It runs on every build
# (a few seconds), so files edited in .work/src after a fetch never reach an image.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
work="$here/.work"
dest="$work/src"

# --no-optional-locks: in a shared clone even a read can take index.lock; nothing here may write there.
git_ro() { git --no-optional-locks -c core.autocrlf=false -c core.safecrlf=false -c core.fileMode=true "$@"; }

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

if [ -n "${ATTRIBUTION_CLONE:-}" ]; then
	src_repo="$ATTRIBUTION_CLONE"
	echo "fetch: reading $UPSTREAM_COMMIT from the clone with git archive"
else
	src_repo="$scratch/repo"
	git_ro init -q "$src_repo"
	echo "fetch: fetching $UPSTREAM_COMMIT from $UPSTREAM_URL"
	git_ro -C "$src_repo" fetch -q --depth 1 "$UPSTREAM_URL" "$UPSTREAM_COMMIT"
	got=$(git_ro -C "$src_repo" rev-parse FETCH_HEAD)
	[ "$got" = "$UPSTREAM_COMMIT" ] || { echo "fetch: FETCH_HEAD is $got, want $UPSTREAM_COMMIT" >&2; exit 1; }
fi

[ "$(git_ro -C "$src_repo" cat-file -t "$UPSTREAM_COMMIT")" = commit ] || { echo "fetch: $UPSTREAM_COMMIT is not a commit" >&2; exit 1; }
tree=$(git_ro -C "$src_repo" rev-parse "$UPSTREAM_COMMIT^{tree}")
[ "$tree" = "$UPSTREAM_TREE" ] || { echo "fetch: tree is $tree, want $UPSTREAM_TREE" >&2; exit 1; }

git_ro -C "$src_repo" archive --format=tar -o "$scratch/src.tar" "$UPSTREAM_COMMIT"
embedded=$(git get-tar-commit-id <"$scratch/src.tar")
[ "$embedded" = "$UPSTREAM_COMMIT" ] || { echo "fetch: archive says $embedded, want $UPSTREAM_COMMIT" >&2; exit 1; }

rm -rf "$dest.new"
mkdir -p "$dest.new"
tar -xf "$scratch/src.tar" -C "$dest.new"

# Hash the extracted files again, in an index outside both trees. -f: add files upstream's own
# .gitignore would hide. The result must be the pinned tree, byte for byte and mode for mode.
git_ro init -q "$scratch/check"
git_ro --git-dir="$scratch/check/.git" --work-tree="$dest.new" add -A -f .
check=$(git_ro --git-dir="$scratch/check/.git" write-tree)
[ "$check" = "$UPSTREAM_TREE" ] || { echo "fetch: extracted files hash to $check, want $UPSTREAM_TREE" >&2; exit 1; }

rm -rf "$dest"
mv "$dest.new" "$dest"
echo "fetch: $dest holds commit $UPSTREAM_COMMIT, tree $UPSTREAM_TREE (verified by re-hashing $(find "$dest" -type f | wc -l) files)"
