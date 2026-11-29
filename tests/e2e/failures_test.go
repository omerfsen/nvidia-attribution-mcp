// Copyright (c) 2026, Omer Sen.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	busyJob   = "busy-0001"
	busyNodes = 6
	// Each node's syslog file is the default 8 MiB window, so every observation is a large
	// ingest for the Service.
	busyFileBytes = 8 << 20
)

// busyRoot is a log root with one generated job whose syslog files are large enough that
// the Service spends seconds on each observation.
func busyRoot(t *testing.T) string {
	t.Helper()

	nodes := []string{}
	for i := range busyNodes {
		nodes = append(nodes, fmt.Sprintf("node-b%02d", i+1))
	}

	root := stageRoot(t, false, row{
		"id": busyJob, "start_time": "2026-08-06T00:00:00+00:00", "end_time": "2026-08-06T23:59:59+00:00",
		"nodes": nodes, "state": "FAILED", "gpus_per_node": 8,
	})

	for _, node := range nodes {
		var data bytes.Buffer

		for i := 0; data.Len() < busyFileBytes; i++ {
			_, _ = fmt.Fprintf(&data, "2026-08-06T%02d:%02d:%02d+00:00 %s kernel: sample benign line %07d, nothing failed here\n",
				(i/3600)%24, (i/60)%60, i%60, node, i)
		}

		writeFile(t, root, "syslog/"+busyJob+"/"+node+"/syslog.log", data.Bytes()[:busyFileBytes])
	}

	writeFile(t, root, "applog/"+busyJob+"/application.log", []byte("step 1\nstep 2\n"))

	return root
}

