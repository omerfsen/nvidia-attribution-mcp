# Build log

What was built, in order, with each failure, dead end and fix. Newest at the bottom.
The build machine: Raspberry Pi 5 (linux/arm64, 16 KiB-page kernel), 4 cores, about 4.5 GB of memory free,
shared with other work. Docker 29.10.1 with buildx 0.39.1, cgroup v2. Go 1.27.4 with `GOTOOLCHAIN=local`.

## Step 0: P0, the lab Service (2026-11-28)

Run first and alone, as the design asks. Nothing else heavy ran on the build machine during the image build
(load average about 1 at the start).

### Fetching upstream by SHA

- **Route used here:** `ATTRIBUTION_CLONE=<clone> make lab-fetch`. `lab/service/fetch.sh` reads the pinned commit
  from the existing read-only clone with `git archive` only (plus `cat-file` and `rev-parse`); nothing in the
  clone is written. Its branch, HEAD, index and refs were unchanged afterwards. Correction from review: a
  `git status` run to check that took a transient `index.lock` in the clone (the clone's `.git` mtime moved to
  15:28:00). Every git call in `fetch.sh` now runs with `--no-optional-locks`, and the clone is only read with
  `show`, `ls-tree`, `grep` and `archive`; the `.git` mtime has not moved since.
- **Route for CI:** with `ATTRIBUTION_CLONE` unset, it runs `git init` in a scratch directory and
  `git fetch --depth 1 <url> <sha>`, then checks `FETCH_HEAD`. Tested once from a scratch copy of the script:
  3.6 s, same result.
- **Verification, both routes:** the commit's tree must be `832609acc18cf4805ad15aaa138ab00bfcbf9751`
  (recorded in `lab/service/pin.env`), `git get-tar-commit-id` on the archive must be the pin, and the extracted
  files are hashed again in a throwaway index (`git add -A -f`, `write-tree`) that must give the same tree.
  1,209 files re-hashed. A wrong tree in a copy of `pin.env` is refused (`fetch: tree is 8326..., want 0000...`,
  exit 1).
- Upstream's `.gitattributes` has no `export-ignore` and no eol rules, so `git archive` gives the exact tree.
- **Dead end:** the first version skipped the fetch when a marker file matched the pin. Removed: a file edited in
  `.work/src` after a fetch would then reach the image. The fetch and re-hash now run on every build (a few seconds).
- **Small slip:** `UPSTREAM_TAGS` had spaces and was not quoted, so sourcing `pin.env` ran `blueprint-v0.1.0` as a
  command. Quoted.

### Building the image

- **Dockerfile:** `lab/service/Dockerfile`, derived from upstream's `service/service-app/Dockerfile` at the pin.
  Upstream hard-codes the builder `FROM python:3.14.6-slim-trixie` and `COPY --from=ghcr.io/astral-sh/uv:0.10.12`,
  so a build arg cannot pin the builder through upstream's file; a lab Dockerfile was needed. Changes:
  - both bases pinned by their multi-arch index digests (resolved with `docker buildx imagetools inspect`):
    `python:3.14.6-slim-trixie@sha256:7bec7ddcddeff7975d6ba9b4be7dd6f6b2f55e7491539145e2978f7f97ce9144` and
    `ghcr.io/astral-sh/uv:0.10.12@sha256:72ab0aeb448090480ccabb99fb5f52b0dc3c71923bffb5e2e26517a1c27b7fec`;
  - no `# syntax=docker/dockerfile:1.7` line, so no frontend image is pulled by tag (the built-in frontend handles
    `RUN --mount=type=cache`);
  - no git in the builder: the context has no `.git`, so `_build_version.py` returns the bare literal `2.0.0`;
  - `USER 10001:10001`, `HOME=/tmp`, `PYTHONDONTWRITEBYTECODE=1`, and `--workers 1` in the CMD.
  - upstream's two SPDX lines (copyright and Apache-2.0) are kept at the top (added in review; the first commit
    had dropped them).
  - `apt-get install build-essential` is still unpinned (Debian packages by name, as upstream). The package
    itself stays in the builder stage, but the unpinned compiler and the unpinned build requirements of the
    pyahocorasick sdist produce the C extension that ships in the runtime image. Same as upstream; acceptable
    for a lab image that is never published.
