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

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

// stableIDs answers every run of the xid scenario's two observations with the IDs its
// canned verdict cites; the fake would otherwise number them on across runs.
func stableIDs(runs int) []reply {
	out := []reply{}

	for range runs {
		out = append(out, reply{ID: pointer(int64(1001)), Accepted: pointer(int64(3))},
			reply{ID: pointer(int64(1002)), Accepted: pointer(int64(2))})
	}

	return out
}

func diagnoseXid(t *testing.T, h *harness) DiagnoseOutput {
	t.Helper()

	return structured[DiagnoseOutput](t, h.call(t, diagnoseToolName, map[string]any{"job": "job-xid"}))
}

// A verdict that lost an observation to the Service is not served again from the cache:
// the next call runs a new diagnosis, which the Service then answers whole.
func TestALossyVerdictIsDiagnosedAgain(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.script.Observations = append([]reply{{Status: 500}, {ID: pointer(int64(1002)), Accepted: pointer(int64(2))}},
		stableIDs(2)...)
	h := startScenario(t, s)

	first := diagnoseXid(t, h)
	require.Contains(t, first.Caveats, verdict.CaveatObservationsFailed)

	second := diagnoseXid(t, h)
	assert.False(t, second.Session.Cached, "a lossy verdict is not a cache hit")
	assert.NotContains(t, second.Caveats, verdict.CaveatObservationsFailed)

	third := diagnoseXid(t, h)
	assert.True(t, third.Session.Cached, "a whole verdict is")
}

// The cache key covers what was not sent, so a file that is now skipped is a new diagnosis
// with its warning, not a clean cached one; and it covers the Service's version.
func TestTheCacheKeyCoversSkipsAndTheServiceVersion(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.script.Observations = stableIDs(3)
	h := startScenario(t, s)

	clean := diagnoseXid(t, h)
	require.False(t, clean.Partial)
	require.True(t, diagnoseXid(t, h).Session.Cached)

	index, _ := h.root.Index()
	row, ok := index.Job("job-xid")
	require.True(t, ok)

	applog := filepath.Join(h.dir, "applog", row.JobID)
	require.NoError(t, os.WriteFile(filepath.Join(applog, "old.log.gz"), []byte("x"), 0o644))

	skipped := diagnoseXid(t, h)
	assert.False(t, skipped.Session.Cached, "a new skip is a new key")
	assert.True(t, skipped.Partial)
	assert.Contains(t, skipped.Evidence.Warnings, verdict.Warning{
		Resource: "applog/" + row.JobID + "/old.log.gz", Kind: logroot.KindCompressed,
	})
	require.True(t, diagnoseXid(t, h).Session.Cached)

	// svcclient holds the version for a minute, so the key is checked directly.
	inv := h.server.root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})
	h.server.root.Hash(inv)

	sources := []string{"applog", "syslog"}
	assert.NotEqual(t, h.server.cacheKey(row, inv, sources, "2.0.0"), h.server.cacheKey(row, inv, sources, "2.0.1"),
		"another Service version is a new key")
}

// The mark that ends a cut warning list is the same string in both packages.
func TestTheWarningsMarkAgrees(t *testing.T) {
	assert.Equal(t, logroot.KindWarningsTruncated, verdict.KindWarningsTruncated)
}

// A cached verdict that is not served (a lossy one, whose rerun is then refused) does not
// become the job's newest: list_jobs and the chain stay on the diagnosis last returned.
func TestAHitThatIsNotServedLeavesTheNewest(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.script.Observations = stableIDs(2)
	h := startScenario(t, s)

	whole := diagnoseXid(t, h)
	require.False(t, whole.Partial)

	returned, ok, _ := h.server.cache.latest("job-xid")
	require.True(t, ok)

	// The next call's key: the same job with one more (skipped) file. A lossy verdict waits
	// there; the whole one is put again so it is the newest, as if returned after it.
	index, _ := h.root.Index()
	row, ok := index.Job("job-xid")
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "applog", row.JobID, "old.log.gz"), []byte("x"), 0o644))

	inv := h.server.root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})
	h.server.root.Hash(inv)

	version, _, err := h.server.client.Version(t.Context())
	require.NoError(t, err)

	lossyView := *returned.View
	lossyView.Partial = true
	lossyView.Caveats = append([]string{verdict.CaveatObservationsFailed}, lossyView.Caveats...)
	lossy := *returned
	lossy.View = &lossyView

	require.True(t, h.server.cache.put(h.server.cacheKey(row, inv, []string{"applog", "syslog"}, version), &lossy))
	require.True(t, h.server.cache.put("returned", returned))

	h.server.diagnose = rate.NewLimiter(0, 0)

	refused := h.call(t, diagnoseToolName, map[string]any{"job": "job-xid"})
	require.True(t, refused.IsError)
	require.Contains(t, text(refused), "rate_limited")

	newest, ok, _ := h.server.cache.latest("job-xid")
	require.True(t, ok)
	assert.Same(t, returned, newest, "the chain stays on what was last returned")

	jobs := structured[ListJobsOutput](t, h.call(t, "attribution_list_jobs", nil))
	require.Len(t, jobs.Jobs, 1)
	require.NotNil(t, jobs.Jobs[0].CachedVerdict)
	assert.False(t, jobs.Jobs[0].CachedVerdict.Partial, "cached_verdict is not the lossy one")
}
