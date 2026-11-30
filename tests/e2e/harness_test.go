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

// Package e2e drives the built server binary over MCP on stdio, as a client would, against
// the real lab Service (make lab-up: the pinned upstream Service 2.0.0 in its own container)
// and the staged upstream corpus (testdata/lab). The corpus verdicts are checked against
// upstream's own expected outcomes (sample-jobs.json), the way upstream's
// .ci/run-end-to-end-tests.sh checks them. `make e2e` runs it; E2E_RESULTS writes the results.
//
// The tests run one at a time (no t.Parallel): the build machine is shared and the Service
// has one worker.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	latestProtocol = "2026-07-28"
	callTimeout    = 5 * time.Minute
	// The staged corpus and its manifest, from upstream at the pin.
	corpusDir   = "../../testdata/lab/sample-data"
	corpusRows  = "../../testdata/goldens/corpus-rows.json"
	manifestRel = "../../testdata/lab/sample-data/sample-jobs.json"
	// The Service's uid in the lab image (lab/service/pin.env LAB_UID).
	serviceUID = "10001"
)

var binary = os.Getenv("E2E_BINARY")

// machineLabel is the label written into every result file: RESULTS_LABEL (make e2e passes
// it), or the build machine and its architecture.
func machineLabel() string {
	if label := os.Getenv("RESULTS_LABEL"); label != "" {
		return label
	}

	return "build machine (" + runtime.GOARCH + ")"
}

// labPort is the published port of the lab Service.
func labPort(t *testing.T) string {
	t.Helper()

	port := os.Getenv("LAB_PORT")
	require.Regexp(t, `^[0-9]{4,5}$`, port, "set LAB_PORT to the lab Service's port (make lab-up)")

	return port
}

func serviceURL(t *testing.T) string { return "http://127.0.0.1:" + labPort(t) }

func needBinary(t *testing.T) {
	t.Helper()
	require.NotEmpty(t, binary, "set E2E_BINARY to the built server (make e2e builds it)")
}

// safeBuffer collects a server's stderr, which holds its audit lines.
type safeBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *safeBuffer) Write(data []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.buffer.Write(data)
}

func (b *safeBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.buffer.String()
}

// copyTree copies a corpus directory into a log root with modes the server accepts
// (the build machine's umask is 002, and a group-writable root is refused).
func copyTree(t *testing.T, from, to string) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relative, _ := filepath.Rel(from, path)
		target := filepath.Join(to, relative)

		if entry.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}

			return os.Chmod(target, 0o755)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(target, data, 0o644)
	}))
}

// row is one contexts.json row.
type row = map[string]any

// stageRoot builds a log root: the corpus logs and rows when withCorpus is set, plus any
// extra rows. It returns the root's path.
func stageRoot(t *testing.T, withCorpus bool, extra ...row) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))

	rows := []row{}

	if withCorpus {
		copyTree(t, filepath.Join(corpusDir, "applog"), filepath.Join(dir, "applog"))
		copyTree(t, filepath.Join(corpusDir, "syslog"), filepath.Join(dir, "syslog"))

		raw, err := os.ReadFile(corpusRows)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &rows))
		require.Len(t, rows, 118)
	}

	for _, d := range []string{"applog", "syslog"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}

	rows = append(rows, extra...)

	encoded, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), encoded, 0o644))

	return dir
}

// writeFile writes one log file under a root, making its directories.
func writeFile(t *testing.T, root, relative string, data []byte) {
	t.Helper()

	path := filepath.Join(root, relative)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

// serverCommand starts the binary with only the given settings: no PATH, HOME or proxy
// variables reach it.
func serverCommand(t *testing.T, root string, settings map[string]string) *exec.Cmd {
	t.Helper()
	needBinary(t)

	command := exec.Command(binary) //nolint:gosec // The test's own build.
	command.Env = []string{"ATTRIBUTION_MCP_LOG_ROOT=" + root}

	for key, value := range settings {
		command.Env = append(command.Env, key+"="+value)
	}

	command.Stderr = os.Stderr

	return command
}

// withService are the settings for the lab Service, one diagnosis a second.
func withService(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()

	settings := map[string]string{
		"ATTRIBUTION_MCP_SERVICE_URL":               serviceURL(t),
		"ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS": "1",
	}

	for key, value := range extra {
		settings[key] = value
	}

	return settings
}

func connect(t *testing.T, command *exec.Cmd) *mcp.ClientSession {
	t.Helper()

	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "test"}, nil)

	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: command}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	return session
}