- **nice does not reach BuildKit.** `nice -n 19 docker build` lowers only the client; the RUN steps run under
  dockerd's BuildKit. So the two `uv sync` steps run as `nice -n 19 uv sync` inside the build container, with
  `UV_CONCURRENT_BUILDS=1`, `UV_CONCURRENT_INSTALLS=2` and `MAKEFLAGS=-j2`. The client is still under nice too.
- **arm64 worked first time; no fallback needed.** The design expected trouble with pyahocorasick and duckdb:
  - pyahocorasick 2.3.0 has no cp314 aarch64 wheel; uv built it from the 104,589-byte sdist with build-essential
    in about 7 s.
  - duckdb 1.4.3 has a cp314 manylinux_2_28 aarch64 wheel in `uv.lock`; it installed and runs on the Pi 5's
    16 KiB-page kernel (the smoke attribution uses it). This settles design B15 item 19 for the cp314 build.
  - 38 packages in the runtime closure, as the design counted.
- **Result:** cold build 110 s including base pulls; a rebuild with the layer cache is 2 s. Image
  `nvidia-attribution-mcp-lab/service:2.0.0`, linux/arm64, 545 MB, a local image only, never pushed.
  - linux/arm64 manifest `sha256:818e6ba41f58cf576fa6d0925618b3ccb118a5564fd2388f0457797f97223fd4`
  - config `sha256:92dd79bb8218b1adb03d70ea5eaa9a2c6fea25ce57b45f5ef20fd46e32ae6552`
  - Correction from review: the first version of this log gave `sha256:d4129428...` as the image ID. That was the
    cold build's index. With the default provenance attestation, `docker image inspect .Id` is a per-build index
    that carries a fresh attestation, so it changed on every `make lab-build` (`2a8d483a...` at the commit,
    `3f4c8154...` after a cached rebuild in review) while the platform manifest and config above stayed the same.
    `build.sh` now builds with `--provenance=false`, so the image ID is the manifest digest; it checks that, and
    writes both digests to `lab/service/.work/build.json`. Three cached rebuilds since gave `818e6ba4...` each time.

### Running it

- **Run line:** `lab/service/up.sh` (`make lab-up`): `--user 10001:10001 --read-only --tmpfs /tmp:size=64m`,
  `--cap-drop=ALL --security-opt=no-new-privileges`, `--memory=2g --memory-swap=2g --cpus=2 --pids-limit=256`,
  `LOG_LEVEL=INFO` and no `OTEL_*`, uvicorn with `--workers 1`, `-p 127.0.0.1:18000:8000`.
- **Dead end: no network at all.** Docker publishes no port from `--network=none`. An `--internal` network was
  tried next with a throwaway alpine listener: the container starts, but `docker port` is empty and nothing
  binds on the build machine, so curl gets "connection refused".
- **What works:** a dedicated bridge network with `enable_ip_masquerade=false` and `enable_icc=false`, plus
  `--dns 127.0.0.1 --dns-search .`. Checked from inside the container with Python sockets on every smoke run:
  a TCP connect to 1.1.1.1:443 fails and `getaddrinfo("example.com")` fails. Without `--dns 127.0.0.1`, Docker's
  embedded resolver answered names (tested), so that flag matters.
- **What stays open:** the container can still open connections to listeners on the build machine itself.
  Correction from review: the first version said only that a probe got "connection refused". Rechecked from inside
  the lab container with Python sockets: the lab bridge gateway `172.19.0.1:22` and `:80` and the default bridge
  gateway `172.17.0.1:22` all accepted a connection; `1.1.1.1:443` timed out. Masquerade off means packets to
  outside addresses get no NAT and so no reply; it is not a block, and it does nothing for the build machine's own
  addresses. So this bridge run line is not the design's topology B. It is kept as the developer run line, with
  the published `127.0.0.1:18000` as a convenience. The Service makes no outbound calls with `OTEL_*` unset.
  Review also confirmed the image runs with the topology B flags (`--network=none`, `--host 127.0.0.1`,
  read-only, cap-drop ALL, no-new-privileges; healthz answered from inside the namespace).
- **Read-only works with no extra mounts:** bytecode was compiled at build time and `HOME=/tmp`. A `docker restart`
  of the read-only container also comes back healthy.

### Smoke test

`make lab-smoke` (`lab/service/smoke.sh`), run three times, all passed. This is the first version's output; four of
its identity checks could not fail, see "Review fixes" below for the checks that replaced them:

