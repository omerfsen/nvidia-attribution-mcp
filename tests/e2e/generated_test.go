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

//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// generatedJob is one job the corpus does not have: the corpus is all failures.
type generatedJob struct {
	row   row
	files map[string][]byte
	check func(t *testing.T, d *diagnosis)
}

func syslogLines(node string, lines ...string) []byte {
	var out bytes.Buffer
	for i, line := range lines {
		_, _ = fmt.Fprintf(&out, "2026-08-06T18:%02d:00+00:00 %s %s\n", 10+i, node, line)
	}

	return out.Bytes()
}

func applogLines(lines ...string) []byte {
	var out bytes.Buffer
	for i, line := range lines {
		_, _ = fmt.Fprintf(&out, "2026-08-06T18:%02d:00+00:00 - trainer - %s\n", 10+i, line)
	}

	return out.Bytes()
}

func genRow(id, state string, nodes ...string) row {
	return row{
		"id": id, "start_time": "2026-08-06T18:00:00+00:00", "end_time": "2026-08-06T19:00:00+00:00",
		"nodes": nodes, "state": state, "workload_type": "slurm", "workload_framework": "pytorch", "gpus_per_node": 8,
	}
}

// The generated jobs of design L3 that reach parts of the verdict the corpus never does: a
// clean Pass with evidence, a Pass on the scheduler state alone, a cancel, hostile bytes,
// and a file over the tail window. Each is diagnosed once through the binary against the
// real Service.
func TestGeneratedJobs(t *testing.T) {
	benignSyslog := []string{"systemd[1]: Started training scope.", "kernel: eth0: link up, 100Gbps"}
	benignApplog := []string{"INFO - step 100 loss 2.31", "INFO - step 200 loss 1.97", "INFO - training complete"}

	var hostile bytes.Buffer
	hostile.Write(syslogLines("node-u01", "systemd[1]: Started training scope."))
	hostile.WriteString("2026-08-06T18:20:00+00:00 node-u01 kernel: bad bytes \xff\xfe\xc3 here\n")
	hostile.WriteString("2026-08-06T18:21:00+00:00 node-u01 kernel: " + strings.Repeat("x", 1<<20) + "\n")
	hostile.WriteString("2026-08-06T18:39:00+00:00 node-u01 kernel: NVRM: Xid (PCI:0000:84:00): 79, pid=1234, GPU has fallen off the bus.\n")

	var big bytes.Buffer
	for i := 0; big.Len() < 9<<20; i++ {
		_, _ = fmt.Fprintf(&big, "2026-08-06T18:%02d:%02d+00:00 - trainer - INFO - step %07d loss 2.31\n", 10+(i/60)%40, i%60, i)
	}

	jobs := map[string]generatedJob{
		"gen-pass-0001": {
			row: genRow("gen-pass-0001", "COMPLETED", "node-p01"),
			files: map[string][]byte{
				"syslog/gen-pass-0001/node-p01/syslog.log": syslogLines("node-p01", benignSyslog...),
				"applog/gen-pass-0001/application.log":     applogLines(benignApplog...),
			},
			check: func(t *testing.T, d *diagnosis) {
				assert.Equal(t, "Pass", d.Verdict.AttributionOutcome)
				assert.Equal(t, "pass", d.Verdict.TerminalState)
				assert.Equal(t, "complete", d.Evidence.Status)
				assert.NotEqual(t, "scheduler_state_only", d.Evidence.Basis)
				assert.NotContains(t, d.Caveats, "pass_without_evidence")
			},
		},
		"gen-nologs-0001": {
			row: genRow("gen-nologs-0001", "COMPLETED", "node-n01"),
			check: func(t *testing.T, d *diagnosis) {
				assert.Equal(t, "pass", d.Verdict.TerminalState)
				assert.Equal(t, "scheduler_state_only", d.Evidence.Basis)
				assert.Contains(t, d.Caveats, "pass_without_evidence", "a Pass with no evidence says so")
			},
		},
		"gen-cancel-0001": {
			row: func() row {
				r := genRow("gen-cancel-0001", "CANCELLED", "node-c01")
				r["cancelled_by"] = "user01"

				return r
			}(),
			files: map[string][]byte{"applog/gen-cancel-0001/application.log": applogLines(benignApplog[:2]...)},
			check: func(t *testing.T, d *diagnosis) {
				assert.Equal(t, "cancelled", d.Verdict.TerminalState)
				assert.Equal(t, "workload_owner", d.Verdict.SubDomain)
			},
		},
		"gen-hostile-0001": {
			row: genRow("gen-hostile-0001", "FAILED", "node-u01"),
			files: map[string][]byte{
				"syslog/gen-hostile-0001/node-u01/syslog.log": hostile.Bytes(),
				"applog/gen-hostile-0001/application.log":     applogLines("INFO - step 100 loss 2.31"),
			},
			check: func(t *testing.T, d *diagnosis) {
				assert.Equal(t, "fail", d.Verdict.TerminalState)
				assert.Equal(t, "hardware", d.Verdict.SubDomain)
				assert.Equal(t, "complete", d.Evidence.Status, "invalid UTF-8 and a 1 MB line are sent, not lost")
				assert.False(t, d.Partial)
			},
		},
		"gen-big-0001": {
			row:   genRow("gen-big-0001", "FAILED", "node-b01"),
			files: map[string][]byte{"applog/gen-big-0001/application.log": big.Bytes()},
			check: func(t *testing.T, d *diagnosis) {
				assert.True(t, d.Partial, "a 9 MiB file is cut to the 8 MiB window")
				assert.Contains(t, d.Caveats, "files_cut")
			},
		},
	}

	ids := []string{}
	rows := []row{}

	for id, job := range jobs {
		ids = append(ids, id)
		rows = append(rows, job.row)
	}

	slices.Sort(ids)

	root := stageRoot(t, false, rows...)

	for _, job := range jobs {
		for relative, data := range job.files {
			writeFile(t, root, relative, data)
		}
	}

	before := readMetrics(t)
	session := connect(t, serverCommand(t, root, withService(t, map[string]string{"ATTRIBUTION_MCP_CACHE_MIB": "0"})))
	saved := []map[string]any{}

	var last time.Time

	for _, id := range ids {
		if wait := time.Second + 50*time.Millisecond - time.Since(last); wait > 0 {
			time.Sleep(wait)
		}

		last = time.Now()

		t.Run(id, func(t *testing.T) {
			result, took := call(t, session, "attribution_diagnose_job", map[string]any{"job": id})
			require.False(t, result.IsError, message(result))

			var d diagnosis
			decode(t, result, &d)
			assert.Equal(t, "deleted", d.Session.Deleted)
			jobs[id].check(t, &d)

			saved = append(saved, map[string]any{
				"job": id, "state": jobs[id].row["state"], "attribution_outcome": d.Verdict.AttributionOutcome,
				"terminal_state": d.Verdict.TerminalState, "sub_domain": d.Verdict.SubDomain,
				"evidence_status": d.Evidence.Status, "evidence_basis": d.Evidence.Basis, "partial": d.Partial,
				"caveats": d.Caveats, "session": d.Session.Deleted, "duration_ms": took.Milliseconds(),
			})
		})
	}

	after := readMetrics(t)
	assert.Equal(t, len(ids), after.since(before, creates))
	assert.Equal(t, after.since(before, creates), after.since(before, deletes), "every session deleted")

	save(t, "generated-jobs", "Generated jobs the corpus lacks (a clean Pass, a Pass on scheduler state only, a "+
		"cancel, invalid UTF-8 with a 1 MB line, a 9 MiB file), each diagnosed once against the real Service.",
		map[string]any{"jobs": saved, "service": map[string]any{
			"creates": after.since(before, creates), "deletes": after.since(before, deletes),
		}})
}

