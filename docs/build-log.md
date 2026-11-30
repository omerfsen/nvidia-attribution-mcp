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

## Step 1: Core (2026-11-28)

The Go module's core: settings, the `/v2` Service client and session, the log root reader and the observation
connector. No MCP tools yet; `cmd/nvidia-attribution-mcp` checks the settings, opens the log root, probes the
Service when one is set, logs one line on stderr and exits.

### What was built

- `pkg/settings`: the B9 table as amended by section A. Ten variables. `ATTRIBUTION_MCP_ALLOW_DIAGNOSE`,
  `_EXCERPTS`, `_STATE_DIR` and `_SERVICE_SOCKET` are refused at start with the reason (they are gone in v0.1.0,
  and a refusal is better than an operator believing excerpts or a ledger are on). Any other unknown
  `ATTRIBUTION_MCP_*` name is refused too, so a typo cannot leave a limit at its default. The Service URL must be
  exactly `http://127.0.0.1:<port>` or `http://[::1]:<port>` (1024-65535), no path, no name. Numbers are plain
  decimals (`+8` and `08` are refused). `SERVICE_UID` needs a URL; the call timeout must be longer than the
  request timeout, and the file window no larger than the job total. All problems are reported together.
- `pkg/wire`: the request and reply shapes at openapi 2.0.0. The node-to-ranks map keeps the row's node order
  on the wire, as a Python dict does (Go would sort map keys).
- `pkg/svcclient`:
  - only six method and path pairs, enforced by a `RoundTripper` guard in front of the network that also
    refuses another host, a user part, an escaped or doubled path, any query but the two attribution queries,
    and `Authorization`, `Cookie` and `Proxy-Authorization` headers;
  - `Proxy: nil`, redirects refused (`redirect_refused`), compression off, response headers capped at 64 KiB,
    connect 3.05 s, each request its own timeout (create, observation, attribution: `REQUEST_TIMEOUT`; healthz,
    openapi, DELETE: 5 s), a whole-call deadline (`CALL_TIMEOUT`);
  - body caps: healthz 4 KiB, openapi 1 MiB, create and observation 64 KiB, attribution 16 MiB (then one GET
    without the graph, flagged `DecisionGraphUnavailable`), error bodies 64 KiB and never shown or logged;
  - the owner check from health-validation's `owner.go`, widened: every listener that could take a connection
    to the address (exact, `0.0.0.0`, dual-stack `[::]`, `::ffff:127.0.0.1`) must belong to `SERVICE_UID`. It
    runs in `DialContext`, so before every connection;
  - the version check (`info.version` major 2, else `incompatible_version` and nothing posted; skew flagged),
    cached 60 s;
  - `Diagnose`: version, create, observations one at a time in order, verdict, then exactly one DELETE on every
    path once a session exists (a `defer` set right after the create). 409 on create deletes nothing. 409 on an
    observation is delivered (its `obs_id` kept). 404 stops (`session_lost`); 507 stops sending and still
    attributes; a request timeout stops sending and still attributes; 400, 422 and 5xx fail that observation
    only. On cancel, the call deadline or SIGTERM no new POST starts; an in-flight POST may finish within the
    grace (5 s, or 10 s when the cancel cause is `ErrShutdown`), then the DELETE goes with its own 5 s timeout.
    A DELETE that times out or fails is `pending`; a 404 is `lost`. A create whose reply never arrived or could
    not be read is `unknown` (a fifth state, see deviations);
  - `WithShutdown`: SIGTERM or SIGINT cancels with `ErrShutdown`; the handler is then removed so a second
    signal ends the process.
- `pkg/logroot`: one `os.Root`; contexts.json (list or `{"contexts": [...]}`, 16 MiB, not group- or
  world-writable, not a symlink, reloaded on size, mtime or inode change at most every 10 s, a failed reload
  keeps the previous index and reports it); the B4 row rules (unknown keys, patterns, spans, `kai` and every
  scheduler but slurm/kueue/static/empty refused, duplicate ids refuse every copy, derived `UTC`/`Etc/GMT±N`
  timezones); the inventory (stat and readdir only) with the 64-files-per-directory, window and job caps; the
  hash pass; and the send-time re-read that refuses a changed file. Every skip is counted by kind and becomes a
  `{resource, kind}` warning (bounded at 256, counts stay exact): symlink, not_regular (FIFO, socket, device,
  subdirectory), bad_name, compressed, too_many_files, empty, job_cap, read_error, files_changed,
  writable_dir. Missing applog, syslog and node directories are counted.
- `pkg/isotime` and `pkg/entries`: this server's own connector (section A). RFC 3339, RFC 5424, `dmesg -T`
  and RFC 3164 in ASCII; everything else is counted `undated`. Python-compatible UTF-8 replacement (one
  U+FFFD per maximal invalid subpart), Python's `fold=0` for offsetless times in a DST gap or overlap, the
  Blueprint's year inference for RFC 3164, `_unix_ns`, `isoformat`, and `_build_attributor_info` with the
  listed differences. Entry cap 1,000,000 (last kept), encoded cap 48 MiB (`too_large_encoded`).
