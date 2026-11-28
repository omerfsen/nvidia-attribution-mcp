# Test results: build machine (arm64)

Written by `make e2e` and `make evals`: the built server binary, spoken to over MCP on stdio as a client
would, against the real lab Service. Real output from one run on 2026-11-28; the binary is commit `52061f3`
(`summary.json`).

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
  - every root `file_ref` names the manifest's `evidence_path` file. On 102 jobs it is the line holding
    `evidence_marker`; on 12 it is another line of the same file that the Service cited for the root (the
    server only maps a site to a line whose text holds the site's own `line`). 4 roots (0065, 0066, 0101, 0111)
    are sites the Service built from the scheduler state (`slurm_info`), so there is no file line to cite.
    The 102/12 split moved between runs (105/9 on an earlier run): after a Service restart the Service cited
    another line of the root symptom for 0067, 0068 and 0069. The root symptom and the file did not change;
  - evidence `complete` and the session `deleted` for all 118; 0101 to 0120 all name node-0101;
  - 6 jobs' `responsible_nodes` differ from the manifest, each with its stated reason: 0043, 0044, 0079 and
    0080 name the node only in the tenant-written marker (`log_text_node_hints`); for 0073 and 0074 the
    Service names `127.0.0.1` (from "Connect to 127.0.0.1" in the log text, seen in a direct probe of the
    Service), which is not a job node, so it is dropped with the caveat `node_outside_job`.
- **No session leaks** (`corpus-leaks.json`): 118 audit lines, each `ok` and `deleted`; a final DELETE of
  every audited attributor ID answers 404; the Service's own counters show 118 creates, 118 attributions,
  118 deletes and 326 observations, all 2xx, the same 326 the audit lines count.
- **SIGTERM while the Service is busy** (`sigterm-while-busy.json`): a generated job of six 8 MiB syslog files.
  SIGTERM was sent while the first 8 MiB observation was being ingested. The audit line says `failed` /
  `cancelled` with 2 of 7 observations sent, which a normal finish (`ok`) cannot produce; the observation in
  flight at the signal still completed on the Service (1 landed at the signal, 2 after), no new one started,
  no verdict was asked for, the one session was deleted (a final DELETE answers 404), and the process exited
  5.1 s after the signal. A second diagnose call during the run was refused `busy` and never reached the
  Service (one create). The client got no reply to the interrupted call: the connection closed.
- **An address that never answers** (`never-answering.json`): a loopback listener that accepts and never
  writes. The call ends `not_responding` at the 5 s probe timeout (not the 60 s request timeout); a
  `notifications/cancelled` ends the work 20 ms later (audit `cancelled`) with no reply to the cancelled
  request; closing stdin ends the process 2 ms later.
- **The owner check** (`owner-check.json`): a listener of this user, with the server told the Service runs as
  uid 10001, is refused `wrong_owner` and gets no connection. The lab port is refused for uid 10001 too, with
  no request reaching the Service, because Docker's `docker-proxy` (uid 0) holds the published port.
- **Gate and stopped Service** (`diagnose-tools-gate.json`, `service-stopped.json`): with no Service configured
  only the five read tools are registered; with nothing listening, diagnose answers `not_running` at once.
- **The wire** (`wire.json`): raw JSON-RPC on the binary's stdio: `server/discover` with `resultType`,
  2026-07-28 among the versions, `serverInfo`, capabilities `{"tools":{}}`; `tools/list` with `ttlMs` and
  `cacheScope`, 7 tools in a stable order, each with all four hints, `additionalProperties: false`, an output
  schema and a title; bad input is `isError`; an unknown tool is -32602; an undeclared method -32601; a
  non-JSON line -32700 and the session goes on; null arguments are taken as none; the process exits on stdin
  close.
- **Evals** (`evals.json`): the 10 answers in `docs/evals/evals.xml`, each worked out with the tools through
  the binary against the real Service.

## What these do not prove

- **The corpus is synthetic, and every job in it fails.** There is no Pass, no cancelled job and no
  health_check in it, and its logs are a few lines per file. Real logs, real scale and real hardware are not
  tested.
- **The owner check against the Service itself.** The corpus run checked the port against uid 0, which is
  `docker-proxy`, not the Service. The run line where the server shares the Service's network namespace and
  checks uid 10001 (topology B) needs the server's image, which does not exist yet.
- **The image** (L4), the permission manifest (`deploy/compose.yaml`) and CI were not run: none exists yet.
- **Upstream's responsible-node method over raw replies.** This server never returns a node outside the job,
  so the comparison above is the union of its two fields. Upstream's own method would store `127.0.0.1` for
  0073 and 0074; upstream's script does not assert those jobs.
- **SIGKILL.** Not run: v0.1.0 keeps no ledger, and a killed process leaves its one session to the
  Service's 24-hour expiry.
- **Generated hostile jobs** other than the one injection job of the evals (benign COMPLETED, no logs,
  U+2028, superscript digits, invalid UTF-8, a 1 MB line, a cut file, a job over the job cap): covered only by
  unit tests and scenario goldens, not through the real Service.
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
| `sigterm-while-busy.json`, `never-answering.json`, `owner-check.json`, `service-stopped.json`, `diagnose-tools-gate.json` | the failure paths |
| `wire.json` | the raw protocol checks |
| `evals.json` | the eval answers as the tools gave them |

Rerun: `make lab-up`, `make e2e`, `make evals`, `make lab-down` (about 2.5 minutes on this machine, most of it
the one-second interval between the 118 diagnoses; each diagnosis took 160 ms at the median, 425 ms at most).