// The interval, the cache and the chain against the real Service: a second new diagnosis
// inside the interval is refused (rate_limited, audit refused_interval, nothing sent); a
// repeat of the first is served from the cache at once with no session; the symptom chain
// of the cached diagnosis is available; and list_jobs shows the cached verdict.
func TestIntervalCacheAndChain(t *testing.T) {
	root := stageRoot(t, true)

	var stderr safeBuffer

	command := serverCommand(t, root, withService(t, map[string]string{"ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS": "30"}))
	command.Stderr = &stderr
	session := connect(t, command)

	before := readMetrics(t)
	first, firstTook := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})

	var d diagnosis
	decode(t, first, &d)
	require.True(t, d.Session.Opened)
	require.True(t, d.ChainAvailable)

	afterFirst := readMetrics(t)
	require.Equal(t, 1, afterFirst.since(before, creates))

	refused, refusedTook := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0004"})
	require.True(t, refused.IsError)
	assert.True(t, strings.HasPrefix(message(refused), "rate_limited: "), message(refused))

	cached, cachedTook := call(t, session, "attribution_diagnose_job", map[string]any{"job": "workload-0001"})

	var c diagnosis
	decode(t, cached, &c)
	assert.True(t, c.Session.Cached)
	assert.False(t, c.Session.Opened)
	assert.Equal(t, d.Verdict, c.Verdict, "the cached verdict is the first one")

	chain, chainTook := call(t, session, "attribution_get_symptom_chain", map[string]any{"job": "workload-0001"})
	chainOut := asMap(t, chain)
	assert.NotEmpty(t, chainOut["nodes"], "the chain has decision nodes")
	assert.Equal(t, d.Verdict.TerminalState, chainOut["terminal_state"])

	listed, _ := call(t, session, "attribution_list_jobs", map[string]any{"page": 1})

	var jobsOut struct {
		Jobs []struct {
			CachedVerdict *struct {
				TerminalState string `json:"terminal_state"`
			} `json:"cached_verdict"`
			Job string `json:"job"`
		} `json:"jobs"`
	}

	decode(t, listed, &jobsOut)

	var cachedVerdict any

	for _, job := range jobsOut.Jobs {
		switch job.Job {
		case "workload-0001":
			require.NotNil(t, job.CachedVerdict, "list_jobs shows the cached verdict")
			assert.Equal(t, d.Verdict.TerminalState, job.CachedVerdict.TerminalState)
			cachedVerdict = job.CachedVerdict
		case "workload-0004":
			assert.Nil(t, job.CachedVerdict, "the refused job has no verdict")
		}
	}

	require.NotNil(t, cachedVerdict)

	after := readMetrics(t)
	seen := 0

	for key, value := range after {
		if !strings.HasSuffix(key, "/metrics 2xx") {
			seen += int(value - afterFirst[key])
		}
	}

	assert.Zero(t, seen, "the refusal, the cache hit, the chain and the list sent nothing to the Service")

	outcomes := []string{}
	for _, a := range audits(t, stderr.String()) {
		outcomes = append(outcomes, fmt.Sprintf("%s:%s:cache_hit=%t", a.Job, a.Outcome, a.CacheHit))
	}

	assert.Equal(t, []string{"workload-0001:ok:cache_hit=false", "workload-0004:refused_interval:cache_hit=false",
		"workload-0001:ok:cache_hit=true"}, outcomes)

	save(t, "interval-cache-chain", "A second new diagnosis inside the interval is refused with nothing sent; a "+
		"repeat is served from the cache with no session; the chain and list_jobs read the cached diagnosis.",
		map[string]any{
			"first":   map[string]any{"terminal_state": d.Verdict.TerminalState, "session_opened": d.Session.Opened, "duration_ms": firstTook.Milliseconds()},
			"refused": record(t, "attribution_diagnose_job", map[string]any{"job": "workload-0004"}, refused, refusedTook),
			"cached": map[string]any{"cached": c.Session.Cached, "session_opened": c.Session.Opened,
				"duration_ms": cachedTook.Milliseconds()},
			"chain":                                 map[string]any{"nodes_total": chainOut["nodes_total"], "duration_ms": chainTook.Milliseconds()},
			"list_jobs_cached_verdict":              cachedVerdict,
			"audit_outcomes":                        outcomes,
			"service_requests_after_the_first_call": seen,
			"service_creates_during_the_first_call": afterFirst.since(before, creates),
		})
}
