# nvidia-attribution-mcp

An MCP server for NVIDIA Attribution ([`github.com/dsx-ai-factory/attribution`](https://github.com/dsx-ai-factory/attribution)):
an MCP client such as Claude Code can list the GPU jobs in a log root, ask the local Attribution Service
why one of them failed and which node to blame, follow the Service's decision graph, and read the failure
catalog. It is written in Go, as an external client of the Service's stable `/v2` API, the one interface
upstream calls stable; the Blueprint and the library are not.

The server changes no file and has no tool that acts on a node. A diagnosis sends one job's log files to
the Service in a session of its own and deletes that session afterwards. Draining a node or rerunning a
job belongs to the scheduler or to a person.

This is an independent project. It is not made, endorsed or supported by NVIDIA.

## How it works

```text
MCP client --stdio--> nvidia-attribution-mcp --/v2 over loopback TCP--> Attribution Service 2.0.x
                        |  one session per diagnosis:                  upstream image, one worker,
                        |  create, observations, verdict, delete       uid 10001, read-only, no network
                        +--read-only, os.Root--> log root: contexts.json, applog/<job_id>/*, syslog/<job_id>/<node>/*
```

- **The log root** holds `contexts.json` (one row per job: id, times, nodes, state, as upstream's static
  execution contexts), `applog/<job_id>/` and `syslog/<job_id>/<node>/`. The server reads it through one
  `os.Root`, skips symlinks, compressed and special files, and reports every file it skips or cuts.
- **The Service builds the verdict.** The server converts each log file into an observation (its own
  connector, pinned by goldens from upstream's Blueprint functions), sends them, and projects the
  Service's answer into one view. It never re-implements upstream's matching.
- **The blame you can trust is `responsible_nodes`**: bad node sites on job nodes. Upstream's
  `responsible_node=` marker in log text is returned apart, in `log_text_node_hints`, as tenant-written
  and unverified.
- `attribution_diagnose_job` and `attribution_get_symptom_chain` exist only when a Service URL is set.

Pinned to upstream commit `6bbb99c0` (service-app-v2.0.0, blueprint-v0.1.0, attribution-lib-v0.5.0):
applog and syslog only; health_check and `.jsonl` logs wait for the 2.1.0 release.

## Test results

[docs/test-results/build-machine-arm64](docs/test-results/build-machine-arm64) holds real output from the
built binary and the image against the real Attribution Service 2.0.0, built from the pinned upstream
commit, on upstream's synthetic corpus: all 118 outcomes equal upstream's expected outcomes, every root
symptom and file reference checked, no session left behind, SIGTERM while the Service ingests, the owner
check, a never-answering address, generated Pass and cancel jobs, the raw wire, and the image run by the
permission manifest. **The corpus is synthetic, and every job in it fails**; see
[What is not tested](#what-is-not-tested).

[docs/evals/evals.xml](docs/evals/evals.xml) holds 10 questions an operator might ask, each needing several
tool calls, with one checkable answer each. `make evals` works out every answer through the built binary
against the real Service and fails if one is wrong. No model has answered them yet.

## Standards

Each requirement, its status, the test that proves it and the known gaps are in
[docs/mcp-standards.md](docs/mcp-standards.md), with links to check for newer versions.

| Standard | Version |
|---|---|
| [Model Context Protocol](https://modelcontextprotocol.io/specification/latest) | 2026-07-28, through go-sdk v1.8.0. Older revisions are offered back to 2025-06-18 (not tested); earlier ones need JSON-RPC batches, which this server refuses |
| [MCP Registry `server.json`](https://github.com/modelcontextprotocol/registry/blob/main/docs/reference/server-json/generic-server-json.md) | 2025-12-11, valid (`mcp-publisher validate`), not published yet |
| [AGENTS.md](https://agents.md) | [AGENTS.md](AGENTS.md), imported by `CLAUDE.md` |
| [Agent Skills](https://agentskills.io/home) | [skills/nvidia-attribution](skills/nvidia-attribution/SKILL.md) |
| Attribution Service API | `/v2`, major version 2 only; any 2.x other than 2.0.0 adds the caveat `version_skew` |

It has not been run through the official [conformance suite](https://github.com/modelcontextprotocol/conformance),
which only tests HTTP servers. MCP has no standard for written docs, so [docs/tools.md](docs/tools.md) is
generated from the server.

## Tools

| Tool | Reads | What it does |
|---|---|---|
| `attribution_service_status` | the Service's healthz and openapi.json | Whether the Service answers, its API version, the owner check, whether a diagnosis is running or waiting, the cache, the log root's valid and skipped rows |
| `attribution_list_jobs` | `contexts.json` and directory listings | The jobs, 25 per page, by id or end time, filtered by state or node count, with any cached verdict |
| `attribution_describe_job` | `contexts.json`, stat and readdir | What a diagnosis would send: each file, its window, what is skipped and why, the totals against the job cap |
| `attribution_list_failures` | the compiled-in catalog | The 378 catalog entries, 25 per page, filtered by category, owner, severity and operational state |
| `attribution_explain_failure` | the compiled-in catalog | One entry in full: summary, impact, recommended state and remediation steps |
| `attribution_diagnose_job` | one job's log files, sent to the Service | The verdict: `terminal_state`, `sub_domain`, the root symptom with its catalog entry and line, `responsible_nodes`, node pairs, symptoms, evidence, caveats. One at a time; clients confirm each call (`readOnlyHint: false`) |
| `attribution_get_symptom_chain` | the cached diagnosis | The decision graph: the path from the root evidence to the outcome, 50 decision nodes per page |

**Branch on `terminal_state` and `sub_domain`, and read `partial`, `caveats` and `evidence` before
trusting a verdict.** A pass with `pass_without_evidence` is not a healthy job: either there was nothing to
read (`evidence.basis` is `scheduler_state_only`), or the evidence reached the Service only in part
(`evidence.status` is not `complete`). No raw log text is returned: symptom names and the Service's reasons come fenced in
`<untrusted-text-...>` markers, as data.

Every argument is an enum, a bounded integer, or `job`, which must be a row of `contexts.json`. No
argument names a path, a URL, a node or a session. Every tool's inputs, outputs and annotations:
[docs/tools.md](docs/tools.md), generated from `tools/list`, as is the raw [docs/tools.json](docs/tools.json).

Credentials: none. This server holds no credential and sends no Authorization or Cookie header to the Attribution Service.

## Install

There is no release yet. Until there is, build it with Go 1.27.4 or later:

```shell
go install github.com/omerfsen/nvidia-attribution-mcp/cmd/nvidia-attribution-mcp@latest
```

or from a checkout, `make build`, which writes `bin/nvidia-attribution-mcp`.

Once released, each release carries two binaries, with `checksums.txt`, an SBOM and build provenance.
**Linux only:** the socket-owner and file-mode checks need it, so there are no macOS or Windows builds.

| Platform | File |
|---|---|
| Linux, x86-64 | `nvidia-attribution-mcp-linux-amd64` |
| Linux, Arm | `nvidia-attribution-mcp-linux-arm64` |

```shell
FILE=nvidia-attribution-mcp-linux-amd64
BASE=https://github.com/omerfsen/nvidia-attribution-mcp/releases/latest/download
curl -fsSLO "$BASE/$FILE"
curl -fsSL "$BASE/checksums.txt" | grep " $FILE\$" | sha256sum -c -
gh attestation verify "$FILE" --repo omerfsen/nvidia-attribution-mcp
install -m 755 "$FILE" ~/.local/bin/nvidia-attribution-mcp
```

Check it with `nvidia-attribution-mcp --version`, which also prints the pinned Service API and upstream
commit. Run with no flags, it logs one line to stderr and then waits for an MCP client on stdin, so it looks
idle: that is normal, and Ctrl-C stops it. `--help` lists the flags and settings, and `--debug` logs each
call to the Service on stderr (route, status, duration, error kind, never a body). It refuses to run as
root.

**Add it to your client.** For Claude Code, catalog and listing tools only:

```shell
claude mcp add attribution -e ATTRIBUTION_MCP_LOG_ROOT=/srv/attribution-logs -- nvidia-attribution-mcp
```

With diagnosis, against a Service that listens on 127.0.0.1:8000 in this machine's own network namespace,
as uid 10001 (a Service run natively on the host, or in a container with `--network=host --user 10001`).
The Service as [deploy/service.sh](deploy/service.sh) runs it has no network at all, so only the image
through [deploy/mcp.sh](deploy/mcp.sh), which joins its namespace, can reach it; the native binary then
reports `not_running`. `make lab-up` publishes the lab Service through Docker's proxy, which runs as root,
so it fails the owner check (`wrong_owner`) unless `ATTRIBUTION_MCP_SERVICE_UID` is unset:

```shell
claude mcp add attribution -e ATTRIBUTION_MCP_LOG_ROOT=/srv/attribution-logs \
  -e ATTRIBUTION_MCP_SERVICE_URL=http://127.0.0.1:8000 -e ATTRIBUTION_MCP_SERVICE_UID=10001 -- nvidia-attribution-mcp
```

Other clients take the same command and environment in their MCP config:

```json
{ "mcpServers": { "attribution": { "command": "nvidia-attribution-mcp",
  "env": { "ATTRIBUTION_MCP_LOG_ROOT": "/srv/attribution-logs" } } } }
```

**The image and the permission manifest.** `docker.io/omerfsen/nvidia-attribution-mcp` is published for
linux/amd64 and linux/arm64, signed: a release as `X.Y.Z`, `X.Y` and `latest`, and every push to `main`
that changes the code as `main` and `sha-<commit>`. Nothing is published yet. One static binary on
distroless, user 65532, about 20 MB. An image built from `main` reports the release in `version.txt` in
`--version`, `serverInfo` and the status tool (`0.0.0` before the first release), not its commit: the vendored
docker pipeline passes no build arguments. Its `sha-<commit>` tag and `org.opencontainers.image.revision`
label name the commit; the release binaries from a branch build are stamped with the commit instead. Build it locally with `make image` (`nvidia-attribution-mcp:local`). Run it only through
[deploy/mcp.sh](deploy/mcp.sh), the permission manifest, which the image e2e runs as written. It joins the
Service's network namespace, mounts the log root read-only, drops every capability and passes only the
server's own settings:

```shell
claude mcp add attribution -e ATTRIBUTION_DEPLOY_LOG_ROOT=/srv/attribution-logs \
  -e ATTRIBUTION_DEPLOY_IMAGE=nvidia-attribution-mcp:local -- /path/to/deploy/mcp.sh
```

`server.json` gives the Registry the same flags in the same order. The exact `docker run` line and how to
verify a released image are in [docs/security.md](docs/security.md#identity-and-the-image).

**Optional: the skill**, which tells an agent how to read verdicts safely. It holds only instructions:

```shell
gh skill install omerfsen/nvidia-attribution-mcp nvidia-attribution
npx skills add omerfsen/nvidia-attribution-mcp --skill nvidia-attribution
```

## Run the Attribution Service beside it

The Service is not part of this repo and its image is never published from here. `make lab-build` builds it
from the pinned upstream commit, fetched by SHA and re-hashed against its tree, with its bases pinned by
digest. [deploy/service.sh](deploy/service.sh) then runs it as the server expects: no network at all, so it
listens on 127.0.0.1:8000 inside its own namespace and nowhere else, uid 10001, read-only, no capabilities,
one uvicorn worker.

- One worker only: sessions live in the Service's memory, so several workers or a load balancer would lose
  them.
- The Service has no authentication. Set `ATTRIBUTION_MCP_SERVICE_UID` to the uid it runs as, and the server
  checks, on Linux, that the listening socket belongs to that uid before it sends anything.
- Pin the Service to 2.0.x. Another major version is refused (`incompatible_version`); another 2.x works
  with the caveat `version_skew`.
- A session left by a killed server expires in the Service after 24 to 25 hours idle.

## Settings

| Variable | Default | What it does |
|---|---|---|
| `ATTRIBUTION_MCP_LOG_ROOT` | required | The log root: an absolute directory, refused when it or `contexts.json` is group- or world-writable |
| `ATTRIBUTION_MCP_SERVICE_URL` | off | `http://127.0.0.1:<port>` or `http://[::1]:<port>`, port 1024-65535, never a host name. When set, the two diagnose tools are registered |
| `ATTRIBUTION_MCP_SERVICE_UID` | off | The uid that must own the Service's listening socket. Needs `ATTRIBUTION_MCP_SERVICE_URL`, and Linux: elsewhere it stops the server |
| `ATTRIBUTION_MCP_GPUS_PER_NODE` | unset | 1-64, the rank width for rows without `gpus_per_node`; unset, such rows are refused |
| `ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS` | `10` | 1-3600, between new diagnoses; cache hits do not count |
| `ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS` | `60` | 10-600, each Service request; must be shorter than the call timeout |
| `ATTRIBUTION_MCP_CALL_TIMEOUT_SECONDS` | `300` | 30-1800, a whole diagnosis; must be longer than the request timeout |
| `ATTRIBUTION_MCP_MAX_FILE_MIB` | `8` | 1-64, the tail window sent per file; must not be larger than the job total |
| `ATTRIBUTION_MCP_MAX_JOB_MIB` | `64` | 1-512, the total sent per diagnosis; must not be smaller than the file window |
| `ATTRIBUTION_MCP_CACHE_MIB` | `64` | 0-256, the verdict cache; 0 turns it off |

A bad value, a pair of values that breaks one of the rules above (a request timeout of 300 with the
default call timeout of 300, or a job total under the default file window of 8), or an unknown name with
the `ATTRIBUTION_MCP_` prefix, stops the server at start. All tool
calls share a limit of 10 per second, burst 20. A second diagnosis while one runs is refused, not queued.
Nothing is retried.

## What is not tested

- **Real logs.** The corpus is upstream's synthetic sample: 118 jobs of a few lines per file, every one a
  failure. The only Pass and cancelled jobs the real Service has seen are generated ones (two Pass, one
  cancel). Real scale, real hardware and real tenant logs are not tested.
- **Any Service version but 2.0.0**, and the 2.1.0 features (health_check, `.jsonl`).
- **CI itself.** The workflows pass `actionlint`, and each job's make targets have run on the build machine,
  but no workflow has run on GitHub yet: there is no remote.
- **amd64.** Everything ran on the build machine (linux/arm64). CI runs the real-Service e2e and the image
  e2e on amd64; the linux/amd64 binary and image are built there, not run here.
- **The published image and release binaries:** nothing is published yet.
- **SIGKILL.** A killed server leaves its one session to the Service's expiry; not run.
- **The race detector** cannot start on the build machine's kernel (47-bit address space); it runs in CI's
  go-binaries pipeline on amd64 and under emulation with `make test-race-amd64` (about an hour, 3 GiB).
  Under emulation the two tests that count memory skip, because a forced collection crashes the Go
  runtime there; see the build log for the last run.
- **Docker's classic image store.** `make lab-build` reads the image's config digest from either store,
  but it has only been built on the containerd store.
- **Evaluations by a model.** `make evals` checks the answers mechanically.
- **Other MCP clients:** only the Go SDK's client has been used.

## Scans

Every PR and every push to `main` runs govulncheck (`ci.yml`) and OSV and gitleaks (`security.yml`). Trivy
(`docker.yml`, telemetry off) scans the dependencies and the image on a PR, and the image on a push to
`main`, but only when the change touches more than the paths `DOCKER_PATHS_IGNORE` lists in
`.github/cicd/config` (docs, tests, lab, skills, testdata, deploy, Markdown): a change to those alone, such as
`lab/goldens/requirements.txt` or `deploy/mcp.sh`, gets no Trivy run. `make scan` runs govulncheck,
OSV, Trivy and Cisco `mcp-scanner` by hand (the tools must be installed). Run by hand on the build machine on
2026-11-28:

| Scanner | Result |
|---|---|
| Cisco `mcp-scanner` (YARA and schema, offline, all seven tools listed) | 7 tools, all safe |
| govulncheck v1.9.0 | No vulnerabilities found |
| OSV-scanner, Trivy | Not installed on the build machine; they run in CI only |

Every step, failure and dead end is in [docs/build-log.md](docs/build-log.md).

## License

Apache-2.0, like NVIDIA Attribution. [NOTICE](NOTICE) lists the upstream material this repo includes.