// SIGTERM while the Service is ingesting a large observation. A normal finish also leaves
// the session deleted, and the Service finishes an abandoned POST by itself, so neither the
// final 404 nor the Service's counters can tell the grace apart from no grace. What only the
// grace produces is in the server's own record (-d writes one line per Service call): the
// POST in flight at the signal answers 201 after the signal, the audit counts no failed
// observation, and the DELETE goes after that POST and answers 204 at once, because no
// ingest is left for it to wait behind. Without the grace the POST is cancelled (the audit
// counts it failed) and the DELETE waits inside the Service or times out (session pending).
// It also checks the second call is refused, not queued, while the first runs.
func TestSIGTERMWhileTheServiceIsBusy(t *testing.T) {
	root := busyRoot(t)
	before := readMetrics(t)

	var stderr safeBuffer

	command := serverCommand(t, root, withService(t, nil))
	command.Args = append(command.Args, "-d")
	command.Stderr = &stderr
	session := connect(t, command)

	results := make(chan *mcp.CallToolResult, 1)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()

		result, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "attribution_diagnose_job", Arguments: map[string]any{"job": busyJob},
		})
		if err != nil {
			result = &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
		}

		results <- result
	}()

	// Wait for the first observation to land, so the next one is the Service's current work.
	deadline := time.Now().Add(2 * time.Minute)
	firstDone := time.Time{}

	for time.Now().Before(deadline) {
		if readMetrics(t).since(before, observations) >= 1 {
			firstDone = time.Now()
			break
		}

		time.Sleep(50 * time.Millisecond)
	}

	require.False(t, firstDone.IsZero(), "no observation landed")

	second, _ := call(t, session, "attribution_diagnose_job", map[string]any{"job": busyJob})
	require.True(t, second.IsError)
	assert.True(t, strings.HasPrefix(message(second), "busy: "), message(second))

	// Long enough for the client to read and post the next 8 MiB window, well short of the
	// seconds the Service takes to ingest it.
	time.Sleep(500 * time.Millisecond)

	atSignal := readMetrics(t)
	landedAtSignal := atSignal.since(before, observations)
	signalled := time.Now()

	require.NoError(t, command.Process.Signal(syscall.SIGTERM))
	require.NoError(t, waitForExit(command, 20*time.Second))

	exited := time.Since(signalled)
	result := <-results

	lines := waitForAudit(t, &stderr, 2, 5*time.Second)
	after := readMetrics(t)

	var run audit

	for _, a := range lines {
		if a.Outcome != "refused_busy" {
			run = a
		}
	}

	// The server's own record of its Service calls, from -d.
	var posts []serviceCall

	deleteCall := serviceCall{}
	deleteAfterPosts := true

	for _, c := range serviceCalls(t, stderr.String()) {
		switch c.Route {
		case "POST /v2/attributor/{att_id}/observation":
			posts = append(posts, c)
			deleteAfterPosts = deleteAfterPosts && deleteCall.Route == ""
		case "DELETE /v2/attributor/{att_id}":
			require.Empty(t, deleteCall.Route, "one DELETE")
			deleteCall = c
		}
	}

	require.NotEmpty(t, posts)
	inFlight := posts[len(posts)-1]
	deleteAt := deleteCall.Time

	assert.Equal(t, "refused_busy", lines[0].Outcome, "the second call was refused while the first ran")
	assert.Equal(t, "failed", run.Outcome, "a normal finish would be ok")
	assert.Equal(t, "cancelled", run.Kind)
	assert.Equal(t, "deleted", run.Session)
	assert.Less(t, run.Sent, busyNodes+1, "sending stopped before the last file")
	assert.Equal(t, landedAtSignal+1, run.Sent, "one observation was in flight at the signal, and no new one started")
	assert.Equal(t, 0, run.Failed, "the in-flight observation was not abandoned (the grace)")

	assert.Len(t, posts, run.Sent, "one debug line per observation sent")
	for i, p := range posts {
		assert.Equal(t, 201, p.Status, "observation %d: %+v", i+1, p)
	}

	assert.True(t, inFlight.Time.After(signalled), "the in-flight observation answered after the signal (the grace): %s, signal %s",
		inFlight.Time.Format(time.RFC3339Nano), signalled.Format(time.RFC3339Nano))
	assert.True(t, deleteAfterPosts && !deleteAt.Before(inFlight.Time), "the DELETE went after the in-flight POST")
	assert.Equal(t, 204, deleteCall.Status, "the DELETE answered: %+v", deleteCall)
	assert.Less(t, deleteCall.Seconds, 2.0, "the DELETE did not wait behind an ingest")

	landed := after.since(before, observations)
	assert.Greater(t, landed, landedAtSignal, "an observation in flight at the signal completed")
	assert.Equal(t, run.Sent, landed+after.since(before, "POST /v2/attributor/{att_id}/observation 5xx")+
		after.since(before, "POST /v2/attributor/{att_id}/observation 4xx"), "every observation sent reached the Service")
	assert.Equal(t, 1, after.since(before, creates), "one create: the second call was refused, not queued")
	assert.Equal(t, 1, after.since(before, deletes), "the session was deleted")
	assert.Equal(t, 0, after.since(before, attributions), "no verdict was asked for")
	assert.Equal(t, 404, deleteStatus(t, run.AttributorID), "a final DELETE finds nothing")
	assert.Less(t, exited, 16*time.Second, "the process waits at most the grace plus the DELETE")

	save(t, "sigterm-while-busy", "SIGTERM while the Service ingested an 8 MiB observation: the observation in "+
		"flight at the signal answered 201 after it (the shutdown grace; the audit counts no failed observation), "+
		"no new one started, the DELETE went after that POST and answered 204, and the process exited.", map[string]any{
		"job":         map[string]any{"nodes": busyNodes, "syslog_bytes_per_node": busyFileBytes},
		"second_call": map[string]any{"is_error": second.IsError, "message": message(second)},
		"audit": map[string]any{
			"outcome": run.Outcome, "kind": run.Kind, "session": run.Session, "observations_sent": run.Sent,
			"observations_failed": run.Failed, "bytes_sent": run.BytesSent, "duration_ms": run.DurationMS,
			"attributor_id_present": run.AttributorID != "",
		},
		"server_debug_log": map[string]any{
			"observation_statuses":                  statuses(posts),
			"in_flight_observation_seconds":         inFlight.Seconds,
			"in_flight_observation_after_signal_ms": inFlight.Time.Sub(signalled).Milliseconds(),
			"delete_status":                         deleteCall.Status,
			"delete_seconds":                        deleteCall.Seconds,
			"delete_after_in_flight_observation_ms": deleteAt.Sub(inFlight.Time).Milliseconds(),
		},
		"service": map[string]any{
			"observations_landed_at_signal": landedAtSignal, "observations_landed_after": landed,
			"creates": after.since(before, creates), "deletes": after.since(before, deletes),
			"attributions": after.since(before, attributions), "final_delete_status": 404,
		},
		"signal_after_first_observation_ms": signalled.Sub(firstDone).Milliseconds(),
		"exit_after_signal_ms":              exited.Milliseconds(),
		"call_result":                       map[string]any{"is_error": result.IsError, "message": message(result)},
	})
}

