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
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiagnoseHappyPath(t *testing.T) {
	f := newFake(t)
	client := f.client(t)

	out, err := client.Diagnose(context.Background(), twoObservations())
	require.NoError(t, err)

	assert.Equal(t, SessionDeleted, out.Session)
	assert.Equal(t, testID, out.AttributorID)
	assert.Equal(t, "2.0.0", out.Version)
	assert.False(t, out.VersionSkew)
	assert.JSONEq(t, `{"model_type":"AttributionResponseV2","verdict":{}}`, string(out.Attribution))
	require.Len(t, out.Observations, 2)
	assert.Equal(t, ObservationDelivered, out.Observations[0].State)
	assert.Equal(t, int64(-35375116567369637), *out.Observations[0].ObservationID)
	assert.Equal(t, int64(3), out.Observations[0].Accepted)
	assert.Equal(t, map[string]int64{"unknown_node": 1}, out.Observations[0].Dropped)
	assert.Equal(t, "GET /openapi.json | POST /v2/attributor | POST /v2/attributor/{att_id}/observation | "+
		"POST /v2/attributor/{att_id}/observation | GET /v2/attributor/{att_id}/attribution | "+
		"DELETE /v2/attributor/{att_id}", routesOf(f.recorded()))
	assert.Equal(t, queryFull, f.last(RouteAttribution).query)
	assert.Equal(t, "/v2/attributor/"+testID, f.last(RouteDelete).path)
}

// Each step of a session fails in turn, in every way a step can fail. Whenever a session
// was created, exactly one DELETE follows; when none was, there is no DELETE at all.
func TestSessionIsDeletedOnEveryPath(t *testing.T) {
	type failure struct {
		handler http.HandlerFunc
		name    string
		// What a failing observation records: a 409 is a duplicate, so delivered; every other
		// failure is failed, with its kind.
		state ObservationState
		kind  Kind
	}

	failures := []failure{
		{status(http.StatusInternalServerError, `{"detail":"boom"}`), "500", ObservationFailed, KindObservationFailed},
		{status(http.StatusNotFound, `{}`), "404", ObservationFailed, KindSessionLost},
		{status(http.StatusConflict, `{"model_type":"DuplicateAttributorError","att_id":"1"}`), "409", ObservationDuplicate, ""},
		{status(http.StatusUnprocessableEntity, `{"body":"echo"}`), "422", ObservationFailed, KindObservationFailed},
		{status(http.StatusInsufficientStorage, `{}`), "507", ObservationFailed, KindStorageFull},
		{status(http.StatusFound, ``), "302", ObservationFailed, KindRedirect},
		{status(http.StatusOK, `not json`), "200 garbage", ObservationFailed, KindBadResponse},
		{hang, "timeout", ObservationFailed, KindNotResponding},
		{hangUp, "connection closed", ObservationFailed, KindUnreachable},
	}

	type step struct {
		route   string
		nth     int  // which call to that route fails (1-based)
		created bool // a session exists when this step runs
	}

	steps := []step{
		{RouteOpenAPI, 1, false},
		{RouteCreate, 1, false},
		{RouteObservation, 1, true},
		{RouteObservation, 2, true},
		{RouteAttribution, 1, true},
		{RouteDelete, 1, true},
	}

	for _, s := range steps {
		for _, fail := range failures {
			t.Run(s.route+"#"+string(rune('0'+s.nth))+"/"+fail.name, func(t *testing.T) {
				f := newFake(t)

				var n atomic.Int32

				f.on(s.route, func(w http.ResponseWriter, r *http.Request) {
					if int(n.Add(1)) == s.nth {
						fail.handler(w, r)
						return
					}

					defaultHandler(w, r, s.route)
				})

				out, err := f.client(t).Diagnose(context.Background(), twoObservations())
				require.NotNil(t, out)

				deletes := f.count(RouteDelete)
				if s.created {
					assert.Equal(t, 1, deletes, "exactly one DELETE: %s", routesOf(f.recorded()))
					assert.NotEqual(t, SessionNotCreated, out.Session)
				} else {
					assert.Equal(t, 0, deletes, "no session, no DELETE: %s", routesOf(f.recorded()))
					assert.Contains(t, []SessionState{SessionNotCreated, SessionUnknown}, out.Session)
				}

				if s.route == RouteObservation {
					require.GreaterOrEqual(t, len(out.Observations), s.nth)
					got := out.Observations[s.nth-1]
					assert.Equal(t, fail.state, got.State, "observation %d", s.nth)
					assert.Equal(t, fail.kind, got.Kind, "observation %d", s.nth)
					assert.NotNil(t, got.Dropped)

					for i, other := range out.Observations {
						if i != s.nth-1 {
							assert.Equal(t, ObservationDelivered, other.State, "observation %d", i+1)
						}
					}
				}

				// A failure before the verdict is an error; a failed observation or DELETE is not.
				switch s.route {
				case RouteOpenAPI, RouteCreate, RouteAttribution:
					require.Error(t, err)
					assert.Nil(t, out.Attribution)
				}

				if err != nil {
					assert.NotContains(t, err.Error(), "boom")
					assert.NotContains(t, err.Error(), "echo")
					assert.NotContains(t, err.Error(), testID)
				}
			})
		}
	}
}

