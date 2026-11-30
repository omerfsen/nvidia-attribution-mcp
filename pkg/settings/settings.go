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

// Package settings reads the ATTRIBUTION_MCP_* environment. Every value is checked at start:
// a bad or unknown value stops the server instead of leaving it half configured.
package settings

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Prefix is shared by every setting. An unknown name with this prefix is refused, so a typo
// cannot leave a limit at its default unnoticed.
const Prefix = "ATTRIBUTION_MCP_"

// The settings.
const (
	EnvLogRoot          = "ATTRIBUTION_MCP_LOG_ROOT"
	EnvGPUsPerNode      = "ATTRIBUTION_MCP_GPUS_PER_NODE"
	EnvServiceURL       = "ATTRIBUTION_MCP_SERVICE_URL"
	EnvServiceUID       = "ATTRIBUTION_MCP_SERVICE_UID"
	EnvDiagnoseInterval = "ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS"
	EnvRequestTimeout   = "ATTRIBUTION_MCP_REQUEST_TIMEOUT_SECONDS"
	EnvCallTimeout      = "ATTRIBUTION_MCP_CALL_TIMEOUT_SECONDS"
	EnvMaxFileMiB       = "ATTRIBUTION_MCP_MAX_FILE_MIB"
	EnvMaxJobMiB        = "ATTRIBUTION_MCP_MAX_JOB_MIB"
	EnvCacheMiB         = "ATTRIBUTION_MCP_CACHE_MIB"
)

// Settings of the design that v0.1.0 does not have. Setting one stops the server with the
// reason, so nobody believes a feature is on when it is not there.
var removed = map[string]string{
	"ATTRIBUTION_MCP_ALLOW_DIAGNOSE": "there is no separate switch: the diagnose tools are registered whenever " +
		EnvServiceURL + " is set",
	"ATTRIBUTION_MCP_EXCERPTS":       "v0.1.0 returns no raw log text, so there is no excerpt mode",
	"ATTRIBUTION_MCP_STATE_DIR":      "v0.1.0 keeps no session ledger; the Service expires a leftover session",
	"ATTRIBUTION_MCP_SERVICE_SOCKET": "the Unix socket transport is not in v0.1.0; use " + EnvServiceURL,
}

const mib = 1 << 20

// Settings is the checked configuration.
type Settings struct {
	// ServiceUID, when set, is the user that must own the Service's listening socket.
	ServiceUID *uint32
	// LogRoot is the absolute log root directory.
	LogRoot string
	// ServiceHost is "127.0.0.1" or "::1"; empty when no Service is configured.
	ServiceHost string
	// GPUsPerNode is the rank width for rows that do not set it; 0 when unset.
	GPUsPerNode      int
	ServicePort      int
	DiagnoseInterval time.Duration
	RequestTimeout   time.Duration
	CallTimeout      time.Duration
	MaxFileBytes     int64
	MaxJobBytes      int64
	CacheBytes       int64
}

// ServiceConfigured reports whether a Service target is set, which is what registers the
// diagnose tools.
func (s Settings) ServiceConfigured() bool { return s.ServiceHost != "" }

type intSetting struct {
	name     string
	min, max int64
	fallback int64
}

var (
	gpusPerNode      = intSetting{EnvGPUsPerNode, 1, 64, 0}
	serviceUID       = intSetting{EnvServiceUID, 0, 4294967294, -1}
	diagnoseInterval = intSetting{EnvDiagnoseInterval, 1, 3600, 10}
	requestTimeout   = intSetting{EnvRequestTimeout, 10, 600, 60}
	callTimeout      = intSetting{EnvCallTimeout, 30, 1800, 300}
	maxFileMiB       = intSetting{EnvMaxFileMiB, 1, 32, 8}
	maxJobMiB        = intSetting{EnvMaxJobMiB, 1, 512, 64}
	cacheMiB         = intSetting{EnvCacheMiB, 0, 256, 64}
)

// Bound is one number setting's range and default, for the docs and the tests that check
// them. Default is -1 for a setting that is unset by default.
type Bound struct {
	Min, Max, Default int64
}

// Bounds lists every number setting's range.
func Bounds() map[string]Bound {
	out := map[string]Bound{}
	for _, setting := range []intSetting{
		gpusPerNode, serviceUID, diagnoseInterval, requestTimeout, callTimeout, maxFileMiB, maxJobMiB, cacheMiB,
	} {
		fallback := setting.fallback
		if fallback <= 0 && setting.name != EnvCacheMiB {
			fallback = -1
		}

		out[setting.name] = Bound{Min: setting.min, Max: setting.max, Default: fallback}
	}

	return out
}