// call runs one tool and returns its result and how long it took.
func call(t *testing.T, session *mcp.ClientSession, tool string, arguments map[string]any) (*mcp.CallToolResult, time.Duration) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()

	if arguments == nil {
		arguments = map[string]any{}
	}

	start := time.Now()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
	require.NoError(t, err, tool)

	return result, time.Since(start)
}

func message(result *mcp.CallToolResult) string {
	if len(result.Content) > 0 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok {
			return text.Text
		}
	}

	return ""
}

// decode reads a result's structured content into out.
func decode(t *testing.T, result *mcp.CallToolResult, out any) {
	t.Helper()
	require.False(t, result.IsError, message(result))

	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(encoded, out))
}

func asMap(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()

	out := map[string]any{}
	decode(t, result, &out)

	return out
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()

	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)

	names := []string{}
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}

	return names
}

// unfence removes this call's fence markers from a value the server fenced.
func unfence(text, marker string) string {
	return strings.NewReplacer("<"+marker+">", "", "</"+marker+">", "").Replace(text)
}

// audit is one audit line from the server's stderr.
type audit struct {
	Message      string `json:"msg"`
	Tool         string `json:"tool"`
	Job          string `json:"job"`
	Outcome      string `json:"outcome"`
	Kind         string `json:"kind"`
	AttributorID string `json:"attributor_id"`
	Session      string `json:"session"`
	BytesSent    int64  `json:"bytes_sent"`
	Sent         int    `json:"observations_sent"`
	Failed       int    `json:"observations_failed"`
	Duplicate    int    `json:"observations_duplicate"`
	DurationMS   int64  `json:"duration_ms"`
	CacheHit     bool   `json:"cache_hit"`
}

// audits returns every diagnose audit line in a server's stderr.
func audits(t *testing.T, stderr string) []audit {
	t.Helper()

	out := []audit{}

	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(line, `"msg":"diagnose"`) {
			continue
		}

		var a audit
		require.NoError(t, json.Unmarshal([]byte(line), &a), line)
		out = append(out, a)
	}

	return out
}

// waitForAudit waits until stderr holds n diagnose audit lines.
func waitForAudit(t *testing.T, stderr *safeBuffer, n int, within time.Duration) []audit {
	t.Helper()

	deadline := time.Now().Add(within)

	for time.Now().Before(deadline) {
		if lines := audits(t, stderr.String()); len(lines) >= n {
			return lines
		}

		time.Sleep(20 * time.Millisecond)
	}

	require.FailNow(t, "no audit line", "wanted %d within %s; stderr:\n%s", n, within, stderr.String())

	return nil
}

// serviceCall is one debug line the server writes per Service call when started with -d.
type serviceCall struct {
	Time      time.Time `json:"time"`
	Message   string    `json:"msg"`
	Route     string    `json:"route"`
	ErrorKind string    `json:"error_kind"`
	Status    int       `json:"status"`
	Seconds   float64   `json:"seconds"`
}

// serviceCalls returns the server's debug lines for its calls to the Service, in order.
func serviceCalls(t *testing.T, stderr string) []serviceCall {
	t.Helper()

	out := []serviceCall{}

	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(line, `"msg":"call to the Service"`) {
			continue
		}

		var c serviceCall
		require.NoError(t, json.Unmarshal([]byte(line), &c), line)
		out = append(out, c)
	}

	return out
}

