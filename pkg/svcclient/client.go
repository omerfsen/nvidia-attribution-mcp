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

// Package svcclient talks to the Attribution Service's /v2 API on the loopback interface.
// The address is fixed to 127.0.0.1 or ::1 by the operator, so no tool argument can point
// it anywhere else. It sends only six method and path pairs, ignores proxy settings,
// refuses redirects, caps every body, gives each request its own timeout, checks before
// each connection who owns the listening socket, and sends no credential of any kind.
package svcclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fixed limits (design B3). They are not settings.
const (
	ConnectTimeout = 3050 * time.Millisecond // the Blueprint's connect timeout
	StatusTimeout  = 5 * time.Second
	DeleteTimeout  = 5 * time.Second
	CancelGrace    = 5 * time.Second  // an in-flight POST may finish after notifications/cancelled
	ShutdownGrace  = 10 * time.Second // and after SIGTERM, SIGINT or stdin EOF
	VersionCache   = 60 * time.Second

	MaxHeaderBytes      = 64 << 10
	MaxHealthzBytes     = 4 << 10
	MaxOpenAPIBytes     = 1 << 20
	MaxReplyBytes       = 64 << 10 // create and observation replies
	MaxAttributionBytes = 16 << 20
	MaxErrorBytes       = 64 << 10 // read, then discarded: error bodies echo the request

	// PinnedVersion is the openapi.json info.version of the pinned Service.
	PinnedVersion = "2.0.0"
)

// Config says where the Service listens. Only loopback addresses are accepted.
type Config struct {
	// OwnerUID, when set, is the user that must own the Service's listening socket.
	OwnerUID *uint32
	// Host is "127.0.0.1" or "::1".
	Host string
	// ProcNet is where the owner check reads tcp and tcp6; /proc/net when empty.
	ProcNet string
	// UserAgent names this server; it carries no credential.
	UserAgent string
	Port      int
	// RequestTimeout bounds each create, observation and attribution request.
	RequestTimeout time.Duration
	// CallTimeout bounds a whole diagnosis.
	CallTimeout time.Duration
	// The timeouts and graces below default to the constants above; tests shorten them.
	StatusTimeout  time.Duration
	DeleteTimeout  time.Duration
	CancelGrace    time.Duration
	ShutdownGrace  time.Duration
	ConnectTimeout time.Duration
}

func (c *Config) fill() {
	defaults := []struct {
		field *time.Duration
		value time.Duration
	}{
		{&c.StatusTimeout, StatusTimeout}, {&c.DeleteTimeout, DeleteTimeout}, {&c.CancelGrace, CancelGrace},
		{&c.ShutdownGrace, ShutdownGrace}, {&c.ConnectTimeout, ConnectTimeout},
	}
	for _, d := range defaults {
		if *d.field == 0 {
			*d.field = d.value
		}
	}

	if c.ProcNet == "" {
		c.ProcNet = "/proc/net"
	}

	if c.UserAgent == "" {
		c.UserAgent = "nvidia-attribution-mcp"
	}
}

// Validate refuses anything but an exact loopback host, a sane port and positive timeouts.
// The settings package holds the operator-facing ranges.
func (c Config) Validate() error {
	if c.Host != "127.0.0.1" && c.Host != "::1" {
		return errors.New("the Service host must be 127.0.0.1 or ::1")
	}

	if c.Port < 1 || c.Port > 65535 {
		return errors.New("the Service port must be from 1 to 65535")
	}

	if c.RequestTimeout <= 0 || c.CallTimeout <= 0 {
		return errors.New("the request and call timeouts must be positive")
	}

	return nil
}

// Address is host:port, with brackets for ::1.
func (c Config) Address() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// Client calls the Service. It is safe for concurrent use.
type Client struct {
	http   *http.Client
	base   string
	config Config

	versionMu    sync.Mutex
	versionAt    time.Time
	versionValue string
	versionErr   error
	now          func() time.Time
}

// New builds a client. It never reads proxy variables and never follows a redirect.
func New(config Config) (*Client, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	config.fill()

	client := &Client{config: config, base: "http://" + config.Address(), now: time.Now}
	dialer := &net.Dialer{Timeout: config.ConnectTimeout}
	address := config.Address()

	transport := &http.Transport{
		Proxy: nil,
		// The owner check runs before every new connection, not once per call.
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address {
				return nil, newError(KindRefusedRequest, fmt.Errorf("dial to %q refused", target))
			}

			if err := client.checkOwner(); err != nil {
				return nil, err
			}

			return dialer.DialContext(ctx, "tcp", address)
		},
		MaxResponseHeaderBytes: MaxHeaderBytes,
		// One connection per request: the owner check then runs before every request, and
		// net/http never replays a GET on a reused connection that broke, so no request is
		// ever sent twice.
		DisableKeepAlives:  true,
		DisableCompression: true,
		ForceAttemptHTTP2:  false,
	}

	client.http = &http.Client{
		Transport: guard{next: transport, host: address},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return client, nil
}

// Config returns the settings the client uses.
func (c *Client) Config() Config { return c.config }

// reply is one answer, with its body read up to a cap.
type reply struct {
	body   []byte
	status int
	over   bool // the body was larger than the cap
}

