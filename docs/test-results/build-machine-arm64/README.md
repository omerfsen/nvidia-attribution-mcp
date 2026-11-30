# Test results: build machine (arm64)

Written by `make e2e` and `make evals`: the built server binary, spoken to over MCP on stdio as a client
would, against the real lab Service. Real output from one run on 2026-11-29 from a clean tree; the binary is commit
`b2563a4` (`summary.json`). `image.json` is written by `make e2e-image`, from the image built at the same
commit. Each
file's `machine` field is the run's `RESULTS_LABEL`.

| | |
|---|---|
| Machine | build machine (arm64): Raspberry Pi 5, linux/arm64, 4 cores, shared with other work |
| Service | the pinned upstream Attribution Service 2.0.0 (`6bbb99c0`), one uvicorn worker, uid 10001, read-only root, no capabilities (`make lab-up`) |
| Service image | `nvidia-attribution-mcp-lab/service:2.0.0`, `sha256:818e6ba4...`, built here from the SHA-verified upstream tree; never published |
| Corpus | upstream's static sample corpus at the pin: 118 jobs, 326 log files (`testdata/lab`), rows from `testdata/goldens/corpus-rows.json` |
| Oracle | upstream's `sample-jobs.json`, checked the way upstream's `.ci/run-end-to-end-tests.sh` checks the Blueprint |
| Go | go1.27.4, `GOTOOLCHAIN=local` |

## What these prove

- **The corpus, against upstream's own oracle** (`corpus-oracle.json`). All 118 outcomes equal the manifest
  (70 Fail InfraHW, 27 Fail MultiCategory, 14 Fail InfraSW, 5 Fail User, 2 Fail Undetermined); the
  responsible nodes of the four jobs upstream asserts (0069, 0070, 0079, 0080) match; workload-0004 keeps no
  XID-145 symptom; workload-0069's node pairs equal the manifest's `expected_bad_pairs`; 114 runs name a
  node; the Service log for the run has none of the error strings upstream's script looks for.
  Upstream's responsible nodes are the bad node sites plus the `responsible_node=` marker in log text. This
  server returns the two apart (owner decision 4), so the four assertion jobs are compared as the union of
  `responsible_nodes` and `log_text_node_hints`; 0079 and 0080 match only through the hints.
