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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigOnlyAcceptsLoopback(t *testing.T) {
	good := testConfig(18000)
	require.NoError(t, good.Validate())

	six := testConfig(18000)
	six.Host = "::1"
	require.NoError(t, six.Validate())
	assert.Equal(t, "[::1]:18000", six.Address())

	for _, host := range []string{"localhost", "0.0.0.0", "10.0.0.1", "127.0.0.2", "::", "[::1]", "127.0.0.1:80", ""} {
		bad := testConfig(18000)
		bad.Host = host
		assert.Error(t, bad.Validate(), host)
	}
}

// The six method and path pairs, and nothing else, ever leave the client.
func TestClientSendsOnlyTheSixRoutes(t *testing.T) {
	f := newFake(t)
	big := `{"pad":"` + strings.Repeat("x", MaxAttributionBytes) + `"}`

	f.on(RouteAttribution, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == queryFull {
			_, _ = w.Write([]byte(big)) // forces the second, verdict-only query
			return
		}

		defaultHandler(w, r, RouteAttribution)
	})

	// A 16 MiB reply takes far longer than 300 ms under the race detector's emulation.
	client := f.client(t, func(c *Config) { c.RequestTimeout, c.CallTimeout = 10*time.Minute, 20*time.Minute })
	client.Status(context.Background())

	_, err := client.Diagnose(context.Background(), twoObservations())
	require.NoError(t, err)

	seen := map[string]bool{}
	queries := map[string]bool{}

	for _, c := range f.recorded() {
		require.NotEmpty(t, c.route, "unexpected request %s %s", c.method, c.path)
		seen[c.route] = true

		if c.route == RouteAttribution {
			queries[c.query] = true
		} else {
			assert.Empty(t, c.query, c.route)
		}
	}

	routes := make([]string, 0, len(seen))
	for route := range seen {
		routes = append(routes, route)
	}

	want := Routes()
	sort.Strings(routes)
	sort.Strings(want)
	assert.Equal(t, want, routes, "all six pairs used, and only those")
	assert.Equal(t, map[string]bool{queryFull: true, queryVerdict: true}, queries)
}