// do sends one request with its own timeout context and reads the reply. A 2xx body is
// read up to okCap; any other body up to MaxErrorBytes. No body is ever shown or logged.
func (c *Client) do(ctx context.Context, method, path string, body []byte, okCap int64) (r reply, err error) {
	start := time.Now()

	defer func() { c.logCall(ctx, method, path, start, r.status, err) }()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	request, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return reply{}, newError(KindUnexpected, err)
	}

	request.Header.Set("User-Agent", c.config.UserAgent)
	request.Header.Set("Accept", "application/json")

	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return reply{}, transportError(ctx, err)
	}
	defer func() { _ = response.Body.Close() }()

	r.status = response.StatusCode

	limit := okCap
	if response.StatusCode < 200 || response.StatusCode > 299 {
		limit = MaxErrorBytes
	}

	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return r, transportError(ctx, err)
	}

	if int64(len(raw)) > limit {
		r.over = true
		raw = nil
	}

	// A non-2xx body is only ever decoded for a known shape (the 409 bodies); it is never
	// shown or logged.
	r.body = raw

	return r, nil
}

// logCall writes one debug line per Service call: the route, never a body or an ID.
func (c *Client) logCall(ctx context.Context, method, path string, start time.Time, status int, err error) {
	route := routeOf(method, strings.SplitN(path, "?", 2)[0])
	attributes := []any{
		"route", route, "status", status, "seconds", time.Since(start).Round(time.Millisecond).Seconds(),
	}

	if err != nil {
		attributes = append(attributes, "error_kind", string(KindOf(err)))
	}

	slog.DebugContext(ctx, "call to the Service", attributes...)
}

// Status is what attribution_service_status reports about the Service.
type Status struct {
	Version     string
	ErrorKind   Kind
	OwnerCheck  string // off, passed or failed
	Reachable   bool
	Healthy     bool
	Compatible  bool
	VersionSkew bool
}

// Status probes GET /v2/healthz (each time) and the API version (cached for 60 s).
func (c *Client) Status(ctx context.Context) Status {
	status := Status{OwnerCheck: "off"}

	if c.config.OwnerUID != nil {
		status.OwnerCheck = "passed"
		if err := c.checkOwner(); err != nil {
			status.OwnerCheck = "failed"
			status.ErrorKind = KindOf(err)

			return status
		}
	}

	if err := c.healthz(ctx); err != nil {
		status.ErrorKind = KindOf(err)
		status.Reachable = KindOf(err) != KindNotRunning && KindOf(err) != KindNotResponding &&
			KindOf(err) != KindUnreachable

		return status
	}

	status.Reachable, status.Healthy = true, true

	version, skew, err := c.Version(ctx)
	status.Version, status.VersionSkew = version, skew

	if err != nil {
		status.ErrorKind = KindOf(err)
		return status
	}

	status.Compatible = true

	return status
}

func (c *Client) healthz(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.config.StatusTimeout)
	defer cancel()

	r, err := c.do(ctx, http.MethodGet, "/v2/healthz", nil, MaxHealthzBytes)
	if err != nil {
		return err
	}

	switch {
	case r.status != http.StatusOK:
		return statusError(KindServiceError, r.status)
	case r.over:
		return newError(KindTooLarge, errors.New("healthz body over its cap"))
	case strings.TrimSpace(string(r.body)) != "null":
		return newError(KindBadResponse, errors.New("healthz did not answer null"))
	}

	return nil
}

// Version returns openapi.json's info.version, cached for 60 s. Only major version 2 is
// compatible; any version but the pinned one sets skew. A failed probe is cached too, so a
// flood of calls cannot turn into a flood of requests.
func (c *Client) Version(ctx context.Context) (version string, skew bool, err error) {
	c.versionMu.Lock()
	defer c.versionMu.Unlock()

	if c.versionAt.IsZero() || c.now().Sub(c.versionAt) >= VersionCache {
		c.versionValue, c.versionErr = c.fetchVersion(ctx)
		c.versionAt = c.now()
	}

	version, err = c.versionValue, c.versionErr
	if err != nil && KindOf(err) != KindIncompatibleVersion {
		// Do not hold a transient failure for a whole minute.
		c.versionAt = time.Time{}
	}

	return version, version != "" && version != PinnedVersion, err
}

func (c *Client) fetchVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.config.StatusTimeout)
	defer cancel()

	r, err := c.do(ctx, http.MethodGet, "/openapi.json", nil, MaxOpenAPIBytes)
	if err != nil {
		return "", err
	}

	if r.status != http.StatusOK {
		return "", statusError(KindServiceError, r.status)
	}

	if r.over {
		return "", newError(KindTooLarge, errors.New("openapi.json over its cap"))
	}

	var document struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}

	if err := json.Unmarshal(r.body, &document); err != nil || document.Info.Version == "" {
		return "", newError(KindBadResponse, fmt.Errorf("openapi.json has no info.version: %v", err))
	}

	version := document.Info.Version
	if !versionPattern.MatchString(version) {
		return "", newError(KindBadResponse, errors.New("openapi.json info.version is not a version"))
	}

	if major, _, _ := strings.Cut(version, "."); major != "2" {
		return version, newError(KindIncompatibleVersion, fmt.Errorf("API version %s", version))
	}

	return version, nil
}
