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

// Package main is the nvidia-attribution-mcp binary: an MCP server over stdio for the NVIDIA
// Attribution Service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // IANA zones for contexts.json timezones, also on distroless

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/server"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
)

// Populated during the build.
var version = "dev"

// How long the process waits, after stdin closes or a signal, for a running diagnosis: the
// in-flight POST's shutdown grace, then the DELETE's own timeout, then a second to spare.
const shutdownWait = svcclient.ShutdownGrace + svcclient.DeleteTimeout + time.Second

const usage = `nvidia-attribution-mcp: an MCP server for the NVIDIA Attribution Service.

It speaks MCP over stdin and stdout, so an MCP client starts it. Run by hand, it logs one
line to stderr and then waits for a client: press Ctrl-C to stop it (a second Ctrl-C ends
it at once).

Usage:
  nvidia-attribution-mcp [flags]

Flags:
  -h, --help     show this help
  -v, --version  show the version
  -d, --debug    log each call to the Service to stderr (route and status, never a body)

Environment:
  ATTRIBUTION_MCP_LOG_ROOT                   required: the log root (contexts.json, applog/, syslog/)
  ATTRIBUTION_MCP_GPUS_PER_NODE              1-64, rank width for rows without gpus_per_node
  ATTRIBUTION_MCP_SERVICE_URL                http://127.0.0.1:<port> or http://[::1]:<port>; when set,
                                             attribution_diagnose_job and attribution_get_symptom_chain
                                             are registered (clients confirm each diagnosis)
  ATTRIBUTION_MCP_SERVICE_UID                the user that must own the Service's listening socket
  ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS  1-3600 (default 10), between new diagnoses
  ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS    10-600 (default 60), each Service request
  ATTRIBUTION_MCP_CALL_TIMEOUT_SECONDS       30-1800 (default 300), a whole diagnosis
  ATTRIBUTION_MCP_MAX_FILE_MIB               1-32 (default 8), tail window per file; a window that
                                             encodes over 48 MiB is skipped whole (too_large_encoded),
                                             which ordinary logs can reach from about 16 MiB
  ATTRIBUTION_MCP_MAX_JOB_MIB                1-512 (default 64), total per diagnosis
  ATTRIBUTION_MCP_CACHE_MIB                  0-256 (default 64), verdict cache; 0 turns it off

` + server.CredentialClaim + `
`

func main() {
	debugLog, exitCode, done := parseFlags(os.Args[1:], os.Stdout, os.Stderr)
	if done {
		os.Exit(exitCode)
	}

	if err := run(debugLog, os.Environ(), os.Stdin, os.Stdout, os.Stderr); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

// parseFlags reads the command line. When done is true, the program ends with exitCode.
func parseFlags(args []string, stdout, stderr io.Writer) (debugLog bool, exitCode int, done bool) {
	flags := flag.NewFlagSet("nvidia-attribution-mcp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	var showHelp, showVersion bool

	flags.BoolVar(&showHelp, "h", false, "")
	flags.BoolVar(&showHelp, "help", false, "")
	flags.BoolVar(&showVersion, "v", false, "")
	flags.BoolVar(&showVersion, "version", false, "")
	flags.BoolVar(&debugLog, "d", false, "")
	flags.BoolVar(&debugLog, "debug", false, "")

	if err := flags.Parse(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n\n%s", err, usage)
		return false, 2, true
	}

	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n\n%s", flags.Arg(0), usage)
		return false, 2, true
	}

	switch {
	case showHelp:
		_, _ = fmt.Fprint(stdout, usage)
		return false, 0, true
	case showVersion:
		_, _ = fmt.Fprintf(stdout, "%s (Attribution Service API %s, upstream %s)\n", buildVersion(),
			svcclient.PinnedVersion, catalog.UpstreamCommit[:8])
		return false, 0, true
	}

	return debugLog, 0, false
}

// buildVersion falls back to the module version, which `go install ...@vX.Y.Z` records.
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" && info.Main.Version != "" &&
		info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	return version
}

// rootOptions is what the log root reader gets from the settings.
func rootOptions(s settings.Settings) logroot.Options {
	return logroot.Options{DefaultGPUsPerNode: s.GPUsPerNode, MaxFileBytes: s.MaxFileBytes, MaxJobBytes: s.MaxJobBytes}
}

// clientConfig is what the Service client gets from the settings.
func clientConfig(s settings.Settings) svcclient.Config {
	return svcclient.Config{
		Host: s.ServiceHost, Port: s.ServicePort, OwnerUID: s.ServiceUID, RequestTimeout: s.RequestTimeout,
		CallTimeout: s.CallTimeout, UserAgent: "nvidia-attribution-mcp/" + buildVersion(),
	}
}

