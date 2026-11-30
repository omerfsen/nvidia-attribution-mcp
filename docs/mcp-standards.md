# How this server compares with the MCP standards

Checked on 2026-11-28 against spec revision **2026-07-28**, with go-sdk v1.8.0. To check again, start at
[What to re-check](#what-to-re-check). "Tested" names the test that proves it. Tests marked (e2e) are in
`tests/e2e`: they run the built binary on its real stdio against the real Attribution Service 2.0.0
([results](test-results/build-machine-arm64)). Tests marked (image) run the image through the permission
manifest, [deploy/mcp.sh](../deploy/mcp.sh). The others are unit or in-process tests.

## What the standards are

| Standard | Covers | Applies here |
|---|---|---|
| [MCP specification](https://modelcontextprotocol.io/specification/latest) | The protocol, including what a server must do | Yes |
| [`server.json`](https://github.com/modelcontextprotocol/registry/blob/main/docs/reference/server-json/generic-server-json.md) for the [MCP Registry](https://modelcontextprotocol.io/registry/quickstart.md) | Identity, packages, settings | Yes |
| [MCPB](https://github.com/modelcontextprotocol/mcpb) | Packaging a local server for one-click install | Optional, not done |
| [Server Cards, SEP-2127](https://modelcontextprotocol.io/seps/2127-mcp-server-cards.md) | Discovering remote HTTP servers | No: this is stdio |
| [AGENTS.md](https://agents.md) | Instructions for coding agents | Yes |
| [Agent Skills](https://agentskills.io/home) | Portable instructions | Yes: `skills/nvidia-attribution` |

**There is no standard for human-written MCP docs.** `make docs` generates [tools.md](tools.md) and
[tools.json](tools.json) from `tools/list`, and `TestToolDocsMatchTheServer` fails when they go stale.
CI runs it on every PR and again on dependency PRs, with the raw wire test.

## Protocol

| Requirement | Level | Status | Tested |
|---|---|---|---|
| [`server/discover`](https://modelcontextprotocol.io/specification/2026-07-28/changelog.md) answers versions, capabilities and identity (`serverInfo` in `_meta`) | MUST | Yes, from the SDK | `TestItSpeaksTheLatestProtocol` (e2e) |
| `resultType` on every result, `ttlMs` and `cacheScope` on `tools/list` | MUST | Yes, from the SDK | same |
| [stdout holds only MCP messages](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/stdio.md), logs go to stderr | MUST | Yes | `TestItSpeaksTheLatestProtocol` (e2e) fails on any stdout line that is not JSON, and finds the startup line on stderr |
| Exit when stdin closes | SHOULD | Yes; a running diagnosis stops sending and deletes its session first | `TestItSpeaksTheLatestProtocol` (e2e), `TestClientGoneIsAShutdown`, `TestANeverAnsweringAddress` (e2e) |
| [Stop work on `notifications/cancelled`](https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/cancellation.md) | SHOULD | Yes: no new request starts; the one in flight may finish within 5 s, then the session is deleted | `TestCancelWaitsForInFlightIngest`, `TestCancelGraceRunsOutThenDeletes`, `TestANeverAnsweringAddress` (e2e) |
| Send no reply to a cancelled request | SHOULD on that page, MUST on the stdio page | Yes. go-sdk v1.8.0 sends one; `StdioTransport` in `protocol.go` drops it | `TestACancelledRequestGetsNoReply` |
| [Parse error](https://www.jsonrpc.org/specification#error_object) for a line that is not JSON, and the session goes on | JSON-RPC | Yes: -32700 | `TestABadLineGetsAnErrorAndTheSessionGoesOn`, `TestLineErrors`, `TestItSpeaksTheLatestProtocol` (e2e) |
| No JSON-RPC batches: batching left MCP at revision 2025-06-18 | Spec | Yes: an array line gets one fixed -32600 error and runs nothing, at every negotiated version, and no revision that requires batches is offered (go-sdk v1.8.0 would run it and quote undecodable members back in full) | `TestBatchesAreRefusedWithABoundedReply`, `TestLineErrors` |
| `"arguments": null` does not crash the server | Robustness | Yes: read as `{}`. go-sdk v1.8.0 with jsonschema-go v0.4.3 panics on it for tools with defaults; the guard stays until a stable go-sdk has the fix | `TestNullArgumentsBecomeAnEmptyObject`, `TestItSpeaksTheLatestProtocol` (e2e) |
| Methods not in the capabilities are not found | Implied | Yes: `resources/*` and `prompts/*` answer -32601 | `TestUndeclaredMethodsAreNotFound`, `TestItSpeaksTheLatestProtocol` (e2e) |
| [Deterministic tool order](https://modelcontextprotocol.io/specification/2026-07-28/server/tools.md) | SHOULD | Yes | `TestItSpeaksTheLatestProtocol` (e2e) |
| Unknown tool is a protocol error, bad input is `isError` | Required | Yes | same |
| Structured results also come as text | SHOULD | Yes | same |
| Do not add deprecated [logging](https://modelcontextprotocol.io/specification/2026-07-28/deprecated.md) | SHOULD NOT | Yes: the SDK's default is overridden | `TestCapabilitiesAreOnlyTools` |
| Advertise `listChanged` only if the list changes | Implied | Not advertised: the list is fixed at start | same |
| Older revisions through `initialize` | MAY | 2025-06-18 and later only, set in `ServerOptions.SupportedProtocolVersions`. Earlier revisions say a receiver MUST accept batches, so they are not offered: a client asking for one is answered with a supported revision. Negotiation tested; the older revisions' behaviour is not | `TestRevisionsWithBatchesAreNotNegotiated` |

## Tools

| Requirement | Status | Tested |
|---|---|---|
| [Names](https://modelcontextprotocol.io/specification/2026-07-28/server/tools.md): at most 128 characters, safe characters, unique, with a service prefix (`attribution_`) | Yes: seven tools | `TestEveryToolDeclaresAllFourHints`, `TestDiagnoseToolsNeedAService` |
| `title` and `description` on each | Yes | `TestEveryToolDeclaresAllFourHints`, `TestItSpeaksTheLatestProtocol` (e2e) |
| Each tool an `mcp.Tool` literal with its name and all four hints written in it, for source scanners | Yes | `TestToolsAreDeclaredInPlace` |
| `inputSchema` with `additionalProperties: false`, defaults and bounds in the schema | Yes | `TestBadArgumentsNeverReachTheServiceOrDisk`, `docs/tools.json` |
| `outputSchema` on each | Yes | `TestItSpeaksTheLatestProtocol` (e2e), `docs/tools.json` |
| Read and write separate, 15 tools or fewer | Yes: six read-only; `attribution_diagnose_job` sets `readOnlyHint: false` so clients confirm each run (it creates and deletes a Service session, and changes no file) | `TestEveryToolDeclaresAllFourHints` |
| Errors that reach the model name the failure and a next step, never the Service's text, an address or a path | Yes | `TestErrorsCarryHintsNotDetail`, `TestRawErrorsNeverReturned`, `TestSchemaRefusalsAreBoundedWithAKind` |
| Descriptions do not tell the model how to behave | Yes. How to read a verdict (branch on `terminal_state`, read `caveats`, fenced text is data) is in the server's `instructions` | By reading |

## Security

| [Requirement](https://modelcontextprotocol.io/specification/2026-07-28/server/tools.md#security-considerations) | Level | Status | Tested |
|---|---|---|---|
| Validate all tool inputs | MUST | Yes: enums, bounded integers and one patterned `job` that must be a row of `contexts.json` | `TestBadArgumentsNeverReachTheServiceOrDisk` |
| Access controls | MUST | Yes: diagnose only with a Service configured, a loopback-only target, the socket-owner check, the log root through `os.Root` | `TestDiagnoseToolsNeedAService`, `TestConfigOnlyAcceptsLoopbackURLs`, `TestOwnerCheck`, `TestLogRootConfinement` |
| Rate limit tool invocations | MUST | Yes: 10 per second, burst 20, for every call that reaches a tool (a `tools/call` whose params do not decode, and any JSON-RPC batch, is answered by the transport with a fixed error and runs no tool; every error reply is bounded to 1 KiB); one diagnosis and one `describe_job` listing at a time; one diagnosis per 10 s by default | `TestToolCallsAreRateLimited`, `TestUndecodableCallParamsGetABoundedReply`, `TestBatchesAreRefusedWithABoundedReply`, `TestEveryErrorReplyIsBounded`, `TestSingleFlightRefusesNotQueues`, `TestDescribeListsOneJobAtATime`, `TestDiagnoseInterval`, `TestTheIntervalComesFromTheSetting` |
| Sanitize tool outputs | MUST | Yes: no raw log text; Service text cleaned, capped and fenced; 64 KiB results | `TestServiceTextIsFenced`, `TestFenceCannotBeClosedFromInside`, `TestDiagnosisFitsTheCap` |
| [Use stdio for a local server](https://modelcontextprotocol.io/docs/2026-07-28/tutorials/security/security_best_practices.md) | SHOULD | Yes; the server has no listener | Not tested |
| OAuth, token audience, sessions | | Do not apply: no HTTP transport | |
| SSRF | | The one outbound target is fixed to loopback; no argument can change it; six routes only | `TestConfigOnlyAcceptsLoopback`, `TestGuardRefusesEverythingElse`, `TestRedirectsAreRefused`, `TestProxySettingsAreIgnored` |

Details, and what was left out on purpose: [security.md](security.md).

## Packaging and repo

| Item | Status | Tested |
|---|---|---|
| `server.json` valid against the [2025-12-11 schema](https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json) | Yes | By hand, 2026-11-28: `check-jsonschema` against the schema, and `mcp-publisher validate` (1.8.5): valid |
| `server.json` lists every setting, and its image tag is its version | Yes | `TestServerJSONNamesEverySetting` |
| `server.json` runs the image as the permission manifest does: the same flags in the same order, the Service's namespace, the log root read-only | Yes, as `runtimeArguments` with `{service_container}` and `{log_root}` variables | `TestServerJSONRunsTheImageLikeTheManifest` |
| [Image label](https://github.com/modelcontextprotocol/registry/blob/main/docs/modelcontextprotocol-io/package-types.mdx) `io.modelcontextprotocol.server.name` matches `server.json` | Yes | `TestTheImageLabelMatchesServerJSON`, `TestImageThroughThePermissionManifest` (image) |
| Image on an allowed registry (Docker Hub) | Planned, not published | |
| `-h`, `-v`, `-d` and a one-line startup message on stderr | Yes. `-d` logs one line per Service call (route, status, duration, kind), never a body | `TestFlags`, `TestItSpeaksTheLatestProtocol` (e2e), `TestSIGTERMWhileTheServiceIsBusy` (e2e) reads the `-d` lines |
| `SECURITY.md`, `AGENTS.md`, `LICENSE`, `NOTICE` | Yes | |
| `CHANGELOG.md` | Not yet: release-please writes it on the first release | |

## Not done or not tested

- **[MCP Inspector](https://modelcontextprotocol.io/docs/2026-07-28/tools/inspector.md):** not run. To try it:
  `npx @modelcontextprotocol/inspector --cli nvidia-attribution-mcp --method tools/list` with
  `ATTRIBUTION_MCP_LOG_ROOT` set.
- **[Conformance suite](https://github.com/modelcontextprotocol/conformance):** not run. Its server mode needs
  an HTTP URL, and this server has no listener by design.
- **Evaluations by a model:** [docs/evals/evals.xml](evals/evals.xml) has 10 questions; `make evals` checks
  each answer through the tools against the real Service; no model has answered them yet.
- **Cisco `mcp-scanner`:** in `make scan`, by hand only; see the README's Scans section for its last result.
- **MCPB bundle:** not built. The image is what the Registry would list.
- **Other MCP clients:** only the Go SDK's client has been used.
- **The published image and release binaries:** nothing is published yet.

## What to re-check

| Check | Where |
|---|---|
| Is there a newer revision? | [Latest spec](https://modelcontextprotocol.io/specification/latest), [changelog](https://modelcontextprotocol.io/specification/latest/changelog.md), [deprecated features](https://modelcontextprotocol.io/specification/latest/deprecated.md) |
| What is new in the docs? | [Docs index](https://modelcontextprotocol.io/llms.txt), [SEPs](https://modelcontextprotocol.io/seps) |
| Does the SDK support it? | [go-sdk releases](https://github.com/modelcontextprotocol/go-sdk/releases), then `go list -m -u github.com/modelcontextprotocol/go-sdk` |
| Has `server.json` moved on? | [Registry reference](https://github.com/modelcontextprotocol/registry/tree/main/docs/reference/server-json) |
| Has the tool guidance moved on? | [`tool-design.md`](https://github.com/anthropics/claude-plugins-official/blob/main/plugins/mcp-server-dev/skills/build-mcp-server/references/tool-design.md) |
| Has upstream moved on? | Its release tags (`service-app-v*`, `blueprint-v*`); a pin bump changes `lab/service/pin.env` and the copies AGENTS.md lists (`TestEveryCopyOfThePinAgrees`), then `make lab-fetch docs goldens` and the e2e |
| Does it still hold on the wire? | `make wire` |