func statuses(calls []serviceCall) []int {
	out := []int{}
	for _, c := range calls {
		out = append(out, c.Status)
	}

	return out
}

// An address that accepts connections and never answers: the call ends at its own probe
// timeout, a cancel ends the work, and closing stdin ends the process, each well before the
// request and call timeouts.
func TestANeverAnsweringAddress(t *testing.T) {
	root := stageRoot(t, true)
	port, accepted := silentListener(t)
	settings := map[string]string{
		"ATTRIBUTION_MCP_SERVICE_URL": "http://127.0.0.1:" + port, "ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS": "1",
	}
	saved := map[string]any{}

	t.Run("call", func(t *testing.T) {
		session := connect(t, serverCommand(t, root, settings))

		result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})
		require.True(t, result.IsError)
		assert.True(t, strings.HasPrefix(message(result), "not_responding: "), message(result))
		assert.Less(t, took, 8*time.Second, "the 5 s probe timeout, not the 60 s request timeout")

		status, statusTook := call(t, session, "attribution_service_status", nil)
		service := asMap(t, status)["service"].(map[string]any)
		assert.Equal(t, false, service["reachable"])
		assert.Equal(t, "not_responding", service["error_kind"])
		assert.Less(t, statusTook, 12*time.Second)

		saved["call"] = record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0001"}, result, took)
		saved["status"] = record(t, "attribution_service_status", map[string]any{}, status, statusTook)
	})

	t.Run("cancel", func(t *testing.T) {
		var stderr safeBuffer

		command := serverCommand(t, root, settings)
		command.Stderr = &stderr
		raw := startRaw(t, command)

		raw.send(t, 1, "tools/call", map[string]any{"name": "attribution_diagnose_job", "arguments": map[string]any{"job": "workload-0001"}})
		time.Sleep(time.Second)
		require.Empty(t, audits(t, stderr.String()), "the call must still be running when the cancel goes")

		cancelled := time.Now()
		raw.cancel(t, 1)
		line := waitForAudit(t, &stderr, 1, 10*time.Second)[0]
		took := time.Since(cancelled)

		assert.Equal(t, "failed", line.Outcome)
		assert.Equal(t, "cancelled", line.Kind, "the cancel ended it, not the probe timeout")
		assert.Less(t, took, 2*time.Second)

		// No reply for the cancelled request: the next one is the first answered.
		raw.send(t, 2, "tools/list", map[string]any{})
		assert.Contains(t, resultOf(t, raw.reply(t, 2)), "tools")

		saved["cancel"] = map[string]any{"audit": line, "cancel_to_audit_ms": took.Milliseconds(), "reply_to_cancelled_request": false}
	})

	t.Run("stdin_close", func(t *testing.T) {
		var stderr safeBuffer

		command := serverCommand(t, root, settings)
		command.Stderr = &stderr
		raw := startRaw(t, command)

		raw.send(t, 1, "tools/call", map[string]any{"name": "attribution_diagnose_job", "arguments": map[string]any{"job": "workload-0001"}})
		time.Sleep(time.Second)
		require.Empty(t, audits(t, stderr.String()))

		closed := time.Now()
		require.NoError(t, raw.stdin.Close())

		select {
		case err := <-raw.exited:
			t.Logf("the server exited: %v", err)
		case <-time.After(20 * time.Second):
			require.FailNow(t, "the server did not exit after stdin closed")
		}

		took := time.Since(closed)
		lines := audits(t, stderr.String())
		require.Len(t, lines, 1)
		assert.Equal(t, "failed", lines[0].Outcome)
		assert.Equal(t, "cancelled", lines[0].Kind)
		assert.Less(t, took, 3*time.Second)

		saved["stdin_close"] = map[string]any{"audit": lines[0], "close_to_exit_ms": took.Milliseconds()}
	})

	saved["connections_accepted_by_the_silent_listener"] = accepted.Load()
	save(t, "never-answering", "A loopback address that accepts and never answers: each of call, cancel and "+
		"stdin close ends within its own bound.", saved)
}