func TestConflictDeletesNothing(t *testing.T) {
	f := newFake(t)
	f.on(RouteCreate, status(http.StatusConflict, `{"model_type":"DuplicateAttributorError","att_id":"`+testID+`"}`))

	out, err := f.client(t).Diagnose(context.Background(), twoObservations())
	require.Error(t, err)
	assert.Equal(t, KindConflict, KindOf(err))
	assert.Equal(t, SessionNotCreated, out.Session)
	assert.Empty(t, out.AttributorID)
	assert.Equal(t, 0, f.count(RouteDelete))
	assert.Equal(t, 0, f.count(RouteObservation))
}

func TestDuplicateObservationIsDelivered(t *testing.T) {
	f := newFake(t)
	f.on(RouteObservation, status(http.StatusConflict,
		`{"model_type":"DuplicateObservationError","obs_id":9223372036854775807}`))

	out, err := f.client(t).Diagnose(context.Background(), twoObservations())
	require.NoError(t, err)
	require.Len(t, out.Observations, 2)

	for _, o := range out.Observations {
		assert.Equal(t, ObservationDuplicate, o.State)
		require.NotNil(t, o.ObservationID)
		assert.Equal(t, int64(9223372036854775807), *o.ObservationID)
		assert.Empty(t, o.Kind)
	}

	assert.Equal(t, 1, f.count(RouteAttribution))
}

func TestObservationIDsDecodeAsIntegers(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int64
		ok   bool
	}{
		{`{"observation_id":-9223372036854775808,"ingest":{"accepted":1,"dropped":{}},"model_type":"ObservationResponseV2"}`, -1 << 63, true},
		{`{"observation_id":2305843009213693951,"ingest":{"accepted":1,"dropped":{}},"model_type":"ObservationResponseV2"}`, 1<<61 - 1, true},
		{`{"observation_id":1.5,"ingest":{"accepted":1,"dropped":{}},"model_type":"ObservationResponseV2"}`, 0, false},
		{`{"observation_id":9223372036854775808,"ingest":{"accepted":1,"dropped":{}},"model_type":"ObservationResponseV2"}`, 0, false},
		{`{"observation_id":"12","ingest":{"accepted":1,"dropped":{}},"model_type":"ObservationResponseV2"}`, 0, false},
		{`{"observation_id":12,"ingest":{"accepted":1,"dropped":{}},"model_type":"SomethingElse"}`, 0, false},
	} {
		f := newFake(t)
		f.on(RouteObservation, status(http.StatusCreated, tc.body))

		out, err := f.client(t).Diagnose(context.Background(), planOf(1))
		require.NoError(t, err)
		require.Len(t, out.Observations, 1)

		if tc.ok {
			require.NotNil(t, out.Observations[0].ObservationID, tc.body)
			assert.Equal(t, tc.want, *out.Observations[0].ObservationID)
		} else {
			assert.Equal(t, ObservationFailed, out.Observations[0].State, tc.body)
			assert.Equal(t, KindBadResponse, out.Observations[0].Kind, tc.body)
		}
	}
}