// The share of the cgroup's memory limit given to the Go heap as its soft limit. The rest is
// for the runtime, stacks and what the collector has not returned yet.
const (
	cgroupMemoryMax = "/sys/fs/cgroup/memory.max"
	// cgroupV1MemoryLimit is read when there is no cgroup v2 memory.max.
	cgroupV1MemoryLimit = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
	// cgroupV1NoLimit and above is cgroup v1's "no limit": it writes the largest page-aligned
	// int64 (9223372036854771712 on 4 KiB pages), never a real limit.
	cgroupV1NoLimit    = int64(1) << 62
	memoryLimitPercent = 85
)

// readCgroupFile reads the cgroup files; a test of run replaces it.
var readCgroupFile = os.ReadFile

// setMemoryLimit gives the Go heap a soft limit under the container's memory limit, so the
// collector runs before the kernel kills the process: without one the heap may grow to
// twice what the last diagnosis kept before it is collected. It reads cgroup v2's
// memory.max, or cgroup v1's memory.limit_in_bytes when there is none. GOMEMLIMIT, when set,
// wins, and with no cgroup limit nothing is set. It returns the limit set, 0 for none.
func setMemoryLimit(environ []string, readFile func(string) ([]byte, error)) int64 {
	for _, pair := range environ {
		if strings.HasPrefix(pair, "GOMEMLIMIT=") {
			return 0
		}
	}

	limit, ok := cgroupLimit(readFile, cgroupMemoryMax)
	if !ok {
		limit, ok = cgroupLimit(readFile, cgroupV1MemoryLimit)
		if ok && limit >= cgroupV1NoLimit {
			return 0
		}
	}

	if !ok || limit <= 0 {
		return 0 // "max", unreadable, or no cgroup: no limit
	}

	limit = limit / 100 * memoryLimitPercent
	debug.SetMemoryLimit(limit)

	return limit
}

// cgroupLimit reads one cgroup memory file. ok is false when the file cannot be read; a
// value that is not a number (v2's "max") is 0.
func cgroupLimit(readFile func(string) ([]byte, error), name string) (limit int64, ok bool) {
	raw, err := readFile(name)
	if err != nil {
		return 0, false
	}

	limit, err = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, true
	}

	return limit, true
}

func run(debugLog bool, environ []string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.Writer) error {
	level := slog.LevelInfo
	if debugLog {
		level = slog.LevelDebug
	}

	// Stderr only: stdout belongs to the MCP protocol.
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	// A client that goes away leaves stderr on a broken pipe. Go would end the process with
	// SIGPIPE on the next log line, before a running diagnosis deletes its session; ignored,
	// the write fails with EPIPE instead and the shutdown runs as on stdin EOF.
	signal.Ignore(syscall.SIGPIPE)

	if os.Geteuid() == 0 {
		return errors.New("refusing to run as root; run as an unprivileged user such as 65532")
	}

	s, err := settings.Load(environ)
	if err != nil {
		return err
	}

	memoryLimit := setMemoryLimit(environ, readCgroupFile)

	root, err := logroot.Open(s.LogRoot, rootOptions(s))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	var client *svcclient.Client

	if s.ServiceConfigured() {
		client, err = svcclient.New(clientConfig(s))
		if err != nil {
			return err
		}
	}

	// SIGTERM and SIGINT cancel this with svcclient.ErrShutdown, and so does stdin closing
	// below. Handlers follow it: on stdio the SDK waits for running handlers but does not
	// cancel them.
	shutdown, cancelShutdown, stop := svcclient.WithShutdown(context.Background())
	defer stop()

	mcpServer := server.New(shutdown, server.Config{
		Settings: s, Version: buildVersion(), WritableWarning: root.WritableWarning,
	}, root, client, logger)

	index, _ := root.Index()
	address := ""

	if client != nil {
		address = client.Config().Address()
	}

	logger.Info("started: waiting for an MCP client on stdin (see --help)",
		"version", buildVersion(), "valid_jobs", len(index.Rows), "skipped_rows", index.SkippedReasons(),
		"service", address, "diagnose_tools", client != nil,
		"owner_check", client != nil && client.Config().OwnerUID != nil,
		"log_root_writable_warning", root.WritableWarning, "memory_limit_bytes", memoryLimit)

	runErr := mcpServer.MCP().Run(shutdown, &server.StdioTransport{Reader: stdin, Writer: stdout, Logger: logger})

	cancelShutdown(svcclient.ErrShutdown)

	waitCtx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()

	if waitErr := mcpServer.Wait(waitCtx); waitErr != nil {
		return waitErr
	}

	if runErr == nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, mcp.ErrConnectionClosed) ||
		errors.Is(runErr, io.EOF) {
		return nil
	}

	return runErr
}
