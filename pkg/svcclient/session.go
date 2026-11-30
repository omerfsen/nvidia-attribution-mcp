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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// SessionState says what became of the Service session a diagnosis opened.
type SessionState string

// The session states.
const (
	// SessionNotCreated: no session was opened, so nothing was deleted.
	SessionNotCreated SessionState = "not_created"
	// SessionDeleted: the DELETE answered 204 (or 200).
	SessionDeleted SessionState = "deleted"
	// SessionLost: the Service no longer had it (a 404), which also means it is gone.
	SessionLost SessionState = "lost"
	// SessionPending: the DELETE timed out or failed. The Service finishes a delete that was
	// waiting for an ingest, and expires any session left idle for 24 to 25 hours.
	SessionPending SessionState = "pending"
	// SessionUnknown: the create may have opened a session whose ID never reached this server
	// (its reply was cut off or unreadable). Nothing can be deleted; the Service expires it.
	SessionUnknown SessionState = "unknown"
)

// ObservationState says what became of one observation.
type ObservationState string

// The observation states.
const (
	// ObservationDelivered: 201.
	ObservationDelivered ObservationState = "delivered"
	// ObservationDuplicate: 409, the Service already holds an identical one, so it is delivered.
	ObservationDuplicate ObservationState = "duplicate"
	// ObservationFailed: refused or not answered; the others were still sent.
	ObservationFailed ObservationState = "failed"
)

// Item is one encoded ObservationV2. Ref is the caller's own index, handed back in the result.
type Item struct {
	Body []byte
	Ref  int
}

// Plan is one diagnosis: the create body and the observations, produced one at a time so
// only one is in memory.
type Plan struct {
	// Next returns the next observation, or false when there are no more. It is called
	// only while sending is still allowed.
	Next func(ctx context.Context) (Item, bool)
	// Info is the encoded AttributorInfoV2.
	Info []byte
	// Outcome, when set, is filled in place of a new one, so a caller that recovers a panic
	// still knows the session and its attributor ID.
	Outcome *Outcome
}

// ObservationResult is the fate of one observation.
type ObservationResult struct {
	Dropped map[string]int64
	// ObservationID is the Service's ID for it (from a 201 or a 409), when known.
	ObservationID *int64
	State         ObservationState
	Kind          Kind
	Ref           int
	Bytes         int
	Status        int
	Accepted      int64
}

// Outcome is everything a diagnosis learned. It is returned on every path, errors included.
type Outcome struct {
	// AttributorID is for the audit line only. It is never returned to a caller.
	AttributorID string
	Version      string
	Session      SessionState
	// StoppedBy says why sending stopped before the last observation; "" if it did not.
	StoppedBy Kind
	// Attribution is the raw 200 body; nil when there is no verdict.
	Attribution  []byte
	Observations []ObservationResult
	BytesSent    int64
	VersionSkew  bool
	// DecisionGraphUnavailable: the full answer was over 16 MiB, so the verdict was fetched
	// again without the decision graph and the demoted sites.
	DecisionGraphUnavailable bool
}

// Diagnose runs one session: version check, create, the observations in order, the
// verdict, then exactly one DELETE. The DELETE runs on every path once a session exists:
// success, an error at any step, cancellation, the call deadline, SIGTERM and a panic in
// plan.Next.
//
// When ctx ends, no new POST is started. A POST already in flight may finish within the
// grace period (5 s, or 10 s when ctx was cancelled with ErrShutdown as its cause), because
// a DELETE sent mid-ingest waits for that ingest while holding the Service's manager lock.
// Then the DELETE is sent with its own 5 s timeout, whether or not the grace ran out.
func (c *Client) Diagnose(ctx context.Context, plan Plan) (out *Outcome, err error) {
	out = plan.Outcome
	if out == nil {
		out = &Outcome{}
	}

	*out = Outcome{Session: SessionNotCreated, Observations: []ObservationResult{}}

	call, cancelCall := context.WithTimeout(ctx, c.config.CallTimeout)
	defer cancelCall()

	// Requests follow this, not call: it ends only after the grace period.
	requests, stopGrace := c.graceContext(call)
	defer stopGrace()

	if err := stopped(call); err != nil {
		return out, err
	}

	out.Version, out.VersionSkew, err = c.Version(requests)
	if err != nil {
		return out, err
	}

	if err := stopped(call); err != nil {
		return out, err
	}

	id, state, err := c.create(requests, plan.Info)
	out.Session = state

	if err != nil {
		if call.Err() != nil && KindOf(err) == KindCancelled {
			return out, stopped(call)
		}

		return out, err
	}

	out.AttributorID = id

	// From here on there is a session: delete it exactly once, whatever happens below.
	defer func() {
		out.Session = c.deleteSession(ctx, id)
	}()

	stop := c.send(call, requests, id, plan, out)

	switch stop {
	case "", KindStorageFull, KindNotResponding:
		// Every observation went, or the Service is full or slow: still ask for the verdict.
	default:
		out.StoppedBy = stop
		if stop == KindCancelled {
			return out, stopped(call)
		}

		return out, newError(stop, errors.New("sending stopped"))
	}

	if stop != "" {
		out.StoppedBy = stop
	}

	if err := stopped(call); err != nil {
		return out, err
	}

	if err := c.attribution(requests, id, out); err != nil {
		// The call's deadline ends the grace context with a plain cancel: say what ended it.
		if call.Err() != nil && KindOf(err) == KindCancelled {
			return out, stopped(call)
		}

		return out, err
	}

	return out, nil
}