func TestStopReasons(t *testing.T) {
	for _, tc := range []struct {
		handler     http.HandlerFunc
		name        string
		wantKind    Kind
		firstKind   Kind // the first observation's own kind; its state is always failed
		wantSent    int
		attributes  bool
		wantSession SessionState
	}{
		{status(http.StatusNotFound, `{}`), "session lost", KindSessionLost, KindSessionLost, 1, false, SessionDeleted},
		{status(http.StatusInsufficientStorage, `{}`), "storage full", KindStorageFull, KindStorageFull, 1, true, SessionDeleted},
		{hang, "not responding", KindNotResponding, KindNotResponding, 1, true, SessionDeleted},
		{status(http.StatusBadRequest, `{}`), "one refused", "", KindObservationFailed, 3, true, SessionDeleted},
		{status(http.StatusUnprocessableEntity, `{}`), "one invalid", "", KindObservationFailed, 3, true, SessionDeleted},
		{status(http.StatusInternalServerError, `{}`), "one 500", "", KindObservationFailed, 3, true, SessionDeleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)

			var n atomic.Int32

			f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) == 1 {
					tc.handler(w, r)
					return
				}

				defaultHandler(w, r, RouteObservation)
			})

			out, err := f.client(t).Diagnose(context.Background(), planOf(3))
			assert.Equal(t, tc.wantKind, out.StoppedBy)
			assert.Equal(t, tc.wantSent, f.count(RouteObservation))
			assert.Equal(t, tc.wantSent, len(out.Observations))
			assert.Equal(t, tc.wantSession, out.Session)
			assert.Equal(t, 1, f.count(RouteDelete))

			// The failed one is reported as failed, never as delivered; the rest went.
			require.NotEmpty(t, out.Observations)
			assert.Equal(t, ObservationFailed, out.Observations[0].State)
			assert.Equal(t, tc.firstKind, out.Observations[0].Kind)

			for _, later := range out.Observations[1:] {
				assert.Equal(t, ObservationDelivered, later.State)
				assert.Empty(t, later.Kind)
			}

			if tc.attributes {
				require.NoError(t, err)
				assert.Equal(t, 1, f.count(RouteAttribution))
			} else {
				require.Error(t, err)
				assert.Equal(t, tc.wantKind, KindOf(err))
				assert.Equal(t, 0, f.count(RouteAttribution))
			}
		})
	}
}

func TestAttributionStatusMapping(t *testing.T) {
	for code, kind := range map[int]Kind{
		http.StatusNotFound: KindSessionLost, http.StatusInsufficientStorage: KindTooMuchEvidence,
		http.StatusInternalServerError: KindServiceError, http.StatusUnprocessableEntity: KindRejected,
		http.StatusTemporaryRedirect: KindRedirect,
	} {
		f := newFake(t)
		f.on(RouteAttribution, status(code, `{"detail":"x"}`))

		out, err := f.client(t).Diagnose(context.Background(), planOf(1))
		require.Error(t, err)
		assert.Equal(t, kind, KindOf(err), code)
		assert.Nil(t, out.Attribution)
		assert.Equal(t, 1, f.count(RouteDelete))
	}
}

func TestOversizedVerdictIsFetchedWithoutTheGraph(t *testing.T) {
	f := newFake(t)
	big := `{"model_type":"AttributionResponseV2","pad":"` + strings.Repeat("x", MaxAttributionBytes) + `"}`

	f.on(RouteAttribution, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == queryFull {
			_, _ = w.Write([]byte(big))
			return
		}

		_, _ = w.Write([]byte(`{"model_type":"AttributionResponseV2","small":true}`))
	})

	// A 16 MiB reply takes far longer than 300 ms under the race detector's emulation.
	slow := func(c *Config) { c.RequestTimeout, c.CallTimeout = 10*time.Minute, 20*time.Minute }

	out, err := f.client(t, slow).Diagnose(context.Background(), planOf(1))
	require.NoError(t, err)
	assert.True(t, out.DecisionGraphUnavailable)
	assert.JSONEq(t, `{"model_type":"AttributionResponseV2","small":true}`, string(out.Attribution))
	assert.Equal(t, 2, f.count(RouteAttribution))
	assert.Equal(t, queryVerdict, f.last(RouteAttribution).query)

	// Still too big without the graph: too_large, and still one DELETE.
	f2 := newFake(t)
	f2.on(RouteAttribution, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(big)) })

	_, err = f2.client(t, slow).Diagnose(context.Background(), planOf(1))
	assert.Equal(t, KindTooLarge, KindOf(err))
	assert.Equal(t, 1, f2.count(RouteDelete))
}

