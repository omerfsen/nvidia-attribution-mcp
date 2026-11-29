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

// Taken from nvidia-health-validation-mcp's pkg/server/protocol.go (go-sdk v1.8.0).

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// receive guards what reaches the SDK's own request handling.
//
//   - tools/call with "arguments": null becomes {}. go-sdk v1.8.0 unmarshals null into a
//     nil map and jsonschema-go v0.4.3 then panics writing a default into it, which ends
//     the process. go-sdk v1.9.0-pre.1 fixes it.
//   - A panic anywhere in tools/call becomes a tool error, not a crash.
//   - resources/* and prompts/* get "method not found", as the capabilities say. The SDK
//     would answer them with empty lists.
func receive(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (result mcp.Result, err error) {
		if strings.HasPrefix(method, "resources/") || strings.HasPrefix(method, "prompts/") {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"}
		}

		if method != "tools/call" {
			return next(ctx, method, request)
		}

		if call, ok := request.(*mcp.CallToolRequest); ok && call.Params != nil &&
			bytes.Equal(bytes.TrimSpace(call.Params.Arguments), []byte("null")) {
			call.Params.Arguments = json.RawMessage("{}")
		}

		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("a tool call panicked", "panic", fmt.Sprint(recovered))

				result = errorResult(&toolError{Kind: kindUnexpected, Next: nextStepLog})
				err = nil
			}
		}()

		return next(ctx, method, request)
	}
}

// StdioTransport is the SDK's stdio transport with four changes the specs ask for.
//
//   - A line that is not JSON gets a -32700 parse error, and a JSON line that is not a
//     JSON-RPC message gets -32600; the session goes on. The SDK would end the session.
//   - A JSON-RPC batch (an array) gets one fixed -32600 error and runs nothing. Batches left
//     MCP at revision 2025-06-18, and go-sdk v1.8.0 would answer each bad member with its
//     whole params quoted back.
//   - Every error reply is bounded: an error message over maxErrorBytes, which only the SDK
//     writes (it quotes undecodable params back, as large as the line), becomes a fixed one.
//   - A response to a request the client has cancelled is not sent. The stdio spec says
//     it MUST NOT be; go-sdk v1.8.0 sends it.
//
// Lines over mcp.DefaultMaxLineLength are left to the SDK, which ends the session.
type StdioTransport struct {
	Reader io.ReadCloser
	Writer io.WriteCloser
	Logger *slog.Logger
}

// Connect starts reading Reader.
func (t *StdioTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	writer := &lockedWriter{writer: t.Writer}
	pipeReader, pipeWriter := io.Pipe()

	go filterLines(t.Reader, pipeWriter, writer, t.Logger)

	inner, err := (&mcp.IOTransport{
		Reader: &joinedCloser{Reader: pipeReader, closers: []io.Closer{pipeReader, t.Reader}}, Writer: writer,
	}).Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connecting stdio: %w", err)
	}

	return &cancelAware{
		Connection: inner, logger: t.Logger, inFlight: map[jsonrpc.ID]bool{}, cancelled: map[jsonrpc.ID]bool{},
	}, nil
}

// lockedWriter keeps the parse errors filterLines writes from interleaving with the
// SDK's messages. The SDK writes each message with one Write call.
type lockedWriter struct {
	writer io.WriteCloser
	mu     sync.Mutex
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.writer.Write(p)
}

func (w *lockedWriter) Close() error {
	return w.writer.Close()
}

type joinedCloser struct {
	io.Reader

	closers []io.Closer
}

func (c *joinedCloser) Close() error {
	var errs []error
	for _, closer := range c.closers {
		errs = append(errs, closer.Close())
	}

	return errors.Join(errs...)
}

var (
	parseError     = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` + "\n")
	invalidRequest = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}` + "\n")
	batchRefused   = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request: ` +
		`JSON-RPC batches are not supported; send one message per line"}}` + "\n")
)

// filterLines copies each JSON-RPC line from in to out and answers the others itself.
func filterLines(in io.Reader, out *io.PipeWriter, replies io.Writer, logger *slog.Logger) {
	reader := bufio.NewReaderSize(in, 64<<10)

	for {
		line, readErr := readLine(reader, mcp.DefaultMaxLineLength)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			reply := lineError(trimmed)
			if reply == nil {
				_, err := out.Write(append(trimmed, '\n'))
				if err != nil {
					return
				}
			} else {
				logger.Warn("refused a line that is not a JSON-RPC message, a batch, or a tools/call whose params "+
					"do not decode", "bytes", len(trimmed))

				if _, err := replies.Write(reply); err != nil {
					_ = out.CloseWithError(err)
					return
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				readErr = nil
			}

			_ = out.CloseWithError(readErr)

			return
		}
	}
}