// stopped returns the error for a call that has ended, or nil.
func stopped(call context.Context) error {
	switch {
	case call.Err() == nil:
		return nil
	case errors.Is(call.Err(), context.DeadlineExceeded):
		return newError(KindNotResponding, fmt.Errorf("the call deadline passed: %w", context.Cause(call)))
	}

	return newError(KindCancelled, context.Cause(call))
}

// graceContext returns a context that ends a grace period after call ends.
func (c *Client) graceContext(call context.Context) (context.Context, func()) {
	base, cancel := context.WithCancel(context.WithoutCancel(call))

	var (
		mu    sync.Mutex
		timer *time.Timer
	)

	stopAfter := context.AfterFunc(call, func() {
		grace := c.config.CancelGrace
		if errors.Is(context.Cause(call), ErrShutdown) {
			grace = c.config.ShutdownGrace
		}

		mu.Lock()
		timer = time.AfterFunc(grace, cancel)
		mu.Unlock()
	})

	return base, func() {
		stopAfter()
		mu.Lock()

		if timer != nil {
			timer.Stop()
		}

		mu.Unlock()
		cancel()
	}
}

func (c *Client) create(requests context.Context, info []byte) (string, SessionState, error) {
	ctx, cancel := context.WithTimeout(requests, c.config.RequestTimeout)
	defer cancel()

	r, err := c.do(ctx, http.MethodPost, "/v2/attributor", info, MaxReplyBytes)
	if err != nil {
		switch KindOf(err) {
		case KindNotResponding, KindCancelled, KindUnreachable:
			// The request may have reached the Service; its reply did not reach us.
			return "", SessionUnknown, err
		}

		return "", SessionNotCreated, err
	}

	switch r.status {
	case http.StatusCreated, http.StatusOK:
	case http.StatusConflict:
		// "does not establish that the session is stale or safe to delete": delete nothing.
		return "", SessionNotCreated, statusError(KindConflict, r.status)
	case http.StatusUnprocessableEntity, http.StatusBadRequest:
		return "", SessionNotCreated, statusError(KindRejected, r.status)
	default:
		return "", SessionNotCreated, statusError(KindServiceError, r.status)
	}

	if r.over {
		return "", SessionUnknown, newError(KindTooLarge, errors.New("create reply over its cap"))
	}

	var created wire.NewResponse
	if err := json.Unmarshal(r.body, &created); err != nil || !attributorIDPattern.MatchString(created.AttributorID) {
		return "", SessionUnknown, newError(KindBadResponse, fmt.Errorf("create reply has no usable attributor_id: %v", err))
	}

	return created.AttributorID, SessionNotCreated, nil
}

// send posts the observations in order and returns why it stopped early, or "".
func (c *Client) send(call, requests context.Context, id string, plan Plan, out *Outcome) Kind {
	if plan.Next == nil {
		return ""
	}

	for {
		if call.Err() != nil {
			return KindCancelled
		}

		item, ok := plan.Next(call)
		if !ok {
			return ""
		}

		if call.Err() != nil {
			return KindCancelled
		}

		result := c.observe(requests, id, item)
		out.Observations = append(out.Observations, result)
		out.BytesSent += int64(result.Bytes)

		switch result.Kind {
		case "", KindObservationFailed, KindRejected, KindServiceError, KindBadResponse, KindTooLarge:
			continue // that observation failed; send the rest
		case KindCancelled:
			if call.Err() != nil {
				return KindCancelled
			}

			return KindNotResponding
		default:
			// session_lost, storage_full, not_responding: and any transport failure
			// (not_running, unreachable, wrong_owner, request_not_allowed).
			return result.Kind
		}
	}
}