func TestCreateReplyOverItsCapLeavesTheSessionUnknown(t *testing.T) {
	f := newFake(t)
	f.on(RouteCreate, status(http.StatusCreated, `{"attributor_id":"1","pad":"`+strings.Repeat("x", MaxReplyBytes)+`"}`))

	out, err := f.client(t).Diagnose(context.Background(), planOf(1))
	assert.Equal(t, KindTooLarge, KindOf(err))
	assert.Equal(t, SessionUnknown, out.Session)
	assert.Equal(t, 0, f.count(RouteDelete), "no ID was read, so nothing can be deleted")
}

func TestCreateIDMustBeDecimalDigits(t *testing.T) {
	for _, id := range []string{"", "abc", "../1", "1/observation", strings.Repeat("9", 21), "-1"} {
		f := newFake(t)
		f.on(RouteCreate, status(http.StatusCreated, `{"attributor_id":"`+id+`","model_type":"NewResponseV2"}`))

		out, err := f.client(t).Diagnose(context.Background(), planOf(1))
		assert.Equal(t, KindBadResponse, KindOf(err), id)
		assert.Equal(t, SessionUnknown, out.Session)
		assert.Equal(t, 0, f.count(RouteDelete)+f.count(RouteObservation), id)
	}
}

func TestDeleteTimeoutIsPending(t *testing.T) {
	f := newFake(t)
	f.on(RouteDelete, hang)

	start := time.Now()
	out, err := f.client(t).Diagnose(context.Background(), planOf(1))

	require.NoError(t, err, "the verdict stands; only the cleanup is pending")
	assert.Equal(t, SessionPending, out.Session)
	assert.Equal(t, 1, f.count(RouteDelete))
	assert.Less(t, time.Since(start), 3*time.Second)
}

func TestDeleteNotFoundIsLost(t *testing.T) {
	f := newFake(t)
	f.on(RouteDelete, status(http.StatusNotFound, `{}`))

	out, err := f.client(t).Diagnose(context.Background(), planOf(1))
	require.NoError(t, err)
	assert.Equal(t, SessionLost, out.Session)
}

// The DELETE must not interleave with an ingest: the Service's delete waits for the session
// lock while holding the manager lock, which stalls every other request.
func TestCancelWaitsForInFlightIngest(t *testing.T) {
	f := newFake(t)

	started := make(chan struct{})

	var finished atomic.Int64

	f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(400 * time.Millisecond)
		finished.Store(time.Now().UnixNano())
		defaultHandler(w, r, RouteObservation)
	})

	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		<-started
		cancel()
	}()

	out, err := f.client(t, func(c *Config) {
		c.CancelGrace = 2 * time.Second
		c.RequestTimeout = 5 * time.Second
	}).Diagnose(ctx, planOf(3))

	require.Error(t, err)
	assert.Equal(t, KindCancelled, KindOf(err))
	assert.Equal(t, 1, f.count(RouteObservation), "no new POST after the cancel")
	assert.Equal(t, 0, f.count(RouteAttribution))
	require.Equal(t, 1, f.count(RouteDelete))
	assert.Greater(t, f.last(RouteDelete).at.UnixNano(), finished.Load(), "DELETE only after the in-flight POST ended")
	assert.Equal(t, ObservationDelivered, out.Observations[0].State)
	assert.Equal(t, SessionDeleted, out.Session)
}

func TestCancelGraceRunsOutThenDeletes(t *testing.T) {
	f := newFake(t)

	started := make(chan struct{})

	f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		hang(w, r)
	})

	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		<-started
		cancel()
	}()

	begin := time.Now()
	out, err := f.client(t, func(c *Config) { c.RequestTimeout = 30 * time.Second }).Diagnose(ctx, planOf(3))

	assert.Equal(t, KindCancelled, KindOf(err))
	assert.Equal(t, 1, f.count(RouteDelete))
	assert.Equal(t, SessionDeleted, out.Session)
	assert.Less(t, time.Since(begin), 2*time.Second, "200 ms grace, then the DELETE")
}

