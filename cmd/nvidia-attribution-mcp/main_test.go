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
	"bytes"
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

func TestMemoryLimitFollowsTheCgroup(t *testing.T) {
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(-1))

	read := func(content string, err error) func(string) ([]byte, error) {
		return func(name string) ([]byte, error) {
			assert.Equal(t, cgroupMemoryMax, name)
			return []byte(content), err
		}
	}

	limit := setMemoryLimit(nil, read("402653184\n", nil)) // --memory=384m
	assert.Equal(t, int64(402653184/100*85), limit)
	assert.Equal(t, limit, debug.SetMemoryLimit(-1))

	assert.Zero(t, setMemoryLimit(nil, read("max\n", nil)), "no cgroup limit, no heap limit")
	assert.Zero(t, setMemoryLimit(nil, read("", os.ErrNotExist)))
	assert.Zero(t, setMemoryLimit([]string{"GOMEMLIMIT=100MiB"}, read("402653184\n", nil)), "GOMEMLIMIT wins")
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