func (c *Client) observe(requests context.Context, id string, item Item) ObservationResult {
	// Dropped is never nil, on every return below.
	result := ObservationResult{Ref: item.Ref, State: ObservationFailed, Bytes: len(item.Body), Dropped: map[string]int64{}}

	ctx, cancel := context.WithTimeout(requests, c.config.RequestTimeout)
	defer cancel()

	r, err := c.do(ctx, http.MethodPost, "/v2/attributor/"+id+"/observation", item.Body, MaxReplyBytes)
	if err != nil {
		result.Kind = KindOf(err)
		return result
	}

	result.Status = r.status

	switch r.status {
	case http.StatusCreated, http.StatusOK:
		var reply wire.ObservationResponse
		if r.over || json.Unmarshal(r.body, &reply) != nil || reply.ModelType != "ObservationResponseV2" {
			result.Kind = KindBadResponse
			return result
		}

		result.State = ObservationDelivered
		result.ObservationID = &reply.ObservationID
		result.Accepted = reply.Ingest.Accepted

		if reply.Ingest.Dropped != nil {
			result.Dropped = reply.Ingest.Dropped
		}
	case http.StatusConflict:
		// An identical observation is already in the session: delivered, not failed.
		result.State = ObservationDuplicate

		var duplicate wire.DuplicateObservation
		if !r.over && json.Unmarshal(r.body, &duplicate) == nil && duplicate.ObsID != 0 {
			result.ObservationID = &duplicate.ObsID
		}
	case http.StatusNotFound:
		result.Kind = KindSessionLost
	case http.StatusInsufficientStorage:
		result.Kind = KindStorageFull
	default:
		result.Kind = KindObservationFailed
		if r.status >= 300 && r.status < 400 {
			result.Kind = KindRedirect
		}
	}

	return result
}

func (c *Client) attribution(requests context.Context, id string, out *Outcome) error {
	for _, query := range []string{queryFull, queryVerdict} {
		ctx, cancel := context.WithTimeout(requests, c.config.RequestTimeout)
		r, err := c.do(ctx, http.MethodGet, "/v2/attributor/"+id+"/attribution?"+query, nil, MaxAttributionBytes)

		cancel()

		if err != nil {
			return err
		}

		switch r.status {
		case http.StatusOK:
		case http.StatusNotFound:
			return statusError(KindSessionLost, r.status)
		case http.StatusInsufficientStorage:
			return statusError(KindTooMuchEvidence, r.status)
		case http.StatusUnprocessableEntity, http.StatusBadRequest:
			return statusError(KindRejected, r.status)
		default:
			return statusError(KindServiceError, r.status)
		}

		if !r.over {
			// The strict decode is pkg/verdict's; this only refuses what is not a v2 verdict.
			var head struct {
				ModelType string `json:"model_type"`
			}

			if err := json.Unmarshal(r.body, &head); err != nil || head.ModelType != "AttributionResponseV2" {
				return newError(KindBadResponse, fmt.Errorf("the attribution reply is not an AttributionResponseV2: %v", err))
			}

			out.Attribution = r.body
			out.DecisionGraphUnavailable = query == queryVerdict

			return nil
		}
	}

	return newError(KindTooLarge, errors.New("the verdict without the decision graph is still over 16 MiB"))
}

// deleteSession sends the one DELETE, with its own timeout, even after ctx has ended.
func (c *Client) deleteSession(ctx context.Context, id string) SessionState {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.config.DeleteTimeout)
	defer cancel()

	r, err := c.do(deleteCtx, http.MethodDelete, "/v2/attributor/"+id, nil, MaxReplyBytes)

	switch {
	case err != nil:
		return SessionPending
	case r.status == http.StatusNoContent || r.status == http.StatusOK:
		return SessionDeleted
	case r.status == http.StatusNotFound:
		return SessionLost
	}

	return SessionPending
}
