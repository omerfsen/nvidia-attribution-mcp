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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
)

// reply is one canned Service answer.
type reply struct {
	Body     json.RawMessage  `json:"body,omitempty"`
	Dropped  map[string]int64 `json:"dropped,omitempty"`
	ID       *int64           `json:"id,omitempty"`
	Accepted *int64           `json:"accepted,omitempty"`
	Status   int              `json:"status,omitempty"`
}

// serviceScript is service.json: how the fake Service answers. Observation replies go in
// sending order; one not listed answers 201 with ID 1001+k and one entry accepted.
type serviceScript struct {
	Attribution  reply   `json:"attribution"`
	Version      string  `json:"version,omitempty"`
	Observations []reply `json:"observations,omitempty"`
	Create       reply   `json:"create"`
	Delete       reply   `json:"delete"`
	OpenAPI      reply   `json:"openapi"`
	Healthz      reply   `json:"healthz"`
}

type seenRequest struct {
	Header http.Header
	Method string
	Route  string
	Bytes  int
}

// fakeService stands in for the Attribution Service's /v2 API. It answers from a script and
// records every request.
type fakeService struct {
	server  *httptest.Server
	script  serviceScript
	seen    []seenRequest
	mu      sync.Mutex
	block   chan struct{} // when set, the attribution GET waits on it
	entered chan struct{}
	nextObs int
}

func newFakeService(t *testing.T, script serviceScript) *fakeService {
	t.Helper()

	fake := &fakeService{script: script}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)

	return fake
}

func routeOf(method, path string) string {
	parts := strings.Split(path, "/")
	if len(parts) >= 4 && parts[1] == "v2" && parts[2] == "attributor" {
		parts[3] = "{id}"
	}

	return method + " " + strings.Join(parts, "/")
}

func (f *fakeService) serve(writer http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	route := routeOf(request.Method, request.URL.Path)

	f.mu.Lock()
	f.seen = append(f.seen, seenRequest{Method: request.Method, Route: route, Header: request.Header.Clone(), Bytes: len(body)})
	script := f.script
	block, entered := f.block, f.entered
	index := 0

	if route == "POST /v2/attributor/{id}/observation" {
		index = f.nextObs
		f.nextObs++
	}
	f.mu.Unlock()

	answer := func(r reply, status int, fallback string) {
		if r.Status != 0 {
			status = r.Status
		}

		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)

		if r.Body != nil {
			_, _ = writer.Write(r.Body)
		} else if fallback != "" {
			_, _ = writer.Write([]byte(fallback))
		}
	}

	switch route {
	case "GET /v2/healthz":
		answer(script.Healthz, http.StatusOK, "null")
	case "GET /openapi.json":
		version := script.Version
		if version == "" {
			version = "2.0.0"
		}

		answer(script.OpenAPI, http.StatusOK, `{"openapi":"3.1.0","info":{"version":"`+version+`"}}`)
	case "POST /v2/attributor":
		answer(script.Create, http.StatusCreated, `{"attributor_id":"717858980224593030","model_type":"NewResponseV2"}`)
	case "POST /v2/attributor/{id}/observation":
		r := reply{}
		if index < len(script.Observations) {
			r = script.Observations[index]
		}

		id := int64(1001 + index)
		if r.ID != nil {
			id = *r.ID
		}

		accepted := int64(1)
		if r.Accepted != nil {
			accepted = *r.Accepted
		}

		dropped, _ := json.Marshal(r.Dropped)
		if r.Dropped == nil {
			dropped = []byte("{}")
		}

		status := r.Status
		if status == 0 {
			status = http.StatusCreated
		}

		fallback := fmt.Sprintf(`{"ingest":{"accepted":%d,"dropped":%s},"model_type":"ObservationResponseV2","observation_id":%d}`,
			accepted, dropped, id)
		if status == http.StatusConflict {
			fallback = fmt.Sprintf(`{"model_type":"DuplicateObservationErrorV2","obs_id":%d}`, id)
		}

		answer(reply{Status: status, Body: r.Body}, status, fallback)
	case "GET /v2/attributor/{id}/attribution":
		if block != nil {
			close(entered)
			select {
			case <-block:
			case <-request.Context().Done():
				return
			}
		}

		answer(script.Attribution, http.StatusOK, "")
	case "DELETE /v2/attributor/{id}":
		answer(script.Delete, http.StatusNoContent, "")
	default:
		http.NotFound(writer, request)
	}
}