type countingTransport struct{ calls atomic.Int32 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestGuardRefusesEverythingElse(t *testing.T) {
	const host = "127.0.0.1:18000"

	next := &countingTransport{}
	g := guard{next: next, host: host}

	id := testID

	refused := []struct {
		header map[string]string
		method string
		url    string
	}{
		{nil, http.MethodGet, "http://" + host + "/latest/healthz"},
		{nil, http.MethodGet, "http://" + host + "/v1/healthz"},
		{nil, http.MethodGet, "http://" + host + "/metrics"},
		{nil, http.MethodGet, "http://" + host + "/docs"},
		{nil, http.MethodPost, "http://" + host + "/v2/healthz"},
		{nil, http.MethodDelete, "http://" + host + "/v2/attributor"},
		{nil, http.MethodGet, "http://" + host + "/v2/attributor"},
		{nil, http.MethodPut, "http://" + host + "/v2/attributor/" + id},
		{nil, http.MethodGet, "http://" + host + "/v2/attributor/" + id},
		{nil, http.MethodDelete, "http://" + host + "/v2/attributor/" + id + "/"},
		{nil, http.MethodDelete, "http://" + host + "/v2/attributor/" + id + "/observation"},
		{nil, http.MethodPost, "http://" + host + "/v2/attributor/abc/observation"},
		{nil, http.MethodPost, "http://" + host + "/v2/attributor/../healthz/observation"},
		{nil, http.MethodPost, "http://" + host + "/v2/attributor/%31/observation"},
		{nil, http.MethodPost, "http://" + host + "/v2/attributor/" + id + "/observation?x=1"},
		{nil, http.MethodGet, "http://" + host + "/v2/attributor/" + id + "/attribution"},
		{nil, http.MethodGet, "http://" + host + "/v2/attributor/" + id + "/attribution?include_decision_graph=true"},
		{nil, http.MethodGet, "http://" + host + "/v2/attributor/" + id + "/attribution?" + queryFull + "&x=1"},
		{nil, http.MethodGet, "http://" + host + "/v2/healthz?x"},
		{nil, http.MethodGet, "http://" + host + "//v2/healthz"},
		{nil, http.MethodGet, "http://127.0.0.1:18001/v2/healthz"},
		{nil, http.MethodGet, "http://localhost:18000/v2/healthz"},
		{nil, http.MethodGet, "https://" + host + "/v2/healthz"},
		{nil, http.MethodGet, "http://user:pass@" + host + "/v2/healthz"},
		{map[string]string{"Authorization": "Bearer x"}, http.MethodGet, "http://" + host + "/v2/healthz"},
		{map[string]string{"Cookie": "a=b"}, http.MethodGet, "http://" + host + "/v2/healthz"},
		{map[string]string{"Proxy-Authorization": "Basic x"}, http.MethodGet, "http://" + host + "/v2/healthz"},
	}

	for _, tc := range refused {
		request, err := http.NewRequest(tc.method, tc.url, nil)
		require.NoError(t, err, tc.url)

		for k, v := range tc.header {
			request.Header.Set(k, v)
		}

		_, err = g.RoundTrip(request)
		require.Error(t, err, "%s %s", tc.method, tc.url)
		assert.Equal(t, KindRefusedRequest, KindOf(err), "%s %s", tc.method, tc.url)
	}

	assert.Equal(t, int32(0), next.calls.Load(), "nothing refused reached the network")

	allowedRequests := []struct{ method, url string }{
		{http.MethodGet, "/v2/healthz"},
		{http.MethodGet, "/openapi.json"},
		{http.MethodPost, "/v2/attributor"},
		{http.MethodPost, "/v2/attributor/" + id + "/observation"},
		{http.MethodGet, "/v2/attributor/" + id + "/attribution?" + queryFull},
		{http.MethodGet, "/v2/attributor/" + id + "/attribution?" + queryVerdict},
		{http.MethodDelete, "/v2/attributor/" + id},
	}

	for _, tc := range allowedRequests {
		request, err := http.NewRequest(tc.method, "http://"+host+tc.url, nil)
		require.NoError(t, err)

		response, err := g.RoundTrip(request)
		require.NoError(t, err, "%s %s", tc.method, tc.url)
		_ = response.Body.Close()
	}

	assert.Equal(t, int32(len(allowedRequests)), next.calls.Load())
}

// net/http never proxies a loopback host, so setting HTTP_PROXY proves nothing here.
// The transport itself must have no proxy function.
func TestProxySettingsAreIgnored(t *testing.T) {
	client, err := New(testConfig(18000))
	require.NoError(t, err)

	g, ok := client.http.Transport.(guard)
	require.True(t, ok)

	transport, ok := g.next.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy, "a proxy function would read HTTP_PROXY")
	assert.True(t, transport.DisableCompression)
	assert.Equal(t, int64(MaxHeaderBytes), transport.MaxResponseHeaderBytes)
}

func TestRedirectsAreRefused(t *testing.T) {
	var followed atomic.Bool

	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer other.Close()

	f := newFake(t)
	f.on(RouteHealthz, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v2/healthz", http.StatusFound)
	})
	f.on(RouteCreate, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v2/attributor", http.StatusTemporaryRedirect)
	})

	client := f.client(t)
	assert.Equal(t, KindRedirect, client.Status(context.Background()).ErrorKind)

	_, err := client.Diagnose(context.Background(), planOf(1))
	assert.Equal(t, KindRedirect, KindOf(err))
	assert.False(t, followed.Load())
}

func TestNoCredentialHeaders(t *testing.T) {
	f := newFake(t)
	// A 16 MiB reply takes far longer than 300 ms under the race detector's emulation.
	client := f.client(t, func(c *Config) { c.RequestTimeout, c.CallTimeout = 10*time.Minute, 20*time.Minute })
	client.Status(context.Background())

	_, err := client.Diagnose(context.Background(), twoObservations())
	require.NoError(t, err)

	for _, c := range f.recorded() {
		for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key"} {
			assert.Empty(t, c.header.Get(name), "%s on %s", name, c.route)
		}

		assert.Equal(t, "nvidia-attribution-mcp/test", c.header.Get("User-Agent"))
		assert.Empty(t, c.header.Get("Accept-Encoding"), "compression is off")
	}
}

func writeProcNet(t *testing.T, tcp, tcp6 string) string {
	t.Helper()

	dir := t.TempDir()
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

	require.NoError(t, os.WriteFile(filepath.Join(dir, "tcp"), []byte(header+tcp), 0o600))

	if tcp6 != "-" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tcp6"), []byte(header+tcp6), 0o600))
	}

	return dir
}

