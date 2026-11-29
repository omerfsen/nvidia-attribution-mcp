# AGENTS.md

Guidance for coding agents and people working in this repo. `CLAUDE.md` imports this file, so this is
the only copy. [README.md](README.md) covers using the server; [docs/design.md](docs/design.md) holds the
design, whose part A (the owner's decisions) overrides part B.

## What this repo is

An MCP server, in Go, for NVIDIA Attribution (`github.com/dsx-ai-factory/attribution`, "upstream"
below). It is an external client of the Attribution Service's `/v2` HTTP API, the one interface upstream
calls stable. It never imports upstream's library or Blueprint, and it never re-implements upstream's
matching: the Service builds every verdict (upstream's client rule R2). The pin is commit `6bbb99c0`
(service-app-v2.0.0, blueprint-v0.1.0, attribution-lib-v0.5.0), applog and syslog only.

It changes no file and has no tool that acts on a node, and must not get one: draining a node or rerunning
a job belongs to the scheduler or a person. Seven tools, no more in v0.1.0.

## How it works

```text
MCP client --stdio--> pkg/server --> pkg/logroot --os.Root, read-only--> log root
                      tools, gates,     contexts.json, inventory, windows, hashes
                      limiter, audit --> pkg/entries: our own connector (files to observations)
                          |          --> pkg/svcclient --/v2, loopback TCP--> Attribution Service
                          |              six routes, owner check, session, timeouts
                          |          --> pkg/verdict: decode, Project (one builder, many views)
                          +--> pkg/output: clean, cut, fence      pkg/catalog: the compiled-in catalog
```

| Path | What it holds |
|---|---|
| `cmd/nvidia-attribution-mcp/main.go` | Flags (`-h`, `-v`, `-d`), `usage`, the stderr logger, the root refusal, signals and the shutdown wait |
| `pkg/settings/settings.go` | Every `ATTRIBUTION_MCP_*` setting, its bounds, and the removed ones that stop the server with a reason |
| `pkg/server/server.go` | `Config`, `Instructions`, `CredentialClaim`, the call limiter, `register`, `schemaFor`, errors and the audit of refused calls |
| `pkg/server/tools.go` | The seven tool literals and their schemas (`register`) |
| `pkg/server/diagnose.go` | `attribution_diagnose_job`: single flight, the interval, the cache, the audit line (`logDiagnose`) |
| `pkg/server/jobs.go`, `failures.go`, `render.go`, `cache.go` | The listing tools, the catalog tools, the views and their 64 KiB fitting, the verdict cache |
| `pkg/server/protocol.go` | What goes around the SDK: null arguments, the panic guard, `resources/*` and `prompts/*` not found, `StdioTransport` (parse errors, batches refused, error replies bounded, no reply to a cancelled request) |
| `pkg/logroot/` | `os.Root`, `contexts.json` loading and reload, the safe open, inventory, windows, hashes |
| `pkg/entries/`, `pkg/isotime/` | The connector: applog and syslog entries, Python-compatible `splitlines`, UTF-8 replace, timestamps |
| `pkg/svcclient/` | The `/v2` client: `guard.go` (the six routes), `owner.go`, `session.go` (create, observations, verdict, delete, the grace), `errors.go` (kinds) |
| `pkg/verdict/` | Strict decode, `Project`, the taxonomy rows, evidence status and basis, caveats, file refs, the chain |
| `pkg/wire/` | Request and reply shapes of `/v2` at the pin |
| `pkg/catalog/` | `failures.json` and `enums_gen.go`, both **generated** from the pinned `failures.yml` |
| `pkg/output/` | `Clean`, `Cut`, `Fence` |
| `internal/upstream/upstream.lock` | The pin, its tags, and the blob hash of every ported or embedded upstream file |
| `deploy/mcp.sh`, `deploy/service.sh` | **The permission manifest**: the one way the image runs, and the Service beside it. The image e2e runs both as written |
| `Dockerfile` | Static binary on distroless, bases pinned by digest, the Registry label |
| `server.json`, `glama.json` | The Registry entry (tested against the manifest) and the Glama maintainers |
| `docs/tools.md`, `docs/tools.json` | **Generated:** never edit them by hand |
| `docs/security.md`, `docs/mcp-standards.md` | The threat model with a test per control; the standards with their proof |
| `docs/build-log.md` | Every step, failure and dead end |
| `testdata/scenarios/` | Scenario goldens: a log root, the fake Service's answers, the calls, what they return |
| `testdata/goldens/` | Parity goldens from upstream's own Blueprint functions (`make goldens`) |
| `testdata/lab/` | Upstream's sample corpus, copied unchanged and checked by blob hash |
| `lab/service/` | Fetching the pin by SHA and building the lab Service image (never published) |
| `lab/goldens/` | `gen.py` and its hashed requirements: Python 3.12, in a venv under `lab/` only |
| `tests/e2e/` | The binary (`-tags e2e`) and the image (`-tags 'e2e image'`) against the real Service; `wire_test.go` is the raw protocol test |
| `tests/evals/`, `docs/evals/evals.xml` | The 10 eval questions and the test that checks their answers (`-tags evals`) |
| `docs/test-results/` | What the e2e runs returned, one directory per machine |
| `skills/nvidia-attribution/` | How an agent should use the tools |

## Commands

```shell
make build lint test      # no Service needed; run all three before a PR
make lab-fetch docs       # regenerate the catalog, enums_gen.go, docs/tools.md and docs/tools.json
make scenarios            # rewrite testdata/scenarios/*/expected.json; read the diff
make lab-build lab-up     # build and start the real Service from the pin (run lab-build alone on a small machine)
make e2e evals lab-down   # the binary against it; writes docs/test-results/<label>
make e2e-image            # the image through deploy/service.sh and deploy/mcp.sh (lab-build first, not lab-up)
make wire                 # the raw wire test alone, no Service needed
make test-race-amd64      # the race detector under emulation (3 GiB, one package at a time, about an hour)
make scan                 # govulncheck, OSV, Trivy and mcp-scanner (the tools must be installed)
```

The build machine is shared and small: the Makefile runs Go under `nice -n 10` with `-p 2`. Never run two
heavy builds at once.

## Rules that keep it safe

- **No argument names a path, URL, host, node or session.** Every argument is an enum, a bounded integer, or
  `job` with its pattern, through `schemaFor`, which refuses unknown fields. Add a hostile value to
  `TestBadArgumentsNeverReachTheServiceOrDisk` for any new argument.
- **Write each tool as an `mcp.Tool` literal** in `register` with its name, a title and all four hints
  written in it (`TestToolsAreDeclaredInPlace` reads the source). `register[In, Out]` in `server.go` adds only
  the limiter and the guards.
- **The Service gets only the six routes** in `pkg/svcclient/guard.go`. A new route is a design change: it
  must also go into `deploy/mcp.sh`'s route list (`TestTheManifestListsTheSixRoutes`).
- **The target is fixed:** an exact loopback URL, no proxy, no redirects, no credential header. The one
  credential statement is `CredentialClaim`; do not write a second one.
- **Delete every session on every path.** Keep the deferred DELETE with `context.WithoutCancel`, the grace for
  the in-flight POST, single flight (refuse, never queue) and the interval. Never retry a call to the Service,
  and never delete after a 409 on create.
- **Every diagnose attempt writes one audit line to stderr**, refusals included (`logDiagnose`, and
  `guardCalls` for calls the schema or the limiter refuses).
- **No raw log text in results.** Service text goes through `pkg/output` (cleaned, capped, fenced with a
  marker per call). Errors are a kind and a next step; the detail goes to stderr only.
- **Blame comes only from bad NodeSource sites on job nodes.** The `responsible_node=` marker goes to
  `log_text_node_hints`, never `responsible_nodes`.
- **Never empty, one shape for nothing:** skips and cuts become `{resource, kind}` warnings and `partial`;
  every collection is `[]`, never null (`TestEmptyCollectionsSerializeAsArrays`).
- **One builder, many views:** every view comes from `verdict.Project`; `TestViewsAgree` checks them.
- **stdout belongs to MCP.** Log to stderr.
- **Only claim what a test proves.** `docs/security.md` lists a control only with a test that enforces it.

## How to add things

**A tool.** v0.1.0 has seven, by owner decision; adding one needs the owner. Then: the logic in its package
with a test; an `mcp.Tool` literal in `register` with an `attribution_` name, a title, all four hints, a
description that says what it reads and returns and when to use a sibling; `allTools` in
`pkg/server/server_test.go`; a row in the README's tool table (`TestTheReadmeListsEveryToolAndSetting`);
`make docs`; a scenario if it reads a verdict; `docs/security.md` if it adds a control or a risk.

**A setting.** An `Env...` constant, its `intSetting` and its entry in `known` in `pkg/settings/settings.go`
(a bad value must stop the server); `usage` in `main.go`; the README's settings table; `server.json`
(`TestServerJSONNamesEverySetting`); and, if it is a limit an operator may tune, the pass-through list in
`deploy/mcp.sh` (`TestServerJSONRunsTheImageLikeTheManifest` checks that list).

**A pin bump.** Change `lab/service/pin.env`, then `make lab-fetch docs goldens` (the Python venv first:
`make goldens-setup`), update `internal/upstream/upstream.lock` (its `commit` and `tags` lines and the blobs),
and the Go constants that carry the pin: `catalog.UpstreamCommit` (`pkg/catalog/catalog.go`),
`svcclient.PinnedVersion` (`pkg/svcclient/client.go`, drives `version_skew`) and `upstreamTags`
(`pkg/server/server.go`); `TestEveryCopyOfThePinAgrees` fails until all of them, and the parity goldens'
`testdata/goldens/README.json`, match `pin.env`. Read what moved in every ported file, then rerun the e2e
and evals (they hard-code the Service version 2.0.0) and update the version in the README and
`docs/security.md` if the API moved.

**A run flag in the manifest.** Change `deploy/mcp.sh` and `server.json` together (the test compares them
flag by flag), then `make e2e-image`, which reads the result back from `docker inspect`.

## Commits, PRs and releases

- Conventional Commits with a short one-line subject, normally no body. No AI attribution anywhere.
- One branch and one PR per change, squash-merged once every check passes.
- `feat`, `fix`, `perf`, `security`, `revert` and `deps` cut a release through release-please; `docs`, `ci`,
  `test`, `chore` and `refactor` do not.
- CI: five pipelines vendored from `omerfsen/cicd` v0.15.1 (`release-please`, `pr-title`, `security`, `docker`,
  `go-binaries`; never edit them here, re-run cicd's `install.sh`; `.github/cicd/SOURCE` holds their hashes)
  and this repo's own `ci.yml`: lint, unit, generated files and scenario goldens on every PR; tools.json drift
  and the wire test on dependency PRs; the real-Service e2e, evals and image e2e on main, nightly and on PRs
  that touch `cmd/`, the log reader, the connector (`pkg/entries`, `pkg/isotime`), `pkg/wire`, the Service
  client, the verdict projector, `pkg/server`, the pin, the e2e suites, `testdata/` or the run scripts.
  `ci.yml` pins golangci-lint v2.15.0; run `make lint GOLANGCI_LINT=<that version>` locally. Settings
  and every kill switch (`CI_ENABLED`, `E2E_SERVICE_ENABLED`) are in `.github/cicd/config`, read from the
  base commit.
- After a release, record it in a `docs:` PR: the image digest in the README and `docs/security.md`, the
  version in `server.json` and `deploy/mcp.sh`, and what was verified in `docs/build-log.md`.
- Add what failed and why to `docs/build-log.md`, dead ends included. Say what was not tested.
- Never write a host name, node ID or internal domain in this repo or on GitHub: say "the build machine".
- Upstream is read-only: nothing is filed there without verified results and the owner's OK.