// A process of this user squats a loopback port; the server is told the Service runs as
// uid 10001. The owner check refuses before any connection, so the squatter sees nothing.
// The same check against the real lab port names docker-proxy (uid 0), not 10001.
func TestASquatterIsRefused(t *testing.T) {
	root := stageRoot(t, true)
	port, accepted := silentListener(t)
	require.NotEqual(t, serviceUID, strconv.Itoa(os.Getuid()), "the squatter must run as another user than the Service")

	session := connect(t, serverCommand(t, root, map[string]string{
		"ATTRIBUTION_MCP_SERVICE_URL": "http://127.0.0.1:" + port, "ATTRIBUTION_MCP_SERVICE_UID": serviceUID,
	}))

	result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})
	require.True(t, result.IsError)
	assert.True(t, strings.HasPrefix(message(result), "wrong_owner: "), message(result))

	status, statusTook := call(t, session, "attribution_service_status", nil)
	service := asMap(t, status)["service"].(map[string]any)
	assert.Equal(t, "failed", service["owner_check"])
	assert.Equal(t, "wrong_owner", service["error_kind"])
	assert.Equal(t, int32(0), accepted.Load(), "the squatter got no connection")

	// The real lab port, held by docker-proxy as root: refused for uid 10001, nothing sent.
	before := readMetrics(t)
	real := connect(t, serverCommand(t, root, withService(t, map[string]string{"ATTRIBUTION_MCP_SERVICE_UID": serviceUID})))
	refused, refusedTook := call(t, real, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})
	require.True(t, refused.IsError)
	assert.True(t, strings.HasPrefix(message(refused), "wrong_owner: "), message(refused))

	after := readMetrics(t)
	seen := 0

	for key, value := range after {
		if !strings.HasSuffix(key, "/metrics 2xx") {
			seen += int(value - before[key])
			assert.InDelta(t, before[key], value, 0, "%s: nothing reached the Service", key)
		}
	}

	save(t, "owner-check", "The owner check reads the real socket table: a squatter of another uid is refused "+
		"with no connection made, and so is the lab port for uid 10001, because docker-proxy (uid 0) holds it.",
		map[string]any{
			"squatter": map[string]any{
				"diagnose":             record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0001"}, result, took),
				"status":               record(t, "attribution_service_status", map[string]any{}, status, statusTook),
				"connections_accepted": accepted.Load(),
			},
			"lab_port_uid_10001": map[string]any{
				"diagnose":              record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0001"}, refused, refusedTook),
				"service_requests_seen": seen,
			},
		})
}

// containerCommand runs the binary in a container that shares the lab Service's network
// namespace, so the Service's own socket, owned by its uid 10001, is the one the owner check
// reads. The container runs as 65532, read-only, with no capabilities; the log root is
// mounted read-only. It uses the lab image (already local) only as a base for the static
// binary, with the binary as the entrypoint.
func containerCommand(t *testing.T, root string, settings map[string]string) *exec.Cmd {
	t.Helper()
	needBinary(t)

	image := os.Getenv("LAB_IMAGE")
	require.NotEmpty(t, image, "set LAB_IMAGE (make e2e)")

	name := fmt.Sprintf("nvidia-attribution-mcp-e2e-%d-%d", os.Getpid(), time.Now().UnixNano())
	args := []string{
		"run", "--rm", "-i", "--pull=never", "--name", name, "--network=container:" + labContainer(t),
		"--user", "65532:65532", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"-v", binary + ":/server:ro", "-v", root + ":/logs:ro", "--entrypoint", "/server",
		"-e", "ATTRIBUTION_MCP_LOG_ROOT=/logs",
	}

	for key, value := range settings {
		args = append(args, "-e", key+"="+value)
	}

	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() }) //nolint:gosec // Our own name.

	command := exec.Command("docker", append(args, image)...) //nolint:gosec // The lab's own image.
	command.Stderr = os.Stderr

	return command
}

