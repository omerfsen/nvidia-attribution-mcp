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

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/server"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
)

func TestFlags(t *testing.T) {
	var out, errOut bytes.Buffer

	_, code, done := parseFlags([]string{"-h"}, &out, &errOut)
	assert.True(t, done)
	assert.Equal(t, 0, code)
	assert.Contains(t, out.String(), server.CredentialClaim)

	for _, name := range settings.Names() {
		assert.Contains(t, out.String(), name, "--help lists every setting")
	}

	out.Reset()
	_, code, done = parseFlags([]string{"--version"}, &out, &errOut)
	assert.True(t, done)
	assert.Equal(t, 0, code)
	assert.Equal(t, "dev (Attribution Service API 2.0.0, upstream 6bbb99c0)\n", out.String())

	debugLog, _, done := parseFlags([]string{"-d"}, &out, &errOut)
	assert.False(t, done)
	assert.True(t, debugLog)

	_, code, done = parseFlags([]string{"extra"}, &out, &errOut)
	assert.True(t, done)
	assert.Equal(t, 2, code)
}

func TestRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run refuses root")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), []byte(`[]`), 0o644))

	var stderr bytes.Buffer

	// stdin is already at its end, so the server starts, logs its line and stops.
	stdin := func() io.ReadCloser { return io.NopCloser(strings.NewReader("")) }

	require.NoError(t, run(false, []string{settings.EnvLogRoot + "=" + dir}, stdin(), nopWriter{}, &stderr))
	assert.Contains(t, stderr.String(), `"valid_jobs":0`)
	assert.Contains(t, stderr.String(), "started: waiting for an MCP client on stdin")
	assert.Contains(t, stderr.String(), `"diagnose_tools":false`)

	assert.Error(t, run(false, []string{settings.EnvLogRoot + "=" + filepath.Join(dir, "missing")}, stdin(),
		nopWriter{}, &stderr))
	assert.Error(t, run(false, []string{settings.EnvLogRoot + "=" + dir, "ATTRIBUTION_MCP_EXCERPTS=full"}, stdin(),
		nopWriter{}, &stderr))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriter) Close() error                { return nil }

// Every setting the binary passes on reaches the reader and the client as set: the owner
// check, the job and file caps, both timeouts and the rank width. Each value differs from its
// default and from the others, so a swapped or dropped field fails here.
func TestSettingsReachTheReaderAndTheClient(t *testing.T) {
	s, err := settings.Load([]string{
		settings.EnvLogRoot + "=/logs", settings.EnvServiceURL + "=http://127.0.0.1:18000",
		settings.EnvServiceUID + "=10001", settings.EnvGPUsPerNode + "=4", settings.EnvMaxFileMiB + "=3",
		settings.EnvMaxJobMiB + "=7", settings.EnvRequestTimeout + "=11", settings.EnvCallTimeout + "=31",
	})
	require.NoError(t, err)

	options := rootOptions(s)
	assert.Equal(t, int64(3<<20), options.MaxFileBytes)
	assert.Equal(t, int64(7<<20), options.MaxJobBytes)
	assert.Equal(t, 4, options.DefaultGPUsPerNode)

	config := clientConfig(s)
	require.NotNil(t, config.OwnerUID, "the owner check reaches the client")
	assert.Equal(t, uint32(10001), *config.OwnerUID)
	assert.Equal(t, "127.0.0.1", config.Host)
	assert.Equal(t, 18000, config.Port)
	assert.Equal(t, 11*time.Second, config.RequestTimeout)
	assert.Equal(t, 31*time.Second, config.CallTimeout)
}

// The started line reads the owner check from the client that was built, not the setting.
func TestRunReportsTheOwnerCheckOfTheClient(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run refuses root")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), []byte(`[]`), 0o644))

	var stderr bytes.Buffer

	require.NoError(t, run(false, []string{
		settings.EnvLogRoot + "=" + dir, settings.EnvServiceURL + "=http://127.0.0.1:18000",
		settings.EnvServiceUID + "=10001",
	}, io.NopCloser(strings.NewReader("")), nopWriter{}, &stderr))
	assert.Contains(t, stderr.String(), `"owner_check":true`)
	assert.Contains(t, stderr.String(), `"diagnose_tools":true`)
}

