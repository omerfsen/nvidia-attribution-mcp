# Build log

What was built, in order, with each failure, dead end and fix. Newest at the bottom.
The build machine: Raspberry Pi 5 (linux/arm64, 16 KiB-page kernel), 4 cores, about 4.5 GB of memory free,
shared with other sessions. Docker 29.10.1 with buildx 0.39.1, cgroup v2. Go 1.27.4 with `GOTOOLCHAIN=local`.

## Step 0: P0, the lab Service (2026-11-28)

Run first and alone, as the design asks. Nothing else heavy ran on the build machine during the image build
(load average about 1 at the start).

### Fetching upstream by SHA

- **Route used here:** `ATTRIBUTION_CLONE=<clone> make lab-fetch`. `lab/service/fetch.sh` reads the pinned commit
  from the existing read-only clone with `git archive` only (plus `cat-file` and `rev-parse`); nothing in the
  clone is written. `git status` in the clone was clean afterwards, and its branch was unchanged.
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
  - `apt-get install build-essential` is still unpinned (Debian packages by name, as upstream). It is only in the
    builder stage.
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
  `nvidia-attribution-mcp-lab/service:2.0.0`, ID
  `sha256:d412942833695ecaabd8e18b89944cf89ab15e517eb909803d61a624b6d5ff4a`, linux/arm64, 545 MB. It is a local
  image only and is never pushed. `lab/service/.work/build.json` records these values on each build.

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
- **What stays open:** the container can still open connections to listeners on the build machine's own bridge
  gateway address (172.19.0.1 here; a probe got "connection refused" from it, not a timeout). The Service makes no
  outbound calls with `OTEL_*` unset, but this is not `--network=none`. Topology B in the design
  (`--network=container:`) avoids the bridge for the image e2e.
- **Read-only works with no extra mounts:** bytecode was compiled at build time and `HOME=/tmp`. A `docker restart`
  of the read-only container also comes back healthy.

### Smoke test

`make lab-smoke` (`lab/service/smoke.sh`), run three times, all passed:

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
the middle. Peak memory of the container (cgroup `memory.peak`) was 119 to 125 MiB. A first version counted
uvicorn processes by grepping `/proc/*/cmdline` from a shell in the container and counted its own pipeline (4);
it now uses `docker top` and requires exactly 1.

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
- **The 422 body echoes internals:** a create without `job_end_time` returned
  `{"errors":"","body":"JobInfoIncompleteEndTimeError()","message":"Workload validation failed."}`. Error bodies
  must stay out of tool results, as the design says.
- **`job_end_time` is required in practice** at create time, although openapi.json marks it nullable and optional.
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
  file. `make lab-corpus-verify` re-hashes every file with `git hash-object` and also fails on extra files; it
  needs no clone or network. Result: `verify: 452 files in testdata/lab match their upstream blobs at 6bbb99c0...`.
- No `.gitattributes`: the global git ignore on the build machine excludes that file name, and it was not
  force-added. No eol conversion is configured, and `make lab-corpus-verify` would catch a changed blob.
- The license that applies to the corpus is `blueprint/LICENSE` (upstream's AGENTS.md: use the closest LICENSE).
  It has the same blob as the root LICENSE. `NOTICE` names the copied and derived files.
- gitleaks over the repo found 7 generic-api-key hits, all in upstream test fixtures and rule files under the
  ignored `lab/service/.work/src`, none in committed files.

### Other

- `go.mod` only: `module github.com/omerfsen/nvidia-attribution-mcp`, `go 1.27.4`. No Go code yet.
- shellcheck v0.10.0 is clean on every lab script.
- Not done in P0: the design's "workload-0001 diagnoses" check needs the observation builder, so it moves to the
  e2e stage; topology A (`--uds`) is out of v0.1 by owner decision 5; CI for P0 is not written.
