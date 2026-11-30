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

//go:build e2e && image

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The image e2e (`make e2e-image`): the server's image started by deploy/mcp.sh, the
// permission manifest, exactly as a client would start it, beside a Service started by
// deploy/service.sh (no network at all; the server joins its namespace). Neither script is
// copied or rewritten here: the test runs the two files.
const (
	manifestScript = "../../deploy/mcp.sh"
	serviceScript  = "../../deploy/service.sh"
	// A container name of the e2e's own, so a Service someone runs as attribution-svc is
	// never touched.
	imageService = "nvidia-attribution-mcp-e2e-image-svc"
	serverLabel  = "io.modelcontextprotocol.server.name=io.github.omerfsen/nvidia-attribution-mcp"
)

func serverImage(t *testing.T) string {
	t.Helper()

	image := os.Getenv("E2E_IMAGE")
	require.NotEmpty(t, image, "set E2E_IMAGE to the server's image (make e2e-image builds it)")

	return image
}

// scriptEnv is what the scripts see: the docker client's own variables, the deploy settings,
// and the given server settings. Nothing else from the test's environment.
func scriptEnv(t *testing.T, settings map[string]string) []string {
	t.Helper()

	env := []string{}

	for _, name := range []string{"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CONTEXT"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}

	env = append(env, "ATTRIBUTION_DEPLOY_SERVICE_CONTAINER="+imageService,
		"ATTRIBUTION_DEPLOY_SERVICE_IMAGE="+os.Getenv("LAB_IMAGE"))

	for key, value := range settings {
		env = append(env, key+"="+value)
	}

	return env
}

// startImageService runs deploy/service.sh and removes the container when the test ends.
func startImageService(t *testing.T) {
	t.Helper()
	require.NotEmpty(t, os.Getenv("LAB_IMAGE"), "set LAB_IMAGE to the lab Service image (make e2e-image)")

	stop := exec.Command(serviceScript, "stop") //nolint:gosec // The repo's own script.
	stop.Env = scriptEnv(t, nil)
	_ = stop.Run()

	start := exec.Command(serviceScript) //nolint:gosec // The repo's own script.
	start.Env = scriptEnv(t, nil)
	output, err := start.CombinedOutput()
	require.NoError(t, err, string(output))

	t.Cleanup(func() {
		stop := exec.Command(serviceScript, "stop") //nolint:gosec // The repo's own script.
		stop.Env = scriptEnv(t, nil)
		_ = stop.Run()
	})
}

// manifestCommand is deploy/mcp.sh with the image and the log root; args go to the server.
func manifestCommand(t *testing.T, root string, settings map[string]string, args ...string) *exec.Cmd {
	t.Helper()

	all := map[string]string{
		"ATTRIBUTION_DEPLOY_LOG_ROOT": root, "ATTRIBUTION_DEPLOY_IMAGE": serverImage(t),
		"ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS": "1",
	}

	for key, value := range settings {
		all[key] = value
	}

	command := exec.Command(manifestScript, args...) //nolint:gosec // The repo's own script.
	command.Env = scriptEnv(t, all)
	command.Stderr = os.Stderr

	return command
}

// insideService runs the Service's own Python inside its container, the only place that
// can reach it, and returns what the program printed.
func insideService(t *testing.T, program string) string {
	t.Helper()

	//nolint:gosec // Our own container and program.
	output, err := exec.Command("docker", "exec", imageService, "/app/.venv/bin/python", "-c", program).CombinedOutput()
	require.NoError(t, err, string(output))

	return string(output)
}

// imageMetrics reads the Service's request counters from inside its namespace.
func imageMetrics(t *testing.T) metrics {
	t.Helper()

	text := insideService(t, `import urllib.request; print(urllib.request.urlopen("http://127.0.0.1:8000/metrics", timeout=5).read().decode())`)
	out := metrics{}

	for _, line := range strings.Split(text, "\n") {
		if m := metricLine.FindStringSubmatch(line); m != nil {
			var value float64

			_, err := fmt.Sscan(m[4], &value)
			require.NoError(t, err)

			out[m[2]+" "+m[1]+" "+m[3]] = value
		}
	}

	return out
}

// imageDeleteStatus sends a DELETE for an attributor ID from inside the Service's namespace.
func imageDeleteStatus(t *testing.T, id string) string {
	t.Helper()
	require.Regexp(t, `^[0-9]{1,20}$`, id)

	return strings.TrimSpace(insideService(t, fmt.Sprintf(`import urllib.request, urllib.error
try:
    print(urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:8000/v2/attributor/%s", method="DELETE"), timeout=5).status)
except urllib.error.HTTPError as e:
    print(e.code)`, id)))
}