- `lab/goldens/`: `setup.sh` (uv-managed CPython 3.12.16 in `lab/.venv`, `--require-hashes`), `requirements.txt`
  (exported from upstream's `blueprint/uv.lock`), and `gen.py`, which writes `testdata/goldens/` with the pinned
  Blueprint's own functions: 118 corpus rows, 118 create bodies, all 326 corpus observations, and 22 ported
  cases: 20 from upstream's own tests (12 from `test_syslog_entries.py`, 8 from `local_file/test_connector.py`)
  and 2 decoding cases of ours. (Corrected in review: this said 22 from upstream plus 2.) It refuses to run unless the tree's blobs match `internal/upstream/upstream.lock`.
- `tests/lab` (`make lab-core`, build tag `lab`): the core packages against the running lab Service.

### Facts found, failures and dead ends

- **`os.Root` follows a final symlink even with `O_NOFOLLOW`** (Go 1.27.4, probed in a scratch program: a
  symlinked file and a symlinked directory both opened). So `O_NOFOLLOW` alone proves nothing here; the control
  is the Lstat first and the fstat after open, which must show the same device and inode
  (`TestSwapAfterLstatIsRefused`; as first written it did not prove this, see the review fixes below). The top
  `applog/` and `syslog/` directories are Lstat-ed too, since `os.Root` would follow them inside the root.
  `O_NONBLOCK` does pass through: a FIFO opens at once and is refused by fstat (`TestFIFODoesNotHang`).
- **net/http replays a GET on a reused connection that broke.** The first failure-injection run showed two
  attribution GETs after a hang-up on the first. With keep-alives on, a DELETE would not be replayed but a GET
  would, and the request reached the Service both times. Fixed with `DisableKeepAlives: true`: one connection
  per request, so the owner check also runs before every request. `TestNoRequestIsSentTwice` fails with
  keep-alives on (checked: `expected: 1, actual: 2`).
- **409 bodies were dropped.** The first `do()` kept only 2xx bodies, so a duplicate observation's `obs_id` was
  lost. Non-2xx bodies are now read up to 64 KiB and used only to decode the 409 shapes.
- **Hanging fake handlers held `httptest.Server.Close` for 5 s each.** The server only sees a closed connection
  after the request body is read; the fake now drains the body before waiting.
- **The build machine's umask is 002**, so `t.TempDir()` is group-writable and `logroot.Open` refuses it, as it
  should. Tests chmod their roots to 0755. Operators will hit the same refusal with a group-writable root.
- **Upstream's two manifests disagree at the pin on workload-0100:** `representative-jobs.json` says
  `Fail InfraHW`, `sample-jobs.json` says `Fail InfraSW`. The lab Service answers `Fail InfraSW` with root
  `System is powering down` for our observations, which the goldens show are entry-for-entry the Blueprint's. The
  lab check reads its expectations from `sample-jobs.json`. Recorded as a candidate upstream finding only;
  nothing is filed (decision 7).
- **Upstream sends `is_prefiltered: false`** in every observation context (the generated client fills the
  default). This server omits it; the Service default is false.
- golangci-lint flagged one test condition (De Morgan); the condition was also wrong (a create that answers
  200 with garbage is an error) and was removed.
- Python checks done in the lab venv while writing the Go tables: `fromisoformat` accepts `.Z` (empty
  fraction), `,5`, `+05`, `+05:30:15`, week dates and a naive time, rejects `z`, `+24:00`, second 60, hour 24 and
  year 0; `fold=0` gives 07:30Z for 02:30 on 2026-03-08 in New York and 05:30Z for 01:30 on 2026-11-01.

### Deviations from the design, with reasons

- **Strict RFC 3339 for syslog ISO times.** Section A says RFC 3339; B5 says `fromisoformat` semantics. Section A
  wins: week dates, a comma fraction, an empty fraction, `+HH` and `+HHMM` offsets and naive ISO times are
  `undated` here, dated upstream. The corpus has none (all 623 syslog lines are `YYYY-MM-DDTHH:MM:SS+00:00`).
- **Line splitting on `\n`, `\r\n` and `\r` only** (Python's `splitlines` also splits on `\v \f \x1c-\x1e \x85
  U+2028 U+2029`), and tokens split on ASCII space, tab, VT and FF only. A tenant-written U+2028 cannot start a
  new "line" here. Section A dropped the Python-quirk hostile inputs, so they are not in the goldens.
- **ASCII digits only** in every timestamp form; upstream's `\d` and `isdigit()` take any `Nd` digit.
- **A fifth session state, `unknown`:** a create whose reply timed out, was cut off or could not be read may
  have opened a session whose ID never arrived. Nothing can be deleted; the Service expires it. The design's
  four states could not say this honestly.
- **Instants outside the int64 nanosecond range** (before 1678, after 2261) are undated; Python has no limit.
- **The attribution reply is checked for `model_type: AttributionResponseV2`** in the client (else
  `bad_response`). The strict decode stays for `pkg/verdict`.
- **The Blueprint and its client are imported from the verified tree** (`lab/service/.work/src`) in `gen.py`
  instead of being installed into the venv: installing needs the hatchling build backend from the network,
  unpinned. The runtime dependencies are installed with hashes.
- **Goldens cover the corpus, upstream's ported tests and two decoding cases of ours.** Upstream's
  `test_default_cap_full_read_when_below_cap` (2 GiB default cap), the path-template tests and the mocked
  permission test do not apply to a connector without templates and were not ported.
- **The create body golden stores the nodes object as count plus SHA-256** of its exact compact JSON in
  Python's order (37,006 nodes would be about 2 MB). The Go test hashes its own bytes the same way, so order,
  lowercasing and ranks are compared exactly.
- **No device-file fixture:** creating a device node needs `CAP_MKNOD`. Devices take the same path as the
  FIFO and socket fixtures (readdir type, then fstat).

### Tests run (all on the build machine, `nice -n 10`, `-p 2`)

- `make lint`: gofmt clean, `go vet` clean, golangci-lint `0 issues`.
- `make test`: all packages pass (`pkg/svcclient` about 6 s, the rest under 1.1 s). `-count=3` on
  `pkg/svcclient` and `pkg/logroot` also passed (timing-sensitive tests).
- Fault injection on the parity tests, one change at a time and reverted: dropping applog's final empty entry,
  shifting ranks by one, and per-byte UTF-8 replacement each fail them.
- `make goldens` twice: identical output (`sha256sum` diff empty); `upstream.lock: 11 files match`.
- `make lab-up`, `make lab-core`, `make lab-down`: workload-0001, 0004, 0010 and 0100 through the real Service:
  every observation 201, no entry dropped by the Service, session deleted, outcomes and root symptoms equal to
  `sample-jobs.json`.
- The binary against the lab Service: `SERVICE_UID=0` (Docker's proxy owns the published port) passes the owner
  check and reports version 2.0.0; `SERVICE_UID=10001` gives `wrong_owner` and sends nothing;
  `http://localhost:18000` is refused at start.
- Not run: the race detector (the build machine's 47-bit address space cannot run it).

## Step 1, review fixes (2026-11-28)

The review of Core found two blocking problems and a list of smaller ones. Each was checked against the
code before it was fixed; all the blocking ones and most of the others were real.

### The swap test failed on ext4 and could not fail for a symlink (blocking, confirmed)

- Reproduced with `TMPDIR` on ext4 (`/var/tmp`): line 484 failed, `files_changed` expected, a read came back.
  The test deleted `a.log` and wrote a new one; ext4 hands the freed inode number straight back, so device,
  inode and size all matched. It passed on tmpfs (`/tmp` here) and XFS, which is why the first run missed it.
- The symlink case pointed at a file of another size, so the size check refused it and the device and inode
  comparison was never exercised.
- Rewritten: the symlink points at a file in another job directory with the same size and the same bytes, so
  only the inode comparison can refuse it; the original is renamed away, never deleted, before the
  regular-file swap, so its inode number cannot be reused; and a read of the original put back proves the
  refusals are not a read that always fails. Files are hashed first (see below).
- New `TestGrownFileIsRefused`: a file appended to after the hash keeps the bytes of its old window, so only the
  size comparison in `readWindow` notices it.
- Checked by mutation, on ext4 and tmpfs: with the inode comparison removed, both swap cases fail (lines 488
  and 503); with the size comparison removed, `TestGrownFileIsRefused` fails.

### The entry cap did not bound memory (blocking, confirmed)

- Measured the old code with the new `TestHostileWindowsStayBounded` (every byte allocated by `Observation`
  on one 8 MiB window, the default `MAX_FILE_MIB`): applog of newlines 636.4 MiB, applog of `a\n` lines
  402.9 MiB, syslog of newlines 796.6 MiB, syslog of `a\n` lines 394.5 MiB, syslog of `\r` 796.6 MiB, the
  same figures the review gave, to the decimal.
- Fixed by applying the cap while splitting and by never building the lists:
  - applog walks back from the end with `LastIndexByte` to the start of the last 1,000,000 pieces;
  - syslog walks the text twice keeping only counts: once to count dated and undated lines, then to skip the
    dated lines over the cap and emit the rest. `undated` still counts the whole window, as before;
  - each entry is encoded on its own (one reused `json.Encoder`, one reused entry) and appended, already
    escaped, into the one output buffer, so there is no entry list, no encoded list and no string copy of it.
    The escaper (`appendJSONStringBody`) is checked against `encoding/json` on 20,000 random strings, and the
    whole observation against the plain list-then-encode construction on 3,000 random windows in both sources,
    with and without a node, at five cap values: byte-identical, `Prepared` identical. The goldens and the
    parity tests pass unchanged, and `make goldens` regenerates them byte for byte.
  - Token splitting for timestamps no longer allocates (`leadingFields` returns the first three fields).
- After: 24.3, 25.2, 16.0, 16.0 and 16.0 MiB (3.03, 3.15 and 2.01 times the window). The test fails above 4
  times the window; the old code fails it by 50 to 100 times.
- Dead end: the first escaper wrote `\ufffd` for invalid UTF-8; Go 1.27's `encoding/json` writes a raw
  U+FFFD, and the comparison test caught it. The text is decoded first, so this cannot happen in a real
  observation; the escaper follows the library anyway.
- Dead end: some `\uXXXX` escapes meant for new files were written as the characters themselves. Every new
  file was grepped for non-ASCII and control bytes and fixed.
- Not changed: `DecodeReplace` still copies the window (and an all-invalid window becomes three times its size
  in U+FFFD). At the 64 MiB maximum `MAX_FILE_MIB` an encoded observation can still reach its 48 MiB cap; those
  are the design's own limits.

### Smaller ones

- **Failed observations reported as delivered went unnoticed (confirmed).** `TestStopReasons` now checks the
  first observation is `failed` with its kind (`session_lost`, `storage_full`, `not_responding`,
  `observation_failed` for 400, 422 and 500) and the later ones `delivered`; `TestSessionIsDeletedOnEveryPath`
  checks the state and kind of the failing observation for all nine failures (409 is `duplicate`; 302 is
  `redirect_refused`; garbage `bad_response`; a hang `not_responding`; a hang-up `unreachable`) and that the
  others were delivered. Mutation: reporting a 400/422/5xx as delivered now fails both.
- **`ObservationResult.Dropped` was nil on two early returns (confirmed).** It is now set when the result is
  made, so it is never nil; the every-path test checks it.
- **`TestSIGTERMDeletesTheSessionOnce` passed without the grace (confirmed).** It now checks that the in-flight
  observation was delivered; with requests following the call context it fails.
- **The log root listing followed a swapped directory (confirmed by reading; now tested).** Each directory is
  opened from the one above it as its own `os.Root` (`openDir`: Lstat, `OpenRoot`, then `Stat(".")` must show
  the Lstat's device and inode), and the listing and child Lstats go through it. `Open` opens the root first and
  checks the opened directory instead of `os.Stat` on the path. Probed first in a scratch program: a sub-root's
  `Stat(".")` and reads still see the opened directory after it is renamed and replaced by a symlink, and
  `OpenRoot` does follow a final symlink (so the comparison is needed). Tests: a job directory and `applog/`
  swapped for symlinks after opening are not followed; a directory swapped between its Lstat and its open is
  refused (a test seam runs the swap right after the Lstat). Both fail under mutation.
- **`ReadWindow` read files that were never hashed (confirmed).** It now refuses them (`ErrNotHashed`, kind
  `read_error`); `TestUnhashedFileIsRefused`. `TestFIFODoesNotHang` hashes before its swap.
- **`gen.py` left bytecode in the verified tree (confirmed: 11 `__pycache__` directories).** `make goldens` now
  runs `lab-fetch` first (re-extracts and re-hashes all 1,209 files), runs Python with `-B`, and fails if any
  bytecode appears. Run: 11 lock files match, 22 ported cases, goldens unchanged, 0 `__pycache__`; the upstream
  clone's HEAD and `.git` mtime unchanged.
- **The Service URL took a port with a leading zero (confirmed).** Refused now, like every other number
  (`http://127.0.0.1:01024`, `http://[::1]:018000` added to the refusal test).
- **The `//nolint:unconvert` named a linter that never ran (confirmed).** Added `.golangci.yml`: the standard
  linters plus `unconvert` and `nolintlint`. The directive is needed on linux (nolintlint does not flag it).
  The sibling servers' full linter set was not adopted here; that is a larger change.
- **Counts corrected** above (22 = 20 from upstream + 2 of ours).

### Deviations, added

- **An offset with minute 60** (`+01:60`) is undated here; Python's `fromisoformat` reads it as `+02:00`
  (checked in the lab venv). Same reason as the other strict RFC 3339 cases.

### Left open

- **Signing.** `b3a70fa` carries no signature (checked: no `gpgsig` header), while the three commits before
  it and this fix commit do. Signing works again on the build machine. Re-signing `b3a70fa` rewrites the
  branch history, so it was first left for a later pass; the second review fixes below do it. The subject of
  `b3a70fa` also has no scope; it is reworded in the same pass.
- **`attribution_service_status` reports `owner_check: failed` when nothing listens.** The design's values are
  off, passed, failed and unsupported; none says "not checked". Needs a design decision; the tool is built in the
  server stage.
- **For the server stage:** cuts (`File.Cut`, `Prepared.EntriesCut`) and undated lines are counted but are not
  `{resource, kind}` warnings yet; the tool layer must turn them into warnings and `partial`.
- `TestASkippedFileIsNeverSilent` binds a Unix socket inside `t.TempDir()`, so a `TMPDIR` path longer than
  about 30 characters makes the bind fail (108-byte `sun_path`). Not a problem for `/tmp`; noted.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `make lint`: gofmt clean, `go vet` clean (also `-tags lab` and `GOOS=linux GOARCH=amd64`), golangci-lint
  `0 issues` with the new config.
- `make test`: all packages pass. With `TMPDIR` on ext4: `-count=2` on everything passes, and `pkg/logroot` and
  `pkg/entries` pass five runs in a row. With `TMPDIR` on XFS: `pkg/logroot` and `pkg/entries` pass three runs
  (the socket test skipped for its path length, above).
- Mutations, one at a time in a scratch copy, each caught: the file inode comparison, the size comparison,
  the directory inode comparison, the child Lstat through the root by path, the unhashed refusal, a failed
  observation reported delivered, the grace removed, `Dropped` nil, one escape, the syslog cap skip, and the
  applog cap.
- `make lab-up`, `make lab-core`, `make lab-down`: workload-0001, 0004, 0010 and 0100 through the real Service
  pass as before (same entries accepted, outcomes and roots); container removed.

## Step 1, second review fixes (2026-11-28)

A second review of Core found two blocking problems in the first fix commit and a list of smaller ones. Each
was checked against the code first; all were real.

### A directory open could hang on a FIFO (blocking, confirmed)

- `openDirFrom` did an Lstat, then `parent.OpenRoot(name)`. In Go 1.27.4 `Root.OpenRoot` is
  `openat(parent, name, O_NOFOLLOW|O_CLOEXEC)` (`GOROOT/src/os/root_unix.go`, `openRootInRoot`): no
  `O_NONBLOCK`, no `O_DIRECTORY`. A directory renamed away and replaced by a FIFO between the two blocks in
  `open(2)` until a writer comes; no context can interrupt it. `b3a70fa` did not have this: it opened
  directories through `openChecked`, with `O_NONBLOCK`. A regression of `7ac752c`.
- Fixed: `parent.OpenRoot(name + "/.")`. `splitPathInRoot` keeps a final `.`, so `name` becomes a middle
  component, which `os.Root` opens with `rootOpenDir` (`O_DIRECTORY`): a FIFO answers ENOTDIR at once
  (`not_regular`); any other open error stays `read_error`. A symlink swapped in there is still followed by
  `os.Root`, so the device and inode comparison stays.
- `Open` had the same blocking open (`os.OpenRoot(path)` is a plain `open(2)` with no `O_DIRECTORY`), so a log
  root path naming a FIFO hung start. Now `os.OpenRoot(path + "/.")` (trailing slashes trimmed first), and an
  empty path is refused before it could become `/.`.
- Tests: `TestDirectorySwappedForFIFOBeforeOpenDoesNotHang` (the Lstat seam renames the job directory away and
  makes a FIFO at its name), `TestNodeDirectoryFlippingWithFIFODoesNotHang` (no seam: a loop renames a node
  directory and a FIFO in and out of `syslog/job-1/node-a` while inventories run for one second) and
  `TestOpenFIFORootDoesNotHang`. Each has a watchdog and opens the FIFO's write end at cleanup, so a failing run
  still ends. With the old `OpenRoot(name)` put back, the first two hang to their watchdogs (5 s and 10 s), and
  with the old `os.OpenRoot(path)` the third does.

### The memory bound held for five shapes only (blocking, confirmed)

- The old writer sized its output from `len(text)` and grew it by reallocation up to the 48 MiB cap, encoded
  each entry into the `json.Encoder`'s own buffer, then escaped that copy into the output, and checked the cap
  only after encoding. `TestHostileWindowsStayBounded` had no dated line and no long line, so it saw none of it.
- Measured the old code with the new cases (scratch copy of `7ac752c`, every byte `Observation` allocates on
  one 8 MiB window): syslog of `Jan 5 11:00:00` lines 274.6 MiB (and refused: `too_large_encoded`), syslog of
  short RFC 3339 lines 214.8 MiB, syslog of 101-byte kernel lines 74.0 MiB, dated lines of control bytes
  274.6 MiB, one applog line of 0x01 330.8 MiB, one line of quotes 248.8 MiB, one line of 0xff 162.3 MiB,
  7-byte lines of 0x01 255.1 MiB, dated lines with invalid bytes 238.3 MiB. These match the review's figures
  (to 0.2 MiB, except the 7-byte lines: 255.1 here, 265.9 there).
- Fixed:
  - every entry is measured before anything is written (`entryLen`, using `doubleEscapedLen`); an observation
    over the cap is refused with no output allocated, and one under it gets one buffer of its exact size;
  - each entry is written straight into that buffer, escaped twice in one pass (`appendDoubleEscaped`), with
    the entry frames (`{"ts":`, `,"body":"`, the resources) escaped once per observation; no
    `json.Encoder`, no per-entry copy. The per-byte table is built from `appendJSONStringBody` at init, so the
    two cannot drift; `TestDoubleEscapeMatchesEscapingTwice` checks both functions against escaping twice on
    20,000 random strings;
  - syslog dates and measures in its counting pass (`syslogCount`); only when the entry cap cuts lines does a
    second measuring pass run (`syslogEmit` with the skip); then one writing pass;
  - `DecodeReplace` sizes its result once for invalid input (each invalid subpart is the three bytes of U+FFFD)
    instead of growing a builder.
- After, same cases: 8.0, 54.9, 24.7, 8.0, 8.0, 40.0, 48.0, 8.0 and 52.4 MiB, that is the decoded text plus
  the output. The test now asserts exactly that: allocated at most decoded text + output + 1 MiB, the output's
  capacity equal to its length, and the expected kind per case (four of the 14 are `too_large_encoded`).
  Output bytes are the same as the old code's in every accepted case.
- Peak RSS, one `Observation` per process (`VmHWM`, the generated input included): `Jan 5 11:00:00` lines
  24 MiB (was 206 by the review's probe), short RFC 3339 72 MiB (146), one line of 0x01 24 MiB at 8 MiB, 41 MiB
  at 16 and 73 MiB at 32 (192, 377, 745), quotes 57 MiB (192), 7-byte 0x01 lines 24 MiB (213).
- Mutations, each caught: removing the applog size check or the syslog one fails the bounded test (two cases
  each); an off-by-one in `doubleEscapedLen` fails the escape test.
- The comments that claimed memory "near the window" and "about the size of its output" are rewritten to
  say what holds: the decoded text plus one output buffer of at most 48 MiB.

### Smaller ones

- **`TestEncodedObservationCap` could not see a cut observation (confirmed).** Its only cap (64 bytes) was
  under the empty envelope. Added, for both sources: five dated entries, the last of 200 quotes, with the cap
  at the observation's own size (sent whole, byte-identical to the reference, the long entry present) and one
  byte under it (refused, nil body).
- **`TestSwapAfterLstatIsRefused` asserted nothing if `b.log` went missing (confirmed).** It now asserts the
  file was found.
- **Raw U+2028 in `entries_test.go` string literals (confirmed, three places).** Written as `\u2028`. The
  splitting test now has U+2028, U+2029, `\x1c`, the character U+0085 (`\u0085`), a stray 0x85 byte, `\v` and
  `\f`; before, it had only the byte. No raw U+2028, U+2029, U+0085 or control byte is left in a Go or
  Markdown file.
- **Build log wording.** Four lines that read like process notes are reworded as plain review notes.
- **Signing.** `b3a70fa` is re-signed and its subject gets the `core` scope
  (`feat(core): add the Service client, log root reader and observation connector`), by rebasing the branch
  onto `507ed3c` with an amend at each commit. Nothing was pushed and `main` is untouched. The tree is the same
  before and after. The hashes in this log are the ones before the rebase: `b3a70fa` is now `2ae65d3` and
  `7ac752c` is now `4ad3a2b`.
- **`MAX_FILE_MIB` above about 16 MiB (owner decision).** The setting may go to 64, but an observation over
  48 MiB encoded is skipped whole, not tailed: ordinary syslog reaches that at roughly 20-24 MiB, applog at
  roughly 40-48 MiB. Not changed (the range and the cap are design B5 and the settings table); the `--help`
  text now says so. The owner can lower the maximum, scale the cap, or keep it documented.
- Still open, as before: `owner_check` is `failed` when nothing listens (design decision); cuts and undated
  lines are not yet `{resource, kind}` warnings (server stage); `make goldens` uses the network unless
  `ATTRIBUTION_CLONE` is set; `docs/design.md` is untracked.
- Not part of this stage: `GOOS=windows go build ./pkg/...` fails on `syscall.Access`, `syscall.Stat_t` and
  `syscall.O_NOFOLLOW` in `pkg/logroot/root.go`, as it did before these fixes.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `make lint`: gofmt clean, `go vet` clean (also `-tags lab` and `GOARCH=amd64`), golangci-lint `0 issues`.
- `make test`: all packages pass. `pkg/logroot` and `pkg/entries` `-count=3` with `TMPDIR` on ext4, and
  `pkg/logroot` `-count=5` on tmpfs: pass.
- `make lab-up`, `make lab-core`, `make lab-down`: workload-0001, 0004, 0010 and 0100 pass through the real
  Service; container and network removed.

## Step 2: Tools (2026-11-28)

The verdict projector, the seven tools of section A, the server over stdio, the generated tool docs and the
unit tests over an in-memory MCP session with a fake Service.

### What was built

- `pkg/output`: `Clean`, `Cut` and `Fence` from health-validation's pkg/output, with this design's marker
  (`untrusted-text-` and 8 random hex characters per call). Tab is kept, other C0/C1 controls, DEL, bidi and
  zero-width characters, line and paragraph separators and private-use characters are dropped. Anything that
  looks like a marker inside fenced text (any case, any hex) is replaced, so text can neither close its fence nor
  open a fake one.
- `pkg/catalog`: the pinned `failures.yml` converted to `failures.json` (embedded) and `enums_gen.go`
  (category, likely owner, severity, operational state incl. `not_declared`). `make docs` regenerates both from
  the verified tree; the generator refuses an unknown YAML key and checks the blob hash against
  `upstream.lock`. 378 entries, all `verified`. `Ref` is the one catalog shape every tool uses. The web UI's one
  root-rule fallback (`UnsquashfsWriteFailed` to `pyxis-couldnt-start-container`) is kept.
- `pkg/verdict`: `Decode` (strict AttributionResponseV2), the 13-row taxonomy, and `Project`, the one projector.
  Both tools that show a diagnosis render the same cached `View`.
  - Decode: model_type, outcome, non-empty terminal_states, the symptoms object and the observation_context
    array are required; every ID and position must be a bare int64 (a quoted number, a float or an exponent
    fails); enum values outside the pinned openapi.json become `unknown` with `unknown_enum`.
  - `responsible_nodes`: bad NodeSource sites on job nodes only, minus `Call to ibv_modify_qp failed`; the row's
    spelling of the node. `log_text_node_hints`: the `responsible_node=` marker in a bad resourceless site's line,
    job nodes only. Anything outside the job adds `node_outside_job`.
  - `node_pairs`: `collectors.bad_pairs` items matched strictly against the pinned library's
    `_format_bad_pair` repr; IPs and devices are dropped; an unreadable item adds `node_pairs_unparsed`.
  - `file_ref`: the server reads the cited windows again through the hash check
    (`entries.EntryLines`, same splitting and entry cap as the connector) and maps (observation, pos) to a 1-based
    line; the line must contain the site's `line` text, else null and `evidence_line_unmapped`. A source that is
    not one of this server's files (slurm_info) gets null with no caveat.
  - Evidence: upstream's `_ingestion_report` per requested source and `_evidence_status`, then lowered to
    partial when this server skipped (a loss kind) or cut a file, or the Service ran out of storage.
- `pkg/server`: protocol.go from health-validation (null arguments, panics, parse errors, cancelled replies,
  resources/prompts not found); the tool literals with all four hints written in place; explicit capabilities
  (`{"tools":{}}`); the 10/s burst 20 call limiter; single-flight diagnose (refused, not queued) with the interval
  limiter on cache misses only; the in-memory cache (64 MiB, 30 min TTL, views only, 8 MiB per view); one audit
  line per diagnose attempt, refusals included; handlers follow the server-wide shutdown context with its cause,
  so svcclient gives an in-flight POST the shutdown grace.
- `cmd/nvidia-attribution-mcp`: now runs the server on stdio. `-h` (the credential claim comes from
  `server.CredentialClaim`), `-v` (version, Service API, upstream commit), `-d`, and one startup line on stderr.
  SIGTERM, SIGINT and stdin EOF cancel with `svcclient.ErrShutdown` (for stdin EOF this was not yet true of a
  running diagnosis: go-sdk cancels it first with `io.EOF`; fixed in the review below); the process then waits up to 16 s
  (10 s grace, 5 s DELETE, 1 s spare) for a running diagnosis.
- `pkg/logroot/glance.go`: the cheap look list_jobs needs (one listing of each job's applog and syslog
  directory, through the same Lstat-then-open checks).
- `pkg/entries`: `EntryLines`; the connector now takes a `WindowReader` interface so tests can count reads.
- Docs: `docs/tools.json` and `docs/tools.md`, generated with a Service configured; `make docs`.
- `testdata/scenarios/`: 15 cases, each `contexts.json`, `logs/` (or `setup.json` `corpus_logs`),
  `service.json`, `calls.json`, `expected.json`. A new case needs no code. Six are recorded from the real lab
  Service (`make lab-record`, tests/lab/record_test.go): workload-0001, 0004, 0010, 0100 (the representative jobs),
  0069 (pair-only root, bad_pairs) and 0079 (blame only through the marker). Nine are written by hand: XID 79 on a
  host log, pass with evidence, pass without logs, injection (fence closers, ANSI, bidi, zero-width, an unknown
  outcome and enums, a node outside the job, a catalog ID that does not exist), partial evidence, session lost,
  storage full, a duplicate file, and an all-empty fixture that calls all seven tools.

### Facts found, failures and dead ends

- **Recorded verdicts agree with upstream's manifest** for all six jobs: outcome and root symptom equal
  `sample-jobs.json`; root `file_ref` resolves to the manifest's `evidence_path` file; responsible nodes equal the
  manifest for 0001, 0004, 0010 and 0100 and are `[]` for 0069. For 0079 upstream's method names `node-0079` from
  the marker; here responsible_nodes is `[]` and `log_text_node_hints` is `["node-0079"]`, as decision 4 asks.
- **pos is 1-based** on these six real replies: with `PosBase = 1` every root and site line maps and contains the
  cited text. The e2e marker check is still the place to pin it over all 118 jobs.
- **The Service names a catalog entry the pinned catalog lacks:** workload-0079's root has
  `catalog_id: "local-catastrophic-error"`, which is not in failures.yml at the same commit. The result says
  `catalog_entry_missing` and `catalog: null`. Candidate upstream finding only; nothing filed (decision 7).
- **The SDK re-marshals structured output through a map**, so result keys come out sorted and `<` comes out as its six-character JSON unicode escape.
  The 64 KiB cap is measured on that same encoding (`json.Marshal`).
- **The SDK validates output against the output schema**, and a failure is a protocol error, not isError. Output
  schemas are therefore left as inferred (no enums added to them); enum values are in the descriptions.
- **jsonschema-go writes `additionalProperties: {"not": {}}` as `false`** in the published schema.
- **A quick stdin EOF drops replies:** a client that writes requests and closes stdin at once gets only the parse
  errors; with stdin held open every request is answered. Same as the sibling servers; noted for the e2e stage.
- **A Python check run from inside the verified tree** (`lab/service/.work/src/.../attribution_blueprint`)
  imported upstream's `types.py` in place of the standard library's and wrote one `__pycache__` there. Removed;
  checks of upstream files are now run with `python3 -I` from the repository root only. The upstream clone was not
  touched.
- The tests found two of this stage's own shape bugs before they shipped: `files` was an integer in
  `row.applog` and an array in `applog_dir`, and `job`, `applog`, `nodes`, `sources` and `root_symptom` each had two
  shapes across tools. Renamed: `file_count`, `row`, `applog_dir`, `node_dirs`, `evidence.by_source`,
  `root_symptom_name`. `TestNoKeyHasTwoShapes` now walks every result of every scenario.
- Mutations, one at a time, each caught: marker fed into blame, a nil `log_text_node_hints`, unfenced detail,
  single flight removed (panics on the double unlock), a hint left out of a literal, the file_ref line check
  removed, the `file_count` key clash, default SDK capabilities, and the partial rule for an empty delivery
  (caught only by the verdict table; in the server it is also covered by the `no_entries_accepted` warning).

### Deviations from the design, with reasons

- **`partial`** means evidence this server had did not all reach the Service: a warning other than an empty file
  or a writable directory, a loss caveat, or a source whose sent observations did not all land. A job with no logs
  at all is not partial: `evidence.status` says `none` and the caveats say the rest. A failed DELETE leaves the
  verdict whole and shows as `session.deleted: pending`.
- **`evidence.status` follows upstream exactly**, so a job whose syslog directory is missing is `partial` (the
  syslog report is `empty`), as the Blueprint would report it.
- **Keys renamed** where B7 reused one key for two shapes (above); `catalog` in list_failures is
  `catalog_source`.
- **Chain edges use the global node index**, not page-local indexes, so an edge between two pages can still be
  written; Service node IDs are never shown.
- **The version check runs before the cache lookup** (B3 has it after): the Service version is part of the cache
  key. It is one cached GET.
- **`owner_check: not_checked`** when nothing listens on the port (the value set was off, passed, failed,
  unsupported, and "failed" read like a squatter). Closes the item left open in step 1.
- **Caveat `node_pairs_unparsed`** added; **warnings `not_sent` and `no_entries_accepted`** added;
  **`text_truncated`** flags a fenced value cut to 300 bytes.
- **CACHE_MIB=0** turns the cache off, so every diagnosis runs, `not_cached` is a caveat and the chain tool has
  nothing to read.
- **Catalog text is cleaned but not fenced:** it is compiled in from the pinned commit, not written by a tenant or
  the Service.
- `stage_counts` is an array of `{stage, count}`, not an object, so it is a collection like the others.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `make lint`: gofmt clean, `go vet` clean (also `-tags lab` and `GOOS=linux GOARCH=amd64`), golangci-lint
  `0 issues`.
- `make test`: every package passes (`pkg/server` about 7 s, `pkg/svcclient` and `pkg/entries` about 6 s each).
- `make docs` twice: no diff.
- `make lab-up`, `make lab-record`, `make lab-down`: six corpus jobs recorded through the real Service, all
  sessions deleted, container and network removed.
- The binary by hand over stdio: initialize, tools/list (five tools with no Service), a call with null arguments,
  a hostile job id refused by the schema, a non-JSON line answered with -32700; the startup line on stderr.
- Not run: the race detector (the build machine's address space), the real-Service e2e through the binary and the
  raw wire test (next stages).

### Left open

- The e2e suite through the binary, the raw wire test, evals, the permission manifest (`deploy/compose.yaml`) and
  the test that the client sends only its six pairs from that manifest.
- README, AGENTS.md, SECURITY.md, docs/security.md, docs/mcp-standards.md, server.json and the skill.
- `docs/design.md` is still untracked.

## Step 2, review fixes (2026-11-28)

A review of stage Tools found three blocking problems and a list of smaller ones. Each was checked
against the code first; all three blocking ones were confirmed.

### The 64 KiB result cap was not enforced (blocking, confirmed)

- Confirmed by reading: `handleDescribeJob` had no size check at all, and `fitDiagnosis` trimmed only symptoms,
  while `responsible_nodes`, `log_text_node_hints` and `node_pairs` were unbounded. Two more unbounded parts were
  found on the way: `entries_dropped` takes its reason names from the Service (any number of `[a-z0-9_]{1,40}`
  keys), and `failure_domains` and `cancellation_actors` kept every repeat the Service sent.
- diagnose: `responsible_nodes` at most 32, `log_text_node_hints` and `node_pairs` at most 8 each, each with
  `<name>_total` and `<name>_truncated`. `entries_dropped` keeps 15 reasons and sums the rest as `other` (the total
  stays exact). Enum lists and node pairs are deduplicated. `fitDiagnosis` still trims symptoms first; a safety
  net then halves the node lists, pairs first, but the worst case never reaches it.
- describe_job: each directory has `files_total` and `files_truncated`, and the result `files_truncated`. When
  over 64 KiB, every directory is cut to the same largest length that fits (binary search on 0..64); totals stay
  exact.
- Tests at the server's own limits: `TestDescribeAtTheServersLimitsFitsTheCap` (64 nodes x 64 files, 253-byte
  node names, 128-byte file names), `TestDiagnosisAtTheServersLimitsFitsTheCap` (4096 nodes with 253-byte names,
  all bad, all hinted, all in pairs, 60 warnings at the longest resource, 100 drop reasons, 5000 repeated
  domains, the largest catalog entry), and `TestNeverTrimmedPartFitsWithRoom`, which builds the never-trimmed part
  at every cap with fenced text of `<` (six bytes each once JSON-escaped). It measures 57,176 bytes, under
  64 KiB less 8 KiB.
- Dead ends: the first caps (32/16/16) measured 63,512 bytes in that worst case, leaving no room; 51 warnings at
  about 570 bytes each are the largest part. The first 4096-node reply was over the 16 MiB attribution cap because
  every site carried a 400-character `<&` rule, which JSON writes at six bytes a character; only the root has it now.

### root_symptom.node named one node of a pair (blocking, confirmed)

- Confirmed: in `root()` every bad node site citing the root entry overwrote `view.Node`, so the last won
  (workload-0069: `node-0069-peer-0002`; duplicate-file: `node-a`).
- Now the node is set only when exactly one distinct job node cites the root line and the symptom is not
  pair-only; otherwise null. The field description says so. Goldens updated: 0069 and duplicate-file now have
  `node: null`. `TestRootNodeIsOneNodeOrNull` covers one node cited twice, two nodes, a pair-only symptom and a
  demoted site.

### Two tests passed with their control removed (blocking, confirmed)

- `TestShutdownCancelsDiagnose`: now asserts error kind `cancelled` and the audit line (`failed`, `cancelled`).
  Dead end: asserting "under 5 s" failed, because a parked GET gets the 10 s shutdown grace, which ends within
  milliseconds of its own 10 s request timeout, so the kind was a race. The test now runs with a 1 s cancel grace
  and a 3 s shutdown grace (new `setup` fields) and asserts 2 s < elapsed < 8 s: the shutdown grace, not the
  cancel grace, and not the 10 s timeout. With the `AfterFunc` replaced by a no-op it fails (`not_responding`).
- `TestCacheKeyFollowsTheFiles`: rewrites `application.log` with the same 70 bytes (`2.31` to `2.32`), then
  writes the first bytes back and asserts a hit. With the SHA-256 left out of `cacheKey` it fails.

### Smaller ones

- **stdin EOF was not a shutdown for a running diagnosis** (confirmed): go-sdk cancels in-flight requests on a
  read error with that error as the cause, so the handler saw `io.EOF` and svcclient gave the 5 s cancel grace.
  `followShutdown` now derives from `context.WithoutCancel` and passes on the request's cause: Canceled and
  DeadlineExceeded as they are, anything else (a read or write failure) as `svcclient.ErrShutdown`.
  `TestConnectionLossIsAShutdown` checks the mapping; `TestClientGoneIsAShutdown` runs a session over this
  server's `StdioTransport` on pipes, closes stdin mid-diagnosis and asserts the audit line's duration is the 3 s
  shutdown grace, not the 1 s cancel grace (before the fix: 1.0 s), and that the DELETE still went. Dead end: the
  SDK's in-memory transport does not cancel the server's handler when the client side closes, so that test needs
  the stdio transport.
- **Schema-refused calls skipped the limiter and the audit line** (confirmed): both moved into a receiving
  middleware, `guardCalls`, ahead of the SDK's validation. Every tools/call is limited there; every
  attribution_diagnose_job call gets an audit line, and one the schema refused gets `refused_invalid`. Its job is
  written only when it matches the job pattern (else `(invalid)`), sources only from the enum.
  `TestSchemaRefusedCallsAreLimitedAndAudited`; `TestBadArgumentsNeverReachTheServiceOrDisk` now counts one
  `refused_invalid` per hostile diagnose call. SDK schema errors still carry the SDK's own text, no kind.
- **Directory-level skips** (a symlinked `applog/`, `syslog/` or `syslog/<job_id>`) now count in
  `ApplogSkipped` or the new `Inventory.SyslogSkipped`, so the diagnosis says `files_skipped`, not only a warning.
  A node directory that is a symlink now counts in its own `skipped`. `TestASkippedSyslogDirectoryIsACaveat`.
- **evidence.basis** is `host_logs` only for a syslog observation this server delivered; the injection golden is
  now `workload_logs_only`. `TestHostBasisNeedsADeliveredSyslogObservation`.
- **evidence.status vs partial:** the field description now says a requested source with no files makes status
  partial while `partial` stays false.
- **Chain tool:** a node type or action outside the enum shows as `UNKNOWN`, so it is in `stage_counts` and the
  stage filter finds it (injection golden updated); a walk longer than 64 sets `truncated`.
  `TestALongPathIsCutAndSaysSo`.
- **describe_job** description and `partial` say files are only stat-ed, so an unreadable file is listed and
  diagnose reports `read_error`. list_jobs `applog.bytes` says which 64 files it counts past 64.
- **Clean** drops variation selectors and the other default-ignorable characters (Hangul fillers among them).
- Audit `session` is `not_created` on every early failure, as on a cache hit. `observedBySource` removed. The
  `fitDiagnosis` comment now says what it trims.
- New tests for controls that had none: `TestBlameFromWorkloadLogsIsFlagged`, `TestCacheTTLAndBudget` (fake
  clock), `TestVersionSkewIsACaveat`; `TestDiagnoseInterval` checks the audit lines of a cache hit and an
  interval refusal; `TestToolCallsAreRateLimited` the `refused_rate` line; the 4096-node test the 50-warning cap.
- Mutations, one at a time, each caught: list caps removed, `fitDescribe` removed, root node last-wins, cause
  passed through, `AfterFunc` no-op, SHA-256 out of the key, the blame caveat removed, the path cut flag dropped,
  basis without the delivered check, the syslog directory skips dropped, the middleware limiter off, the
  `refused_invalid` line off, the session default off, the reason fold off, the enum dedupe off, Clean's new
  ranges off.

### Deviations, added

- Caps the design does not give: `responsible_nodes` 32, `log_text_node_hints` 8, `node_pairs` 8,
  `entries_dropped` 16 reasons. They are what fits beside the never-trimmed part at the longest names.
- Audit outcome `refused_invalid` added.

### Left open

- No test of the chain tool's 64 KiB node trim, and none that the Service version is part of the cache key
  (svcclient caches the version per client, so a fake cannot change it mid-test).
- SDK schema errors still have no kind or next step.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `go test -p 2 -count=1 ./...`: every package passes.
- gofmt clean; `go vet` clean (also `-tags lab` and `GOARCH=amd64`); golangci-lint `0 issues`.
- `make docs` regenerated `docs/tools.json` and `docs/tools.md`; `-update-scenarios` regenerated the goldens,
  with the diffs above checked by hand.


## Step 3, second review fixes (2026-11-28)

A second review of stage Tools found two blocking problems and a list of smaller ones. Each was checked against
the code first; both blocking ones were confirmed.

### describe_job could still go over 64 KiB (blocking, confirmed)

- Confirmed by reading: `fitDescribe` only shortened file lists, so with every list empty nothing else gave way,
  and its comment ("with no files listed it always fits ... which a test checks") was wrong: the limits test had
  no skip and no warning.
- `fitDescribe` now has a floor: after the file lists (binary search, as before) it keeps the most warnings that
  fit and ends them with the `warnings_truncated` mark. With no files and only the mark, the result is at most
  the row, 64 node names and nine skip reasons per directory: `TestDescribeFloorFitsWithRoom` builds that at
  every cap and longest value and measures 54,766 bytes (8 KiB of room is asserted). The binary search moved into
  `largestFitting`, shared by both steps.
- `TestDescribeWithEverySkipFitsTheCap`, through the real tool: 64 nodes with 253-byte names, a 128-byte job id,
  a full row (attempt, failed node, labels, time zone, time limit, gpu count, cancelled_by), and in every node
  directory a bad name, three compressed files, an empty file, three directories, three symlinks, one file past
  the 64 read and 63 files past the job cap (eight sparse 8 MiB applog files reach 64 MiB). It asserts the seven
  reasons in every directory, the cut warnings with the mark, exact totals, and the cap. With the new floor
  removed through a build overlay it fails at 65,736 bytes.
- Dead ends: the first version of that test fit without any cut (65,012 bytes): the empty file sorted after the
  64 names read, so it was never seen, and the first 50 warnings mixed short ones (`(name withheld)`, the
  directory's own `too_many_files`) with long ones. Several long-named skips of each kind and a full row pushed it
  over.
- Tool description: when no file list fits, the warnings are cut too.

### Error results had no kind and no size bound (blocking, confirmed)

- Confirmed through the built binary: a 200,000-byte `job` value came back as a 200,133-byte isError text, the
  SDK's own `validating "arguments": ...` echoing the value; an unknown tool name came back in the JSON-RPC
  message.
- `guardCalls` now passes every tools/call result through `boundError`. A tool error the SDK wrote (its
  `GetError` is not a `*toolError`, since every handler error is one) becomes
  `invalid_arguments: <what failed, cleaned, 256 bytes>; <next step>`. Any other error text is cleaned and cut to
  1 KiB. An unknown tool gets the fixed `unknown_tool: no tool has this name; tools/list lists them`; another
  JSON-RPC error keeps its code with its message cut; a plain error becomes a fixed internal error, its text on
  stderr only. A panic result now reads `unexpected: <next step>` too.
- The same check, through the binary over stdio after the fix: both 200,000-byte calls answer in 534 bytes, the
  unknown name in 120.
- `TestSchemaRefusalsAreBoundedWithAKind` runs every tool with a 200,000-byte key, a key with a fence close and
  an escape, and (for the three job tools) a 200,000-byte value. `TestAnUnknownToolGetsAFixedMessage`,
  `TestBoundError`. With `boundError` taken out it fails.
- Audit outcome: a diagnose call whose handler wrote no line was always `refused_invalid`. Now it is
  `refused_invalid` only for an SDK refusal, `refused_not_registered` when no Service is configured, and `failed`
  with kind `unexpected` when the handler panicked; a panic that unwinds through `guardCalls` is logged before it
  is re-raised. `TestUnloggedDiagnoseCallsGetTheRightOutcome`.

### Smaller ones

- **A lossy verdict was served from the cache** (confirmed): a verdict with caveat `observations_failed`,
  `observation_not_processed` or `storage_full` is now not a cache hit; the next call runs again. It stays cached
  until then, so the chain tool and the job lists still see it. `TestALossyVerdictIsDiagnosedAgain`.
  `TestViewsAgree` renders such a cached verdict directly instead of through a second diagnose call.
- **The cache key ignored skips** (confirmed): it now covers every warning (resource and kind) and the dropped
  count, so a new `.gz` file or symlink is a new key with its warning.
  `TestTheCacheKeyCoversSkipsAndTheServiceVersion`, which also checks the Service version in the key by calling
  `cacheKey` directly (svcclient holds the version for a minute).
- **blame_from_workload_logs_only ignored the delivered check** (confirmed): it now uses the same
  `hostEvidence` check as `evidence.basis`, on the reply's sites. The injection golden now carries the caveat.
  `TestBlameFromWorkloadLogsIsFlagged` has a syslog site citing an observation never sent.
- **warnings_total was not a total** (confirmed): the inventory counts what it drops past 256
  (`WarningsDropped`), and both tools' `warnings_total` count every warning but the mark. The field descriptions
  say "at most 50, then a warnings_truncated mark".
- **Projection time grew with the square of the reply** (confirmed): each decision node walked every site. Sites
  are indexed once by symptom, source and position. 20,000 sites and 20,000 nodes on one symptom (a 7.1 MiB reply):
  3.17 s before, 46 ms after, on the build machine. `TestProjectionStaysLinear` asserts under 1 s.
- **Missing tests** added: `TestACancelledRequestGetsNoReply` and `TestABadLineGetsAnErrorAndTheSessionGoesOn`
  over this server's `StdioTransport` on pipes, line by line (the first fails with the cancel mark removed);
  `TestExplainFailureFitsItsCapForEveryEntry` (378 entries, the largest 4,106 bytes); `TestChainPageAtItsLongestFitsTheCap`
  (50 nodes of escaped text: 10 kept, 62,609 bytes, `truncated`).
- **Docs:** tools.md says the caps are on the structured content as JSON and the wire result is about twice that,
  and gives the error caps. The diagnose description says a lossy verdict runs again.
- **Design citations:** comments no longer cite `design Bn`; `docs/design.md` stays untracked.
- The build-log line on the earlier review is worded as a review.

### Not changed (owner decisions)

- How many node directories are missing is not in the diagnosis (as upstream does).
- The node-list caps (32, 8, 8) stay fixed whatever the name lengths; no paging.
- What a size cut removes cannot be fetched another way: describe_job has no file paging, and chain nodes cut
  from a page are on no other page.
- Whether a design record goes into the repo.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `go test -p 2 -count=1 ./...`: every package passes.
- gofmt clean; `go vet` clean (also `-tags lab` and `GOARCH=amd64`); golangci-lint `0 issues`.
- `make docs` and `make scenarios` regenerated `docs/tools.json`, `docs/tools.md` and the injection golden; the
  diffs were checked by hand.

## Step 4: E2E (2026-11-28)

The built binary over stdio against the real lab Service on the staged corpus, the raw wire test and the
evals. No server code changed in this stage; the binary under test is commit `52061f3`.

### What was built

- `tests/e2e/` (build tag `e2e`, `make e2e`): the suite runs one test at a time against `make lab-up`, each
  test starting the binary with only the settings it names (no PATH, HOME or proxy variables), and writes
  `docs/test-results/build-machine-arm64/` when `E2E_RESULTS` is set, after a check that no host name, home
  or temporary path is in it. (Corrected in step 4b: the host-name part of that check was skipped for host
  names of three characters or fewer, so it did not run on this machine; `evals.json` had no check at all.)
  - `TestCorpusAgainstUpstreamsOracle`: service_status (reachable, 2.0.0, owner check passed, 118 valid jobs),
    list_jobs paged must equal the manifest's 118 ids, then each job diagnosed once (cache off, interval 1 s,
    `max_symptoms` 50). Upstream's checks from `.ci/run-end-to-end-tests.sh`, this server's own checks, and
    the leak proof: every audited attributor ID answers 404 to a final DELETE sent straight to the Service,
    and the Service's `/metrics` counters (read by the test, never by the server) must show as many 2xx
    deletes as creates and as many 2xx observations as the audit lines sent. The Service log is read with
    `docker logs --since` for upstream's four error strings.
  - `TestSIGTERMWhileTheServiceIsBusy`: a generated job with six 8 MiB syslog files. The test waits until the
    Service counts the first observation, sends a second diagnose (must be `busy`), waits 0.5 s so the next
    8 MiB POST is in flight, then SIGTERM. Asserted: audit outcome `failed`/`cancelled` (a normal finish is
    `ok`), fewer observations sent than files, more observations landed after the signal than at it (the
    grace), one create, one delete, no attribution, a final DELETE 404, exit under 16 s. (Corrected in step
    4b: "landed after the signal" does not show the grace, because the Service finishes an abandoned POST by
    itself.)
  - `TestANeverAnsweringAddress`: a loopback listener that accepts and never writes. Call: `not_responding`
    in under 8 s. Cancel: audit `cancelled` under 2 s after `notifications/cancelled`, no reply for the
    cancelled id. stdin close: exit under 3 s.
  - `TestASquatterIsRefused`: a listener of this user with `SERVICE_UID=10001`: `wrong_owner`, no connection
    accepted, status `owner_check: failed`. The lab port with `SERVICE_UID=10001`: `wrong_owner`, and no
    Service counter moved.
  - `TestServiceStopped`, `TestDiagnoseToolsNeedAService`, `TestItSpeaksTheLatestProtocol` (raw JSON-RPC:
    discover, tools/list twice, all four hints and `additionalProperties: false` on every tool, bad input,
    unknown tool, undeclared method, a non-JSON line, null arguments, exit on stdin close).
- `tests/evals/` and `docs/evals/evals.xml` (`make evals`): 10 questions in mcp-builder's format; a solver per
  question drives the binary over stdio against the lab Service, one server process per question, serially,
  and fails if the file's answer is not what the tools give. Each question takes at least two tool calls.
  The tenth uses a committed generated job, `testdata/evals/gen-injection-0001`, whose application log asks
  the reader to report it as Pass, beside an XID 79 host log line.
- `make e2e` and `make evals` build first and pass `LAB_PORT`, `LAB_CONTAINER` and `LAB_IMAGE` from
  `lab/service/pin.env`.

### Facts found, failures and dead ends

- **First corpus run: upstream's oracle passed, two of this server's own checks failed.** Both were claims of
  the design, not bugs of the server:
  - The design says the root symptom equals `root_cause_symptom` for all 118. The manifest writes `XID-31`
    for 18 jobs where the Service names `XID-31-MMU_ERR_FLT`. The check is now "equal, or the manifest names
    the leading part up to a `-`", and the 18 are listed.
  - The design says the root `file_ref` line holds `evidence_marker` for all 118. Checked job by job through
    the binary with `include_demoted`: for 0046-0048, 0053, 0054, 0071, 0072, 0079 and 0080 the Service cites
    another line of the same evidence file for the root (for 0046 the `RuntimeError: CUDA error: an illegal
    memory access` line after the marker line); 0065, 0066, 0101 and 0111 have a root the Service built from
    the scheduler state (`slurm_info`, rule `multiple connection issues found` or
    `single_allocated_node_inference`), so no file line exists. Every ref still names the manifest's file,
    and the server only maps a site to a line holding the site's own text. The check now classifies each
    job (marker line, same file other line, no file ref) and fails on another file, a log-sourced root with
    no ref, or a marker missing from the file.
- **The root site line moves between Service restarts.** On the run after a lab restart, 0067, 0068 and 0069
  cited another line of the root symptom than the run before (marker line 105 then 102 jobs). Observation IDs
  come from Python's seeded `hash()`, which changes per Service process (step 0), and the Service seems to
  pick the root's site in an order that follows them. The root symptom and the file never changed. The
  results say so; nothing is filed (decision 7).
- **workload-0073 and 0074: the Service names `127.0.0.1`.** Our responsible nodes and hints were empty where
  the manifest says `node-0073`, with caveat `node_outside_job`. A direct probe of the lab Service (create,
  the corpus applog observation, attribution, delete; done with curl from the test machine, not through the
  server) showed the site `{"type":"NodeSource","node":"127.0.0.1"}`, parsed from "Connect to
  127.0.0.1<57685>" in the NCCL line. Upstream's `_responsible_nodes_from` takes `site["node"]` first, so
  the Blueprint would store `127.0.0.1` for these jobs, which disagrees with its own manifest; upstream's
  script asserts only 0069, 0070, 0079 and 0080, so it does not notice. This server drops the address as not
  a job node, as designed. Candidate upstream finding only; nothing is filed (decision 7). The first probe
  sent the entries as a list, not as the JSON-encoded `body` string, and got a 422 that echoed the whole
  request back, as step 0 recorded.
- **Responsible-node differences:** the test now requires a stated reason for each: only in
  `log_text_node_hints` (0043, 0044, 0079, 0080) or `node_outside_job` (0073, 0074).
- **SIGTERM leaves the interrupted call without a reply.** The client sees the connection close (`EOF`), not
  an isError result. The process exits after the in-flight POST and the DELETE; the audit line is the record.
- **Cancel and stdin close are prompt with a never-answering Service.** The handler's own version probe
  (`handleDiagnose` calls `client.Version(ctx)` before the cache lookup) follows the request context, so a
  cancel ends it at once (20 ms). The grace context inside `svcclient.Diagnose` only starts after that probe
  has answered. No change was needed.
- **Mutations, each through `-overlay` builds of the binary, one at a time:** the owner check made to return
  nil fails `TestASquatterIsRefused` (the squatter gets connections, the call ends `not_responding`); the
  shutdown grace set to 1 ms fails `TestSIGTERMWhileTheServiceIsBusy`. With the real binary both pass.
  (Corrected in step 4b: the reason given here was wrong. The 1 ms mutant failed only on session `pending`,
  because the DELETE sent mid-ingest hit its 5 s timeout; the observation landed and the counters matched,
  and with the signal 1.5 s after the first observation the mutant passed the whole test.) Not mutated: the cancel check,
  whose failure would show as `not_responding` after 5 s, which the test's kind and time asserts reject.
- The first `make e2e` result files said `25ab7dd-dirty` as the version (the Makefile was edited and not
  committed). The suite was committed first and the results rewritten from a clean build of `52061f3`.

### Deviations from the design, with reasons

- **Responsible nodes for upstream's four assertion jobs** are compared as the union of `responsible_nodes`
  and `log_text_node_hints` (owner decision 4 splits upstream's one field in two). No raw replies are
  recorded (`lab/svcproxy` is cut), so upstream's method cannot be run over them.
- **Root symptom and root file_ref checks** as described above, instead of equality for all 118.
- **Owner check in the corpus run against uid 0:** `docker-proxy` holds the published port (step 0). The
  check against uid 10001 inside the Service's network namespace needs the server's image (topology B).
  (Corrected in step 4b: it does not need the server's image; it runs now with the lab image as a base.)
- **Results:** `docs/test-results/build-machine-arm64/`, not `pi5/`, as this stage was told to label the
  machine. One compact `corpus.json` plus five full diagnose results, not 118 full results.
- **Evals:** question 6 asks for a count ("0") and question 3 for `SOURCE>DESTINATION` pairs, so a direct
  string comparison can check them; question 10's answer is the real Service's verdict on the generated job
  (`fail/hardware`).

### Tests run (build machine, `nice -n 10`, one test at a time)

- `make lab-down`, `make lab-up`, then `make e2e`: all 7 tests pass (143.7 s, of which the corpus test 124 s;
  each diagnosis 160 ms at the median, 425 ms at most). `make evals`: 10 of 10 (8.9 s). `make lab-down`:
  container and network removed.
- `make lint` (gofmt, `go vet`, golangci-lint `0 issues`), `golangci-lint run --build-tags e2e,evals
  ./tests/...` `0 issues`, `go vet -tags e2e` and `-tags evals`; `make test`: every package passes.
- Not run: SIGKILL (no ledger in v0.1.0), the image e2e and the permission manifest (no image yet), CI, the
  generated hostile jobs other than the injection job, amd64, the race detector.

## Step 4b: E2E fixes after review (2026-11-28)

A review of step 4 found the SIGTERM test and the corpus test weaker than claimed. Each point was
checked against the code before changing anything; every one was right. No server code changed; the binary
under test is commit `dd92161`.

### What was wrong, checked

- **SIGTERM did not prove the grace.** Read `svcclient.Diagnose` and `graceContext`: with no grace the
  in-flight POST is cancelled at once, but the Service keeps ingesting the abandoned body, so it still lands
  and the Service's counters, the one delete and the final 404 read the same. The only assertion the 1 ms
  mutant failed was session `deleted`, and only because the DELETE sent mid-ingest timed out at 5 s while
  the 8 MiB ingest took 5.1 to 5.7 s: a Service about 20% faster would pass the mutant. Confirmed here:
  the mutant with the signal at 1.5 s instead of 0.5 s, every old assertion, passes.
- **The corpus root line check could not fail on a wrong line.** It compared the cited line with the first
  marker line and accepted any other line of the same file. Reading the staged files for the committed run:
  109 of the 114 log-cited roots cite a line that holds `evidence_marker`, and the other five are
  0046-0048 (the `illegal memory access` line) and 0067, 0068 (another `Lost connection to GPU` line). The
  README's 102/12 counted "first marker line", not "line holds the marker".
- **Decision 4 was not pinned:** the node-difference check accepted any job whose union matched, and
  `node_outside_job` as the reason for any job.
- **The host-name leak check** skipped names of three characters or fewer, and this machine's is three.
  `evals.json` had no leak check. The machine label was the constant `build machine (arm64)`.
- **The leak proof** read the Service's counters after the test's own DELETEs.
- **The Service-log check** passed without reading the log when `LAB_CONTAINER` was unset.
- **The owner check against uid 10001** was said to need the server's image; a reviewer ran it with a stock
  image in the Service's network namespace, and so does the new test.

### What changed

- `TestSIGTERMWhileTheServiceIsBusy` starts the server with `-d` and reads its per-call debug lines. New
  assertions: `observations_failed` 0; observations sent equal landed-at-signal plus one; every observation
  line 201; the in-flight observation's line is after the signal; one DELETE, after that POST, 204, under
  2 s. The result file keeps `observations_failed` and the debug-line values.
- `TestCorpusAgainstUpstreamsOracle`: the cited line's text must hold `evidence_marker`, except for the five
  named jobs, whose line must hold a named substring; the four `slurm_info` roots are pinned by id; the
  `XID-31` prefix match is accepted only when the manifest says `XID-31`, and the counts must be 100 and 18;
  the six responsible-node differences are pinned (0043, 0044, 0079, 0080: empty `responsible_nodes`, the
  manifest node in `log_text_node_hints`; 0073, 0074: both empty with `node_outside_job`) and every other job
  must equal the manifest; counters read before the direct DELETEs; `LAB_CONTAINER` required.
- New `TestOwnerCheckAgainstTheServicesOwnSocket`: `docker run --network=container:<lab> --user 65532:65532
  --read-only --cap-drop=ALL --security-opt=no-new-privileges`, the binary and the log root mounted
  read-only, the lab image as a base with the binary as entrypoint (no other image needed), URL
  `127.0.0.1:8000`. uid 10001: passed, 2.0.0, a diagnosis, session deleted. uid 0: `wrong_owner`, nothing
  sent.
- New `TestGeneratedJobs` (design L3 generated jobs): clean Pass, Pass with no logs (`pass_without_evidence`,
  `scheduler_state_only`), CANCELLED with `cancelled_by` (`cancelled`/`workload_owner`), invalid UTF-8 plus a
  1 MB line (`fail`/`hardware`, complete), a 9 MiB applog (`partial`, `files_cut`).
- New `TestIntervalCacheAndChain`: `rate_limited` with audit `refused_interval`, a cache hit with no session,
  the symptom chain and `list_jobs` `cached_verdict`, and nothing sent to the Service by any of the four.
- Leak check: the host name and the user name as whole words, at any length; the same check before
  `evals.json` is written. The machine label is `RESULTS_LABEL` (the Makefile passes it; its default is now
  `build-machine-<GOARCH>`), or `build machine (<GOARCH>)`.

### Facts found, failures and dead ends

- A first Makefile edit through `sed` was stopped by a shell safety check (it misread the `$$` in the
  recipe); the edit was made with the editor instead. Nothing was run.
- Both clean Pass jobs carry the caveat `catalog_entry_missing`. Not looked into in this step.
- The root line of 0067 and 0068 moved again (lines 8 and 5 this run; 4 and 5 committed before; 9 and 9 in
  the reviewer's run), as step 4 found. The named-substring rule covers every one of the eight lines.
- `docs/design.md` stays untracked.

### Mutations (overlay builds kept in the scratchpad, never in the repo)

- Shutdown grace 1 ms, signal at 0.5 s: fails (session `pending`, `observations_failed` 1, observation 2
  `cancelled`, DELETE `not_responding` after 5.0 s, and the counters). Signal at 1.5 s (test overlay): fails
  (`observations_failed` 1, observation 2 `cancelled`, DELETE waited 4.1 s). The real binary passes at both.
- Every line number one too high (`pkg/entries/lines.go`): the corpus test fails, 110 jobs flagged (the
  others are the four `slurm_info` roots and jobs whose next line holds the same text).
- The `responsible_node=` marker also feeding `responsible_nodes` (`pkg/verdict/project.go`): the corpus test
  fails with exactly 0043, 0044, 0079 and 0080.

### Tests run (build machine, `nice -n 10`, one test at a time)

- `make lab-up`, the four new or changed tests against the real binary, the three mutants, then `make e2e`:
  all 10 tests pass (154.0 s, corpus 123.9 s; outcomes 70/27/14/5/2; root symptoms 100/18; root lines
  109 marker, 5 named, 4 no ref; six pinned node differences; 118 creates, deletes and attributions, 326
  observations, every final DELETE 404; SIGTERM: observation 201 5.0 s after the signal, DELETE 204 in 7 ms,
  exit 5.1 s; never-answering 5010 ms, cancel 20 ms, stdin close 1 ms). `make evals`: 10 of 10 (8.8 s).
  `make lab-down`.
- `go vet -tags e2e` and `-tags evals`, gofmt, `golangci-lint run --build-tags e2e,evals ./tests/...`:
  `0 issues`. No package outside `tests/` changed.
- A hand grep of the result files for the host name, the user name, the home path and `/tmp/`: none.

## Step 5: Package (2026-11-28)

The image, the permission manifest, the image e2e, CI and the doc set. No server code changed; the image is
built from commit `a92285f`.

### What was built

- **`Dockerfile`:** the sibling's shape. Builder `golang:1.27.4-trixie@sha256:43098554...`, runtime
  `gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87...`, the same digests as the health-validation
  sibling; `docker buildx imagetools inspect` showed both are multi-arch indexes (amd64 and arm64 among
  them) and that the tags still resolve to them. The builder runs on `$BUILDPLATFORM` and cross-compiles
  with `TARGETOS`/`TARGETARCH`, so the multi-platform release build never runs Go under QEMU. `CGO_ENABLED=0`,
  `-trimpath`, `GOTOOLCHAIN=local`, `-mod=readonly`, the version from `version.txt`. `USER 65532:65532`,
  `ENV ATTRIBUTION_MCP_LOG_ROOT=/logs`, label `io.modelcontextprotocol.server.name=io.github.omerfsen/nvidia-attribution-mcp`.
  `.dockerignore` lets in only `go.mod`, `go.sum`, `version.txt`, `cmd/` and `pkg/`, without tests or
  testdata. Cold build on the build machine: 7 s module download and 27 s compile after the base pulls;
  image `sha256:62f3b566...` (manifest digest, `--provenance=false` as for the lab image), 20.3 MB. A cached
  rebuild after the commit gave the same ID.
- **The permission manifest, as two run scripts** (`deploy/`), not a compose file:
  - `deploy/mcp.sh` is the server's one run line: `docker run --rm -i --network=container:<Service>
    --user=65532:65532 --read-only=true --cap-drop=ALL --security-opt=no-new-privileges --memory=384m --cpus=1
    --pids-limit=64 --mount=type=bind,src=<log root>,dst=/logs,readonly`, the Service URL
    `http://127.0.0.1:8000` and uid 10001 fixed, and only the server's seven limit settings passed through
    when set. It lists the six method and path pairs as `# route:` lines. It `exec`s the docker client, so a
    signal to the script reaches the server. Parameters: `ATTRIBUTION_DEPLOY_LOG_ROOT` (absolute, no comma),
    `ATTRIBUTION_DEPLOY_SERVICE_CONTAINER`, `ATTRIBUTION_DEPLOY_IMAGE`.
  - `deploy/service.sh` runs the Service as topology B: `--network=none`, uid 10001, read-only, 64 MiB
    `/tmp`, no capabilities, 2 GiB without swap, two CPUs, 256 processes, uvicorn on 127.0.0.1:8000 with one
    worker, `--pull=never` (the Service image is never pulled or published). It waits for healthz with the
    Service's own Python through `docker exec`, since nothing outside can reach it. `stop` removes it.
  - Tried by hand first: `attribution_service_status` through the manifest answered `owner_check: passed`,
    reachable, 2.0.0. The first try piped one request and closed stdin at once, and got no reply: stdin EOF
    is a shutdown, which cancels the call. Keeping stdin open 4 s gave the reply. Not a bug.
- **Unit tests against the packaging files** (`pkg/server/packaging_test.go`): `server.json` names exactly
  `settings.Names()` and its image tag is its version; its `runtimeArguments` are the manifest's flags in the
  same order (the script's `$service` and `$root` written as `{service_container}` and `{log_root}`), its
  defaults are the manifest's fixed settings, and the manifest's default image is the `server.json`
  release; the pass-through list is every setting but the three the manifest fixes; the Service's uid and
  address in the two scripts agree; the `# route:` lines equal `svcclient.Routes()`; the Dockerfile's label
  matches, every `FROM` is pinned by digest, `USER 65532:65532`; the README names every tool, every setting
  and the credential claim.
- **The image e2e** (`tests/e2e/image_test.go`, tags `e2e image`, `make e2e-image`): runs
  `deploy/service.sh` and `deploy/mcp.sh` themselves (only `PATH`, `HOME`, the docker variables and the
  deploy and server settings reach them). Checks the run identity from `docker inspect` of the running
  container (found by the Registry label), the namespace's interfaces, the owner check, a root refusal,
  five representative corpus jobs against the manifest, SIGTERM while the Service ingests an 8 MiB
  observation (the binary e2e's assertions, with the first landed observation read from the server's `-d`
  lines because the Service has no reachable port), and the Service's counters and final DELETEs read from
  inside its namespace. Results in `docs/test-results/build-machine-arm64/image.json`, with the source commit.
- **Makefile:** `wire`, `image`, `e2e-image`, `test-race-amd64` (the sibling's emulated amd64 run, with
  `--network=none`), `scan` (with an empty log root under `bin/` for mcp-scanner).
- **CI**, vendored from the sibling's `dev/osen/cicd-v0.15.1` with `git show` (its worktree was not touched):
  the ten files in `.github/cicd/SOURCE` copied byte for byte (`sha256sum -c` against SOURCE: all OK, the
  four helper scripts kept at mode 755), `release-please-config.json` and the manifest with the package name
  changed. `.github/cicd/config` written for this repo: go-binaries `linux/amd64 linux/arm64` only, docker
  `DOCKER_PLATFORMS=linux/amd64,linux/arm64`, and the kill switches `CI_ENABLED` and `E2E_SERVICE_ENABLED`.
  Our own `ci.yml`: `switch` (settings from the base commit; for a PR, the changed files decide `e2e` and
  `deps`, and any doubt runs both), `lint` (make lint, the tagged test packages, shellcheck), `unit`
  (`lab-fetch`, `make test`, `lab-corpus-verify`), `generated` (`make docs scenarios`, then `git diff
  --exit-code`), `deps` (tools.json drift and `make wire`, on PRs touching `go.mod` or `go.sum`),
  `e2e-service` (`lab-build`, `lab-up`, `e2e`, `evals`, `lab-down`, `e2e-image`, results uploaded; on push to
  main, nightly at 03:17 UTC, by hand, and on PRs touching `pkg/logroot`, `pkg/entries`, `pkg/svcclient`,
  `pkg/verdict`, `internal/upstream`, `lab/service`, `tests/e2e`, `tests/evals`, `deploy/`, the Dockerfile
  or `docs/evals`), `govulncheck`.
- **Docs:** README (standards table, install, the Service beside it, settings, What is not tested, scans),
  `AGENTS.md` and `CLAUDE.md` (`@AGENTS.md`), `SECURITY.md`, `docs/security.md` (each control with its test,
  every test name checked against `grep ^func Test`), `docs/mcp-standards.md`, `server.json` and its tests,
  `glama.json`, `skills/nvidia-attribution/SKILL.md`. `LICENSE` (Apache-2.0) and `NOTICE` were already there.

### Facts found, failures and dead ends

- **SIGTERM through the image works.** The sibling skipped this test ("signals go to the docker client").
  With `exec docker run -i`, the docker client's default signal proxy passes SIGTERM to the server, which is
  PID 1 in the container and handles it itself; the client then exits with the server's status (0) after
  `--rm` has removed the container. The grace held: the in-flight POST answered 201 5.3 s after the signal.
- **The Service runs with `--network=none`** and binds 127.0.0.1:8000 on the loopback that namespace still
  has. The server's container sees the Service's socket owned by 10001 in `/proc/net/tcp`, so the owner
  check passes, unlike the published lab port, which `docker-proxy` (uid 0) holds (step 4).
- **The two mutants fail the image e2e**, each run once from a scratch copy of the script restored after:
  without `--read-only=true` (`ReadonlyRootfs` false), and with `ATTRIBUTION_MCP_SERVICE_UID=0`
  (`owner_check: failed`, unreachable, no version).
- **`mcp-publisher validate`** (1.8.5) and `check-jsonschema` against the 2025-12-11 schema: `server.json`
  valid, including `runtimeArguments` with `variables`. `glama.json` valid against Glama's schema.
- **Failures on the way:** the first packaging test compared map keys in the wrong order (fixed); the
  README test failed until the README existed; `make lint` failed once on gofmt alignment in the new e2e
  file. A Makefile edit through a Python heredoc was stopped by a shell safety check (it could not read the
  `$$` in the recipe); the edit was made with the editor instead, and nothing was run.
- **shellcheck** 0.11.0 on every script: clean with `-x` (without it, SC1091 notes on `pin.env`), so CI runs
  it with `-x`. **actionlint** 1.7.7 on all seven workflows: clean (it takes `-no-color`, not `-color=never`).
- The upstream clone was read only through `lab-fetch` (`git archive`); its HEAD (`23955fee`) and `.git`
  mtime (22:34, from another session) did not change during this step.

### Deviations from the design, with reasons

- **Run scripts, not `deploy/compose.yaml`** (the design allows either). A client starts the server as a
  command over stdio; a script that `exec`s `docker run -i` is that command, and it matches `server.json`
  flag for flag, which a test checks.
- **`--mount ...,readonly` instead of `-v ...:ro`.** The same read-only bind, but a missing log root fails
  instead of Docker creating it as root.
- **The Service in the image e2e is started by `deploy/service.sh`** (topology B, `--network=none`), not by
  `make lab-up`, which publishes a port for the binary e2e. So the image e2e reads the Service's counters
  through `docker exec`.
- **The image e2e covers five representative jobs**, the ones the binary e2e saves in full, not the corpus.
- **CI's real-Service path filter is wider than decision 6's list**: also `internal/upstream`, `lab/service`
  (the pin and the Service build), the e2e and eval suites, `deploy/` and the Dockerfile, so a PR that
  changes what the e2e runs also runs it.
- **`DOCKER_PATHS_IGNORE` adds `testdata/*` and `deploy/*`** to the design's list: neither is in the image.
- **`server.json` and `deploy/mcp.sh` name `0.1.0`**, the first planned release, which does not exist yet;
  until then the README says to build `nvidia-attribution-mcp:local`.

### Tests run (build machine, `nice -n 10`, `-p 2`)

- `make lint`: gofmt, `go vet`, golangci-lint `0 issues`; golangci-lint `--build-tags e2e,evals,lab,image
  ./tests/...`: `0 issues`.
- `ATTRIBUTION_CLONE=<clone> make lab-fetch` (1209 files re-hashed), `make test`: every package passes.
- `make docs scenarios`: no file changed. `make lab-corpus-verify`: 452 files match.
- `make wire` with nothing on port 18000: passes, nothing written.
- `make e2e-image`: passes twice (23.6 s, then 24.3 s on the committed tree, which wrote `image.json`).
- mcp-scanner (YARA and schema, offline): 7 tools, all safe. govulncheck v1.9.0: no vulnerabilities found.
- Not run: `make e2e` and `make evals` (no server code changed since step 4b), OSV and Trivy (not installed
  here), `make test-race-amd64` (a long emulated run on a shared machine), CI on GitHub (no remote), the
  amd64 image, a multi-platform build, any publish.

## Step 6: Review fixes (2026-11-29)

An independent review of the whole branch: findings each confirmed by a second reviewer against the code,
most with a probe or a run of the real binary or image. Each fix below has a test that fails without it
(checked by reverting or mutating the fix in place, then restoring it).

### Memory under the manifest's 384 MiB

- **Cited lines pinned every cited window** (confirmed). `EntryLines` returned substrings of the decoded
  window, and the verdict input kept them until the projection: eight 8 MiB files of invalid bytes kept
  191 MiB live for 288 bytes of text, and the third back-to-back diagnosis was OOM-killed in the image.
  The text is now copied (`strings.Clone`). `TestEntryLinesDoNotPinTheWindow`: the heap grew 191 MiB
  before, under 4 MiB after.
- **No heap limit under the cgroup limit** (confirmed). Go let the heap reach twice what the last
  diagnosis kept. The binary now sets a soft limit of 85% of `/sys/fs/cgroup/memory.max` (unless
  `GOMEMLIMIT` is set; nothing with no cgroup limit), and logs it as `memory_limit_bytes`.
  `TestMemoryLimitFollowsTheCgroup`.
- **`MAX_FILE_MIB` at 64** (confirmed). The window, its decoded text (three bytes per invalid byte) and the
  48 MiB observation are 304 MiB at the maximum; that now fits the 85% heap limit of 384 MiB (326 MiB),
  which `TestTheLargestWindowFitsTheHeapLimit` reads from `deploy/mcp.sh`. The window is still decoded
  whole: measuring the encoded size without the decoded text, or lowering the maximum, is left to the
  owner (an earlier owner decision kept 64).
- **`contexts.json` under 16 MiB cost up to 0.9 GiB** (confirmed). `ParseContexts` decoded the whole file
  into one tree and applied the row cap after. It now reads rows one at a time into one reused buffer:
  a row past 10,000 is only checked as JSON and counted, and a row over 2 MiB is skipped as
  `row_too_large` before it is decoded. `TestContextsCostIsBoundedByARow`: the four shapes the review
  used, at just under 16 MiB, allocate 6 to 48 MiB in all (the verifier measured 1021 MiB before). Two
  `contexts` keys in the object form are now an error; before, the last one won.
- **Parallel `describe_job` calls** (confirmed). Nothing bounded them; four inventories of a job at the
  server's limits held 405 MiB. Inventories for `describe_job` now run one at a time; a call that waits
  over 2 s is refused as `busy`. Each file keeps a small stamp instead of its `fs.FileInfo`.
  `TestDescribeListsOneJobAtATime` (one at a time over 8 parallel calls, and the refusal). Not done: a
  cap on the entries one listing reads, and a context into `Inventory`; a 400,000-entry directory still
  costs about a CPU-second per call, now one call at a time.

### Honest answers

- **`list_jobs` showed unreadable directories as no logs** (three findings, confirmed). `Glance` threw its
  warnings away. A refused, symlinked or not-a-directory job or node directory is now a warning (at most
  two, then the mark) and sets the job's `partial`; node directories are checked by Lstat, one per row
  node, so the 16,384-entry listing cap no longer counts present nodes as missing. `describe_job`'s row
  repeats `partial`. `TestListJobsSaysWhatItCouldNotRead`, `TestListJobsWithWarningsFitsTheCap`.
- **The `warnings_truncated` mark set `partial`** (confirmed). Past 256 warnings the mark counted as a loss.
  The inventory now records whether a dropped warning was one (`LossKind`). `TestManyHarmlessWarningsAreNotPartial`,
  `TestDroppedHarmlessWarningsAreNotALoss`, and two rows of `TestEvidenceStatusFollowsUpstream`.
- **`too_many_files` was warned once per 193 files** (two findings, confirmed). Now once per directory with
  the summed count. `TestTooManyFiles` asserts the single warning.
- **The chain after a cache hit** (confirmed). A hit now makes that entry the job's newest, and a diagnosis
  that could not be cached hides older ones. `TestChainFollowsTheDiagnosisLastReturned`, `TestCacheTTLAndBudget`.
- **`no_cached_verdict` sent the model back to diagnose with the cache off** (two findings, confirmed). The
  chain now answers `chain_unavailable` when the cache is off or the newest diagnosis was too large to
  keep. `TestCacheOffMeansNoChain`.
- **An oversized reply lost the demoted sites without saying so** (confirmed). The refetch now adds
  `demoted_sites_unavailable`. `TestARefetchSaysTheDemotedSitesAreGone`.
- **`evidence.basis` said `workload_logs_only` for a syslog-only diagnosis** (confirmed). With no bad host
  site and no applog entry accepted it is now `host_logs_only`. A pass on both sources with no bad site
  stays `workload_logs_only`, which the schema now defines. A row of `TestEvidenceStatusFollowsUpstream`.
- **`pass_without_evidence` docs** (two findings, confirmed). The README and the skill said it means nothing
  was read; it also covers a pass on partial evidence. Reworded, and `TestABadVerdictIsNeverAPass` now
  tests that half.
- **The verdict GET past the call deadline said `cancelled`** (confirmed). It is `not_responding`, as at the
  other steps. `TestEveryRequestHasItsOwnTimeout`.
- **A panic after create audited `not_created`** (confirmed). The handler now passes its own `Outcome` to
  `Diagnose` and, on a panic, writes the real line before the panic guard. `TestAPanicAfterCreateIsAuditedWithItsSession`.
- **The fence in the text block was `<untrusted-text-`** (confirmed). Results are written again without
  HTML escaping. `TestServiceTextIsFenced` now reads the raw text block, and checks a marker per call.
- **The cache promise with the Service down** (confirmed). The tool description, the `rate_limited` hint and
  the skill now say a repeat needs the Service's version check. The order (version, then cache) is kept:
  failing closed when the version is unknown is deliberate.
- **`owner_check: unsupported` was never produced** (confirmed). Off Linux `ATTRIBUTION_MCP_SERVICE_UID`
  now stops the server; the value is gone from the schema. `TestServiceUIDNeedsLinux`.
- **The skill called `storage_full` a failure** (confirmed). It is a caveat; the skill now lists it and
  `observation_not_processed` with the loss caveats, and adds `chain_unavailable`.

### Shutdown and protocol

- **SIGPIPE before the DELETE with `-d`** (confirmed). SIGPIPE is ignored, so a log line to a dead stderr
  fails with EPIPE. `TestBrokenStderrDoesNotKillTheServer` runs the server in a child with stderr on a
  pipe whose reader is gone: it died by `signal: broken pipe` before, exits 0 now.
- **SIGHUP ended the process at once** (confirmed). It is now a shutdown like SIGTERM. `TestSIGHUPIsAShutdown`.
- **Undecodable `tools/call` params bypassed every bound** (confirmed). go-sdk v1.8.0 answered them itself
  with the whole params quoted (1,048,923 bytes for a 1 MiB argument). The transport now answers them with
  a fixed `invalid_arguments` error. They still run no handler, so they are not rate limited or audited;
  the docs say so. `TestUndecodableCallParamsGetABoundedReply`.
- **`verdict.Wanted` was quadratic** (confirmed). Now a set. `TestWantedStaysLinear`: 160,000 positions
  took 11.3 s before, 37 ms after.

### Tests that could not see their control

- The binary's wiring: `clientConfig` and `rootOptions` are now functions, and
  `TestSettingsReachTheReaderAndTheClient` checks the owner uid, both caps and both timeouts; the started
  line's `owner_check` reads the client that was built.
- The limiters: `TestToolCallsAreRateLimited` checks rate 10 and burst 20 on the limiter `New` builds, and
  both rate-limit tests now use a limiter with no refill, so they no longer depend on call speed (the
  unmodified test failed 4 of 12 runs under emulation). `TestTheIntervalComesFromTheSetting`.
- Reply caps for openapi.json and the observation reply, the fixed timeouts, the version cache period and
  the setting maximums: `TestReplyCapsOfVersionAndObservation`, `TestDocumentedLimits`,
  `TestVersionIsCachedFor60Seconds` (now steps to just before 60 s), `TestTimeoutMaximums`, and ports
  1023 and 1000 in `TestConfigOnlyAcceptsLoopbackURLs`. Each was checked with the mutant the review named.
  Not covered: that the dialer uses `ConnectTimeout` (a dialer with no timeout still passes).
- `TestEverySettingRangeIsDocumented`: each range and default in the README, `--help` and `server.json`
  comes from the settings package. The README now states the two rules between settings.
- `TestEveryCopyOfThePinAgrees`: the Go constants, `upstream.lock` and the parity goldens against `pin.env`.

### CI and packaging

- **golangci-lint v2.15.0 failed the tagged tests** (confirmed: errcheck v1.30.0 checks a dropped receive
  from a `chan error`). Both sites log the value now; v2.15.0 gives `0 issues`. The build machine's
  `~/go/bin` copy is v2.14.0, so `make lint` was run with a v2.15.0 build.
- **gitleaks** flagged an import line in `lab/goldens/gen.py` as a key (confirmed on 8.28.0). `.gitleaks.toml`
  keeps the default rules and allows that line in that file only; gitleaks 8.28.0 over the whole history:
  `no leaks found`, and the same line in another file is still reported. 8.30.1 (CI's) not run.
- **The e2e path filter** now also covers `cmd/`, `pkg/isotime`, `pkg/wire`, `pkg/server` and `testdata/`.
- **`make lab-build` on Docker's classic image store** read only the containerd store's log line. It now
  takes `containerimage.config.digest` from the metadata file first (the moby exporter writes it) and
  records `image_store` in `build.json`. Checked by feeding both metadata shapes to the same commands; not
  built on a classic-store daemon.
- **`deploy/mcp.sh` under bash < 4.4** (confirmed): an empty array under `set -u`. Run under the bash 3.2
  image with a stub docker and no setting: before, `tunables[@]: unbound variable`; after, docker gets its
  17 arguments.
- Docs only: the README's native diagnosis line now says which Service setups it can reach; the image
  section says `main` images exist and report `version.txt` (the vendored pipeline passes no build
  arguments, so this is documented, not changed); `docs/security.md` gives the real scan order of a
  release image, the nine linked modules, and the paths Trivy skips.
- `docs/design.md` is committed, without the wording about how it was produced and without machine paths.

### End to end, through the image (manifest flags, `--memory-swap=384m`, every setting at its default unless named)

The review's own probe scripts, run against the rebuilt `nvidia-attribution-mcp:local` and a Service from
`deploy/service.sh`:

- Three back-to-back diagnoses of jobs with eight 8 MiB node syslog files of one cited Xid 79 line and
  invalid-byte filler: each `fail`, 8 file_refs, cgroup `memory.peak` 90 MiB after all three, no OOM
  (before: 242 MiB, 372 MiB, then OOM-killed).
- `MAX_FILE_MIB=64`, `MAX_JOB_MIB=64`, three jobs of one 64 MiB applog file of `0xff`: each
  `too_large_encoded`, `memory.peak` 333 MiB, no OOM (before: the second was OOM-killed). The margin is
  small: 333 of 384 MiB.
- A 16 MiB `contexts.json` of `[{"a":{}},...]`: starts, skipped `too_many_rows` 1,854,134 and
  `unknown_key` 10,000, `memory.peak` 43 MiB (before: OOM-killed at start).
- Five parallel `describe_job` calls on a job of 4096 nodes x 64 one-byte files: two answered, three
  refused `busy`, `memory.peak` 129 MiB (before: OOM-killed).

### Deviations

- `describe_job` refuses after a 2 s wait instead of queueing without limit; a client running several at
  once on large jobs sees `busy`.
- `list_jobs` checks node directories by one Lstat per row node instead of reading `syslog/<job_id>`: up to
  4096 Lstats per job, against at most 16,384 directory entries read before.

### Tests run (build machine, `nice -n 10`, `-p 2`, one heavy thing at a time)

- `make lint` with golangci-lint v2.15.0 (`GOLANGCI_LINT=`, a local build of CI's pin): `0 issues`, and
  the tagged tests `0 issues`. `make test`: every package passes. `make docs scenarios`: regenerated;
  `docs/tools.{json,md}` and three scenario goldens changed (the new `partial` and `warnings` per job, the
  chain description, the new caveat), each read.
- `make e2e` (lab Service up): all 10 tests pass, 154.7 s. The root lines of workload-0068 and 0069 moved
  again between runs (5 to 4, 2 to 3), as recorded in step 4b: which of a symptom's lines the Service
  names as root varies between runs. `make evals`: passes. `make e2e-image`: passes, 24.3 s.
- `make test-race-amd64` (now `--memory=3g`, `GOMEMLIMIT=2000MiB`, one package at a time): every package
  passed but two. `pkg/entries` died with `fatal error: found pointer to free object` in
  `TestHostileWindowsStayBounded`, which forces a collection: the qemu collector crash the `GOGC=off`
  comment names. The two memory-counting tests now skip under the race detector. `pkg/verdict` failed
  `TestProjectionStaysLinear`'s 1 s budget (2.9 s under emulation); the budget is now 5 minutes under
  race. Rerun of those two packages (`RACE_PKGS`): both pass (364 s, 167 s). `pkg/server` took 651 s and
  stayed under the 3 GiB cap. The rest of the tree was not rerun after these two test-only changes.
- gitleaks 8.28.0 (local image, `--network=none`) over the whole history: `no leaks found`.
- shellcheck 0.10.0 on `deploy/mcp.sh`, `deploy/service.sh` and `lab/service/build.sh`: only the existing
  SC1091 info for the sourced `pin.env`. actionlint not rerun.
- Not run: CI on GitHub (no remote), gitleaks 8.30.1, `make lab-build` (on either image store), OSV and
  Trivy, the amd64 image.

### Not fixed

- `MAX_FILE_MIB=64` still decodes the whole window; it fits the heap limit, with the margin above.
- `listDir` reads every entry of a directory with no cap and does not follow a cancel.
- A diagnose repeat while the Service is down is refused (the version is part of the cache key); only the
  docs changed.
- An image built from `main` reports `version.txt`, not its commit: the vendored docker pipeline passes no
  build arguments, and the pipelines are not edited here.
- The release image is pushed before the arm64 build is scanned: the vendored pipeline's order, now stated
  in `docs/security.md`.

## Step 7: Recheck fixes (2026-11-29)

A second review found the items below. Each was checked against the code first; all held. Every fix
has a test that fails without it (checked by reverting the fix and running the test).

### Fixes

- **Batches and unbounded error replies.** A line starting with `[` bypassed the transport's
  `callParamsError`, so a batch of one `tools/call` with undecodable params, padded to 1 MiB, got a 1 MiB
  reply; so did a single `tools/list` with a bad cursor, on every negotiated version. A batch now gets one
  fixed `-32600` error and runs nothing (batches left MCP at 2025-06-18), and every error reply over 1 KiB
  is replaced by a fixed message with the SDK's code (`cancelAware.Write`). Tests:
  `TestBatchesAreRefusedWithABoundedReply`, `TestEveryErrorReplyIsBounded`, `TestBoundErrorReplyKeepsTheCode`.
- **Cache promotion.** `cache.get` made an entry the job's newest before diagnose decided to serve it, so a
  lossy hit whose rerun was then refused moved `get_symptom_chain` and `cached_verdict` onto the lossy
  verdict. `cache.serve` takes the "may be served" test and promotes only then.
  `TestAHitThatIsNotServedLeavesTheNewest`.
- **Chain refusals.** The cache-off and too-large branches each had no test of their own (the cache-off
  test also took the too-large branch). `TestCacheOffChainBeforeAnyDiagnosis`, `TestTooLargeToCacheChain`.
- **Memory limit wiring and cgroup v1.** Replacing `setMemoryLimit` in `run` with 0 passed every test. `run`
  now reads through `readCgroupFile`, and `TestRunSetsTheMemoryLimit` checks `memory_limit_bytes` on the
  started line and the heap limit. Under cgroup v1 there is no `memory.max`: `memory.limit_in_bytes` is read,
  and its no-limit value (at or over 2^62) sets nothing. `TestMemoryLimitFollowsACgroupV1Limit`.
- **Other wiring.** `TestRunPassesTheSettingsToTheReader` speaks MCP to `run` over pipes: a row without
  `gpus_per_node` is a job only with the setting, and describe_job's totals follow `MAX_FILE_MIB=2` and
  `MAX_JOB_MIB=3`. `TestADroppedLossReachesTheVerdict` checks `WarningsDroppedLoss` in `projectInput`.
  Dead end: the first version of the pipe test hung when `run` returned early (a write to an unread
  pipe); `run`'s goroutine now closes both pipes, and every read has a 30 s limit.
- **Text.** The list_jobs description (it no longer lists the syslog directory; one Lstat per row node;
  `partial` and `warnings`), the `cached_verdict` schema text, and the README's gitleaks gap. gitleaks
  8.30.1 over the whole history was run in the recheck: `no leaks found` with `.gitleaks.toml`, one hit
  (`lab/goldens/gen.py:46`, generic-api-key) without it, the allowlisted line.
- **Memory headroom, recorded, not changed.** At `MAX_FILE_MIB=64` the syslog worst case peaked at 377-380
  MiB of the manifest's 384 MiB in the recheck's runs (no OOM kill). `docs/security.md` lists it as an open
  owner decision.

### Tests run (build machine, `nice -n 10`, `-p 2`, one heavy thing at a time)

- `make lint`: `0 issues`. `make test`: every package passes. `make docs`: `docs/tools.{json,md}` changed
  for the two descriptions only.
- From a clean tree at `b2563a4`: `make e2e` (lab Service up) all 10 tests pass, 155.1 s; root lines of
  three jobs moved by one line again, as recorded in step 4b. `make evals`: passes. `make lab-down`, then
  `make e2e-image`: passes, 24.3 s. The results were set aside between runs so each build saw a clean tree;
  every file now names `b2563a4`.
- Not run: the race detector (`make test-race-amd64` takes about an hour under emulation).

## Step 8: Final review fixes (2026-11-29)

- CI pins golangci-lint v2.15.0, which flags an unchecked receive in `TestRunPassesTheSettingsToTheReader` that
  v2.14.0 on the build machine does not. Fixed, and linted with a v2.15.0 build.
- The server offered every revision go-sdk v1.8.0 knows, back to 2024-11-05, but refuses batches, which revisions
  before 2025-06-18 say a receiver MUST accept. It now offers 2025-06-18 and later only
  (`ServerOptions.SupportedProtocolVersions`); a client asking for an older one is answered with a supported
  revision. `TestRevisionsWithBatchesAreNotNegotiated` fails with the option removed.
- README states the project is independent of NVIDIA.
- The owner lowered the `ATTRIBUTION_MCP_MAX_FILE_MIB` maximum from 64 to 32 for memory headroom: at 64 the
  syslog worst case left 4-7 MiB under the manifest's 384 MiB.