```text
smoke: ok: GET /v2/healthz 200 null
smoke: ok: openapi info.version 2.0.0
smoke: ok: POST /v2/attributor 201 (id is 19 decimal digits)
smoke: ok: POST observation 201, accepted 3, dropped {}
smoke: ok: duplicate observation 409, body keys ["model_type","obs_id"]
smoke: ok: GET attribution 200 AttributionResponseV2, outcome "Fail InfraHW", observation in observation_context
smoke: root_symptom: {"symptom":"XID-79-GPU_HAS_FALLEN_OFF_THE_BUS","source":{"observation_id":5395718710163714341,"source":"syslog","pos":2,"line":"2026-08-06T18:39:00+00:00 node-a kernel: NVRM: Xid (PCI:0000:84:00): 79,","rule":"known-xid-event","time":"2026-08-06T18:39:00Z"},"catalog_id":"xid-79"}
smoke: ok: DELETE 204
smoke: ok: second DELETE 404
smoke: ok: uid 10001, /app read-only, egress blocked, DNS blocked, CapEff 0, uvicorn processes 1, memory.peak 119 MiB
smoke: all checks passed
```

The observation is three syslog lines on node `node-a` of a two-node, 8-GPU-per-node job, with an XID 79 line in
the middle. The 119 to 125 MiB above is the cgroup's `memory.peak`, which counts page cache too, not RSS (review
saw 152 MiB on one run). The smoke now also records the Service process's peak RSS (`VmHWM`). A first version
counted uvicorn processes by grepping `/proc/*/cmdline` from a shell in the container and counted its own
pipeline (4). The `docker top | grep uvicorn` count that replaced it was also wrong; see "Review fixes" below.

### Facts found that later stages need

- **Observation IDs are signed and per-process.** `attribution_lib/observation/__init__.py` sets
  `id = hash(obs)`, and `InboundObservation.__hash__` is `hash((context, json.dumps(lines)))`: a tuple of
  strings, so Python's seeded string hash. Ten observations in one session gave IDs across the whole int64 range,
  four of them negative (for example `-35375116567369637`, `8995901549919913519`). The same observation in a
  same-ID session gave `-107840100143998672` twice, then `-3697229992523308711` after a Service restart.
  So design B15 item 10 is wrong for observation IDs: they are not md5 mod 2^61-1, they can be negative and
  reach about ±2^63, and they are not reproducible across Service restarts. Decode as int64 (still fits);
  scenario goldens recorded from the real Service must not compare raw observation IDs.
- **Attributor IDs are as the design says:** `str(hash(info))` where `HashableModel.__hash__` returns the md5 as an
  int, which Python reduces modulo 2^61-1. The same workload gave the same ID `717858980224593030` before and
  after a restart. They match `^[0-9]{1,20}$`.
- **`pos` looks 1-based:** the XID line was the second entry (index 1) and the site reports `pos: 2`. One sample;
  the e2e marker check is still the place to pin it.
- **The duplicate-observation 409 body** has keys `model_type` and `obs_id`.
- **The 422 body echoes internals:** a create with neither `job_end_time` nor `interest_end_time` returned
  `{"errors":"","body":"JobInfoIncompleteEndTimeError()","message":"Workload validation failed."}`. Error bodies
  must stay out of tool results, as the design says.
- **At least one end time is required** at create time, although openapi.json marks both nullable and optional.
  `JobInfoBuilder.build()` (`attribution_lib/job_info.py`) falls back from `interest_end_time` to `job_end_time`
  and raises `JobInfoIncompleteEndTimeError` only when both are missing. Live on the lab Service: without
  `job_end_time` 201, without `interest_end_time` 201, without both 422 with the body above. Correction from
  review: the first version of this log said `job_end_time` alone was required; that was wrong.
- **Sessions live in one worker process.** With `--workers 2`, the create answered 201 and the observation then
  answered 404: the second request reached the other worker, which has no such attributor. `--workers 1` is
  required for correctness, not only for memory.
- **The owner check and Docker's published port:** on the build machine the listener on `127.0.0.1:18000` is
  `docker-proxy`, owned by uid 0, not the Service's uid 10001 (`/proc/net/tcp` shows `0100007F:4650` with uid 0).
  An owner check with `SERVICE_UID=10001` against this lab will fail by design. The native-binary e2e needs
  either `SERVICE_UID=0` with that caveat stated, or the binary inside the Service's network namespace
  (topology B), where the listener belongs to 10001.