// cgroupFiles reads name from files, and any other name as missing.
func cgroupFiles(files map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		content, ok := files[name]
		if !ok {
			return nil, os.ErrNotExist
		}

		return []byte(content), nil
	}
}

func TestMemoryLimitFollowsTheCgroup(t *testing.T) {
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))

	limit := setMemoryLimit(nil, cgroupFiles(map[string]string{cgroupMemoryMax: "402653184\n"})) // --memory=384m
	assert.Equal(t, int64(402653184/100*85), limit)
	assert.Equal(t, limit, debug.SetMemoryLimit(-1))

	assert.Zero(t, setMemoryLimit(nil, cgroupFiles(map[string]string{cgroupMemoryMax: "max\n"})),
		"no cgroup limit, no heap limit")
	assert.Zero(t, setMemoryLimit(nil, cgroupFiles(nil)))
	assert.Zero(t, setMemoryLimit([]string{"GOMEMLIMIT=100MiB"},
		cgroupFiles(map[string]string{cgroupMemoryMax: "402653184\n"})), "GOMEMLIMIT wins")
}

// Under cgroup v1 there is no memory.max: memory.limit_in_bytes holds the limit, and its
// "no limit" is the largest page-aligned int64, which must not become a heap limit.
func TestMemoryLimitFollowsACgroupV1Limit(t *testing.T) {
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))

	limit := setMemoryLimit(nil, cgroupFiles(map[string]string{cgroupV1MemoryLimit: "402653184\n"}))
	assert.Equal(t, int64(402653184/100*85), limit)
	assert.Equal(t, limit, debug.SetMemoryLimit(-1))

	assert.Zero(t, setMemoryLimit(nil, cgroupFiles(map[string]string{cgroupV1MemoryLimit: "9223372036854771712\n"})),
		"cgroup v1's no limit")
	assert.Zero(t, setMemoryLimit(nil, cgroupFiles(map[string]string{
		cgroupMemoryMax: "max\n", cgroupV1MemoryLimit: "402653184\n",
	})), "a v2 memory.max that says max wins over a v1 file")
}

// run sets the heap limit from the cgroup and reports it on the started line.
func TestRunSetsTheMemoryLimit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run refuses root")
	}

	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))

	saved := readCgroupFile
	readCgroupFile = cgroupFiles(map[string]string{cgroupMemoryMax: "402653184\n"})
	t.Cleanup(func() { readCgroupFile = saved })

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), []byte(`[]`), 0o644))

	var stderr bytes.Buffer

	require.NoError(t, run(false, []string{settings.EnvLogRoot + "=" + dir}, io.NopCloser(strings.NewReader("")),
		nopWriter{}, &stderr))
	assert.Contains(t, stderr.String(), `"memory_limit_bytes":342255135`)
	assert.Equal(t, int64(342255135), debug.SetMemoryLimit(-1))
}