var errLineTooLong = errors.New("an input line is longer than the limit")

// readLine returns the next line, its newline included, or what is left at the end.
func readLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var line []byte

	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)

		if len(line) > limit {
			return nil, errLineTooLong
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

// lineError is the reply for a line that the SDK would end the session over, or nil.
func lineError(line []byte) []byte {
	if !json.Valid(line) {
		return parseError
	}

	switch line[0] {
	case '[':
		return batchRefused
	case '{':
		if message, err := jsonrpc.DecodeMessage(line); err == nil {
			return callParamsError(message)
		}
	}

	return invalidRequest
}

// callParamsMessage answers a tools/call whose params do not decode. go-sdk v1.8.0 answers
// those itself, before any middleware, with the whole params quoted in the message, so the
// reply would be as large as the request and pass no limit; this fixed one is sent instead.
const callParamsMessage = "invalid_arguments: tools/call params must be an object with a string name, an object " +
	"arguments and an object _meta; tools/list lists the tools"

// callParamsError is the reply for a tools/call request whose params do not decode into the
// SDK's own shape, or nil for any other message.
func callParamsError(message jsonrpc.Message) []byte {
	request, ok := message.(*jsonrpc.Request)
	if !ok || !request.ID.IsValid() || request.Method != "tools/call" {
		return nil
	}

	var params mcp.CallToolParamsRaw
	if len(request.Params) == 0 || json.Unmarshal(request.Params, &params) == nil {
		return nil
	}

	reply, err := jsonrpc.EncodeMessage(&jsonrpc.Response{
		ID: request.ID, Error: &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: callParamsMessage},
	})
	if err != nil {
		return invalidRequest
	}

	return append(reply, '\n')
}

// cancelAware drops the response to a request the client cancelled while it ran.
type cancelAware struct {
	mcp.Connection

	logger    *slog.Logger
	inFlight  map[jsonrpc.ID]bool
	cancelled map[jsonrpc.ID]bool
	mu        sync.Mutex
}

func (c *cancelAware) Read(ctx context.Context) (jsonrpc.Message, error) {
	message, err := c.Connection.Read(ctx)
	if err != nil {
		return nil, err
	}

	request, ok := message.(*jsonrpc.Request)
	if !ok {
		return message, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	switch {
	case request.ID.IsValid():
		c.inFlight[request.ID] = true
	case request.Method == "notifications/cancelled":
		var params struct {
			RequestID any `json:"requestId"`
		}

		if json.Unmarshal(request.Params, &params) == nil {
			// Only a request still running, so the set never outgrows what is in flight.
			if id, err := jsonrpc.MakeID(params.RequestID); err == nil && c.inFlight[id] {
				c.cancelled[id] = true
			}
		}
	}

	return message, nil
}

func (c *cancelAware) Write(ctx context.Context, message jsonrpc.Message) error {
	if response, ok := message.(*jsonrpc.Response); ok {
		c.mu.Lock()
		cancelled := c.cancelled[response.ID]
		delete(c.inFlight, response.ID)
		delete(c.cancelled, response.ID)
		c.mu.Unlock()

		if cancelled {
			c.logger.Debug("dropped the response to a cancelled request")
			return nil
		}

		if bounded, ok := boundErrorReply(response); ok {
			c.logger.Warn("replaced an error reply over the size bound", "bytes", len(response.Error.Error()))
			message = bounded
		}
	}

	return c.Connection.Write(ctx, message)
}

// oversizedErrorMessage replaces an error message over maxErrorBytes. Only the SDK writes one:
// it quotes params that do not decode back in full.
const oversizedErrorMessage = "the request was refused; its error message was over the size bound and is " +
	"not sent. Check the params against the method's schema; tools/list lists the tools"

// boundErrorReply is response with a fixed error message when its error, as the SDK would
// encode it (the outer message, data included), is over maxErrorBytes; ok is false when the
// reply is already within the bound. The code is the one the SDK would send.
func boundErrorReply(response *jsonrpc.Response) (*jsonrpc.Response, bool) {
	if response.Error == nil {
		return nil, false
	}

	size := len(response.Error.Error())

	var code int64

	if direct, ok := response.Error.(*jsonrpc.Error); ok {
		size += len(direct.Data)
		code = direct.Code
	} else if wrapped := (*jsonrpc.Error)(nil); errors.As(response.Error, &wrapped) {
		code = wrapped.Code
	}

	if size <= maxErrorBytes {
		return nil, false
	}

	return &jsonrpc.Response{
		ID: response.ID, Error: &jsonrpc.Error{Code: code, Message: oversizedErrorMessage}, Extra: response.Extra,
	}, true
}