// Cancelled with ErrShutdown, an in-flight POST gets the longer shutdown grace.
func TestShutdownGivesTheLongerGrace(t *testing.T) {
	f := newFake(t)

	started := make(chan struct{})

	f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(600 * time.Millisecond)
		defaultHandler(w, r, RouteObservation)
	})

	ctx, cancel := context.WithCancelCause(context.Background())

	go func() {
		<-started
		cancel(ErrShutdown)
	}()

	out, err := f.client(t, func(c *Config) {
		c.CancelGrace = 100 * time.Millisecond
		c.ShutdownGrace = 3 * time.Second
		c.RequestTimeout = 5 * time.Second
	}).Diagnose(ctx, planOf(3))

	assert.Equal(t, KindCancelled, KindOf(err))
	require.Len(t, out.Observations, 1)
	assert.Equal(t, ObservationDelivered, out.Observations[0].State, "the POST finished within the shutdown grace")
	assert.Equal(t, 1, f.count(RouteDelete))
}

// A real SIGTERM to this process, through WithShutdown, while an observation is in flight.
func TestSIGTERMDeletesTheSessionOnce(t *testing.T) {
	f := newFake(t)

	started := make(chan struct{})

	var finished atomic.Int64

	f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		finished.Store(time.Now().UnixNano())
		defaultHandler(w, r, RouteObservation)
	})

	ctx, _, stop := WithShutdown(context.Background())
	defer stop()

	go func() {
		<-started
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	}()

	out, err := f.client(t, func(c *Config) { c.RequestTimeout = 5 * time.Second }).Diagnose(ctx, planOf(3))

	assert.Equal(t, KindCancelled, KindOf(err))
	assert.ErrorIs(t, context.Cause(ctx), ErrShutdown)
	assert.Equal(t, 1, f.count(RouteObservation))
	require.Equal(t, 1, f.count(RouteDelete))
	assert.Greater(t, f.last(RouteDelete).at.UnixNano(), finished.Load())
	assert.Equal(t, SessionDeleted, out.Session)
	require.Len(t, out.Observations, 1)
	assert.Equal(t, ObservationDelivered, out.Observations[0].State, "the in-flight POST finished within the grace")
}

func TestPanicStillDeletes(t *testing.T) {
	f := newFake(t)
	calls := 0

	plan := Plan{Info: []byte(`{}`), Next: func(context.Context) (Item, bool) {
		calls++
		if calls == 2 {
			panic("connector bug")
		}

		return Item{Body: []byte(`{}`)}, true
	}}

	func() {
		defer func() {
			assert.Equal(t, "connector bug", recover())
		}()

		_, _ = f.client(t).Diagnose(context.Background(), plan)
	}()

	assert.Equal(t, 1, f.count(RouteDelete))
}

func TestEveryRequestHasItsOwnTimeout(t *testing.T) {
	// A hanging observation costs one request timeout, then the verdict is still fetched.
	f := newFake(t)

	var n atomic.Int32

	f.on(RouteObservation, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			hang(w, r)
			return
		}

		defaultHandler(w, r, RouteObservation)
	})

	begin := time.Now()
	out, err := f.client(t).Diagnose(context.Background(), planOf(2))

	require.NoError(t, err)
	assert.Equal(t, KindNotResponding, out.StoppedBy)
	assert.Equal(t, 1, f.count(RouteAttribution))
	assert.Less(t, time.Since(begin), 2*time.Second)

	// The whole call has a deadline too: a request timeout longer than it does not help.
	f2 := newFake(t)
	f2.on(RouteObservation, hang)

	begin = time.Now()
	out, err = f2.client(t, func(c *Config) {
		c.RequestTimeout, c.CallTimeout = 30*time.Second, 300*time.Millisecond
	}).Diagnose(context.Background(), planOf(2))

	assert.Equal(t, KindNotResponding, KindOf(err))
	assert.Equal(t, 1, f2.count(RouteDelete))
	assert.Equal(t, SessionDeleted, out.Session)
	assert.Less(t, time.Since(begin), 2*time.Second)

	// The call deadline passing during the verdict GET is this server's own deadline too, not
	// a cancel: it gets the same kind as during create or an observation.
	for _, route := range []string{RouteCreate, RouteObservation, RouteAttribution} {
		hanging := newFake(t)
		hanging.on(route, hang)

		_, err = hanging.client(t, func(c *Config) {
			c.RequestTimeout, c.CallTimeout = 30*time.Second, 300*time.Millisecond
		}).Diagnose(context.Background(), planOf(2))
		assert.Equal(t, KindNotResponding, KindOf(err), "%s hangs past the call deadline", route)
	}

	// Status probes have their own 5 s bound (300 ms here).
	f3 := newFake(t)
	f3.on(RouteHealthz, hang)

	begin = time.Now()
	s := f3.client(t).Status(context.Background())
	assert.Equal(t, KindNotResponding, s.ErrorKind)
	assert.Less(t, time.Since(begin), 2*time.Second)
}