// inspect is the part of `docker inspect` the identity checks read.
type inspect struct {
	ID     string `json:"Id"`
	Config struct {
		User   string            `json:"User"`
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode    string   `json:"NetworkMode"`
		CapDrop        []string `json:"CapDrop"`
		CapAdd         []string `json:"CapAdd"`
		SecurityOpt    []string `json:"SecurityOpt"`
		Memory         int64    `json:"Memory"`
		NanoCPUs       int64    `json:"NanoCpus"`
		PidsLimit      *int64   `json:"PidsLimit"`
		Privileged     bool     `json:"Privileged"`
		ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
		Devices        []any    `json:"Devices"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
}

func dockerInspect(t *testing.T, container string) inspect {
	t.Helper()

	output, err := exec.Command("docker", "inspect", container).Output() //nolint:gosec // Our own container.
	require.NoError(t, err)

	var parsed []inspect
	require.NoError(t, json.Unmarshal(output, &parsed))
	require.Len(t, parsed, 1)

	return parsed[0]
}

// serverContainer is the one running container from the server's image, found by the
// Registry label the Dockerfile sets.
func serverContainer(t *testing.T) string {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		//nolint:gosec // Fixed filter values.
		output, err := exec.Command("docker", "ps", "-q", "--filter", "label="+serverLabel,
			"--filter", "ancestor="+serverImage(t)).Output()
		require.NoError(t, err)

		if ids := strings.Fields(string(output)); len(ids) == 1 {
			return ids[0]
		} else if len(ids) > 1 {
			require.FailNow(t, "more than one server container runs", "%v", ids)
		}

		time.Sleep(100 * time.Millisecond)
	}

	require.FailNow(t, "no server container")

	return ""
}

// The server's image through the permission manifest, beside the Service in topology B:
// the run identity as docker records it, the representative corpus jobs, SIGTERM while the
// Service is busy, and the Service's counters at the end.
func TestImageThroughThePermissionManifest(t *testing.T) {
	startImageService(t)

	service := dockerInspect(t, imageService)
	// make e2e-image builds the image from this checkout, so its commit names the code.
	source, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output()
	require.NoError(t, err)

	saved := map[string]any{
		"server_image": imageInfo(t, serverImage(t)), "lab_image": labImage(t),
		"source_commit": strings.TrimSpace(string(source)),
		"manifest":      []string{"deploy/service.sh", "deploy/mcp.sh"},
	}
	before := imageMetrics(t)
	auditedIDs := []string{}

	t.Run("run_identity", func(t *testing.T) {
		root := stageRoot(t, true)
		session := connect(t, manifestCommand(t, root, nil))

		status, statusTook := call(t, session, "attribution_service_status", nil)
		statusOut := asMap(t, status)
		svc := statusOut["service"].(map[string]any)
		assert.Equal(t, "passed", svc["owner_check"], "the listener on 127.0.0.1:8000 is the Service's uid 10001")
		assert.Equal(t, true, svc["reachable"])
		assert.Equal(t, "2.0.0", svc["version"])
		assert.Equal(t, false, statusOut["log_root"].(map[string]any)["writable_warning"],
			"the log root is mounted read-only")
		assert.InDelta(t, 118, statusOut["log_root"].(map[string]any)["valid_jobs"], 0)

		server := dockerInspect(t, serverContainer(t))

		assert.Equal(t, "65532:65532", server.Config.User)
		assert.Equal(t, "io.github.omerfsen/nvidia-attribution-mcp", server.Config.Labels["io.modelcontextprotocol.server.name"])
		assert.True(t, server.HostConfig.ReadonlyRootfs)
		assert.False(t, server.HostConfig.Privileged)
		assert.Equal(t, []string{"ALL"}, server.HostConfig.CapDrop)
		assert.Empty(t, server.HostConfig.CapAdd)
		assert.Contains(t, server.HostConfig.SecurityOpt, "no-new-privileges")
		assert.Equal(t, int64(384<<20), server.HostConfig.Memory)
		assert.Equal(t, int64(1e9), server.HostConfig.NanoCPUs)
		require.NotNil(t, server.HostConfig.PidsLimit)
		assert.Equal(t, int64(64), *server.HostConfig.PidsLimit)
		assert.Empty(t, server.HostConfig.Devices)
		assert.Equal(t, "container:"+service.ID, server.HostConfig.NetworkMode, "the Service's namespace and no other")
		require.Len(t, server.Mounts, 1, "the log root is the only mount")
		assert.Equal(t, "bind", server.Mounts[0].Type)
		assert.Equal(t, "/logs", server.Mounts[0].Destination)
		assert.False(t, server.Mounts[0].RW, "read-only")

		names := []string{}
		for _, variable := range server.Config.Env {
			name, _, _ := strings.Cut(variable, "=")
			names = append(names, name)
		}

		assert.ElementsMatch(t, []string{
			"PATH", "SSL_CERT_FILE", "ATTRIBUTION_MCP_LOG_ROOT", "ATTRIBUTION_MCP_SERVICE_URL",
			"ATTRIBUTION_MCP_SERVICE_UID", "ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS",
		}, names, "only the manifest's settings reach the container")

		assert.Equal(t, "none", service.HostConfig.NetworkMode)
		assert.Equal(t, "10001:10001", service.Config.User)
		assert.True(t, service.HostConfig.ReadonlyRootfs)
		assert.Equal(t, []string{"ALL"}, service.HostConfig.CapDrop)

		// The shared namespace has a loopback interface and nothing else.
		interfaces := []string{}

		for _, line := range strings.Split(insideService(t, `print(open("/proc/net/dev").read())`), "\n") {
			if name, _, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && !strings.Contains(name, "|") {
				interfaces = append(interfaces, name)
			}
		}

		assert.Equal(t, []string{"lo"}, interfaces)

		// Started as root anyway (a wrong --user), the server refuses to run.
		//nolint:gosec // The test's own image.
		asRoot, err := exec.Command("docker", "run", "--rm", "--network=none", "--user=0:0", serverImage(t)).CombinedOutput()
		require.Error(t, err, "the server ran as root")
		assert.Contains(t, string(asRoot), "refusing to run as root")

		saved["run_identity"] = map[string]any{
			"status": record(t, "attribution_service_status", map[string]any{}, status, statusTook),
			"server_container": map[string]any{
				"user": server.Config.User, "read_only_root": server.HostConfig.ReadonlyRootfs,
				"cap_drop": server.HostConfig.CapDrop, "security_opt": server.HostConfig.SecurityOpt,
				"memory_bytes": server.HostConfig.Memory, "nano_cpus": server.HostConfig.NanoCPUs,
				"pids_limit": *server.HostConfig.PidsLimit, "network": "container:<the Service's container>",
				"mounts":    []any{map[string]any{"type": "bind", "destination": "/logs", "read_write": server.Mounts[0].RW}},
				"env_names": names, "registry_label": server.Config.Labels["io.modelcontextprotocol.server.name"],
			},
			"service_container": map[string]any{
				"user": service.Config.User, "network": service.HostConfig.NetworkMode,
				"read_only_root": service.HostConfig.ReadonlyRootfs, "cap_drop": service.HostConfig.CapDrop,
				"interfaces_in_the_shared_namespace": interfaces,
			},
			"as_root_refused": strings.Contains(string(asRoot), "refusing to run as root"),
		}
	})

	t.Run("representative_jobs", func(t *testing.T) {
		root := stageRoot(t, true)

		var stderr safeBuffer

		command := manifestCommand(t, root, nil)
		command.Stderr = &stderr
		session := connect(t, command)
		jobs := map[string]manifestJob{}

		for _, job := range readManifest(t).Jobs {
			jobs[job.ID] = job
		}

		results := map[string]any{}

		for _, id := range []string{"workload-0001", "workload-0004", "workload-0069", "workload-0079", "workload-0101"} {
			time.Sleep(1100 * time.Millisecond) // the run's diagnose interval

			job := jobs[id]
			arguments := map[string]any{"job": id, "max_symptoms": 50}
			result, took := call(t, session, "attribution_diagnose_job", arguments)
			require.False(t, result.IsError, "%s: %s", id, message(result))

			var d diagnosis
			decode(t, result, &d)

			assert.Equal(t, job.ExpectedOutcome, d.Verdict.AttributionOutcome, id)
			assert.NotEqual(t, "different", rootMatch(d.rootName(), job.RootCauseSymptom), "%s: root %q", id, d.rootName())
			assert.Equal(t, "complete", d.Evidence.Status, id)
			assert.Equal(t, "deleted", d.Session.Deleted, id)
			assert.False(t, d.Partial, id)

			if id == "workload-0079" {
				// Owner decision 4: the tenant-written marker is a hint, never blame.
				assert.Empty(t, d.ResponsibleNodes, id)
				assert.ElementsMatch(t, job.ResponsibleNodes, d.LogTextNodeHints, id)
			} else {
				assert.ElementsMatch(t, job.ResponsibleNodes, d.ResponsibleNodes, id)
			}

			if job.ExpectedBadPairs != nil {
				assert.Equal(t, parsePairs(*job.ExpectedBadPairs), d.NodePairs, id)
			}

			for _, prefix := range job.DiscardedPrefixes {
				for _, s := range d.Symptoms {
					assert.False(t, strings.HasPrefix(unfence(s.Symptom, d.FenceMarker), prefix), "%s keeps %s", id, prefix)
				}
			}

			results[id] = map[string]any{
				"attribution_outcome": d.Verdict.AttributionOutcome, "expected_outcome": job.ExpectedOutcome,
				"terminal_state": d.Verdict.TerminalState, "sub_domain": d.Verdict.SubDomain,
				"root_symptom": d.rootName(), "expected_root_symptom": job.RootCauseSymptom,
				"responsible_nodes": d.ResponsibleNodes, "log_text_node_hints": d.LogTextNodeHints,
				"node_pairs": d.NodePairs, "evidence_status": d.Evidence.Status, "evidence_basis": d.Evidence.Basis,
				"caveats": d.Caveats, "session": d.Session.Deleted, "duration_ms": took.Milliseconds(),
			}
		}

		lines := waitForAudit(t, &stderr, 5, 10*time.Second)
		for _, a := range lines {
			assert.Equal(t, "ok", a.Outcome)
			auditedIDs = append(auditedIDs, a.AttributorID)
		}

		saved["representative_jobs"] = results
	})

	t.Run("sigterm_while_busy", func(t *testing.T) {
		saved["sigterm_while_busy"] = imageSIGTERM(t, &auditedIDs)
	})

	after := imageMetrics(t)

	// The leak proof: every session this test created is gone. The counters are read before
	// the direct DELETEs below, which would count as deletes of their own.
	assert.Equal(t, after.since(before, creates), after.since(before, deletes), "one DELETE per session")
	assert.Equal(t, len(auditedIDs), after.since(before, creates))

	finals := []string{}
	for _, id := range auditedIDs {
		status := imageDeleteStatus(t, id)
		assert.Equal(t, "404", status, "session %s is gone", id)
		finals = append(finals, status)
	}

	saved["service_counters"] = map[string]any{
		"creates": after.since(before, creates), "deletes": after.since(before, deletes),
		"attributions": after.since(before, attributions), "observations": after.since(before, observations),
		"final_delete_statuses": finals,
	}

	save(t, "image", "The server's image started by deploy/mcp.sh (the permission manifest, run as written) in the "+
		"network namespace of a Service started by deploy/service.sh (--network=none): the run identity as docker "+
		"records it, the owner check passing for the Service's uid, five representative corpus jobs against "+
		"upstream's expected outcomes, SIGTERM while the Service ingests (the in-flight POST finishes, then one "+
		"DELETE), and every session gone at the end.", saved)
}

// imageSIGTERM is TestSIGTERMWhileTheServiceIsBusy through the image: the signal goes to the
// manifest's process, the docker client, which passes it to the server in the container.
func imageSIGTERM(t *testing.T, auditedIDs *[]string) map[string]any {
	t.Helper()

	root := busyRoot(t)

	var stderr safeBuffer

	command := manifestCommand(t, root, nil, "-d")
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

	// The Service cannot be reached from here, so the first landed observation is read from
	// the server's own debug line.
	deadline := time.Now().Add(2 * time.Minute)
	firstDone := time.Time{}

	for time.Now().Before(deadline) && firstDone.IsZero() {
		for _, c := range serviceCalls(t, stderr.String()) {
			if c.Route == "POST /v2/attributor/{att_id}/observation" && c.Status == 201 {
				firstDone = time.Now()
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	require.False(t, firstDone.IsZero(), "no observation landed")

	second, _ := call(t, session, "attribution_diagnose_job", map[string]any{"job": busyJob})
	require.True(t, second.IsError)
	assert.True(t, strings.HasPrefix(message(second), "busy: "), message(second))

	time.Sleep(500 * time.Millisecond)

	signalled := time.Now()

	require.NoError(t, command.Process.Signal(syscall.SIGTERM))
	require.NoError(t, waitForExit(command, 30*time.Second))

	exited := time.Since(signalled)
	result := <-results
	lines := waitForAudit(t, &stderr, 2, 5*time.Second)

	// Close reaps the process, so its exit status can be read.
	_ = session.Close()
	require.NotNil(t, command.ProcessState)

	var run audit

	for _, a := range lines {
		if a.Outcome != "refused_busy" {
			run = a
		}
	}

	var posts []serviceCall

	deleteCall := serviceCall{}

	for _, c := range serviceCalls(t, stderr.String()) {
		switch c.Route {
		case "POST /v2/attributor/{att_id}/observation":
			assert.Empty(t, deleteCall.Route, "no observation after the DELETE")
			posts = append(posts, c)
		case "DELETE /v2/attributor/{att_id}":
			require.Empty(t, deleteCall.Route, "one DELETE")
			deleteCall = c
		}
	}

	require.NotEmpty(t, posts)
	inFlight := posts[len(posts)-1]

	assert.Equal(t, "refused_busy", lines[0].Outcome)
	assert.Equal(t, "failed", run.Outcome)
	assert.Equal(t, "cancelled", run.Kind)
	assert.Equal(t, "deleted", run.Session)
	assert.Less(t, run.Sent, busyNodes+1, "sending stopped before the last file")
	assert.Equal(t, 0, run.Failed, "the in-flight observation was not abandoned (the grace)")
	assert.Len(t, posts, run.Sent)

	for i, p := range posts {
		assert.Equal(t, 201, p.Status, "observation %d: %+v", i+1, p)
	}

	assert.True(t, inFlight.Time.After(signalled), "the in-flight observation answered after the signal (the grace)")
	assert.False(t, deleteCall.Time.Before(inFlight.Time), "the DELETE went after the in-flight POST")
	assert.Equal(t, 204, deleteCall.Status)
	assert.Less(t, deleteCall.Seconds, 2.0, "the DELETE did not wait behind an ingest")
	assert.Less(t, exited, 20*time.Second, "the process waits at most the grace plus the DELETE")
	assert.Equal(t, 0, command.ProcessState.ExitCode(), "the server exits cleanly and docker passes its status on")
	assert.Equal(t, 0, containersFromTheImage(t), "the container is gone (--rm)")

	*auditedIDs = append(*auditedIDs, run.AttributorID)

	return map[string]any{
		"job":         map[string]any{"nodes": busyNodes, "syslog_bytes_per_node": busyFileBytes},
		"second_call": map[string]any{"is_error": second.IsError, "message": message(second)},
		"audit": map[string]any{
			"outcome": run.Outcome, "kind": run.Kind, "session": run.Session, "observations_sent": run.Sent,
			"observations_failed": run.Failed, "bytes_sent": run.BytesSent, "duration_ms": run.DurationMS,
		},
		"server_debug_log": map[string]any{
			"observation_statuses":                  statuses(posts),
			"in_flight_observation_after_signal_ms": inFlight.Time.Sub(signalled).Milliseconds(),
			"delete_status":                         deleteCall.Status,
			"delete_seconds":                        deleteCall.Seconds,
			"delete_after_in_flight_observation_ms": deleteCall.Time.Sub(inFlight.Time).Milliseconds(),
		},
		"signal_after_first_observation_ms": signalled.Sub(firstDone).Milliseconds(),
		"exit_after_signal_ms":              exited.Milliseconds(),
		"exit_code":                         command.ProcessState.ExitCode(),
		"call_result":                       map[string]any{"is_error": result.IsError, "message": message(result)},
	}
}

func containersFromTheImage(t *testing.T) int {
	t.Helper()

	//nolint:gosec // Fixed filter values.
	output, err := exec.Command("docker", "ps", "-aq", "--filter", "label="+serverLabel,
		"--filter", "ancestor="+serverImage(t)).Output()
	require.NoError(t, err)

	return len(strings.Fields(string(output)))
}

// imageInfo is the image's ID, size and label, for the results.
func imageInfo(t *testing.T, image string) map[string]any {
	t.Helper()

	//nolint:gosec // The test's own image.
	output, err := exec.Command("docker", "image", "inspect", "--format",
		`{{.Id}} {{.Size}} {{.Architecture}} {{index .Config.Labels "io.modelcontextprotocol.server.name"}}`, image).Output()
	require.NoError(t, err)

	fields := strings.Fields(string(output))
	require.Len(t, fields, 4)
	require.True(t, slices.Contains([]string{"amd64", "arm64"}, fields[2]))

	return map[string]any{"name": image, "id": fields[0], "size_bytes": fields[1], "architecture": fields[2], "label": fields[3]}
}
