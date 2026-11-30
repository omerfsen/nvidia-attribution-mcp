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
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// ErrShutdown is the cancel cause for a server-wide stop: SIGTERM, SIGINT, SIGHUP or stdin EOF. A
// diagnosis cancelled with it gives an in-flight POST the longer shutdown grace.
var ErrShutdown = errors.New("the server is shutting down")

// WithShutdown returns a context that is cancelled with ErrShutdown on the first SIGTERM,
// SIGINT or SIGHUP (the terminal of a terminal-based client closed). The handler is then removed, so a second signal ends the process at once. The go-sdk
// does not cancel stdio handlers itself, so handlers must follow this context. stop releases
// the handler and cancels the context.
func WithShutdown(parent context.Context) (ctx context.Context, cancel context.CancelCauseFunc, stop func()) {
	ctx, cancel = context.WithCancelCause(parent)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)

	done := make(chan struct{})

	go func() {
		select {
		case <-signals:
			signal.Stop(signals)
			cancel(ErrShutdown)
		case <-done:
		}
	}()

	var once sync.Once

	return ctx, cancel, func() {
		once.Do(func() {
			close(done)
			signal.Stop(signals)
			cancel(context.Canceled)
		})
	}
}
