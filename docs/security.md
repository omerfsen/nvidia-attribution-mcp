# Security

This server lets an LLM read NVIDIA Attribution verdicts for the jobs in one log root. The listing and
catalog tools read `contexts.json`, directory listings and a catalog compiled into the binary. The one
tool that does more, `attribution_diagnose_job`, sends one job's log files to the local Attribution
Service's `/v2` API, gets its verdict, and deletes the session it opened. The server changes no file and
holds no credential, but it reads tenant-written logs, sends them to a service with no authentication,
and returns a blame verdict that decides which node gets drained. So the main questions are how little a
fooled model can make it read or send, how much it can be fooled by what it reads, and whether a verdict
can look cleaner than its evidence.

A control is listed here only if a test enforces it. Tests named `Test...` are unit tests in `pkg/` and
`cmd/`, most over a real MCP session against a recording fake Service. Tests marked (e2e) are in
`tests/e2e` and run the built binary over stdio against the real Attribution Service 2.0.0, built from the
pinned upstream commit, on upstream's synthetic corpus ([results](test-results/build-machine-arm64)).
Tests marked (image) run the server's image through [deploy/mcp.sh](../deploy/mcp.sh), the permission
manifest, beside a Service started by [deploy/service.sh](../deploy/service.sh). See
[Known limits](#known-limits).

## Threat model

| Asset | Worry |
|---|---|
| The log root | A model reads files outside a job's directories, or a planted file (symlink, FIFO, swapped file) makes it read something else or hang |
| Tenant log content | Secrets in logs reach the model's context, or log text steers the model |
| The blame verdict | A tenant writes a line that blames another node, or a verdict with no evidence reads as a pass |
| The Attribution Service | It is unauthenticated and keeps sessions in memory: a model floods it, leaves sessions behind, or a squatter on its port receives the logs |
| Other services | The server is turned into a client of something other than the Service, or logs leave the machine |
| The public image and binaries | A tampered dependency, base image, Action or build |

| Attacker | Path |
|---|---|
| A prompt-injected LLM | Hostile tool arguments, or tools called in a hostile order or very often |
| A tenant whose job wrote the logs | Log lines that carry instructions, fence closers, control characters, or a `responsible_node=` marker |
| Whoever can write the log root | Symlinks, FIFOs, huge or compressed files, a forged `contexts.json` |
| A local process | Listening on the Service's port while the Service is down, and answering with a forged verdict |
| A supply-chain attacker | Dependencies, bases, CI Actions, the registry |

There is no network attacker: the server speaks stdio and has no listener. Its one outbound target is the
configured Service on an exact loopback address.

## Controls

### Reaching the wrong target

| Control | Proved by |
|---|---|
| The Service URL is exactly `http://127.0.0.1:<port>` or `http://[::1]:<port>`, port 1024-65535: never the name `localhost`, a path, a user or a query. Anything else stops the server at start | `TestConfigOnlyAcceptsLoopbackURLs` (ports 1023, 1000 and 65536 refused, 1024 accepted in `TestTimeoutMaximums`), `TestConfigOnlyAcceptsLoopback`, `TestBadValuesStopTheServer` |
| No tool argument names a path, URL, host, node or session; `job` must match `^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$` and be a valid row of `contexts.json`. Hostile values (`../x`, `/etc/passwd`, NUL, fullwidth dots, URLs, 129 characters) reach neither the Service nor the disk | `TestBadArgumentsNeverReachTheServiceOrDisk` |
| A last RoundTripper refuses any request that is not one of the six method and path pairs, to any host but the configured one, with an escaped or doubled path, or with a credential header. Never `/latest`, `/v1` or `/metrics` | `TestClientSendsOnlyTheSixRoutes`, `TestGuardRefusesEverythingElse` |
| The permission manifest lists exactly those six pairs | `TestTheManifestListsTheSixRoutes` |
| Proxy variables are ignored; redirects are refused, not followed | `TestProxySettingsAreIgnored`, `TestRedirectsAreRefused` |
| No `Authorization`, `Cookie` or `Proxy-Authorization` header is ever sent, and the one statement of that ("Credentials: none ...") is the same in the server instructions, `--help` and `docs/tools.md` | `TestNoCredentialHeaders`, `TestTheCredentialClaimLivesInOnePlace`, `TestFlags` |
| With `ATTRIBUTION_MCP_SERVICE_UID` set, the listening socket on the exact address, and any wildcard listener on that port, must belong to that uid before a connection is used; otherwise `wrong_owner` and nothing is sent | `TestOwnerCheck`, `TestWrongOwnerSendsNothing`, `TestSettingsReachTheReaderAndTheClient` (the binary passes the uid to the client it builds), `TestRunReportsTheOwnerCheckOfTheClient`, `TestServiceUIDNeedsLinux`, `TestASquatterIsRefused` (e2e), `TestOwnerCheckAgainstTheServicesOwnSocket` (e2e), `TestImageThroughThePermissionManifest` (image: `owner_check: passed` for the Service's uid 10001; with the manifest's uid changed to 0 it fails, see the build log) |
| In the permission manifest the server's container joins the Service's network namespace, and the Service runs with `--network=none`, so that namespace has a loopback interface and nothing else: logs cannot leave the machine even through a bug | `TestImageThroughThePermissionManifest` (image: `/proc/net/dev` lists `lo` only, docker records `NetworkMode: container:<Service>` and `none`) |

The owner check is optional, and Linux only: elsewhere the setting stops the server, since every call
would otherwise fail as `wrong_owner`. Without it, a local process that takes the Service's port
while the Service is down receives the job's logs and can answer with a forged verdict. The README and the
manifest set it.

### Load on the Service

| Control | Proved by |
|---|---|
| `attribution_diagnose_job` and `attribution_get_symptom_chain` are registered only when a Service URL is set. `readOnlyHint` is false on diagnose, so a client that honours hints asks before each run | `TestDiagnoseToolsNeedAService`, `TestDiagnoseToolsNeedAService` (e2e), `TestEveryToolDeclaresAllFourHints` |
| One diagnosis at a time: a second is refused (`busy`), not queued, and the Service sees one session | `TestSingleFlightRefusesNotQueues`, `TestSIGTERMWhileTheServiceIsBusy` (e2e), `TestImageThroughThePermissionManifest` (image) |
| At most one new diagnosis per `ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS` (default 10); cache hits do not count | `TestTheIntervalComesFromTheSetting` (the limiter `New` builds), `TestDiagnoseInterval`, `TestIntervalCacheAndChain` (e2e) |
| All tool calls share a limit of 10 per second, burst 20, as the spec requires; calls the schema refuses count too, and a refused diagnose still gets its audit line. A `tools/call` whose params do not even decode (a name that is not a string, a `_meta` that is not an object) is answered by the transport with a fixed `invalid_arguments` error before the SDK sees it: no handler runs, so it is neither limited nor audited (stderr gets one warning with its size), and its reply is bounded. A JSON-RPC batch (a line that is an array; batches left MCP at 2025-06-18) gets one fixed `-32600` error and runs nothing. Every other error reply is bounded too: one over 1 KiB, which only the SDK writes (it quotes params another method cannot decode back in full), is replaced by a fixed message with the same code, and stderr gets a warning | `TestToolCallsAreRateLimited` (checks the limiter's rate and burst, not timing), `TestSchemaRefusedCallsAreLimitedAndAudited`, `TestUndecodableCallParamsGetABoundedReply`, `TestBatchesAreRefusedWithABoundedReply`, `TestEveryErrorReplyIsBounded`, `TestBoundErrorReplyKeepsTheCode` |
| `attribution_describe_job` lists one job at a time; a call that cannot get its turn in 2 s is refused as `busy`, so parallel calls on a job at the server's limits cost one inventory's memory | `TestDescribeListsOneJobAtATime` |
| Nothing is retried. Each Service request has its own timeout (connect 3.05 s, requests 60 s, status 5 s, DELETE 5 s) and the whole call a deadline (300 s); the deadline passing at any step, the verdict GET included, is `not_responding` | `TestNoRequestIsSentTwice`, `TestEveryRequestHasItsOwnTimeout`, `TestDocumentedLimits` (the fixed values and the defaults a client gets), `TestSettingsReachTheReaderAndTheClient` (the binary passes the request and call timeouts), `TestTimeoutMaximums`, `TestANeverAnsweringAddress` (e2e) |
| What is sent is bounded: the last 8 MiB of each file, 64 MiB per job, 64 files per directory, 1,000,000 entries and 48 MiB encoded per observation. A cut or skip is reported | `TestHugeFilesAreTailCapped`, `TestJobByteCap`, `TestSettingsReachTheReaderAndTheClient` (the binary passes both caps), `TestRunPassesTheSettingsToTheReader` (run opens the log root with them), `TestTooManyFiles`, `TestEntryCap`, `TestEncodedObservationCap`, `TestHostileWindowsStayBounded` |
| The Service's replies are capped (healthz 4 KiB, openapi.json 1 MiB, create and observation 64 KiB, attribution 16 MiB; an answer over that is fetched once more without the decision graph or the demoted sites, and caveats `decision_graph_unavailable` and `demoted_sites_unavailable` say so) | `TestStatus`, `TestReplyCapsOfVersionAndObservation`, `TestCreateReplyOverItsCapLeavesTheSessionUnknown`, `TestOversizedVerdictIsFetchedWithoutTheGraph`, `TestARefetchSaysTheDemotedSitesAreGone`, `TestDocumentedLimits` |
| The Service's `openapi.json` must say major version 2, else `incompatible_version` and nothing is posted; another 2.x adds caveat `version_skew` | `TestVersionCheck`, `TestVersionIsCachedFor60Seconds` (cached until just before 60 s, fetched again at 60 s), `TestVersionSkewIsACaveat` |

### Sessions left behind

| Control | Proved by |
|---|---|
| Every session the server opens is deleted on every path: success, a failed observation, a lost session, a panic, a cancel, SIGTERM, SIGINT, SIGHUP, and a client that goes away with stderr on a broken pipe (SIGPIPE is ignored, so a log line to it fails with EPIPE instead of ending the process before the DELETE) | `TestSessionIsDeletedOnEveryPath`, `TestPanicStillDeletes`, `TestSIGTERMDeletesTheSessionOnce`, `TestSIGHUPIsAShutdown`, `TestBrokenStderrDoesNotKillTheServer` |
| A panic after the session was created still writes that attempt's audit line with its full attributor ID and what became of the session | `TestAPanicAfterCreateIsAuditedWithItsSession`, `TestUnloggedDiagnoseCallsGetTheRightOutcome` |
| A 409 on create deletes nothing (the returned ID does not prove the session is stale); a 409 on an observation counts as delivered | `TestConflictDeletesNothing`, `TestDuplicateObservationIsDelivered` |
| On cancel or SIGTERM no new POST starts; the one in flight may finish within the grace (10 s for shutdown, 5 s for a cancel) before the DELETE, because a DELETE sent mid-ingest blocks every request in the Service. A DELETE that times out is reported `pending` | `TestCancelWaitsForInFlightIngest`, `TestCancelGraceRunsOutThenDeletes`, `TestShutdownGivesTheLongerGrace`, `TestDeleteTimeoutIsPending`, `TestSIGTERMWhileTheServiceIsBusy` (e2e), `TestImageThroughThePermissionManifest` (image: SIGTERM to the manifest's process reaches the server through the docker client; the in-flight POST answers 201 after the signal, then one DELETE answers 204) |
| Leak proof against the real Service: as many 2xx DELETEs as creates, and every audited ID answers 404 to a final DELETE | `TestCorpusAgainstUpstreamsOracle` (e2e), `TestImageThroughThePermissionManifest` (image) |

A SIGKILL leaves at most one session (single flight) in the Service's memory, which the Service expires
after 24 to 25 hours idle. There is no ledger or startup sweep in v0.1.0 (see
[Left out on purpose](#left-out-on-purpose)). The audit line carries the full attributor ID.

### Hostile files in the log root

| Control | Proved by |
|---|---|
| The root, or `contexts.json`, being group- or world-writable stops the server; `contexts.json` must be valid JSON under 16 MiB, every row strict, an unknown key refuses the row. A writable job directory is a warning | `TestOpenRefusals`, `TestContextsValidation`, `TestTooManyRows`, `TestRowFields`, `TestWritableJobDirectoryIsAWarning`, `TestWritableWarning` |
| What loading `contexts.json` costs is bounded by one row, not by the file: rows are read one at a time, a row past 10,000 is only checked as JSON and counted, and a row over 2 MiB is skipped (`row_too_large`) before it is decoded. Shapes that cost 0.5 to 0.9 GiB to load whole now allocate under 64 MiB in all | `TestContextsCostIsBoundedByARow` |
| Every access goes through one `os.Root`; symlinks (file or directory) are skipped, not followed | `TestLogRootConfinement`, `TestSymlinkedJobDirectoryIsNotFollowed`, `TestSymlinkedTopDirectoryIsNotFollowed`, `TestListingStaysInTheOpenedDirectory` |
| Files are opened `O_NONBLOCK\|O_NOFOLLOW`, and fstat must match the Lstat's device and inode, so a FIFO cannot hang a call and a file swapped after the check is refused | `TestFIFODoesNotHang`, `TestOpenFIFORootDoesNotHang`, `TestDirectorySwappedForFIFOBeforeOpenDoesNotHang`, `TestNodeDirectoryFlippingWithFIFODoesNotHang`, `TestSwapAfterLstatIsRefused`, `TestDirectorySwappedBeforeOpenIsRefused` |
| A file that changed between the inventory and the send is skipped (`files_changed`) | `TestChangedFileIsSkippedAtSend`, `TestGrownFileIsRefused`, `TestUnhashedFileIsRefused` |
| A skipped, cut or unreadable file is never silent: it becomes a `{resource, kind}` warning and sets `partial`. One directory with too many files is one warning, however long its listing. Past 256 warnings the `warnings_truncated` mark alone sets nothing: `partial` holds only when a kept or dropped warning is a loss | `TestASkippedFileIsNeverSilent`, `TestUnreadableFileIsAWarning`, `TestMissingDirectoriesAreCounted`, `TestAFailedCallIsNeverACleanVerdict`, `TestTooManyFiles`, `TestDroppedHarmlessWarningsAreNotALoss`, `TestADroppedLossReachesTheVerdict`, `TestManyHarmlessWarningsAreNotPartial` |
| `attribution_list_jobs` never shows a job directory it could not read (refused, a symlink, not a directory) as a job with no logs: the job has `partial` and up to two warnings | `TestListJobsSaysWhatItCouldNotRead`, `TestListJobsWithWarningsFitsTheCap` |
| The log root is mounted read-only in the manifest, and the server reports a root it could write | `TestImageThroughThePermissionManifest` (image: one bind mount, `RW: false`, `writable_warning: false`) |

### Hostile output

| Control | Proved by |
|---|---|
| No raw log text is returned at all: no excerpt tool, no `line` or `datum` field | `TestServiceTextIsFenced` (the raw datum is never shown), the `injection` scenario in `TestScenarios` |
| Text from the Service (symptom names, `detail`, `reason`, unknown outcomes) is cleaned of control, bidi and zero-width characters, capped, and fenced with a random marker per call; a marker inside the text is replaced. The text block a client hands the model is written without HTML escaping, so the fence reads `<untrusted-text-...>` as the instructions name it, not `\u003cuntrusted-text-...` | `TestServiceTextIsFenced` (the raw text block holds the fence as written, and three calls get three markers), `TestFenceCannotBeClosedFromInside`, `TestCleanStripsControlAndFormatCharacters`, `TestCleanCutsHugeInputAndSaysSo` |
| Errors carry a kind and a next step, never the Service's body (its 422 handler echoes the request, logs included), an address or a path | `TestRawErrorsNeverReturned`, `TestErrorsCarryHintsNotDetail`, `TestSchemaRefusalsAreBoundedWithAKind`, `TestAnUnknownToolGetsAFixedMessage`, `TestUndecodableCallParamsGetABoundedReply` |
| Results fit 64 KiB; a cut says so, and `caveats` and `evidence` are never cut before symptoms | `TestDiagnosisFitsTheCap`, `TestDiagnosisAtTheServersLimitsFitsTheCap`, `TestNeverTrimmedPartFitsWithRoom`, `TestDescribeAtTheServersLimitsFitsTheCap`, `TestChainPageAtItsLongestFitsTheCap`, `TestExplainFailureFitsItsCapForEveryEntry` |
| One shape for nothing: every collection is `[]` when empty, in the raw bytes of every tool; `file_ref` and `catalog` have one shape everywhere | `TestEmptyCollectionsSerializeAsArrays`, `TestFileRefAndCatalogHaveOneShape`, `TestNoKeyHasTwoShapes` |

### A verdict that looks better than it is

| Control | Proved by |
|---|---|
| `responsible_nodes` comes only from NodeSource sites with status `bad` on job nodes. Upstream's `responsible_node=` marker in log text never feeds it; it goes to `log_text_node_hints` (job nodes only), named tenant-written and unverified | `TestResponsibleNodesComeOnlyFromJobNodeSources`, `TestMarkerIsIgnoredForBlame`, `TestCorpusAgainstUpstreamsOracle` (e2e: the four marker jobs and the two `127.0.0.1` jobs pinned) |
| Blame resting on workload logs only is flagged (`blame_from_workload_logs_only`) | `TestBlameFromWorkloadLogsIsFlagged` |
| A pass with no evidence carries `pass_without_evidence` and basis `scheduler_state_only`; a pass on evidence that reached the Service only in part carries `pass_without_evidence` too | `TestABadVerdictIsNeverAPass` (both halves), `TestGeneratedJobs` (e2e) |
| `evidence.basis` never says `workload_logs_only` for a diagnosis that read no workload log: one that read only host logs, with no bad host-log site, is `host_logs_only` | `TestEvidenceStatusFollowsUpstream` |
| A failed or partial step is never a clean verdict: it is `isError`, or `partial` with what was lost | `TestAFailedCallIsNeverACleanVerdict`, `TestALossyVerdictIsDiagnosedAgain` |
| Strict decode: `model_type` must be `AttributionResponseV2`, required fields present, enums outside the pinned API become `unknown` (caveat `unknown_enum`), IDs decode as int64 | `TestDecodeVerdict`, `TestUnknownEnumsAreUnknown`, `TestObservationIDsDecodeAsIntegers`, `TestEnumsMatchThePinnedOpenAPI` |
| One builder, many views: the diagnosis and the symptom chain of the same verdict agree, also after a cache hit on an older diagnosis; a cached verdict that is not served (a lossy one, rerun and then refused or failed) does not move the chain or `cached_verdict` off the diagnosis last returned; with the cache off (before any diagnosis too) or a verdict too large to keep, the chain says `chain_unavailable` and which of the two, instead of sending the model back to diagnose | `TestViewsAgree`, `TestChainFollowsTheDiagnosisLastReturned`, `TestAHitThatIsNotServedLeavesTheNewest`, `TestCacheTTLAndBudget`, `TestCacheOffMeansNoChain`, `TestCacheOffChainBeforeAnyDiagnosis`, `TestTooLargeToCacheChain` |

### Protocol

| Control | Proved by |
|---|---|
| `"arguments": null` does not end the server; a line that is not JSON gets -32700 and the session goes on; a cancelled request gets no reply; only `tools` is advertised; undeclared methods are not found | `TestNullArgumentsBecomeAnEmptyObject`, `TestABadLineGetsAnErrorAndTheSessionGoesOn`, `TestLineErrors`, `TestACancelledRequestGetsNoReply`, `TestCapabilitiesAreOnlyTools`, `TestUndeclaredMethodsAreNotFound`, `TestItSpeaksTheLatestProtocol` (e2e) |
| A panic in a tool is a tool error, not a dead server | `TestAPanicInAToolCallIsAToolError` |

### Identity and the image

| Control | Proved by |
|---|---|
| The server refuses to run as root | `TestImageThroughThePermissionManifest` (image: `--user=0:0` exits with "refusing to run as root") |
| [deploy/mcp.sh](../deploy/mcp.sh) is the one run line, and the image e2e runs it as written: uid 65532, read-only root, `--cap-drop=ALL`, `no-new-privileges`, 384 MiB, one CPU, 64 processes, no devices, the log root as the only mount (read-only), only the manifest's settings in the environment | `TestImageThroughThePermissionManifest` (image, from `docker inspect` of the running container) |
| Under the manifest's 384 MiB the server gives the Go heap a soft limit of 85% of the cgroup's memory limit (cgroup v2's `memory.max`, or cgroup v1's `memory.limit_in_bytes` when there is none, whose "no limit" value sets nothing; unless `GOMEMLIMIT` is set), and reports it as `memory_limit_bytes` on the started line, so the collector runs before the kernel kills the process; a cited log line is a copy, so a diagnosis keeps one decoded window at a time; and the largest window the settings allow (64 MiB, which decodes to up to 192 MiB) plus the 48 MiB observation fits that heap limit | `TestMemoryLimitFollowsTheCgroup`, `TestMemoryLimitFollowsACgroupV1Limit`, `TestRunSetsTheMemoryLimit` (run wires it), `TestEntryLinesDoNotPinTheWindow`, `TestTheLargestWindowFitsTheHeapLimit`; the measured headroom at the largest window is under [Known limits](#known-limits) |
| The manifest runs under bash 3.2 (the macOS `/bin/bash`) with no setting passed through | not a Go test: run under the bash 3.2 image by hand, see the build log |
| `server.json` runs the image with the manifest's flags in the same order, and its defaults are the manifest's fixed settings | `TestServerJSONRunsTheImageLikeTheManifest`, `TestServerJSONNamesEverySetting` |
| The Service's uid in the manifest is the uid `deploy/service.sh` runs it as; the Service runs with `--network=none`, read-only, no capabilities | `TestTheServiceUIDAndAddressAgree`, `TestImageThroughThePermissionManifest` (image) |
| The image is one static binary on distroless (`static-debian13:nonroot`), both bases pinned by digest, the Registry label set | `TestTheImageLabelMatchesServerJSON` |

Run it as the manifest does (until a release is published, build the image with `make image` and set
`ATTRIBUTION_DEPLOY_IMAGE=nvidia-attribution-mcp:local`):

```shell
ATTRIBUTION_DEPLOY_SERVICE_IMAGE=<your Service image> deploy/service.sh
ATTRIBUTION_DEPLOY_LOG_ROOT=/srv/attribution-logs deploy/mcp.sh
```

which runs:

```shell
docker run --rm -i --network=container:attribution-svc --user=65532:65532 --read-only=true \
  --cap-drop=ALL --security-opt=no-new-privileges --memory=384m --cpus=1 --pids-limit=64 \
  --mount=type=bind,src=/srv/attribution-logs,dst=/logs,readonly \
  -e ATTRIBUTION_MCP_SERVICE_URL=http://127.0.0.1:8000 -e ATTRIBUTION_MCP_SERVICE_UID=10001 \
  docker.io/omerfsen/nvidia-attribution-mcp:0.1.0
```

Once released, deploy by digest and check the signature and provenance first:

```shell
cosign verify docker.io/omerfsen/nvidia-attribution-mcp@sha256:<digest> \
  --certificate-identity-regexp '^https://github.com/omerfsen/nvidia-attribution-mcp/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://docker.io/omerfsen/nvidia-attribution-mcp@sha256:<digest> --repo omerfsen/nvidia-attribution-mcp
```

### Supply chain

- Three direct runtime modules: go-sdk v1.8.0, jsonschema-go v0.4.3 and x/time v0.16.0 (testify and yaml v3
  are test-only). With the SDK's own dependencies the binary links nine third-party modules: those three,
  segmentio/asm v1.1.3, segmentio/encoding v0.5.4, yosida95/uritemplate/v3 v3.0.2, x/oauth2 v0.36.0,
  x/sync v0.24.0 and x/sys v0.50.0 (`go version -m`). All are pinned by `go.sum` and built with
  `GOTOOLCHAIN=local` and `-mod=readonly`.
- CI: govulncheck (`ci.yml`), OSV and gitleaks (`security.yml`, with one allowlisted false positive in
  [.gitleaks.toml](../.gitleaks.toml)), Trivy on the dependencies and the image (`docker.yml`, not for a
  change only to the paths it ignores, see the README), each Action pinned by commit. A release image is
  built without cache and signed keyless with cosign, with an SBOM and build provenance. Before the push
  only a build of the runner's platform (amd64) is scanned, and that scan gates the push; the pushed
  images, arm64 included, are a fresh build that is scanned after the push, and a failing scan there
  only skips the signing: the tags already point at the image. Deploy only a signed digest.
- The lab's Service image is built from a SHA-verified upstream fetch (the tree hash is checked by
  re-hashing every file), with its bases pinned by digest. It is never published from this repo.
- `make scan` runs govulncheck, OSV, Trivy (telemetry off) and Cisco `mcp-scanner` by hand.

## Left out on purpose

- **Raw log excerpts and redaction.** No raw log text is returned at all, so there is nothing to redact.
- **A session ledger, startup sweep and pending re-check.** Single flight leaves at most one session per
  SIGKILL, and the Service expires it. `ATTRIBUTION_MCP_STATE_DIR` stops the server with that reason.
- **The Unix socket transport and `SO_PEERCRED`.** Loopback TCP with the owner check is the v0.1.0
  topology; `ATTRIBUTION_MCP_SERVICE_SOCKET` stops the server with that reason.
- **A remote Service.** It has no authentication; supporting one would need auth at an ingress and a
  credential held here.
- **macOS and Windows binaries.** They lack the owner and file-mode checks.
- **health_check and `.jsonl` logs, metrics, `rule_params`, a catalog-regex matcher, session IDs as
  arguments, writing to the Blueprint database.** Not in the pinned Blueprint, a network source, or
  against upstream's client rule (a client converts its own sources and does not re-implement matching).

Re-checked against the 2026-07-28 spec's security considerations: none of these is a MUST.

## Known limits

- Tool annotations are hints: only a client that honours them prompts a human before a diagnosis.
- Fencing lowers the risk from prompt injection but does not remove it; symptom names come from the
  Service's rules, which read tenant logs.
- syslog is partly writable by tenants, and every verdict inherits that.
- A hung NFS read cannot be interrupted.
- The corpus is synthetic, and every corpus job is a failure; the Pass cases are generated jobs.
- CI runs the real-Service e2e and the image e2e on amd64 only. The arm64 image ran on the build machine.
- The race detector cannot run on the build machine's kernel; `make test-race-amd64` runs it under
  emulation (see the build log for its last run), and the go-binaries pipeline runs `go test -race` on
  amd64.
- `attribution_describe_job` still reads every entry of a directory it lists, without a cap and without
  following a cancel: a directory of 400,000 entries costs about a CPU-second per call. One call runs at a
  time and the others are refused after 2 s, so this costs time, not memory.
- **Open owner decision: the memory headroom at `ATTRIBUTION_MCP_MAX_FILE_MIB=64`.** Measured on the build
  machine under the manifest's 384 MiB, the syslog worst case (one 64 MiB window of a syslog file, and four
  such files in one job) peaked at 377-380 MiB of the 384 MiB (`memory.peak`, three runs of five diagnoses
  each); no run was OOM-killed. That is 4-7 MiB of headroom. The default (8 MiB) is far below it. Whether
  to lower the setting's maximum, raise `--memory`, or keep both is the owner's call; the limit is not
  changed here.
