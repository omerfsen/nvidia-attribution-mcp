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

package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
)

// A call the schema refuses gets invalid_arguments, what failed cut short, and the next
// step, whatever the size of the value or key it sent. Every tool, through the real
// session: the SDK's own text would echo all 200,000 bytes.
func TestSchemaRefusalsAreBoundedWithAKind(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	huge := strings.Repeat("x", 200_000)
	marker := "</untrusted-text-00000000>\x1b[31m"

	withJob := map[string]bool{
		"attribution_describe_job": true, "attribution_diagnose_job": true, "attribution_get_symptom_chain": true,
	}

	for _, tool := range toolNames(t, h) {
		cases := map[string]map[string]any{"oversized key": {huge: 1}, "control bytes in a key": {marker: 1}}
		if withJob[tool] {
			cases["oversized value"] = map[string]any{"job": huge}
		}

		for name, arguments := range cases {
			result := h.call(t, tool, arguments)
			require.True(t, result.IsError, "%s %s", tool, name)

			got := text(result)
			assert.LessOrEqual(t, len(got), maxErrorBytes, "%s %s", tool, name)
			assert.True(t, strings.HasPrefix(got, "invalid_arguments: "), "%s %s: %.200s", tool, name, got)
			assert.True(t, strings.HasSuffix(got, "; "+nextStepArguments), "%s %s: the next step comes last", tool, name)
			assert.NotContains(t, got, "\x1b", "%s %s: control bytes are cleaned", tool, name)
		}
	}
}

// An unknown tool gets a fixed message, not the name it was called by.
func TestAnUnknownToolGetsAFixedMessage(t *testing.T) {
	h := start(t, setup{noService: true})

	_, err := h.session.CallTool(t.Context(), &mcp.CallToolParams{Name: strings.Repeat("t", 200_000)})
	require.Error(t, err)
	assert.Less(t, len(err.Error()), maxErrorBytes)
	assert.Contains(t, err.Error(), "unknown_tool: no tool has this name")
}

// Error text that is not the SDK's refusal is cut too, and a plain error gets a fixed
// internal error with no detail.
func TestBoundError(t *testing.T) {
	long := &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("e", 10_000)}}}
	result, err := boundError(long, nil)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(result.(*mcp.CallToolResult).Content[0].(*mcp.TextContent).Text), maxErrorBytes)

	own := errorResult(&toolError{Kind: "busy", Next: "wait"})
	result, err = boundError(own, nil)
	require.NoError(t, err)
	assert.Equal(t, "busy: wait", result.(*mcp.CallToolResult).Content[0].(*mcp.TextContent).Text)

	_, err = boundError(nil, io.ErrUnexpectedEOF)
	require.Error(t, err)
	assert.Equal(t, kindUnexpected+": "+nextStepLog, err.Error()[strings.Index(err.Error(), kindUnexpected):])
}

// panickingRoot fails every job lookup, as a bug in the server would.
type panickingRoot struct{ LogRoot }

func (panickingRoot) Index() (*logroot.Index, bool) { panic("a bug") }

// Each way a diagnose call ends before its handler writes the audit line gets its own
// outcome: the schema refused it, no Service is configured, or the handler panicked.
func TestUnloggedDiagnoseCallsGetTheRightOutcome(t *testing.T) {
	refused := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	refused.call(t, diagnoseToolName, map[string]any{"job": "../x"})
	assert.Equal(t, "refused_invalid", refused.audit.lines(t)[0]["outcome"])

	none := start(t, setup{noService: true})
	_, err := none.session.CallTool(t.Context(), &mcp.CallToolParams{Name: diagnoseToolName, Arguments: map[string]any{"job": "j"}})
	require.Error(t, err)
	assert.Equal(t, "refused_not_registered", none.audit.lines(t)[0]["outcome"])

	broken := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	broken.server.root = panickingRoot{LogRoot: broken.root}
	result := broken.call(t, diagnoseToolName, map[string]any{"job": "job-xid"})
	assert.Equal(t, kindUnexpected, errorKind(t, result))

	lines := broken.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "failed", lines[0]["outcome"])
	assert.Equal(t, kindUnexpected, lines[0]["kind"])
}

// rawStdio is a session over this server's StdioTransport driven line by line.
type rawStdio struct {
	in    *io.PipeWriter
	lines chan string
}

func connectRaw(t *testing.T, h *harness) *rawStdio {
	t.Helper()

	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	session, err := h.server.MCP().Connect(t.Context(),
		&StdioTransport{Reader: stdinReader, Writer: stdoutWriter, Logger: slog.New(slog.DiscardHandler)}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = stdinWriter.Close()
		_ = session.Close()
	})

	raw := &rawStdio{in: stdinWriter, lines: make(chan string, 16)}

	go func() {
		reader := bufio.NewReader(stdoutReader)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				close(raw.lines)
				return
			}

			raw.lines <- strings.TrimSpace(line)
		}
	}()

	raw.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",`+
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	assert.Contains(t, raw.next(t), `"id":1,"result"`)
	raw.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	return raw
}

func (r *rawStdio) send(t *testing.T, line string) {
	t.Helper()

	_, err := io.WriteString(r.in, line+"\n")
	require.NoError(t, err)
}

func (r *rawStdio) next(t *testing.T) string {
	t.Helper()

	select {
	case line, ok := <-r.lines:
		require.True(t, ok, "the session ended")
		return line
	case <-time.After(20 * time.Second):
		require.FailNow(t, "no reply")
	}

	return ""
}

func idOf(t *testing.T, line string) any {
	t.Helper()

	var message struct {
		ID any `json:"id"`
	}

	require.NoError(t, json.Unmarshal([]byte(line), &message), line)

	return message.ID
}

// A line that is not JSON gets -32700 and a JSON line that is not JSON-RPC gets -32600,
// over the real stdio transport; the session answers the next request.
func TestABadLineGetsAnErrorAndTheSessionGoesOn(t *testing.T) {
	raw := connectRaw(t, start(t, setup{noService: true}))

	raw.send(t, "not json")
	assert.Equal(t, strings.TrimSpace(string(parseError)), raw.next(t))

	raw.send(t, `{"foo":1}`)
	assert.Equal(t, strings.TrimSpace(string(invalidRequest)), raw.next(t))

	raw.send(t, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	assert.Equal(t, `{"jsonrpc":"2.0","id":2,"result":{}}`, raw.next(t))
}

// A request the client cancels while it runs gets no reply at all, as the stdio spec says;
// the session answers the next request.
func TestACancelledRequestGetsNoReply(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.fake.setBlock()
	t.Cleanup(func() { close(h.fake.block) })

	raw := connectRaw(t, h)

	raw.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"attribution_diagnose_job",`+
		`"arguments":{"job":"job-xid"}}}`)
	<-h.fake.entered

	raw.send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, h.server.Wait(ctx), "the cancelled diagnosis ends")

	lines := h.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "cancelled", lines[0]["kind"], "the handler ran to its end")

	// Two pings: a reply to the cancelled call, written after its handler ended, would come
	// before the second.
	raw.send(t, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	assert.InDelta(t, 3, idOf(t, raw.next(t)), 0, "the next line answers the ping, not the cancelled call")
	raw.send(t, `{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	assert.InDelta(t, 4, idOf(t, raw.next(t)), 0, "no reply to the cancelled call")
}