func TestVersionCheck(t *testing.T) {
	for _, tc := range []struct {
		version string
		kind    Kind
		skew    bool
	}{
		{"2.0.0", "", false},
		{"2.0.1", "", true},
		{"2.1.0rc1", "", true},
		{"3.0.0", KindIncompatibleVersion, false},
		{"1.9.0", KindIncompatibleVersion, false},
		{"20.0.0", KindIncompatibleVersion, false},
		{"", KindBadResponse, false},
		{"two", KindBadResponse, false},
	} {
		f := newFake(t)
		f.on(RouteOpenAPI, status(http.StatusOK, `{"info":{"version":"`+tc.version+`"}}`))

		out, err := f.client(t).Diagnose(context.Background(), planOf(1))
		if tc.kind == "" {
			require.NoError(t, err, tc.version)
			assert.Equal(t, tc.skew, out.VersionSkew, tc.version)

			continue
		}

		assert.Equal(t, tc.kind, KindOf(err), tc.version)
		assert.Equal(t, 0, f.count(RouteCreate), "nothing is posted to an incompatible Service")
	}
}

func TestVersionIsCachedFor60Seconds(t *testing.T) {
	f := newFake(t)
	client := f.client(t)
	now := time.Now()
	client.now = func() time.Time { return now }

	for range 3 {
		_, err := client.Diagnose(context.Background(), planOf(1))
		require.NoError(t, err)
	}

	assert.Equal(t, 1, f.count(RouteOpenAPI))

	now = now.Add(VersionCache - time.Second)
	_, err := client.Diagnose(context.Background(), planOf(1))
	require.NoError(t, err)
	assert.Equal(t, 1, f.count(RouteOpenAPI), "still cached just before 60 seconds")

	now = now.Add(time.Second)
	_, err = client.Diagnose(context.Background(), planOf(1))
	require.NoError(t, err)
	assert.Equal(t, 2, f.count(RouteOpenAPI))
}

// The fixed limits the docs state, as values: the tests above shorten most of them.
func TestDocumentedLimits(t *testing.T) {
	assert.Equal(t, 3050*time.Millisecond, ConnectTimeout)
	assert.Equal(t, 5*time.Second, StatusTimeout)
	assert.Equal(t, 5*time.Second, DeleteTimeout)
	assert.Equal(t, 5*time.Second, CancelGrace)
	assert.Equal(t, 10*time.Second, ShutdownGrace)
	assert.Equal(t, 60*time.Second, VersionCache)
	assert.Equal(t, 4<<10, MaxHealthzBytes)
	assert.Equal(t, 1<<20, MaxOpenAPIBytes)
	assert.Equal(t, 64<<10, MaxReplyBytes)
	assert.Equal(t, 16<<20, MaxAttributionBytes)

	// The defaults a Config without them gets, which is what the binary builds.
	config := Config{Host: "127.0.0.1", Port: 1, RequestTimeout: time.Second, CallTimeout: time.Second}
	config.fill()
	assert.Equal(t, ConnectTimeout, config.ConnectTimeout)
	assert.Equal(t, DeleteTimeout, config.DeleteTimeout)
	assert.Equal(t, StatusTimeout, config.StatusTimeout)
}