func (f *fakeService) requests() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]seenRequest(nil), f.seen...)
}

func (f *fakeService) routes() []string {
	out := []string{}
	for _, r := range f.requests() {
		out = append(out, r.Route)
	}

	return out
}

func (f *fakeService) setBlock() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.block, f.entered = make(chan struct{}), make(chan struct{})
}

func (f *fakeService) port(t *testing.T) int {
	t.Helper()

	_, port, err := net.SplitHostPort(f.server.Listener.Addr().String())
	require.NoError(t, err)

	value, err := strconv.Atoi(port)
	require.NoError(t, err)

	return value
}

// countingRoot wraps the real log root and counts every access a tool makes to the job
// directories. Index (contexts.json) is not counted: every job lookup needs it.
type countingRoot struct {
	*logroot.Root

	inventories atomic.Int64
	hashes      atomic.Int64
	reads       atomic.Int64
	glances     atomic.Int64
}

func (c *countingRoot) Inventory(row *logroot.Row, sources logroot.Sources) *logroot.Inventory {
	c.inventories.Add(1)
	return c.Root.Inventory(row, sources)
}

func (c *countingRoot) Hash(inv *logroot.Inventory) {
	c.hashes.Add(1)
	c.Root.Hash(inv)
}

func (c *countingRoot) ReadWindow(f *logroot.File) ([]byte, error) {
	c.reads.Add(1)
	return c.Root.ReadWindow(f)
}

func (c *countingRoot) Glance(row *logroot.Row) logroot.Glance {
	c.glances.Add(1)
	return c.Root.Glance(row)
}

func (c *countingRoot) accesses() int64 {
	return c.inventories.Load() + c.hashes.Load() + c.reads.Load() + c.glances.Load()
}

// syncBuffer collects audit lines written from several goroutines.
type syncBuffer struct {
	buffer bytes.Buffer
	mu     sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.Write(p)
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	var out []map[string]any

	for _, line := range strings.Split(strings.TrimSpace(b.buffer.String()), "\n") {
		if line == "" {
			continue
		}

		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		out = append(out, entry)
	}

	return out
}

type harness struct {
	server  *Server
	session *mcp.ClientSession
	fake    *fakeService
	root    *countingRoot
	audit   *syncBuffer
	stop    context.CancelCauseFunc
	dir     string
	// deadline bounds each call: 60 s, or 30 minutes with setup.slow.
	deadline time.Duration
}

type setup struct {
	script serviceScript
	// files maps a path inside the log root to its content; contexts.json among them.
	files map[string]string
	// from copies a directory into the log root first.
	from string
	// noService leaves the Service unconfigured, so the diagnose tools are absent.
	noService bool
	// limited keeps the diagnose interval; other tests lift it.
	limited  bool
	cacheMiB int64
	// cancelGrace and shutdownGrace replace svcclient's 5 s and 10 s when set.
	cancelGrace, shutdownGrace time.Duration
	// slow gives a test that moves tens of MiB minutes, not seconds, for each request, the
	// whole diagnosis and the call: the race detector under amd64 emulation is that slow.
	slow bool
}

// copyTree copies a directory, making directories 0755 and files 0644 whatever git or the
// umask gave them, since the log root refuses group-writable modes.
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

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, name)

		for parent := filepath.Dir(path); parent != dir && parent != "."; parent = filepath.Dir(parent) {
			require.NoError(t, os.MkdirAll(parent, 0o755))
			require.NoError(t, os.Chmod(parent, 0o755))
		}

		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

