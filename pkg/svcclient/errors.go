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
	"fmt"
	"net"
	"syscall"
)

// Kind names a failure without its detail. The detail (addresses, the Service's own text,
// which can echo the request and so the logs) stays in the server's log on stderr.
type Kind string

// The failure kinds a caller can see.
const (
	KindNotConfigured       Kind = "not_configured"
	KindNotRunning          Kind = "not_running"
	KindNotResponding       Kind = "not_responding"
	KindUnreachable         Kind = "unreachable"
	KindWrongOwner          Kind = "wrong_owner"
	KindRefusedRequest      Kind = "request_not_allowed"
	KindRedirect            Kind = "redirect_refused"
	KindTooLarge            Kind = "too_large"
	KindBadResponse         Kind = "bad_response"
	KindIncompatibleVersion Kind = "incompatible_version"
	KindConflict            Kind = "conflict"
	KindRejected            Kind = "rejected"
	KindServiceError        Kind = "service_error"
	KindSessionLost         Kind = "session_lost"
	KindStorageFull         Kind = "storage_full"
	KindTooMuchEvidence     Kind = "too_much_evidence"
	KindObservationFailed   Kind = "observation_failed"
	KindCancelled           Kind = "cancelled"
	KindUnexpected          Kind = "unexpected"
)

var hints = map[Kind]string{
	KindNotConfigured: "no Service is configured; set ATTRIBUTION_MCP_SERVICE_URL",
	KindNotRunning: "nothing listens on the configured Service address; start the Attribution Service, or " +
		"check ATTRIBUTION_MCP_SERVICE_URL",
	KindNotResponding: "the Service did not answer in time; check it with attribution_service_status, and raise " +
		"ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS if it is only slow",
	KindUnreachable: "the configured Service address did not answer; check it with attribution_service_status",
	KindWrongOwner: "the Service port is not held by the user ATTRIBUTION_MCP_SERVICE_UID names, so nothing was " +
		"sent; check which process holds the port",
	KindRefusedRequest: "this server refused to send a request outside its six /v2 calls; this is a bug, so " +
		"report it",
	KindRedirect: "the Service answered with a redirect, which is refused; check that the configured address " +
		"is the Attribution Service",
	KindTooLarge: "the Service's answer was over this server's size cap; check that the configured address is " +
		"the Attribution Service",
	KindBadResponse: "the Service's answer was not in the expected shape; check that the configured address is " +
		"the Attribution Service 2.0.x",
	KindIncompatibleVersion: "the Service's API is not major version 2, so nothing was sent; run Attribution " +
		"Service 2.0.x",
	KindConflict: "the Service already holds a session for this job, perhaps another caller's; nothing was " +
		"deleted, so try again after it finishes",
	KindRejected:     "the Service refused the job description; check the job's row in contexts.json",
	KindServiceError: "the Service failed while attributing; check the Service's log",
	KindSessionLost: "the Service no longer has the session (a restart, an expiry or more than one worker); " +
		"run the diagnosis again",
	KindStorageFull: "the session went over the Service's memory budget; less evidence was sent",
	KindTooMuchEvidence: "the session went over the Service's memory budget while attributing; lower " +
		"ATTRIBUTION_MCP_MAX_JOB_MIB",
	KindObservationFailed: "the Service refused one observation; the others were still sent",
	KindCancelled:         "the call was cancelled; call the tool again if a verdict is still needed",
	KindUnexpected:        "an unexpected error happened; check this server's log on stderr",
}

// Hint returns the next step for a kind.
func Hint(kind Kind) string { return hints[kind] }

// Error is a failed call to the Service.
type Error struct {
	cause  error
	Kind   Kind
	Status int
}

// Error is safe to show to a caller: it holds no address and no Service text.
func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Kind, hints[e.Kind]) }

// Unwrap gives the detail, for the server's log only.
func (e *Error) Unwrap() error { return e.cause }

// Detail is the full text for the log.
func (e *Error) Detail() string {
	if e.cause == nil {
		return e.Error()
	}

	return e.Error() + ": " + e.cause.Error()
}

// KindOf returns the kind of a client error, or KindUnexpected.
func KindOf(err error) Kind {
	var clientError *Error
	if errors.As(err, &clientError) {
		return clientError.Kind
	}

	return KindUnexpected
}

func newError(kind Kind, cause error) *Error { return &Error{Kind: kind, cause: cause} }

func statusError(kind Kind, code int) *Error {
	if code >= 300 && code < 400 {
		kind = KindRedirect
	}

	return &Error{Kind: kind, Status: code, cause: fmt.Errorf("HTTP status %d", code)}
}

// transportError names a failed round trip. A *Error raised while dialling (the owner
// check, the allowlist) keeps its own kind.
func transportError(ctx context.Context, err error) *Error {
	var own *Error
	if errors.As(err, &own) {
		return own
	}

	var netError net.Error

	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return newError(KindNotResponding, err)
	case ctx.Err() != nil:
		return newError(KindCancelled, err)
	case errors.Is(err, syscall.ECONNREFUSED):
		return newError(KindNotRunning, err)
	case errors.As(err, &netError) && netError.Timeout():
		return newError(KindNotResponding, err)
	}

	return newError(KindUnreachable, err)
}
