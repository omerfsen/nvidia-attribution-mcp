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

// Package main is the nvidia-attribution-mcp binary. At this stage it checks the settings,
// opens the log root and, when a Service is configured, probes it, then exits: the MCP
// tools over stdio are the next stage.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	_ "time/tzdata" // IANA zones for contexts.json timezones, also on distroless

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
)

// Populated during the build.
var version = "dev"

const usage = `nvidia-attribution-mcp: an MCP server for the NVIDIA Attribution Service.

This build has the core only: it checks the settings, opens the log root and, when
ATTRIBUTION_MCP_SERVICE_URL is set, probes the Service, then exits. The MCP tools over
stdio are not built yet.

Usage:
  nvidia-attribution-mcp [flags]

Flags:
  -h, --help     show this help
  -v, --version  show the version
  -d, --debug    log each call to the Service to stderr (route and status, never a body)

Environment:
  ATTRIBUTION_MCP_LOG_ROOT                   required: the log root (contexts.json, applog/, syslog/)
  ATTRIBUTION_MCP_GPUS_PER_NODE              1-64, rank width for rows without gpus_per_node
  ATTRIBUTION_MCP_SERVICE_URL                http://127.0.0.1:<port> or http://[::1]:<port>
  ATTRIBUTION_MCP_SERVICE_UID                the user that must own the Service's listening socket
  ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS  1-3600 (default 10)
  ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS    10-600 (default 60), each Service request
  ATTRIBUTION_MCP_CALL_TIMEOUT_SECONDS       30-1800 (default 300), a whole diagnosis
  ATTRIBUTION_MCP_MAX_FILE_MIB               1-64 (default 8), tail window per file; a window that
                                             encodes over 48 MiB is skipped whole (too_large_encoded),
                                             which ordinary logs can reach from about 16 MiB
  ATTRIBUTION_MCP_MAX_JOB_MIB                1-512 (default 64), total per diagnosis
  ATTRIBUTION_MCP_CACHE_MIB                  0-256 (default 64)

Credentials: none. The server sends no Authorization or Cookie header, ever.
`

func main() {
	debugLog, exitCode, done := parseFlags(os.Args[1:], os.Stdout, os.Stderr)
	if done {
		os.Exit(exitCode)
	}

	if err := run(debugLog, os.Environ(), os.Stderr); err != nil {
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
		_, _ = fmt.Fprintln(stdout, buildVersion())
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

func run(debugLog bool, environ []string, stderr io.Writer) error {
	level := slog.LevelInfo
	if debugLog {
		level = slog.LevelDebug
	}

	// Stderr only: stdout belongs to the MCP protocol.
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	if os.Geteuid() == 0 {
		return fmt.Errorf("refusing to run as root; run as an unprivileged user such as 65532")
	}

	s, err := settings.Load(environ)
	if err != nil {
		return err
	}

	root, err := logroot.Open(s.LogRoot, logroot.Options{
		DefaultGPUsPerNode: s.GPUsPerNode, MaxFileBytes: s.MaxFileBytes, MaxJobBytes: s.MaxJobBytes,
	})
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	index, _ := root.Index()
	attributes := []any{
		"version", buildVersion(), "valid_jobs", len(index.Rows), "skipped_rows", index.SkippedReasons(),
		"log_root_writable_warning", root.WritableWarning, "service_configured", s.ServiceConfigured(),
	}

	if s.ServiceConfigured() {
		client, err := svcclient.New(svcclient.Config{
			Host: s.ServiceHost, Port: s.ServicePort, OwnerUID: s.ServiceUID, RequestTimeout: s.RequestTimeout,
			CallTimeout: s.CallTimeout, UserAgent: "nvidia-attribution-mcp/" + buildVersion(),
		})
		if err != nil {
			return err
		}

		status := client.Status(context.Background())
		attributes = append(attributes, "service_reachable", status.Reachable, "service_version", status.Version,
			"service_compatible", status.Compatible, "owner_check", status.OwnerCheck, "service_error", status.ErrorKind)
	}

	logger.Info("core checks done; the MCP tools are not built in this version", attributes...)

	return nil
}