### Corpus

- `make lab-corpus` (`lab/corpus/stage.sh`) copies from the verified tree into `testdata/lab/`:
  `blueprint/docs/sample-data/static/` to `sample-data/` (333 files: 120 applog, 209 syslog, the two job
  manifests `sample-jobs.json` and `representative-jobs.json`, `static-sample.toml`, `README.md`; the empty
  `out/.gitkeep` is left out, which is the 334th file the design counts), `blueprint/examples/static/configs/` to
  `configs/` (118 TOML files, which `lab/gencorpus` will turn into `contexts.json`), and `blueprint/LICENSE`.
  452 files, 3.8 MB on disk.
- There is no upstream `contexts.json`: the "contexts JSON" are the two job manifests, staged as they are.
- `testdata/lab/SOURCES` records the URL, commit, tree, tags, and one `<blob> <upstream path> <local path>` line per
  file. `make lab-corpus-verify` re-hashes every file with `git hash-object --no-filters` and also fails on extra
  files, symlinks and a wrong file count (see "Review fixes"); it needs no clone or network. Result: `verify: 452 files in testdata/lab match their upstream blobs at 6bbb99c0...`.
- `.gitattributes` with `testdata/lab/** -text`, force-added (`git add -f`) because the global git ignore on the
  build machine excludes that file name and says to do so. The first commit had none. No corpus file contains a
  CR byte today, so the blobs did not change.