func start(t *testing.T, opts setup) *harness {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))

	if opts.from != "" {
		copyTree(t, opts.from, dir)
	}

	writeFiles(t, dir, opts.files)

	if _, err := os.Stat(filepath.Join(dir, logroot.ContextsFile)); err != nil {
		writeFiles(t, dir, map[string]string{logroot.ContextsFile: "[]"})
	}

	opened, err := logroot.Open(dir, logroot.Options{MaxFileBytes: 8 << 20, MaxJobBytes: 64 << 20})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close() })

	root := &countingRoot{Root: opened}
	fake := newFakeService(t, opts.script)

	cacheMiB := opts.cacheMiB
	if cacheMiB == 0 {
		cacheMiB = 64
	}

	if cacheMiB < 0 {
		cacheMiB = 0
	}

	config := Config{
		Version: "test",
		Settings: settings.Settings{
			LogRoot: dir, ServiceHost: "127.0.0.1", ServicePort: fake.port(t), DiagnoseInterval: 10 * time.Second,
			RequestTimeout: 10 * time.Second, CallTimeout: 30 * time.Second, MaxFileBytes: 8 << 20,
			MaxJobBytes: 64 << 20, CacheBytes: cacheMiB << 20,
		},
	}

	var client *svcclient.Client

	if !opts.noService {
		requestTimeout, callTimeout := 10*time.Second, 30*time.Second
		if opts.slow {
			requestTimeout, callTimeout = 10*time.Minute, 20*time.Minute
		}

		client, err = svcclient.New(svcclient.Config{
			Host: "127.0.0.1", Port: fake.port(t), RequestTimeout: requestTimeout, CallTimeout: callTimeout,
			UserAgent: "nvidia-attribution-mcp/test", CancelGrace: opts.cancelGrace, ShutdownGrace: opts.shutdownGrace,
		})
		require.NoError(t, err)
	} else {
		config.Settings.ServiceHost, config.Settings.ServicePort = "", 0
	}

	shutdown, stop := context.WithCancelCause(t.Context())
	t.Cleanup(func() { stop(context.Canceled) })

	audit := &syncBuffer{}
	server := New(shutdown, config, root, client, slog.New(slog.NewJSONHandler(audit, nil)))

	if !opts.limited {
		server.diagnose = rate.NewLimiter(rate.Inf, 1)
	}

	serverSide, clientSide := mcp.NewInMemoryTransports()

	serverSession, err := server.MCP().Connect(t.Context(), serverSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	deadline := 60 * time.Second
	if opts.slow {
		deadline = 30 * time.Minute
	}

	return &harness{server: server, session: session, fake: fake, root: root, audit: audit, stop: stop, dir: dir,
		deadline: deadline}
}

func (h *harness) call(t *testing.T, tool string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()

	if arguments == nil {
		arguments = map[string]any{}
	}

	ctx, cancel := context.WithTimeout(t.Context(), h.deadline)
	defer cancel()

	result, err := h.session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
	require.NoError(t, err)

	return result
}

// raw is the exact JSON the server marshalled for a result: the SDK puts it in the text
// block, so this is the one place absent and null can be told apart.
func raw(t *testing.T, result *mcp.CallToolResult) []byte {
	t.Helper()

	require.False(t, result.IsError, "the call failed: %s", text(result))
	require.Len(t, result.Content, 1)

	content, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)

	return []byte(content.Text)
}

// structured decodes a successful result's JSON into out.
func structured[T any](t *testing.T, result *mcp.CallToolResult) T {
	t.Helper()

	var out T
	require.NoError(t, json.Unmarshal(raw(t, result), &out))

	return out
}

// text is everything a result shows a model, as one string.
func text(result *mcp.CallToolResult) string {
	var out strings.Builder

	for _, content := range result.Content {
		if part, ok := content.(*mcp.TextContent); ok {
			out.WriteString(part.Text)
		}
	}

	if result.StructuredContent != nil {
		raw, _ := json.Marshal(result.StructuredContent)
		out.Write(raw)
	}

	return out.String()
}

// errorKind is the kind an isError result starts with.
func errorKind(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()

	require.True(t, result.IsError, "expected an error, got %s", text(result))

	kind, _, _ := strings.Cut(text(result), ":")

	return kind
}
