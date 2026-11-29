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

package settings

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaults(t *testing.T) {
	s, err := Load([]string{EnvLogRoot + "=/logs", "HOME=/x", "ATTRIBUTION_MCPX=1"})
	require.NoError(t, err)

	assert.Equal(t, Settings{
		LogRoot: "/logs", DiagnoseInterval: 10 * time.Second, RequestTimeout: 60 * time.Second,
		CallTimeout: 300 * time.Second, MaxFileBytes: 8 << 20, MaxJobBytes: 64 << 20, CacheBytes: 64 << 20,
	}, s)
	assert.False(t, s.ServiceConfigured(), "no target: the diagnose tools are not registered")
}

func TestEveryValue(t *testing.T) {
	s, err := Load([]string{
		EnvLogRoot + "=/srv/logs", EnvGPUsPerNode + "=8", EnvServiceURL + "=http://[::1]:18000",
		EnvServiceUID + "=10001", EnvDiagnoseInterval + "=1", EnvRequestTimeout + "=600", EnvCallTimeout + "=1800",
		EnvMaxFileMiB + "=64", EnvMaxJobMiB + "=512", EnvCacheMiB + "=0",
	})
	require.NoError(t, err)

	require.NotNil(t, s.ServiceUID)
	assert.Equal(t, uint32(10001), *s.ServiceUID)
	assert.Equal(t, "::1", s.ServiceHost)
	assert.Equal(t, 18000, s.ServicePort)
	assert.True(t, s.ServiceConfigured())
	assert.Equal(t, 8, s.GPUsPerNode)
	assert.Equal(t, time.Second, s.DiagnoseInterval)
	assert.Equal(t, 600*time.Second, s.RequestTimeout)
	assert.Equal(t, 1800*time.Second, s.CallTimeout)
	assert.Equal(t, int64(64<<20), s.MaxFileBytes)
	assert.Equal(t, int64(512<<20), s.MaxJobBytes)
	assert.Equal(t, int64(0), s.CacheBytes)
}

func TestConfigOnlyAcceptsLoopbackURLs(t *testing.T) {
	s, err := Load([]string{EnvLogRoot + "=/logs", EnvServiceURL + "=http://127.0.0.1:18000"})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", s.ServiceHost)

	for _, url := range []string{
		"http://localhost:18000", "http://127.0.0.1", "http://127.0.0.1:80", "http://127.0.0.1:65536",
		"http://127.0.0.1:1023", "http://127.0.0.1:1000", "http://[::1]:1023",
		"http://127.0.0.1:18000/", "http://127.0.0.1:01024", "http://[::1]:018000", "http://127.0.0.1:18000/v2", "https://127.0.0.1:18000", "http://0.0.0.0:18000",
		"http://10.0.0.1:18000", "http://[::]:18000", "http://user@127.0.0.1:18000", "http://127.0.0.1:18000?x=1",
		"http://127.0.0.2:18000", "http://[0:0:0:0:0:0:0:1]:18000", "http://2130706433:18000", " http://127.0.0.1:18000",
		"unix:///run/attribution/service.sock",
	} {
		_, err := Load([]string{EnvLogRoot + "=/logs", EnvServiceURL + "=" + url})
		assert.Error(t, err, url)
	}
}

