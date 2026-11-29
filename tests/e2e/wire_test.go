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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Raw JSON-RPC on the built binary's real stdio, with the real Service configured. Each
// check is a requirement of the 2026-07-28 revision (the skill's docs/standards.md
// checklist); the SDK implements most of them, so only the wire can prove them.
func TestItSpeaksTheLatestProtocol(t *testing.T) {
	root := stageRoot(t, true)

	var stderr safeBuffer

	command := serverCommand(t, root, withService(t, nil))
	command.Stderr = &stderr
	raw := startRaw(t, command)
	checks := map[string]any{}

	raw.send(t, 1, "server/discover", map[string]any{})
	discover := resultOf(t, raw.reply(t, 1))
	assert.Equal(t, "complete", discover["resultType"])
	assert.Contains(t, discover["supportedVersions"], latestProtocol)
	meta, ok := discover["_meta"].(map[string]any)
	require.True(t, ok, "discover: %v", discover)
	assert.NotNil(t, meta["io.modelcontextprotocol/serverInfo"])
	assert.Equal(t, map[string]any{"tools": map[string]any{}}, discover["capabilities"], "tools only, no listChanged, no logging")
	checks["discover"] = map[string]any{
		"resultType": discover["resultType"], "supportedVersions": discover["supportedVersions"],
		"capabilities": discover["capabilities"], "serverInfo": meta["io.modelcontextprotocol/serverInfo"],
	}

	raw.send(t, 2, "tools/list", map[string]any{})
	first := resultOf(t, raw.reply(t, 2))
	assert.Equal(t, "complete", first["resultType"])
	assert.Contains(t, first, "ttlMs")
	assert.Contains(t, first, "cacheScope")

	tools, ok := first["tools"].([]any)
	require.True(t, ok)
	assert.Len(t, tools, 7)

	names := []string{}

	for _, tool := range tools {
		spec := tool.(map[string]any)
		names = append(names, spec["name"].(string))

		annotations, ok := spec["annotations"].(map[string]any)
		require.True(t, ok, "%v has no annotations", spec["name"])

		for _, hint := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			assert.Contains(t, annotations, hint, "%v", spec["name"])
		}

		input := spec["inputSchema"].(map[string]any)
		assert.Equal(t, false, input["additionalProperties"], "%v", spec["name"])
		assert.Contains(t, spec, "outputSchema", "%v", spec["name"])
		assert.NotEmpty(t, spec["title"], "%v", spec["name"])
	}

	checks["tools_list"] = map[string]any{"resultType": first["resultType"], "ttlMs": first["ttlMs"],
		"cacheScope": first["cacheScope"], "tools": names}

	raw.send(t, 3, "tools/list", map[string]any{})
	assert.Equal(t, first["tools"], resultOf(t, raw.reply(t, 3))["tools"], "the order must be deterministic")

	raw.send(t, 4, "tools/call", map[string]any{"name": "attribution_describe_job", "arguments": map[string]any{"job": "../etc/passwd"}})
	bad := resultOf(t, raw.reply(t, 4))
	assert.Equal(t, true, bad["isError"], "bad input is a tool execution error")

	raw.send(t, 5, "tools/call", map[string]any{"name": "does_not_exist", "arguments": map[string]any{}})
	unknown, ok := raw.reply(t, 5)["error"].(map[string]any)
	require.True(t, ok, "an unknown tool is a protocol error")
	assert.InDelta(t, -32602, unknown["code"], 0)

	raw.send(t, 6, "tools/call", map[string]any{"name": "attribution_list_jobs", "arguments": map[string]any{}})
	listed := resultOf(t, raw.reply(t, 6))
	assert.NotNil(t, listed["structuredContent"])
	assert.NotEmpty(t, listed["content"], "structured results also come as text")

	raw.send(t, 7, "resources/list", map[string]any{})
	notFound, ok := raw.reply(t, 7)["error"].(map[string]any)
	require.True(t, ok, "an undeclared method is not found")
	assert.InDelta(t, -32601, notFound["code"], 0)

	_, err := raw.stdin.Write([]byte("this is not JSON\n"))
	require.NoError(t, err)

	parse, ok := (<-raw.replies)["error"].(map[string]any)
	require.True(t, ok, "a bad line gets an error")
	assert.InDelta(t, -32700, parse["code"], 0)

	raw.send(t, 8, "tools/call", map[string]any{"name": "attribution_service_status", "arguments": nil})
	status := resultOf(t, raw.reply(t, 8))
	assert.NotEqual(t, true, status["isError"], "null arguments are taken as none, and the session goes on")

	checks["bad_input_is_error"] = bad["isError"]
	checks["unknown_tool_code"] = unknown["code"]
	checks["undeclared_method_code"] = notFound["code"]
	checks["parse_error_code"] = parse["code"]
	checks["structured_and_text"] = listed["structuredContent"] != nil && listed["content"] != nil

	require.NoError(t, raw.stdin.Close())

	select {
	case err := <-raw.exited:
		t.Logf("the server exited: %v", err)
	case <-time.After(30 * time.Second):
		assert.Fail(t, "the server must exit when stdin closes")
	}

	checks["exits_on_stdin_close"] = true
	assert.True(t, strings.Contains(stderr.String(), "started: waiting for an MCP client"), "one startup line on stderr")

	save(t, "wire", "Raw JSON-RPC to the built binary on stdio, Service configured.", map[string]any{"checks": checks})
}
