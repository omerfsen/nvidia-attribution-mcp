#!/usr/bin/env bash
# Creates lab/.venv: CPython 3.12 managed by uv, with the Blueprint's runtime dependencies from
# requirements.txt (exported from blueprint/uv.lock at the pin, every file checked by hash).
# The Blueprint and the generated client are not installed: gen.py imports them from the verified
# tree in lab/service/.work/src (make lab-fetch), so no unpinned build backend is downloaded.
# This is the only step that uses the network; gen.py runs offline.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
lab=$(dirname "$here")
uv=${UV:-$HOME/.local/bin/uv}
python_version=3.12

[ -x "$uv" ] || { echo "setup: uv not found at $uv (set UV=...)" >&2; exit 1; }
[ -d "$lab/service/.work/src/blueprint/src/attribution_blueprint" ] ||
	{ echo "setup: no verified upstream tree; run make lab-fetch first" >&2; exit 1; }

"$uv" venv --quiet --python "$python_version" --managed-python "$lab/.venv"
nice -n 10 "$uv" pip install --quiet --python "$lab/.venv/bin/python" --require-hashes --no-deps \
	-r "$here/requirements.txt"
"$lab/.venv/bin/python" -I -c 'import sys; assert sys.version_info[:2] == (3, 12), sys.version; print("setup: ok:", sys.version.split()[0])'