// The owner check against the Service's own socket: inside the Service's network namespace
// the listening socket is the Service's (uid 10001), not docker-proxy's. Told 10001 it
// passes and a diagnosis runs; told 0 it refuses and nothing reaches the Service.
func TestOwnerCheckAgainstTheServicesOwnSocket(t *testing.T) {
	root := stageRoot(t, true)
	// The Service's own port inside its network namespace (lab/service/up.sh).
	const insideURL = "http://127.0.0.1:8000"

	saved := map[string]any{}

	t.Run("service_uid", func(t *testing.T) {
		before := readMetrics(t)
		session := connect(t, containerCommand(t, root, map[string]string{
			"ATTRIBUTION_MCP_SERVICE_URL": insideURL,
			"ATTRIBUTION_MCP_SERVICE_UID": serviceUID, "ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS": "1",
		}))

		status, statusTook := call(t, session, "attribution_service_status", nil)
		statusOut := asMap(t, status)
		service := statusOut["service"].(map[string]any)
		assert.Equal(t, "passed", service["owner_check"])
		assert.Equal(t, true, service["reachable"])
		assert.Equal(t, "2.0.0", service["version"])
		assert.Equal(t, false, statusOut["log_root"].(map[string]any)["writable_warning"])

		result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})

		var d diagnosis
		decode(t, result, &d)
		assert.Equal(t, "Fail InfraHW", d.Verdict.AttributionOutcome)
		assert.Equal(t, "deleted", d.Session.Deleted)

		after := readMetrics(t)
		assert.Equal(t, 1, after.since(before, creates))
		assert.Equal(t, 1, after.since(before, deletes))

		saved["service_uid_10001"] = map[string]any{
			"status":   record(t, "attribution_service_status", map[string]any{}, status, statusTook),
			"diagnose": map[string]any{"attribution_outcome": d.Verdict.AttributionOutcome, "session": d.Session.Deleted, "duration_ms": took.Milliseconds()},
			"service":  map[string]any{"creates": after.since(before, creates), "deletes": after.since(before, deletes)},
		}
	})

	t.Run("wrong_uid", func(t *testing.T) {
		before := readMetrics(t)
		session := connect(t, containerCommand(t, root, map[string]string{
			"ATTRIBUTION_MCP_SERVICE_URL": insideURL, "ATTRIBUTION_MCP_SERVICE_UID": "0",
		}))

		result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})
		require.True(t, result.IsError)
		assert.True(t, strings.HasPrefix(message(result), "wrong_owner: "), message(result))

		after := readMetrics(t)
		seen := 0

		for key, value := range after {
			if !strings.HasSuffix(key, "/metrics 2xx") {
				seen += int(value - before[key])
			}
		}

		assert.Zero(t, seen, "nothing reached the Service")

		saved["service_uid_0"] = map[string]any{
			"diagnose":              record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0001"}, result, took),
			"service_requests_seen": seen,
		}
	})

	save(t, "owner-check-service-socket", "The binary in a container sharing the lab Service's network namespace "+
		"(uid 65532, read-only, no capabilities): the owner check passes for the Service's uid 10001 and a diagnosis "+
		"runs; for uid 0 it refuses with nothing sent.", saved)
}

// Nothing listens: not_running at once, and the status says so.
func TestServiceStopped(t *testing.T) {
	root := stageRoot(t, true)
	session := connect(t, serverCommand(t, root, map[string]string{"ATTRIBUTION_MCP_SERVICE_URL": "http://127.0.0.1:" + closedPort(t)}))

	result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})
	require.True(t, result.IsError)
	assert.True(t, strings.HasPrefix(message(result), "not_running: "), message(result))
	assert.Less(t, took, 2*time.Second)

	status, statusTook := call(t, session, "attribution_service_status", nil)
	service := asMap(t, status)["service"].(map[string]any)
	assert.Equal(t, false, service["reachable"])
	assert.Equal(t, "not_running", service["error_kind"])

	save(t, "service-stopped", "No Service on the configured port.", map[string]any{"calls": []any{
		record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0001"}, result, took),
		record(t, "attribution_service_status", map[string]any{}, status, statusTook),
	}})
}

// With no Service configured the two diagnose tools are not registered at all.
func TestDiagnoseToolsNeedAService(t *testing.T) {
	root := stageRoot(t, true)
	session := connect(t, serverCommand(t, root, nil))

	names := toolNames(t, session)
	assert.Equal(t, []string{
		"attribution_describe_job", "attribution_explain_failure", "attribution_list_failures", "attribution_list_jobs",
		"attribution_service_status",
	}, slices.Sorted(slices.Values(names)))

	with := connect(t, serverCommand(t, root, withService(t, nil)))
	withNames := toolNames(t, with)
	assert.Len(t, withNames, 7)
	assert.Contains(t, withNames, "attribution_diagnose_job")
	assert.Contains(t, withNames, "attribution_get_symptom_chain")

	save(t, "diagnose-tools-gate", "The diagnose tools are registered only when a Service is configured.",
		map[string]any{"without_service": names, "with_service": withNames})
}