func waitForExit(command *exec.Cmd, within time.Duration) error {
	deadline := time.Now().Add(within)

	for time.Now().Before(deadline) {
		if command.ProcessState != nil || command.Process.Signal(syscall.Signal(0)) != nil {
			return nil
		}

		time.Sleep(20 * time.Millisecond)
	}

	return errors.New("the server did not exit")
}

// The lab Service, spoken to directly by the test (never by the server under test) to check
// what reached it.

var metricLine = regexp.MustCompile(`^http_requests_total\{handler="([^"]*)",method="([A-Z]+)",status="([0-9a-z]+)"\} ([0-9.e+]+)$`)

// metrics are the Service's request counters, keyed "METHOD handler status".
type metrics map[string]float64

func readMetrics(t *testing.T) metrics {
	t.Helper()

	response, err := http.Get(serviceURL(t) + "/metrics") //nolint:noctx // A test probe of the lab.
	require.NoError(t, err)

	defer func() { _ = response.Body.Close() }()

	require.Equal(t, http.StatusOK, response.StatusCode)

	out := metrics{}
	scanner := bufio.NewScanner(response.Body)

	for scanner.Scan() {
		if m := metricLine.FindStringSubmatch(scanner.Text()); m != nil {
			value, err := strconv.ParseFloat(m[4], 64)
			require.NoError(t, err)

			out[m[2]+" "+m[1]+" "+m[3]] = value
		}
	}

	require.NoError(t, scanner.Err())

	return out
}

func (m metrics) since(before metrics, key string) int {
	return int(m[key] - before[key])
}

const (
	creates      = "POST /v2/attributor 2xx"
	observations = "POST /v2/attributor/{att_id}/observation 2xx"
	attributions = "GET /v2/attributor/{att_id}/attribution 2xx"
	deletes      = "DELETE /v2/attributor/{att_id} 2xx"
)

// deleteStatus sends a DELETE for an attributor ID straight to the Service; 404 proves the
// session is gone.
func deleteStatus(t *testing.T, id string) int {
	t.Helper()
	require.Regexp(t, `^[0-9]{1,20}$`, id)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, serviceURL(t)+"/v2/attributor/"+id, nil)
	require.NoError(t, err)

	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)

	_ = response.Body.Close()

	return response.StatusCode
}

// labContainer is the lab Service's container name (make e2e passes it from pin.env).
func labContainer(t *testing.T) string {
	t.Helper()

	container := os.Getenv("LAB_CONTAINER")
	require.Regexp(t, `^[A-Za-z0-9][A-Za-z0-9_.-]*$`, container, "set LAB_CONTAINER to the lab Service's container (make e2e)")

	return container
}

// serviceLogSince returns the lab container's log since a time.
func serviceLogSince(t *testing.T, since time.Time) string {
	t.Helper()

	container := labContainer(t)

	//nolint:gosec // The lab's own container name.
	output, err := exec.Command("docker", "logs", "--since", since.UTC().Format(time.RFC3339), container).CombinedOutput()
	require.NoError(t, err, string(output))

	return string(output)
}

// silentListener accepts connections on a loopback port and never answers. It returns the
// port and a count of accepted connections.
func silentListener(t *testing.T) (string, *atomic.Int32) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var (
		accepted atomic.Int32
		mutex    sync.Mutex
		held     []net.Conn
	)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			accepted.Add(1)
			mutex.Lock()
			held = append(held, conn)
			mutex.Unlock()
		}
	}()

	t.Cleanup(func() {
		_ = listener.Close()

		mutex.Lock()
		defer mutex.Unlock()

		for _, conn := range held {
			_ = conn.Close()
		}
	})

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return port, &accepted
}

// closedPort is a loopback port nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	return port
}

// Results.

// save writes one result file to E2E_RESULTS, after a leak check: no host name and no
// path of the log root may appear in it.
func save(t *testing.T, name, claim string, body map[string]any) {
	t.Helper()

	directory := os.Getenv("E2E_RESULTS")
	if directory == "" {
		return
	}

	document := map[string]any{
		"machine": machineLabel(), "case": name, "claim": claim,
		"recorded": time.Now().UTC().Format(time.RFC3339),
	}

	for key, value := range body {
		document[key] = value
	}

	encoded, err := json.MarshalIndent(document, "", "  ")
	require.NoError(t, err)

	leakFree(t, string(encoded))

	if t.Failed() {
		t.Logf("%s not written: the test failed", name)
		return
	}

	require.NoError(t, os.MkdirAll(directory, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(directory, name+".json"), append(encoded, '\n'), 0o644))
}

