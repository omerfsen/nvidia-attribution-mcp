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

package svcclient

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A recording fake Attribution Service on a real loopback listener.

const testID = "717858980224593030"

type call struct {
	at     time.Time
	header http.Header
	method string
	route  string
	path   string
	query  string
}

type fake struct {
	handlers map[string]http.HandlerFunc
	server   *httptest.Server
	calls    []call
	mu       sync.Mutex
}

func newFake(t *testing.T) *fake {
	t.Helper()

	f := &fake{handlers: map[string]http.HandlerFunc{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)

	return f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	route := routeOf(r.Method, r.URL.Path)

	f.mu.Lock()
	f.calls = append(f.calls, call{
		at: time.Now(), header: r.Header.Clone(), method: r.Method, route: route, path: r.URL.Path, query: r.URL.RawQuery,
	})
	handler := f.handlers[route]
	f.mu.Unlock()

	if handler != nil {
		handler(w, r)
		return
	}

	defaultHandler(w, r, route)
}

func defaultHandler(w http.ResponseWriter, r *http.Request, route string) {
	w.Header().Set("Content-Type", "application/json")

	switch route {
	case RouteHealthz:
		_, _ = w.Write([]byte("null"))
	case RouteOpenAPI:
		_, _ = w.Write([]byte(`{"openapi":"3.1.0","info":{"title":"x","version":"2.0.0"},"paths":{}}`))
	case RouteCreate:
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"attributor_id":"` + testID + `","model_type":"NewResponseV2"}`))
	case RouteObservation:
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"observation_id":-35375116567369637,"ingest":{"accepted":3,"dropped":{"unknown_node":1}},` +
			`"model_type":"ObservationResponseV2"}`))
	case RouteAttribution:
		_, _ = w.Write([]byte(`{"model_type":"AttributionResponseV2","verdict":{}}`))
	case RouteDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fake) on(route string, handler http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.handlers[route] = handler
}

func (f *fake) recorded() []call {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]call(nil), f.calls...)
}

func (f *fake) count(route string) int {
	n := 0

	for _, c := range f.recorded() {
		if c.route == route {
			n++
		}
	}

	return n
}

func (f *fake) last(route string) call {
	var found call

	for _, c := range f.recorded() {
		if c.route == route {
			found = c
		}
	}

	return found
}

func (f *fake) port(t *testing.T) int {
	t.Helper()

	_, port, err := net.SplitHostPort(f.server.Listener.Addr().String())
	require.NoError(t, err)

	n, err := strconv.Atoi(port)
	require.NoError(t, err)

	return n
}

// testConfig has short timeouts so failure paths run fast.
func testConfig(port int) Config {
	return Config{
		Host: "127.0.0.1", Port: port, RequestTimeout: 300 * time.Millisecond, CallTimeout: 5 * time.Second,
		StatusTimeout: 300 * time.Millisecond, DeleteTimeout: 300 * time.Millisecond,
		CancelGrace: 200 * time.Millisecond, ShutdownGrace: 2 * time.Second, UserAgent: "nvidia-attribution-mcp/test",
	}
}

func (f *fake) client(t *testing.T, edit ...func(*Config)) *Client {
	t.Helper()

	config := testConfig(f.port(t))
	// The owner check runs in every test, against this process's own listener.
	uid := uint32(os.Getuid())
	config.OwnerUID = &uid

	for _, e := range edit {
		e(&config)
	}

	client, err := New(config)
	require.NoError(t, err)

	return client
}

// twoObservations is a plan with two small observations.
func twoObservations() Plan {
	return planOf(2)
}

func planOf(n int) Plan {
	sent := 0

	return Plan{
		Info: []byte(`{"workload":{},"metadata":{}}`),
		Next: func(context.Context) (Item, bool) {
			if sent >= n {
				return Item{}, false
			}

			sent++

			return Item{Ref: sent - 1, Body: []byte(`{"context":{"time_interval":{"start":null,"end":null},"source":"applog"},"body":"[]"}`)}, true
		},
	}
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

// hang answers only after the client gave up (or after a long time).
func hang(w http.ResponseWriter, r *http.Request) {
	// The server only notices a closed connection once the body is read.
	_, _ = io.Copy(io.Discard, r.Body)

	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}

	w.WriteHeader(http.StatusCreated)
}

// hangUp closes the connection without an answer.
func hangUp(w http.ResponseWriter, _ *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return
	}

	conn, _, err := hijacker.Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func routesOf(calls []call) string {
	var out []string
	for _, c := range calls {
		out = append(out, c.route)
	}

	return strings.Join(out, " | ")
}