// The log root reader run opens gets the settings: a row without gpus_per_node is a job only
// with ATTRIBUTION_MCP_GPUS_PER_NODE, and describe_job sends what the file and job caps allow.
// Over the real stdio of run.
func TestRunPassesTheSettingsToTheReader(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run refuses root")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), []byte(`[{"id":"job-a",`+
		`"start_time":"2026-08-06T18:00:00+00:00","end_time":"2026-08-06T19:00:00+00:00","nodes":["node-a"],`+
		`"state":"FAILED"}]`), 0o644))

	applog := filepath.Join(dir, "applog", "job-a")
	require.NoError(t, os.MkdirAll(applog, 0o755))

	line := strings.Repeat("x", 1023) + "\n"
	for _, name := range []string{"a.log", "b.log"} {
		require.NoError(t, os.WriteFile(filepath.Join(applog, name), []byte(strings.Repeat(line, 3<<10)), 0o644))
	}

	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	done := make(chan error, 1)

	go func() {
		done <- run(false, []string{
			settings.EnvLogRoot + "=" + dir, settings.EnvGPUsPerNode + "=4", settings.EnvMaxFileMiB + "=2",
			settings.EnvMaxJobMiB + "=3",
		}, stdinReader, stdoutWriter, io.Discard)

		// A run that ends early must not leave a write to stdin or a read of stdout waiting.
		_ = stdinReader.Close()
		_ = stdoutWriter.Close()
	}()

	// On any failure the server still stops: stdin at its end, stdout refusing writes.
	t.Cleanup(func() {
		_ = stdinWriter.Close()
		_ = stdoutReader.Close()

		select {
		case err := <-done:
			t.Logf("run returned: %v", err)
		case <-time.After(30 * time.Second):
			t.Error("run did not stop")
		}
	})

	lines := make(chan string, 4)

	go func() {
		defer close(lines)

		reader := bufio.NewReader(stdoutReader)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}

			lines <- line
		}
	}()

	next := func() string {
		select {
		case line, ok := <-lines:
			require.True(t, ok, "stdout closed")
			return line
		case <-time.After(30 * time.Second):
			require.FailNow(t, "no reply")
			return ""
		}
	}

	send := func(line string) {
		_, err := io.WriteString(stdinWriter, line+"\n")
		require.NoError(t, err)
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	next()
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"attribution_describe_job",` +
		`"arguments":{"job":"job-a"}}}`)

	reply := next()

	var message struct {
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Totals struct {
					BytesToSend int64 `json:"bytes_to_send"`
					FilesToSend int   `json:"files_to_send"`
					OverJobCap  int   `json:"over_job_cap"`
				} `json:"totals"`
			} `json:"structuredContent"`
		} `json:"result"`
	}

	require.NoError(t, json.Unmarshal([]byte(reply), &message), reply)
	require.False(t, message.Result.IsError, "a row without gpus_per_node is a job with the setting: %s", reply)

	totals := message.Result.StructuredContent.Totals
	assert.Equal(t, 1, totals.FilesToSend, "the 3 MiB job cap leaves one 2 MiB window")
	assert.Equal(t, int64(2<<20), totals.BytesToSend, "each file is cut to the 2 MiB window")
	assert.Equal(t, 1, totals.OverJobCap)
}

// The heap limit leaves room for the largest window the settings allow: the window, its
// decoded text (three bytes for each invalid byte) and the 48 MiB encoded observation, under
// the manifest's --memory.
func TestTheLargestWindowFitsTheHeapLimit(t *testing.T) {
	script, err := os.ReadFile("../../deploy/mcp.sh")
	require.NoError(t, err)

	var memoryMiB int64

	for _, line := range strings.Split(string(script), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "--memory="); ok {
			memoryMiB, err = strconv.ParseInt(strings.TrimSuffix(strings.TrimSuffix(value, " \\"), "m"), 10, 64)
			require.NoError(t, err)
		}
	}

	require.Positive(t, memoryMiB)

	s, err := settings.Load([]string{settings.EnvLogRoot + "=/logs", settings.EnvMaxFileMiB + "=64"})
	require.NoError(t, err, "64 is the largest MAX_FILE_MIB")

	worst := 4*s.MaxFileBytes + 48<<20
	assert.LessOrEqual(t, worst, memoryMiB<<20/100*memoryLimitPercent)
}

// A client that goes away leaves stderr on a broken pipe: run's log lines must fail with
// EPIPE, not end the process with SIGPIPE before a running diagnosis deletes its session. The
// child runs the server with stderr on a pipe whose reader is gone and stdin at its end.
func TestBrokenStderrDoesNotKillTheServer(t *testing.T) {
	if dir := os.Getenv("ATTRIBUTION_TEST_BROKEN_STDERR"); dir != "" {
		err := run(true, []string{settings.EnvLogRoot + "=" + dir}, io.NopCloser(strings.NewReader("")), nopWriter{},
			os.Stderr)
		if err != nil {
			os.Exit(3)
		}

		os.Exit(0)
	}

	if os.Geteuid() == 0 {
		t.Skip("run refuses root")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), []byte(`[]`), 0o644))

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, reader.Close())

	child := exec.Command(os.Args[0], "-test.run=^TestBrokenStderrDoesNotKillTheServer$")
	child.Env = append(os.Environ(), "ATTRIBUTION_TEST_BROKEN_STDERR="+dir)
	child.Stderr = writer

	err = child.Run()
	_ = writer.Close()
	require.NoError(t, err, "the server must stop as on stdin EOF, not die by SIGPIPE")
}