// The openapi.json and observation reply caps: one byte over each is refused, and nothing
// after it is sent on a refused version.
func TestReplyCapsOfVersionAndObservation(t *testing.T) {
	version := newFake(t)
	version.on(RouteOpenAPI, status(http.StatusOK, `{"openapi":"3.1.0","info":{"version":"2.0.0"},"pad":"`+
		strings.Repeat("x", MaxOpenAPIBytes)+`"}`))

	_, err := version.client(t).Diagnose(context.Background(), planOf(1))
	assert.Equal(t, KindTooLarge, KindOf(err))
	assert.Zero(t, version.count(RouteCreate), "nothing is created after a version that does not fit")

	observation := newFake(t)
	observation.on(RouteObservation, status(http.StatusCreated, `{"observation_id":1,"ingest":{"accepted":1,`+
		`"dropped":{}},"model_type":"ObservationResponseV2","pad":"`+strings.Repeat("x", MaxReplyBytes)+`"}`))

	out, err := observation.client(t).Diagnose(context.Background(), planOf(1))
	require.NoError(t, err)
	require.Len(t, out.Observations, 1)
	assert.Equal(t, ObservationFailed, out.Observations[0].State)
	assert.Equal(t, KindBadResponse, out.Observations[0].Kind)
}

func TestStatus(t *testing.T) {
	f := newFake(t)
	s := f.client(t).Status(context.Background())
	assert.Equal(t, Status{Version: "2.0.0", OwnerCheck: "passed", Reachable: true, Healthy: true, Compatible: true}, s)

	f.on(RouteHealthz, status(http.StatusOK, `{"status":"ok"}`))
	assert.Equal(t, KindBadResponse, f.client(t).Status(context.Background()).ErrorKind)

	f.on(RouteHealthz, status(http.StatusOK, strings.Repeat(" ", MaxHealthzBytes+1)+"null"))
	assert.Equal(t, KindTooLarge, f.client(t).Status(context.Background()).ErrorKind)

	f.server.Close()

	down := f.client(t, func(c *Config) { c.OwnerUID = nil }).Status(context.Background())
	assert.False(t, down.Reachable)
	assert.Equal(t, KindNotRunning, down.ErrorKind)
	assert.Equal(t, "off", down.OwnerCheck)
}

func TestRawErrorsNeverReturned(t *testing.T) {
	marker := "SECRET-LOG-LINE-7f3a"

	f := newFake(t)
	// The Service's 422 handler echoes the request body, logs included.
	f.on(RouteCreate, status(http.StatusUnprocessableEntity,
		`{"errors":"","body":"`+marker+`","message":"Workload validation failed."}`))

	_, err := f.client(t).Diagnose(context.Background(), planOf(1))
	require.Error(t, err)
	assert.Equal(t, KindRejected, KindOf(err))
	assert.NotContains(t, err.Error(), marker)
	assert.NotContains(t, err.Error(), "127.0.0.1")

	var clientError *Error
	require.True(t, errors.As(err, &clientError))
	assert.NotContains(t, clientError.Detail(), marker, "not even the log detail holds the body")
}

// net/http replays a GET on a reused connection that broke; with one connection per request
// it cannot, so a broken answer is never followed by a second copy of the request.
func TestNoRequestIsSentTwice(t *testing.T) {
	for _, route := range []string{RouteOpenAPI, RouteCreate, RouteObservation, RouteAttribution, RouteDelete} {
		f := newFake(t)
		f.on(route, hangUp)

		_, _ = f.client(t).Diagnose(context.Background(), planOf(1))
		assert.Equal(t, 1, f.count(route), route)
	}
}

// SIGHUP (the terminal of a terminal-based client closed) is a shutdown like SIGTERM, not an
// immediate exit that skips the DELETE.
func TestSIGHUPIsAShutdown(t *testing.T) {
	ctx, _, stop := WithShutdown(context.Background())
	defer stop()

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))

	select {
	case <-ctx.Done():
		assert.ErrorIs(t, context.Cause(ctx), ErrShutdown)
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not start the shutdown")
	}
}