- **This server's own claims over the same run** (`corpus-ours.json`, `corpus.json`):
  - every root symptom equals the manifest's `root_cause_symptom` (100 jobs), or the manifest writes only its
    leading part (18 jobs: `XID-31` for the Service's `XID-31-MMU_ERR_FLT`);
  - every root `file_ref` names the manifest's `evidence_path` file, and the test reads the cited line's text.
    On 109 jobs that line holds `evidence_marker`. On 5 jobs the Service cites another line, and the test
    names the text that line must hold: 0046, 0047 and 0048 cite the `CUDA error: an illegal memory access
    was encountered` line after the marker line; 0067 and 0068 cite another of the job's eight `Lost
    connection to GPU` lines (lines 8 and 5 in this run, 4 and 5 in an earlier one: which one moves after a
    Service restart). 4 roots (0065, 0066, 0101, 0111) are sites the Service built from the scheduler state
    (`slurm_info`), so there is no file line to cite. Any other job, line or source fails the test; so does a
    root that only the manifest's `XID-31` prefix matches on a job that is not one of the 18 XID-31 jobs, and
    the root symptom counts must be 100 equal and 18 prefix. A build that numbers every line one too high
    fails it (110 jobs flagged);
  - evidence `complete` and the session `deleted` for all 118; 0101 to 0120 all name node-0101;
  - 6 jobs' `responsible_nodes` differ from the manifest, each pinned by the test: 0043, 0044, 0079 and 0080
    have empty `responsible_nodes` and the manifest's node in `log_text_node_hints` (the tenant-written
    marker; owner decision 4); 0073 and 0074 have both empty with the caveat `node_outside_job`, because the
    Service names `127.0.0.1` (from "Connect to 127.0.0.1" in the log text, seen in a direct probe of the
    Service), which is not a job node. Every other job must equal the manifest. A build where the marker also
    feeds `responsible_nodes` fails it (0043, 0044, 0079, 0080 flagged).
- **No session leaks** (`corpus-leaks.json`): 118 audit lines, each `ok` and `deleted`; a final DELETE of
  every audited attributor ID answers 404; the Service's own counters, read before those final DELETEs, show
  118 creates, 118 attributions, 118 deletes and 326 observations, all 2xx, the same 326 the audit lines
  count.
- **SIGTERM while the Service is busy** (`sigterm-while-busy.json`): a generated job of six 8 MiB syslog files,
  the server started with `-d` (one stderr line per Service call: route, status, seconds). SIGTERM was sent
  0.6 s after the first observation landed, while the second 8 MiB observation was being ingested. The audit
  line says `failed` / `cancelled` with 2 of 7 observations sent and `observations_failed` 0, which a normal
  finish (`ok`) cannot produce. What only the shutdown grace produces: the observation in flight at the
  signal answered 201 5.0 s after the signal, and the DELETE went after it and answered 204 in 7 ms. The
  Service finishes an abandoned POST by itself, so its counters (1 landed at the signal, 2 after), the one
  delete and the final 404 would read the same without the grace; with the grace set to 1 ms the test fails
  either way the signal falls (0.5 s or 1.5 s after the first observation): the POST is `cancelled`, the audit
  counts it failed, and the DELETE waits 4 to 5 s inside the Service or times out (`pending`). No new
  observation started, no verdict was asked for, and the process exited 5.1 s after the signal. A second
  diagnose call during the run was refused `busy` and never reached the Service (one create). The client got
  no reply to the interrupted call: the connection closed.
- **An address that never answers** (`never-answering.json`): a loopback listener that accepts and never
  writes. The call ends `not_responding` at the 5 s probe timeout (not the 60 s request timeout); a
  `notifications/cancelled` ends the work 20 ms later (audit `cancelled`) with no reply to the cancelled
  request; closing stdin ends the process 2 ms later.
- **The owner check** (`owner-check.json`): a listener of this user, with the server told the Service runs as
  uid 10001, is refused `wrong_owner` and gets no connection. The lab port is refused for uid 10001 too, with
  no request reaching the Service, because Docker's `docker-proxy` (uid 0) holds the published port.
- **The owner check against the Service's own socket** (`owner-check-service-socket.json`): the static binary
  in a container that shares the lab Service's network namespace (`--network=container:`, uid 65532,
  read-only, no capabilities, the log root mounted read-only, the lab image used only as a base), pointed at
  the Service's own port 8000. Told uid 10001: owner check `passed`, Service 2.0.0, a diagnosis of
  workload-0001 (Fail InfraHW, session deleted), `writable_warning` false. Told uid 0: `wrong_owner`, and no
  Service counter moved.
- **Generated jobs** (`generated-jobs.json`): jobs the corpus lacks, each diagnosed once. COMPLETED with benign
  logs: `Pass`, evidence `complete`, no `pass_without_evidence`. COMPLETED with no logs: `pass` with the caveat
  `pass_without_evidence` and basis `scheduler_state_only`. CANCELLED with `cancelled_by`: `cancelled` /
  `workload_owner`. Invalid UTF-8 and a 1 MB line beside an XID 79 line: `fail` / `hardware`, evidence
  `complete`. A 9 MiB application log: `partial` with `files_cut`. Both Passes also carry
  the caveat `catalog_entry_missing`; whether a clean Pass should is left to a later stage.
- **Interval, cache and chain** (`interval-cache-chain.json`): with a 30 s interval, a second new diagnosis is
  refused `rate_limited` (audit `refused_interval`); a repeat of the first is served from the cache (no
  session, audit `cache_hit`); `attribution_get_symptom_chain` reads the cached diagnosis (3 decision nodes);
  `list_jobs` shows the `cached_verdict`. None of the four sent anything to the Service.
- **Gate and stopped Service** (`diagnose-tools-gate.json`, `service-stopped.json`): with no Service configured
  only the five read tools are registered; with nothing listening, diagnose answers `not_running` at once.
- **The wire** (`wire.json`): raw JSON-RPC on the binary's stdio: `server/discover` with `resultType`,
  2026-07-28 among the versions, `serverInfo`, capabilities `{"tools":{}}`; `tools/list` with `ttlMs` and
  `cacheScope`, 7 tools in a stable order, each with all four hints, `additionalProperties: false`, an output
  schema and a title; bad input is `isError`; an unknown tool is -32602; an undeclared method -32601; a
  non-JSON line -32700 and the session goes on; null arguments are taken as none; the process exits on stdin
  close.
- **The image through the permission manifest** (`image.json`, `make e2e-image`): `deploy/service.sh` started
  a Service container with `--network=none` (uid 10001, read-only, no capabilities, uvicorn on 127.0.0.1:8000
  inside its own namespace), and `deploy/mcp.sh`, run as written, started the server's image
  (`sha256:62f3b566...`, linux/arm64, 20.3 MB) in that namespace. Read back from `docker inspect` of the
  running container: uid 65532, read-only root, `CapDrop: [ALL]`, `no-new-privileges`, 384 MiB, one CPU, 64
  processes, no devices, one bind mount (`/logs`, read-only), `NetworkMode: container:<the Service>`, only
  the image's three variables (`PATH`, `SSL_CERT_FILE`, `ATTRIBUTION_MCP_LOG_ROOT`) and the three the run set in the environment, and the Registry label. The shared namespace has `lo`
  and no other interface. The owner check `passed` for uid 10001; the image refused to run as root. Five
  representative corpus jobs (0001, 0004, 0069, 0079, 0101) gave upstream's expected outcome and root
  symptom, evidence `complete`, the session deleted, and the manifest's responsible nodes (0079's only in
  `log_text_node_hints`; 0069's node pairs equal the manifest's). SIGTERM to the manifest's process (the
  docker client, which passes it on) 0.55 s after the first 8 MiB observation landed: the in-flight
  observation answered 201 5.3 s after the signal, `observations_failed` 0, one DELETE after it answered 204
  in 6 ms, the process exited 0 after 5.6 s, and the container was gone. The Service's counters, read from
  inside its namespace: 6 creates and 6 deletes, and a final DELETE of each audited ID answered 404. Two
  mutants of `deploy/mcp.sh` (no `--read-only`; the Service uid set to 0) each fail the test.
- **Evals** (`evals.json`): the 10 answers in `docs/evals/evals.xml`, each worked out with the tools through
  the binary against the real Service.

## What these do not prove

- **The corpus is synthetic, and every job in it fails.** There is no Pass, no cancelled job and no
  health_check in it, and its logs are a few lines per file; the five generated jobs above are the only Pass
  and cancel the real Service has seen. Real logs, real scale and real hardware are not tested.
- **CI.** The workflows exist and pass `actionlint`, but have not run on GitHub: there is no remote.
- **The image on amd64, and the published image.** Only the arm64 image built here ran; nothing is
  published.
- **Upstream's responsible-node method over raw replies.** This server never returns a node outside the job,
  so the comparison above is the union of its two fields. Upstream's own method would store `127.0.0.1` for
  0073 and 0074; upstream's script does not assert those jobs.
- **SIGKILL.** Not run: v0.1.0 keeps no ledger, and a killed process leaves its one session to the
  Service's 24-hour expiry.
- **Generated hostile jobs** other than those above and the injection job of the evals (U+2028, superscript
  digits, a job over the job cap): covered only by unit tests and scenario goldens, not through the real
  Service.
- **A model.** The evals are solved by a script making the same tool calls, not by a model; they show the
  answers are reachable with the tools, not that a model finds them.
- **amd64**, the race detector (the build machine's address space cannot run it), and any other Service
  version.

## Files

| File | What it holds |
|---|---|
| `summary.json` | server and Service versions, the Service image, the owner uid checked, Go, run time |
| `corpus.json` | one row per corpus job: this server's answer beside the manifest's |
| `corpus-oracle.json` | upstream's checks |
| `corpus-ours.json` | this server's checks, with every difference and its reason |
| `corpus-leaks.json` | the session leak proof |
| `diagnose-workload-*.json` | five full diagnose results from the corpus run (0001, 0004, 0069, 0079, 0101) |
| `sigterm-while-busy.json`, `never-answering.json`, `owner-check.json`, `owner-check-service-socket.json`, `service-stopped.json`, `diagnose-tools-gate.json`, `interval-cache-chain.json` | the failure paths, the owner check and the interval |
| `generated-jobs.json` | the generated jobs the corpus lacks |
| `wire.json` | the raw protocol checks |
| `image.json` | the image through `deploy/service.sh` and `deploy/mcp.sh`: run identity, five jobs, SIGTERM, the counters |
| `evals.json` | the eval answers as the tools gave them |

Rerun: `make lab-up`, `make e2e`, `make evals`, `make lab-down`, then `make e2e-image` (24 s; it starts its
own Service) (about 2.6 minutes on this machine, most of it
the one-second interval between the 118 diagnoses; each diagnosis took 150 ms at the median, 213 ms at most).