- The license that applies to the corpus is `blueprint/LICENSE` (upstream's AGENTS.md: use the closest LICENSE).
  It has the same blob as the root LICENSE. `NOTICE` names the copied and derived files.
- gitleaks over the repo found 7 generic-api-key hits, all in upstream test fixtures and rule files under the
  ignored `lab/service/.work/src`, none in committed files.

### Other

- `go.mod` only: `module github.com/omerfsen/nvidia-attribution-mcp`, `go 1.27.4`. No Go code yet.
- shellcheck v0.10.0 is clean on every lab script (run from the local `koalaman/shellcheck:v0.10.0` image with
  `--network=none`; no shellcheck binary is installed on the build machine).
- Not done in P0: the design's "workload-0001 diagnoses" check needs the observation builder, so it moves to the
  e2e stage; topology A (`--uds`) is out of v0.1 by owner decision 5; CI for P0 is not written.

## Step 0, review fixes (2026-11-28)

A review of P0 found that four smoke checks could not fail, a wrong fact and a stale image ID in this log, and a
corpus verifier that missed extra files. Each claim was rechecked against the code and the live lab before the fix;
all of them held.

### Smoke checks that could not fail

The old checks and why they proved nothing:

- `touch /app/x` fails without `--read-only` too: `/app` is root-owned 0755 and the Service runs as 10001.
- `CapEff 0` holds for any non-root uid without `--cap-drop=ALL`; `CapBnd` was `00000000a80425fb` and
  `NoNewPrivs` 0 without the flags, and nothing checked them.
- `docker top | grep -c 'uvicorn app.main:app'` stays 1 with `--workers 2`: the workers are
  `multiprocessing.spawn` children (4 processes in all).
- `attribution_outcome` and the root symptom were only printed.

New checks in `lab/service/smoke.sh`:

- the `/` entry in `/proc/mounts` carries `ro`, and writing `/var/tmp` (1777 in the image) is refused;
- `CapInh`, `CapPrm`, `CapEff`, `CapBnd` and `CapAmb` in `/proc/1/status` are all zero, and `NoNewPrivs` is 1;
- exactly one process in the container (`docker top`, header removed, run when no `docker exec` is open);
- the verdict is `Fail InfraHW` with root symptom `XID-79-GPU_HAS_FALLEN_OFF_THE_BUS`;
- it also records `VmHWM` (peak RSS) next to `memory.peak`: 145 to 170 MiB RSS, 109 to 126 MiB `memory.peak` over
  three runs. `VmHWM` is larger because RSS counts shared file pages that this cgroup was not charged for.

Each check was shown to fail once with its control removed, from scratch copies of `up.sh` and `smoke.sh`, one
change per run, on the same image:

| Control removed | Smoke result |
|---|---|
| no `--read-only` | `FAIL: root mount is mounted rw, want ro` |
| no `--read-only`, `ro` mount check deleted from the copy | `FAIL: /var/tmp is writable: the root is not read-only` |
| no `--cap-drop=ALL` | `FAIL: CapBnd is "00000000a80425fb", want 0000000000000000` |
| no `--security-opt=no-new-privileges` | `FAIL: NoNewPrivs is "0", want 1` |
| `--workers 2` | `FAIL: observation answered 404` (the request reached the other worker) |
| `--workers 2`, API cycle deleted from the copy | `FAIL: 4 processes in the container, want 1` |
| XID 79 line replaced by a USB line | `FAIL: attribution_outcome is "Fail User", want "Fail InfraHW" for the XID 79 line` |
| same, outcome check deleted from the copy | `FAIL: root symptom is "job failed", want XID-79-GPU_HAS_FALLEN_OFF_THE_BUS` |

With the real flags, the same identity-only copy and the full `make lab-smoke` pass. The last lines of the current output:

```text
smoke: ok: GET attribution 200 AttributionResponseV2, outcome "Fail InfraHW", root XID-79-GPU_HAS_FALLEN_OFF_THE_BUS, observation in observation_context
smoke: ok: uid 10001, root mount ro, /var/tmp refused, egress blocked, DNS blocked, 1 process, all cap sets 0, NoNewPrivs 1
smoke: ok: peak RSS (VmHWM) 170 MiB, cgroup memory.peak 123 MiB
smoke: all checks passed
```
 The real run line already had
every flag; this was a test defect, not an open hole.

### up.sh

- `docker run --pull=never`, and before it a check that the local image exists and its
  `org.opencontainers.image.revision` label equals `UPSTREAM_COMMIT`. Tested: a missing tag gives
  `up: no local image ...; run make lab-build`; a pin.env copy with another commit gives
  `up: ... is revision '6bbb99c0...', want 0000...; run make lab-build`. Both exit 1 and nothing is pulled.
- The header comment no longer says the bridge gives "no route out of the build machine".

### Corpus verifier

The old `find . -type f ! -name SOURCES ! -name README.md` exempted a `README.md` at any depth and skipped
symlinks, and a header-only SOURCES passed with "0 files". Rechecked with the committed verifier on scratch copies:
an added `sample-data/applog/workload-0001/README.md`, an added symlink, and a header-only SOURCES with the corpus
removed all gave exit 0.

`lab/corpus/verify.sh` now lists everything that is not a directory (`find . ! -type d`), exempts only
`./SOURCES` and `./README.md` by path, requires each listed path to be a regular file and not a symlink, hashes
with `git hash-object --no-filters`, and requires exactly `LAB_CORPUS_FILES` (452, in `pin.env`) lines.
`stage.sh` hashes with `--no-filters` too. Scratch-copy controls, all exit 1 now: added nested README.md, added
symlink, a listed file replaced by a symlink to an identical copy, header-only SOURCES with no corpus, one line
and its file removed (`SOURCES lists 451 files, want 452`), one appended byte, one deleted file. The real tree
passes, also with `core.autocrlf=true` set by the caller. `make lab-corpus` reproduces the committed tree.

### Smaller fixes

- `fetch.sh`: `--no-optional-locks` on every git call; the unused `.lab-fetched` marker is gone. Fetch by SHA
  from GitHub rechecked: 3.2 s, 1,209 files re-hashed.
- `pin.env` no longer claims the Makefile includes it.
- Dockerfile: upstream's SPDX lines restored at the top (comments only, the image did not change).

### Carried forward, still open

- The design's P0 "workload-0001 diagnoses" check: needs the observation builder; e2e stage.
- The topology B run line (`--network=none` Service, the MCP container on `--network=container:`, Service on
  `--host 127.0.0.1`) as a committed script: e2e stage, when the MCP image exists.
- Decision for the e2e stage: run the server inside the Service's network namespace, where the listener belongs
  to uid 10001 and the owner check can pass with `SERVICE_UID=10001`. The published bridge port stays a developer
  convenience only.
- CI for P0.
- `docs/design.md` is untracked and this log cites it by section. Before committing it, remove its process wording
  and machine-specific path. Reconcile `testdata/lab/SOURCES` with the design's `internal/upstream/upstream.lock`
  when that file is added.