// leakFree fails when the host name (as a whole word, whatever its length), a temporary
// path or the home path is in text.
func leakFree(t *testing.T, text string) {
	t.Helper()

	host, err := os.Hostname()
	require.NoError(t, err)
	require.NotEmpty(t, host)
	require.NotRegexp(t, `(?i)(^|[^A-Za-z0-9])`+regexp.QuoteMeta(host)+`($|[^A-Za-z0-9])`, text,
		"the host name must not appear in results")

	require.NotContains(t, text, os.TempDir(), "no temporary path may appear in results")

	if home, err := os.UserHomeDir(); err == nil {
		require.NotContains(t, text, home, "no home path may appear in results")
	}

	if name := os.Getenv("USER"); name != "" {
		require.NotRegexp(t, `(^|[^A-Za-z0-9])`+regexp.QuoteMeta(name)+`($|[^A-Za-z0-9])`, text,
			"the user name must not appear in results")
	}
}

// record is one saved tool call.
func record(t *testing.T, tool string, arguments map[string]any, result *mcp.CallToolResult, took time.Duration) map[string]any {
	t.Helper()

	saved := map[string]any{"tool": tool, "arguments": arguments, "is_error": result.IsError, "duration_ms": took.Milliseconds()}
	if result.IsError {
		saved["message"] = message(result)
	} else {
		saved["result"] = asMap(t, result)
	}

	return saved
}

// rawServer speaks JSON-RPC to the server directly, one line at a time, so a test sees
// exactly what is on the wire rather than what the SDK's client makes of it.
type rawServer struct {
	stdin   io.WriteCloser
	replies chan map[string]any
	exited  chan error
	command *exec.Cmd
}

func startRaw(t *testing.T, command *exec.Cmd) *rawServer {
	t.Helper()

	stdin, err := command.StdinPipe()
	require.NoError(t, err)

	stdout, err := command.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())

	raw := &rawServer{stdin: stdin, replies: make(chan map[string]any, 64), exited: make(chan error, 1), command: command}

	go func() {
		defer close(raw.replies)

		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 1<<20), 4<<20)

		for scanner.Scan() {
			var reply map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil {
				reply = map[string]any{"notJSON": scanner.Text()}
			}

			raw.replies <- reply
		}

		raw.exited <- command.Wait()
	}()

	t.Cleanup(func() {
		_ = stdin.Close()
		_ = command.Process.Kill()
	})

	return raw
}

func (r *rawServer) send(t *testing.T, id int, method string, params map[string]any) {
	t.Helper()

	params["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    latestProtocol,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}

	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	require.NoError(t, err)

	_, err = r.stdin.Write(append(line, '\n'))
	require.NoError(t, err)
}

func (r *rawServer) cancel(t *testing.T, id int) {
	t.Helper()

	line := fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`+"\n", id)
	_, err := r.stdin.Write([]byte(line))
	require.NoError(t, err)
}

func (r *rawServer) reply(t *testing.T, id int) map[string]any {
	t.Helper()

	select {
	case reply, open := <-r.replies:
		require.True(t, open, "the server closed stdout")
		require.Nil(t, reply["notJSON"], "stdout must hold only MCP messages")
		require.InDelta(t, id, reply["id"], 0, "reply: %v", reply)

		return reply
	case <-time.After(time.Minute):
		require.FailNow(t, "no reply", "request %d", id)
		return nil
	}
}

func resultOf(t *testing.T, reply map[string]any) map[string]any {
	t.Helper()

	result, ok := reply["result"].(map[string]any)
	require.True(t, ok, "reply: %v", reply)

	return result
}
