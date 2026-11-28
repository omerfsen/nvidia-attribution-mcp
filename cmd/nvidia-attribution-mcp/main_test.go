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
	"path/filepath"
	"strings"
	"testing"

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
