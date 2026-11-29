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
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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

// readPanicRoot panics when a window is read, after the session was created.
type readPanicRoot struct{ LogRoot }

func (readPanicRoot) ReadWindow(*logroot.File) ([]byte, error) { panic("a bug") }

// A panic after the session exists still writes the audit line of that session: its full
// attributor ID and that it was deleted, never not_created with no ID.
func TestAPanicAfterCreateIsAuditedWithItsSession(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.server.root = readPanicRoot{LogRoot: h.root}

	assert.Equal(t, kindUnexpected, errorKind(t, h.call(t, diagnoseToolName, map[string]any{"job": "job-xid"})))
	assert.Contains(t, h.fake.routes(), "DELETE /v2/attributor/{id}")

	lines := h.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "failed", lines[0]["outcome"])
	assert.Equal(t, kindUnexpected, lines[0]["kind"])
	assert.Equal(t, "deleted", lines[0]["session"])
	assert.NotEmpty(t, lines[0]["attributor_id"])
}

// rawStdio is a session over this server's StdioTransport driven line by line.
type rawStdio struct {
	in    *io.PipeWriter
	lines chan string
}

func connectRaw(t *testing.T, h *harness) *rawStdio {
	t.Helper()

	raw, reply := connectRawAt(t, h, "2025-06-18")
	assert.Contains(t, reply, `"id":1,"result"`)

	return raw
}

// connectRawAt initializes at the given protocol revision and returns the initialize reply.
func connectRawAt(t *testing.T, h *harness, version string) (*rawStdio, string) {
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

	raw.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+version+`",`+
		`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	reply := raw.next(t)
	raw.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	return raw, reply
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

// A tools/call whose params do not decode (a name that is not a string, a _meta that is not
// an object) gets a fixed, bounded reply: the SDK would quote the whole params back, as large
// as the 16 MiB line, before any limit or bound runs. The session goes on.
func TestUndecodableCallParamsGetABoundedReply(t *testing.T) {
	raw := connectRaw(t, start(t, setup{noService: true}))

	for id, params := range []string{
		`{"name":5,"arguments":{"job":"` + strings.Repeat("A", 1<<20) + `"}}`,
		`{"name":"attribution_list_jobs","_meta":7}`,
		`{"name":["attribution_list_jobs"]}`,
	} {
		raw.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, id+10, params))

		reply := raw.next(t)
		assert.LessOrEqual(t, len(reply), maxErrorBytes, "params %d", id)
		assert.Contains(t, reply, fmt.Sprintf(`"id":%d`, id+10))
		assert.Contains(t, reply, `"code":-32602`)
		assert.Contains(t, reply, "invalid_arguments: ")
	}

	raw.send(t, `{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"attribution_list_jobs"}}`)
	assert.Contains(t, raw.next(t), `"id":20,"result"`, "a good call still runs")
}

// A JSON-RPC batch gets one fixed reply and runs nothing: not a tools/call with params that do
// not decode (which the SDK would quote back in full), not a good one. The session goes on.
func TestBatchesAreRefusedWithABoundedReply(t *testing.T) {
	h := start(t, setup{noService: true})
	raw := connectRaw(t, h)

	pad := strings.Repeat("A", 1<<20)
	for _, batch := range []string{
		`[{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":123,"pad":"` + pad + `"}}]`,
		`[{"jsonrpc":"2.0","id":8,"method":"tools/list","params":{"cursor":5,"pad":"` + pad + `"}}]`,
		`[{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"attribution_list_jobs"}}]`,
	} {
		raw.send(t, batch)
		assert.Equal(t, strings.TrimSpace(string(batchRefused)), raw.next(t))
	}

	assert.Empty(t, h.audit.lines(t), "no tool ran")

	raw.send(t, `{"jsonrpc":"2.0","id":20,"method":"ping"}`)
	assert.Equal(t, `{"jsonrpc":"2.0","id":20,"result":{}}`, raw.next(t))
}

// Every error reply is bounded, not only tools/call's: params another method cannot decode,
// and a tool name that is not a tool, would be quoted back in full by the SDK.
func TestEveryErrorReplyIsBounded(t *testing.T) {
	raw := connectRaw(t, start(t, setup{noService: true}))

	pad := strings.Repeat("A", 1<<20)
	for id, line := range []string{
		`{"jsonrpc":"2.0","id":30,"method":"tools/list","params":{"cursor":5,"pad":"` + pad + `"}}`,
		`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"` + pad + `"}}`,
		`{"jsonrpc":"2.0","id":32,"method":"initialize","params":{"protocolVersion":5,"pad":"` + pad + `"}}`,
	} {
		raw.send(t, line)

		reply := raw.next(t)
		assert.LessOrEqual(t, len(reply), maxErrorBytes, "line %d", id)
		assert.Contains(t, reply, fmt.Sprintf(`"id":%d`, id+30))
		assert.NotContains(t, reply, "AAAA", "line %d", id)
	}

	raw.send(t, `{"jsonrpc":"2.0","id":40,"method":"tools/list"}`)
	assert.Contains(t, raw.next(t), `"id":40,"result"`, "the session goes on")
}

// The bound keeps the code the SDK would send, for a wrapped error too, and leaves a short
// error alone.
func TestBoundErrorReplyKeepsTheCode(t *testing.T) {
	long := strings.Repeat("x", maxErrorBytes)
	invalidParams := &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid params"}
	id := func(n float64) jsonrpc.ID {
		made, err := jsonrpc.MakeID(n)
		require.NoError(t, err)

		return made
	}

	bounded, ok := boundErrorReply(&jsonrpc.Response{
		ID: id(1), Error: fmt.Errorf("handling 'tools/list': %w: %s", invalidParams, long),
	})
	require.True(t, ok)
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), bounded.Error.(*jsonrpc.Error).Code)
	assert.Equal(t, oversizedErrorMessage, bounded.Error.Error())

	bounded, ok = boundErrorReply(&jsonrpc.Response{
		ID: id(2), Error: &jsonrpc.Error{Code: -32000, Message: "m", Data: json.RawMessage(`"` + long + `"`)},
	})
	require.True(t, ok)
	assert.Equal(t, int64(-32000), bounded.Error.(*jsonrpc.Error).Code)

	_, ok = boundErrorReply(&jsonrpc.Response{ID: id(3), Error: invalidParams})
	assert.False(t, ok)

	_, ok = boundErrorReply(&jsonrpc.Response{ID: id(4), Result: json.RawMessage(`{}`)})
	assert.False(t, ok)
}

// Revisions before 2025-06-18 require JSON-RPC batches, which this server refuses, so a
// client asking for one is answered with a revision the server does support.
func TestRevisionsWithBatchesAreNotNegotiated(t *testing.T) {
	assert.NotContains(t, protocolVersions(), "2025-03-26")
	assert.NotContains(t, protocolVersions(), "2024-11-05")
	assert.Contains(t, protocolVersions(), "2025-06-18")

	for _, old := range []string{"2025-03-26", "2024-11-05"} {
		_, reply := connectRawAt(t, start(t, setup{noService: true}), old)

		var answer struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal([]byte(reply), &answer), reply)
		assert.GreaterOrEqual(t, answer.Result.ProtocolVersion, oldestProtocol, "asked for %s", old)
	}
}