var known = map[string]bool{
	EnvLogRoot: true, EnvGPUsPerNode: true, EnvServiceURL: true, EnvServiceUID: true,
	EnvDiagnoseInterval: true, EnvRequestTimeout: true, EnvCallTimeout: true, EnvMaxFileMiB: true,
	EnvMaxJobMiB: true, EnvCacheMiB: true,
}

// Names lists every setting, sorted, for --help and the docs.
func Names() []string {
	names := make([]string, 0, len(known))
	for name := range known {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// The only accepted Service URLs: the exact loopback addresses, never the name localhost,
// no path, no user, no query.
// The port is a plain decimal like every other number here: no leading zero.
var serviceURLPattern = regexp.MustCompile(`^http://(127\.0\.0\.1|\[::1\]):([1-9][0-9]{3,4})$`)

var decimal = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)

// Load reads the settings from an environment given as KEY=VALUE pairs (os.Environ()).
// All problems are reported together.
func Load(environ []string) (Settings, error) {
	values := map[string]string{}

	var problems []string

	for _, pair := range environ {
		name, value, _ := strings.Cut(pair, "=")
		if !strings.HasPrefix(name, Prefix) {
			continue
		}

		if reason, ok := removed[name]; ok {
			problems = append(problems, fmt.Sprintf("%s is not a setting in this version: %s", name, reason))
			continue
		}

		if !known[name] {
			problems = append(problems, fmt.Sprintf("%s is not a known setting (known: %s)", name,
				strings.Join(Names(), ", ")))

			continue
		}

		values[name] = value
	}

	var s Settings

	root := values[EnvLogRoot]

	switch {
	case root == "":
		problems = append(problems, EnvLogRoot+" is required: the absolute path of the log root directory")
	case !filepath.IsAbs(root) || filepath.Clean(root) != root:
		problems = append(problems, EnvLogRoot+" must be a clean absolute path")
	default:
		s.LogRoot = root
	}

	if raw := values[EnvServiceURL]; raw != "" {
		match := serviceURLPattern.FindStringSubmatch(raw)
		port, _ := strconv.Atoi(match2(match))

		if match == nil || port < 1024 || port > 65535 {
			problems = append(problems, EnvServiceURL+
				" must be http://127.0.0.1:<port> or http://[::1]:<port> with a port from 1024 to 65535, "+
				"and nothing else (no name such as localhost, no path)")
		} else {
			s.ServiceHost = strings.Trim(match[1], "[]")
			s.ServicePort = port
		}
	}

	read := func(setting intSetting) int64 {
		raw, set := values[setting.name]
		if !set || raw == "" {
			return setting.fallback
		}

		value, err := strconv.ParseInt(raw, 10, 64)
		if !decimal.MatchString(raw) || err != nil || value < setting.min || value > setting.max {
			problems = append(problems, fmt.Sprintf("%s must be a whole number from %d to %d", setting.name,
				setting.min, setting.max))

			return setting.fallback
		}

		return value
	}

	s.GPUsPerNode = int(read(gpusPerNode))

	if uid := read(serviceUID); uid >= 0 {
		owner := uint32(uid)
		s.ServiceUID = &owner

		if !s.ServiceConfigured() {
			problems = append(problems, EnvServiceUID+" needs "+EnvServiceURL)
		}

		// The socket owner check reads /proc/net: elsewhere every call would be refused as
		// wrong_owner, which says something else holds the port.
		if goos != "linux" {
			problems = append(problems, EnvServiceUID+" needs Linux: the socket owner check reads /proc/net")
		}
	}

	s.DiagnoseInterval = time.Duration(read(diagnoseInterval)) * time.Second
	s.RequestTimeout = time.Duration(read(requestTimeout)) * time.Second
	s.CallTimeout = time.Duration(read(callTimeout)) * time.Second
	s.MaxFileBytes = read(maxFileMiB) * mib
	s.MaxJobBytes = read(maxJobMiB) * mib
	s.CacheBytes = read(cacheMiB) * mib

	if s.CallTimeout <= s.RequestTimeout {
		problems = append(problems, fmt.Sprintf("%s must be longer than %s", EnvCallTimeout, EnvRequestTimeout))
	}

	if s.MaxFileBytes > s.MaxJobBytes {
		problems = append(problems, fmt.Sprintf("%s must not be larger than %s", EnvMaxFileMiB, EnvMaxJobMiB))
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return Settings{}, errors.New(strings.Join(problems, "; "))
	}

	return s, nil
}

// goos is runtime.GOOS; a test sets it.
var goos = runtime.GOOS

func match2(match []string) string {
	if len(match) < 3 {
		return ""
	}

	return match[2]
}