func TestBadValuesStopTheServer(t *testing.T) {
	for name, pair := range map[string]string{
		"no log root":           EnvLogRoot + "=",
		"relative log root":     EnvLogRoot + "=logs",
		"unclean log root":      EnvLogRoot + "=/logs/../etc",
		"gpus 0":                EnvGPUsPerNode + "=0",
		"gpus 65":               EnvGPUsPerNode + "=65",
		"gpus +8":               EnvGPUsPerNode + "=+8",
		"gpus 08":               EnvGPUsPerNode + "=08",
		"gpus 8.0":              EnvGPUsPerNode + "=8.0",
		"uid -1":                EnvServiceUID + "=-1",
		"uid 4294967295":        EnvServiceUID + "=4294967295",
		"interval 0":            EnvDiagnoseInterval + "=0",
		"interval 1h":           EnvDiagnoseInterval + "=1h",
		"interval 3601":         EnvDiagnoseInterval + "=3601",
		"request 9":             EnvRequestTimeout + "=9",
		"call 29":               EnvCallTimeout + "=29",
		"file 65":               EnvMaxFileMiB + "=65",
		"job 513":               EnvMaxJobMiB + "=513",
		"cache 257":             EnvCacheMiB + "=257",
		"typo":                  "ATTRIBUTION_MCP_MAX_FILES_MIB=8",
		"removed allow":         "ATTRIBUTION_MCP_ALLOW_DIAGNOSE=true",
		"removed excerpts":      "ATTRIBUTION_MCP_EXCERPTS=redacted",
		"removed state dir":     "ATTRIBUTION_MCP_STATE_DIR=/state",
		"removed socket":        "ATTRIBUTION_MCP_SERVICE_SOCKET=/run/attribution/service.sock",
		"uid without a service": EnvServiceUID + "=10001",
	} {
		environ := []string{EnvLogRoot + "=/logs", pair}
		if name == "no log root" || name == "relative log root" || name == "unclean log root" {
			environ = []string{pair}
		}

		_, err := Load(environ)
		assert.Error(t, err, name)
	}
}

// The upper bounds of the timeouts, each with the other at a value that keeps them consistent,
// so only the bound can refuse it.
func TestTimeoutMaximums(t *testing.T) {
	_, err := Load([]string{EnvLogRoot + "=/logs", EnvRequestTimeout + "=601", EnvCallTimeout + "=1800"})
	assert.ErrorContains(t, err, EnvRequestTimeout+" must be a whole number from 10 to 600")

	_, err = Load([]string{EnvLogRoot + "=/logs", EnvRequestTimeout + "=60", EnvCallTimeout + "=1801"})
	assert.ErrorContains(t, err, EnvCallTimeout+" must be a whole number from 30 to 1800")

	_, err = Load([]string{EnvLogRoot + "=/logs", EnvServiceURL + "=http://127.0.0.1:1024"})
	assert.NoError(t, err, "1024 is the lowest port")
}

// The owner check needs Linux; anywhere else the setting stops the server instead of every
// call failing as wrong_owner.
func TestServiceUIDNeedsLinux(t *testing.T) {
	defer func(saved string) { goos = saved }(goos)

	environ := []string{EnvLogRoot + "=/logs", EnvServiceURL + "=http://127.0.0.1:18000", EnvServiceUID + "=10001"}

	goos = "darwin"
	_, err := Load(environ)
	assert.ErrorContains(t, err, "needs Linux")

	goos = "linux"
	_, err = Load(environ)
	assert.NoError(t, err)
}

func TestLimitsMustBeConsistent(t *testing.T) {
	_, err := Load([]string{EnvLogRoot + "=/logs", EnvRequestTimeout + "=300", EnvCallTimeout + "=300"})
	assert.ErrorContains(t, err, EnvCallTimeout)

	_, err = Load([]string{EnvLogRoot + "=/logs", EnvMaxFileMiB + "=16", EnvMaxJobMiB + "=8"})
	assert.ErrorContains(t, err, EnvMaxFileMiB)
}

func TestAllProblemsAreReportedTogether(t *testing.T) {
	_, err := Load([]string{EnvGPUsPerNode + "=0", "ATTRIBUTION_MCP_EXCERPTS=full"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), EnvLogRoot)
	assert.Contains(t, err.Error(), EnvGPUsPerNode)
	assert.Contains(t, err.Error(), "ATTRIBUTION_MCP_EXCERPTS")
}

func TestNames(t *testing.T) {
	assert.Len(t, Names(), 10)
	assert.Contains(t, Names(), EnvServiceURL)
	assert.NotContains(t, Names(), "ATTRIBUTION_MCP_ALLOW_DIAGNOSE")
}