func line(local string, state string, uid int) string {
	return fmt.Sprintf("   0: %s 00000000:0000 %s 00000000:00000000 00:00000000 00000000 %5d        0 12345 1 0000000000000000 100 0 0 10 0\n",
		local, state, uid)
}

func TestOwnerCheck(t *testing.T) {
	const port = 18000 // 0x4650

	owner := uint32(10001)

	for _, tc := range []struct {
		name, tcp, tcp6 string
		host            string
		want            Kind
	}{
		{"owned", line("0100007F:4650", "0A", 10001), "", "127.0.0.1", ""},
		{"owned, no IPv6 table", line("0100007F:4650", "0A", 10001), "-", "127.0.0.1", ""},
		{"wrong owner", line("0100007F:4650", "0A", 0), "", "127.0.0.1", KindWrongOwner},
		{"no listener", line("0100007F:4651", "0A", 10001), "", "127.0.0.1", KindNotRunning},
		{"only an established socket", line("0100007F:4650", "01", 10001), "", "127.0.0.1", KindNotRunning},
		{"a squatter on the wildcard", line("0100007F:4650", "0A", 10001) + line("00000000:4650", "0A", 1000), "", "127.0.0.1", KindWrongOwner},
		{"a squatter on dual-stack [::]", line("0100007F:4650", "0A", 10001),
			line("00000000000000000000000000000000:4650", "0A", 1000), "127.0.0.1", KindWrongOwner},
		{"a squatter on ::ffff:127.0.0.1", "", line("0000000000000000FFFF00000100007F:4650", "0A", 1000), "127.0.0.1", KindWrongOwner},
		{"wildcard owned", line("00000000:4650", "0A", 10001), "", "127.0.0.1", ""},
		{"::1 owned", "", line("00000000000000000000000001000000:4650", "0A", 10001), "::1", ""},
		{"::1 wrong owner", "", line("00000000000000000000000001000000:4650", "0A", 7), "::1", KindWrongOwner},
		{"::1 without an IPv6 table", "", "-", "::1", KindWrongOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := testConfig(port)
			config.Host, config.OwnerUID, config.ProcNet = tc.host, &owner, writeProcNet(t, tc.tcp, tc.tcp6)

			client, err := New(config)
			require.NoError(t, err)

			err = client.checkOwner()
			if tc.want == "" {
				assert.NoError(t, err)
			} else {
				assert.Equal(t, tc.want, KindOf(err))
			}
		})
	}
}

// With the wrong owner configured, nothing at all is sent: the check runs before each dial.
func TestWrongOwnerSendsNothing(t *testing.T) {
	f := newFake(t)
	other := uint32(os.Getuid() + 1)

	client := f.client(t, func(c *Config) { c.OwnerUID = &other })

	out, err := client.Diagnose(context.Background(), planOf(1))
	assert.Equal(t, KindWrongOwner, KindOf(err))
	assert.Equal(t, SessionNotCreated, out.Session)
	assert.Empty(t, f.recorded())

	s := client.Status(context.Background())
	assert.Equal(t, "failed", s.OwnerCheck)
	assert.Equal(t, KindWrongOwner, s.ErrorKind)
	assert.Empty(t, f.recorded())
}

func TestErrorsCarryHintsNotDetail(t *testing.T) {
	for kind := range hints {
		err := newError(kind, fmt.Errorf("dial tcp 127.0.0.1:18000: secret detail"))
		assert.NotContains(t, err.Error(), "secret detail")
		assert.Contains(t, err.Detail(), "secret detail")
		assert.True(t, strings.HasPrefix(err.Error(), string(kind)+": "))
	}

	for _, kind := range []Kind{
		KindNotRunning, KindNotResponding, KindWrongOwner, KindConflict, KindSessionLost, KindIncompatibleVersion,
		KindStorageFull, KindTooMuchEvidence, KindRefusedRequest, KindRedirect, KindTooLarge, KindBadResponse,
		KindRejected, KindServiceError, KindObservationFailed, KindCancelled, KindUnexpected, KindUnreachable,
		KindNotConfigured,
	} {
		assert.NotEmpty(t, Hint(kind), kind)
	}
}
