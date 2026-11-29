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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/entries"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/output"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

// The longest names the log root accepts: a 128-byte job id, 253-byte node names and
// 128-byte safe file names.
var longJob = "j" + strings.Repeat("o", 127)

func longNode(i int) string { return fmt.Sprintf("n%04d", i) + strings.Repeat("x", 248) }

func longFile(i int) string { return fmt.Sprintf("f%03d", i) + strings.Repeat("y", 124) }

func contextsWith(t *testing.T, nodes []string) string {
	t.Helper()

	return contextsWithRow(t, nodes, nil)
}

// contextsWithRow is contextsWith with more fields in the row.
func contextsWithRow(t *testing.T, nodes []string, extra map[string]any) string {
	t.Helper()

	row := map[string]any{
		"id": longJob, "start_time": "2026-08-06T18:00:00+00:00", "end_time": "2026-08-06T19:00:00+00:00",
		"nodes": nodes, "gpus_per_node": 8, "state": "FAILED", "scheduler": "slurm",
	}
	for key, value := range extra {
		row[key] = value
	}

	encoded, err := json.Marshal([]any{row})
	require.NoError(t, err)

	return string(encoded)
}

// mkdirs makes root/rel and every directory between them 0755, whatever the umask.
func mkdirs(t *testing.T, root, rel string) string {
	t.Helper()

	path := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(path, 0o755))

	for dir := path; dir != root; dir = filepath.Dir(dir) {
		require.NoError(t, os.Chmod(dir, 0o755))
	}

	return path
}

// describe_job at its own limits: 64 nodes on a page, 64 files each, all names at their
// longest. The file lists are cut evenly to fit 64 KiB, and the totals stay exact.
func TestDescribeAtTheServersLimitsFitsTheCap(t *testing.T) {
	nodes := make([]string, 64)
	for i := range nodes {
		nodes[i] = longNode(i)
	}

	h := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWith(t, nodes)}})

	writeFiles(t, mkdirs(t, h.dir, filepath.Join("applog", longJob)), filesNamed(64))

	for _, node := range nodes {
		writeFiles(t, mkdirs(t, h.dir, filepath.Join("syslog", longJob, node)), filesNamed(64))
	}

	result := h.call(t, "attribution_describe_job", map[string]any{"job": longJob})
	out := structured[DescribeOutput](t, result)

	assert.LessOrEqual(t, len(raw(t, result)), output.MaxResultBytes)
	assert.True(t, out.FilesTruncated)
	require.Len(t, out.Nodes, 64)
	assert.Equal(t, 64*65, out.Totals.FilesToSend, "totals stay exact")
	assert.Equal(t, 64, out.Applog.FilesTotal)
	assert.True(t, out.Applog.FilesTruncated)

	shown := len(out.Applog.Files)
	assert.Positive(t, shown, "the cut keeps as many files as fit, not none")

	for _, node := range out.Nodes {
		assert.Equal(t, 64, node.FilesTotal)
		assert.True(t, node.FilesTruncated)
		assert.Len(t, node.Files, shown, "every directory is cut to the same length")
		assert.Equal(t, 0, node.Files[0].Index)
	}

	one := structured[DescribeOutput](t, h.call(t, "attribution_describe_job", map[string]any{"job": longJob}))
	assert.Equal(t, out, one, "the cut is the same on every call")

	small := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWith(t, nodes[:1])}})
	writeFiles(t, mkdirs(t, small.dir, filepath.Join("syslog", longJob, nodes[0])), filesNamed(3))

	whole := structured[DescribeOutput](t, small.call(t, "attribution_describe_job", map[string]any{"job": longJob}))
	assert.False(t, whole.FilesTruncated)
	assert.False(t, whole.Nodes[0].FilesTruncated)
	assert.Len(t, whole.Nodes[0].Files, 3)
	assert.Equal(t, 3, whole.Nodes[0].FilesTotal)
}

// describe_job with every skip reason in every directory and the most warnings at the
// longest resource: 64 long-named nodes, each with a bad name, a compressed file, an empty
// file, a directory, a symlink, one file past the 64 read, and files past the job cap. No
// file list at all fits, so the warnings are cut too, ending with the mark; the counts stay
// exact and the result fits 64 KiB.
func TestDescribeWithEverySkipFitsTheCap(t *testing.T) {
	nodes := make([]string, 64)
	for i := range nodes {
		nodes[i] = longNode(i)
	}

	label := strings.Repeat("w", 32)
	h := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWithRow(t, nodes, map[string]any{
		"attempt_id": strings.Repeat("a", 32), "failed_node": nodes[63], "workload_type": label,
		"workload_framework": label, "timezone": "America/Argentina/Buenos_Aires", "time_limit": logroot.MaxTimeLimit,
		"gpu_count": 512, "cancelled_by": strings.Repeat("c", 64),
	})}})

	// Eight sparse 8 MiB files reach the 64 MiB job cap, so every syslog file is job_cap.
	applog := mkdirs(t, h.dir, filepath.Join("applog", longJob))
	for i := range 8 {
		f, err := os.Create(filepath.Join(applog, fmt.Sprintf("a%d.log", i)))
		require.NoError(t, err)
		require.NoError(t, f.Truncate(8<<20))
		require.NoError(t, f.Close())
	}

	reasons := []string{
		logroot.KindBadName, logroot.KindCompressed, logroot.KindEmpty, logroot.KindJobCap,
		logroot.KindNotRegular, logroot.KindSymlink, logroot.KindTooManyFiles,
	}

	for _, node := range nodes {
		dir := mkdirs(t, h.dir, filepath.Join("syslog", longJob, node))
		files := filesNamed(65)

		files["bad\x01name"] = "x\n"
		files["0"+longFile(201)[1:]] = "" // sorts first, so it is among the 64 read

		// Several of each kind at the longest names, so the warnings shown are long ones.
		for i := range 3 {
			files[longFile(210 + i)[:125]+".gz"] = "x\n"
			require.NoError(t, os.Symlink("x", filepath.Join(dir, longFile(220+i))))
			mkdirs(t, h.dir, filepath.Join("syslog", longJob, node, longFile(230+i)))
		}

		writeFiles(t, dir, files)
	}

	result := h.call(t, "attribution_describe_job", map[string]any{"job": longJob})
	out := structured[DescribeOutput](t, result)

	t.Logf("result with every skip: %d bytes, %d warnings shown", len(raw(t, result)), len(out.Warnings))
	assert.LessOrEqual(t, len(raw(t, result)), output.MaxResultBytes)
	assert.True(t, out.FilesTruncated)
	assert.True(t, out.Partial)
	require.Len(t, out.Nodes, 64)

	for _, node := range out.Nodes {
		var got []string
		for _, item := range node.Skipped {
			got = append(got, item.Reason)
		}

		assert.Equal(t, reasons, got, "every reason is counted in every directory")
		assert.Empty(t, node.Files, "no file list fits beside these")
	}

	require.NotEmpty(t, out.Warnings)
	assert.Less(t, len(out.Warnings), maxWarningsShown+1, "the warnings were cut to fit")
	assert.Equal(t, logroot.KindWarningsTruncated, out.Warnings[len(out.Warnings)-1].Kind, "a cut ends with the mark")
	assert.Greater(t, out.WarningsTotal, logroot.MaxWarnings, "the total counts the warnings left out")
	assert.Equal(t, 8, out.Totals.FilesToSend)
	assert.Equal(t, 64*63, out.Totals.OverJobCap, "totals stay exact: 63 non-empty files of the 64 read, per node")
}

// The floor fitDescribe can always reach: no files and no warnings but the mark, with every
// other field at its cap and longest value, and all nine skip reasons in every directory at
// the largest counts. It fits with room to spare.
func TestDescribeFloorFitsWithRoom(t *testing.T) {
	node, timeLimit, gpus, failed := longNode(0), int64(logroot.MaxTimeLimit), int64(1<<62), longNode(1)
	all := []logroot.ReasonCount{}

	for _, kind := range []string{
		logroot.KindBadName, logroot.KindChanged, logroot.KindCompressed, logroot.KindEmpty, logroot.KindJobCap,
		logroot.KindNotRegular, logroot.KindReadError, logroot.KindSymlink, logroot.KindTooManyFiles,
	} {
		all = append(all, logroot.ReasonCount{Reason: kind, Count: 1 << 62})
	}

	label := strings.Repeat("l", 32)
	when := "2026-08-06T18:39:00.123456789+05:45"
	out := &DescribeOutput{
		Applog: DirFiles{Files: []FileInfo{}, Skipped: all, FilesTotal: 64, Present: true, FilesTruncated: true},
		Job: JobDetail{
			TimeLimit: &timeLimit, GPUCount: &gpus, FailedNode: &failed,
			JobSummary: JobSummary{
				CachedVerdict: &CachedVerdict{TerminalState: "expected_failure", SubDomain: "system_software", AgeSeconds: 1 << 30, Partial: true},
				Job:           longJob, JobID: longJob, AttemptID: strings.Repeat("a", 32), State: strings.Repeat("S", 32),
				StartTime: when, EndTime: when, Timezone: strings.Repeat("Z", 64), NodeCount: logroot.MaxNodes,
				GPUsPerNode: logroot.MaxGPUsPerNode, Applog: ApplogGlance{Files: 64, Bytes: 1 << 62},
				Syslog: SyslogGlance{NodeDirsPresent: logroot.MaxNodes, NodeDirsMissing: logroot.MaxNodes},
			},
			TimezoneSource: "derived", Scheduler: "omitted", SchedulerName: "kueue", WorkloadType: label,
			WorkloadFramework: label, GPUsPerNodeSource: "setting", CancelledByPresent: true,
		},
		PredictedEvidence: "workload_and_host_logs", Partial: true, FilesTruncated: true,
		Warnings: []logroot.Warning{{Resource: "applog+syslog", Kind: logroot.KindWarningsTruncated}},
		Totals:   Totals{BytesToSend: 1 << 62, FilesToSend: 1 << 30, OverJobCap: 1 << 30},
		NodePage: logroot.MaxNodes / nodesPerPage, NodePages: logroot.MaxNodes / nodesPerPage, WarningsTotal: 1 << 30,
	}

	for i := range nodesPerPage {
		out.Nodes = append(out.Nodes, NodeFiles{
			Name: node, Dir: "present", Files: []FileInfo{}, Skipped: all, Index: logroot.MaxNodes - 1 - i,
			FilesTotal: 64, FilesTruncated: true,
		})
	}

	t.Logf("describe floor at its caps: %d bytes", size(out))
	assert.Less(t, size(out), output.MaxResultBytes-8<<10, "at least 8 KiB of room")
}

func filesNamed(n int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[longFile(i)] = "x\n"
	}

	return files
}

// largestCatalogRef is the pinned catalog entry whose Ref is the longest as JSON.
func largestCatalogRef(t *testing.T) string {
	t.Helper()

	best, bestSize := "", 0

	for _, entry := range catalog.Entries() {
		if n := size(catalog.RefOf(entry)); n > bestSize {
			best, bestSize = entry.ID, n
		}
	}

	require.NotEmpty(t, best)

	return best
}

// diagnose_job at the server's own limits: 4096 nodes with 253-byte names, all of them bad,
// all of them hinted in log text, all of them in pairs, the most warnings at their longest
// and a source with many drop reasons. Every list is bounded, says its total and that it
// was cut, and the result fits 64 KiB with caveats and evidence whole.
func TestDiagnosisAtTheServersLimitsFitsTheCap(t *testing.T) {
	nodes := make([]string, logroot.MaxNodes)
	for i := range nodes {
		nodes[i] = longNode(i)
	}

	long := strings.Repeat("<&", 200) // JSON writes each as six bytes
	rootName := strings.Repeat("R", 300)
	siteLine := "kernel: NVRM: Xid 79"

	source := func(id int, src string, line string) map[string]any {
		return map[string]any{
			"observation_id": id, "source": src, "pos": 2, "rule": "known-xid-event", "time": "2026-08-06T18:39:00Z",
			"line": line,
		}
	}
	rootSource := source(1002, "syslog", siteLine)
	rootSource["rule"] = long + " not plain"

	bad, hinted, pairs := []any{}, []any{}, []string{}

	for i, node := range nodes {
		bad = append(bad, map[string]any{"type": "NodeSource", "node": node, "status": "bad", "source": source(1002, "syslog", siteLine)})
		hinted = append(hinted, map[string]any{
			"type": "ResourcelessSource", "status": "bad", "source": source(1001, "applog", "responsible_node="+node),
		})
		pairs = append(pairs, fmt.Sprintf("{'src_node': '%s', 'dst_node': '%s'}", node, nodes[(i+1)%len(nodes)]))
	}

	symptoms := map[string]any{rootName: bad, "hinted": hinted}
	for i := range 40 {
		symptoms[fmt.Sprintf("%s%03d", long, i)] = bad[:12]
	}

	body, err := json.Marshal(map[string]any{
		"model_type": "AttributionResponseV2",
		"verdict": map[string]any{
			"root_symptom": map[string]any{
				"symptom": rootName, "catalog_id": largestCatalogRef(t), "source": rootSource,
			},
			"attribution_outcome": long, "detail": long, "terminal_states": []string{"Fail"},
			"failure_domains": strings.Split(strings.Repeat("InfraHW,", 5000), ",")[:5000], "cancellation_actors": []string{},
			"uncertainty_type": nil,
		},
		"symptoms": symptoms, "collectors": map[string]any{"bad_pairs": strings.Join(pairs, "; ")},
		"observation_context": []int{1001, 1002},
	})
	require.NoError(t, err)

	dropped := map[string]int64{}
	for i := range 100 {
		dropped[fmt.Sprintf("reason_%03d_%s", i, strings.Repeat("q", 28))] = 1
	}

	h := start(t, setup{
		files: map[string]string{logroot.ContextsFile: contextsWith(t, nodes)},
		script: serviceScript{
			Attribution:  reply{Body: body},
			Observations: []reply{{Dropped: dropped}},
		},
		slow: true,
	})

	writeFiles(t, mkdirs(t, h.dir, filepath.Join("applog", longJob)),
		map[string]string{"a.log": "2026-08-06T18:30:00+00:00 step 1\n"})

	// 60 node directories each hold an empty file at the longest name: a warning each, at the
	// longest resource there is, past the 50 shown.
	for _, node := range nodes[:60] {
		writeFiles(t, mkdirs(t, h.dir, filepath.Join("syslog", longJob, node)), map[string]string{longFile(0): ""})
	}

	writeFiles(t, filepath.Join(h.dir, "syslog", longJob, nodes[0]),
		map[string]string{"messages": "2026-08-06T18:39:00+00:00 " + nodes[0] + " " + siteLine + "\n"})

	result := h.call(t, "attribution_diagnose_job", map[string]any{"job": longJob, "max_symptoms": 50})
	out := structured[DiagnoseOutput](t, result)

	assert.LessOrEqual(t, len(raw(t, result)), output.MaxResultBytes)

	assert.Equal(t, logroot.MaxNodes, out.ResponsibleTotal)
	assert.Len(t, out.ResponsibleNodes, maxResponsibleShown)
	assert.True(t, out.ResponsibleCut)
	assert.Equal(t, logroot.MaxNodes, out.HintsTotal)
	assert.Len(t, out.LogTextNodeHints, maxHintsShown)
	assert.True(t, out.HintsCut)
	assert.Equal(t, logroot.MaxNodes, out.PairsTotal)
	assert.Len(t, out.NodePairs, maxPairsShown)
	assert.True(t, out.PairsCut)

	assert.Equal(t, []string{"InfraHW"}, out.Verdict.FailureDomains, "a repeated enum is listed once")
	assert.Len(t, out.Evidence.Warnings, maxWarningsShown+1, "50 warnings and the truncation mark")
	assert.Greater(t, out.Evidence.WarningsTotal, maxWarningsShown)
	assert.NotEmpty(t, out.Caveats)
	require.NotNil(t, out.RootSymptom)
	require.NotNil(t, out.RootSymptom.Catalog)
	assert.Nil(t, out.RootSymptom.Node, "4096 nodes cite the root line: no single node")

	var applogSource *SourceOut

	for i := range out.Evidence.Sources {
		if out.Evidence.Sources[i].Source == "applog" {
			applogSource = &out.Evidence.Sources[i]
		}
	}

	require.NotNil(t, applogSource)
	require.Len(t, applogSource.EntriesDropped, maxReasonsShown)

	var droppedTotal int64
	for _, item := range applogSource.EntriesDropped {
		droppedTotal += item.Count
	}

	assert.Equal(t, int64(100), droppedTotal, "folded into other, the count stays exact")
	assert.Equal(t, "other", applogSource.EntriesDropped[maxReasonsShown-1].Reason)

	assert.True(t, out.SymptomsTruncated)
	assert.NotEmpty(t, out.Symptoms, "with the lists bounded, symptoms are trimmed, not all dropped")
	assert.True(t, out.Symptoms[0].Root)
}

// The never-trimmed part has room to spare: at its caps and longest names, with fenced text
// that JSON escapes at six bytes a character, everything but the symptoms stays well under
// 64 KiB, so fitDiagnosis never needs to halve a node list.
func TestNeverTrimmedPartFitsWithRoom(t *testing.T) {
	fence, err := output.NewFence()
	require.NoError(t, err)

	fenced := func() string {
		wrapped, _ := fence.Wrap(strings.Repeat("<", 400), output.MaxServiceTextBytes)
		return wrapped
	}

	name := longNode(0)
	nodeIndex, rule, when := logroot.MaxNodes-1, fenced(), "2026-08-06T18:39:00.123456789Z"
	entry, ok := catalog.Lookup(largestCatalogRef(t))
	require.True(t, ok)

	out := &DiagnoseOutput{
		Job: longJob, FenceMarker: fence.Marker(), DiagnosedAt: "2026-08-06T18:39:00Z",
		Sources: []string{"applog", "syslog"}, Symptoms: []SymptomOut{}, Caveats: append([]string{}, verdict.AllCaveats...),
		Evidence: EvidenceOut{Status: "partial", Basis: "workload_logs_only", Sources: []SourceOut{}, Warnings: []verdict.Warning{}},
		Session:  SessionOut{Deleted: "not_created", AgeSeconds: 1 << 30},
		RootSymptom: &RootOut{
			Symptom: fenced(), Source: "syslog", Rule: &rule, Time: &when, Node: &name, Catalog: catalog.RefOf(entry),
			FileRef: &verdict.FileRef{NodeIndex: &nodeIndex, Node: &name, Source: "syslog", File: longFile(0), FileIndex: 63, Line: 1 << 30},
		},
		Verdict: VerdictOut{
			AttributionOutcome: fenced(), TerminalState: "expected_failure", SubDomain: "system_software",
			Detail: fenced(), FailureDomains: []string{"User", "InfraHW", "InfraSW", "unknown"},
			CancellationActors: []string{"User", "Operator", "unknown"},
		},
		ResponsibleTotal: logroot.MaxNodes, HintsTotal: logroot.MaxNodes, PairsTotal: logroot.MaxNodes * logroot.MaxNodes,
	}

	for range maxResponsibleShown {
		out.ResponsibleNodes = append(out.ResponsibleNodes, name)
	}

	for range maxHintsShown {
		out.LogTextNodeHints = append(out.LogTextNodeHints, name)
	}

	for range maxPairsShown {
		out.NodePairs = append(out.NodePairs, verdict.Pair{Src: name, Dst: name})
	}

	resource := "syslog/" + longJob + "/" + name + "/" + longFile(0)
	for range maxWarningsShown + 1 {
		out.Evidence.Warnings = append(out.Evidence.Warnings, verdict.Warning{Resource: resource, Kind: "too_large_encoded"})
	}

	for _, src := range []string{"applog", "syslog"} {
		item := SourceOut{Source: src, Status: "partial", Skipped: []logroot.ReasonCount{}, EntriesDropped: []ReasonCount64{}}
		for _, kind := range []string{
			"symlink", "not_regular", "bad_name", "compressed", "too_many_files", "job_cap", "read_error",
			"files_changed", "too_large_encoded", "empty",
		} {
			item.Skipped = append(item.Skipped, logroot.ReasonCount{Reason: kind, Count: 1 << 30})
		}

		for range maxReasonsShown {
			item.EntriesDropped = append(item.EntriesDropped, ReasonCount64{Reason: strings.Repeat("r", 40), Count: 1 << 62})
		}

		out.Evidence.Sources = append(out.Evidence.Sources, item)
	}

	t.Logf("never-trimmed part at its caps: %d bytes", size(out))
	assert.Less(t, size(out), output.MaxResultBytes-8<<10, "at least 8 KiB left for symptoms")

	fitDiagnosis(out)
	assert.False(t, out.PairsCut || out.HintsCut || out.ResponsibleCut, "nothing never-trimmed was cut")
}

// attribution_explain_failure fits 16 KiB for every entry of the pinned catalog. The handler
// is called directly: the call rate limit would refuse a loop over the tool.
func TestExplainFailureFitsItsCapForEveryEntry(t *testing.T) {
	h := start(t, setup{noService: true})
	largest, largestID := 0, ""

	for _, entry := range catalog.Entries() {
		_, out, err := h.server.handleExplainFailure(t.Context(), nil, ExplainFailureInput{FailureID: entry.ID})
		require.NoError(t, err, entry.ID)

		n := size(out)
		assert.LessOrEqual(t, n, output.MaxCatalogResultBytes, entry.ID)

		if n > largest {
			largest, largestID = n, entry.ID
		}
	}

	t.Logf("largest explain_failure result: %d bytes (%s) of %d entries", largest, largestID, len(catalog.Entries()))
}

// get_symptom_chain at its longest text: 50 decision nodes on a page, each with a symptom,
// rule and reason that JSON writes at six bytes a character, and a 253-byte node name. The
// page is cut from its end to fit 64 KiB and says so.
func TestChainPageAtItsLongestFitsTheCap(t *testing.T) {
	nodes := []string{longNode(0), longNode(1)}
	long := strings.Repeat("<&", 200)

	graphNodes, edges := []any{}, []any{}
	for i := range chainPerPage {
		graphNodes = append(graphNodes, map[string]any{
			"node_id": fmt.Sprintf("n%d", i), "node_type": "EXTRACTION", "symptom": fmt.Sprintf("%s%03d", long, i),
			"rule_name": long, "action": "CREATED", "reason": long, "hostname": nodes[i%2],
			"timestamp": "2026-08-06T18:39:00.123456789Z",
		})

		if i > 0 {
			edges = append(edges, map[string]any{
				"parent_id": fmt.Sprintf("n%d", i-1), "child_id": fmt.Sprintf("n%d", i), "edge_type": "x",
			})
		}
	}

	body, err := json.Marshal(map[string]any{
		"model_type": "AttributionResponseV2",
		"verdict": map[string]any{
			"attribution_outcome": "Fail InfraHW", "terminal_states": []string{"Fail"}, "failure_domains": []string{},
			"cancellation_actors": []string{}, "uncertainty_type": nil,
			"decision_graph": map[string]any{"nodes": graphNodes, "edges": edges},
		},
		"symptoms": map[string]any{}, "observation_context": []int{},
	})
	require.NoError(t, err)

	h := start(t, setup{
		files:  map[string]string{logroot.ContextsFile: contextsWith(t, nodes)},
		script: serviceScript{Attribution: reply{Body: body}},
	})
	writeFiles(t, mkdirs(t, h.dir, filepath.Join("applog", longJob)), map[string]string{"a.log": "x\n"})

	diagnosed := h.call(t, diagnoseToolName, map[string]any{"job": longJob})
	require.False(t, diagnosed.IsError, text(diagnosed))

	result := h.call(t, "attribution_get_symptom_chain", map[string]any{"job": longJob})
	out := structured[ChainOutput](t, result)

	t.Logf("chain page at its longest: %d bytes, %d of %d nodes", len(raw(t, result)), len(out.Nodes), out.NodesTotal)
	assert.LessOrEqual(t, len(raw(t, result)), output.MaxResultBytes)
	assert.Equal(t, chainPerPage, out.NodesTotal)
	assert.Less(t, len(out.Nodes), chainPerPage, "the page was cut to fit")
	assert.NotEmpty(t, out.Nodes, "it keeps what fits, not none")
	assert.True(t, out.Truncated)
	assert.Equal(t, 0, out.Nodes[0].Index, "the cut is from the end of the page")
}

// More than MaxWarnings harmless warnings (an empty file in each of 300 node directories)
// do not make a job partial: the warnings_truncated mark is no loss. One symlink skipped past
// the bound is.
func TestManyHarmlessWarningsAreNotPartial(t *testing.T) {
	nodes := make([]string, 300)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("node-%03d", i)
	}

	h := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWith(t, nodes)}})
	writeFiles(t, mkdirs(t, h.dir, filepath.Join("applog", longJob)), map[string]string{"app.log": "x\n"})

	for _, node := range nodes {
		writeFiles(t, mkdirs(t, h.dir, filepath.Join("syslog", longJob, node)), map[string]string{"empty.log": ""})
	}

	out := structured[DescribeOutput](t, h.call(t, "attribution_describe_job", map[string]any{"job": longJob}))
	assert.Equal(t, 300, out.WarningsTotal)
	assert.Equal(t, logroot.KindWarningsTruncated, out.Warnings[len(out.Warnings)-1].Kind)
	assert.False(t, out.Partial, "300 empty files lose nothing")

	last := filepath.Join(h.dir, "syslog", longJob, nodes[len(nodes)-1])
	require.NoError(t, os.Symlink(filepath.Join(last, "empty.log"), filepath.Join(last, "link.log")))

	out = structured[DescribeOutput](t, h.call(t, "attribution_describe_job", map[string]any{"job": longJob}))
	assert.True(t, out.Partial, "a symlink skipped past the warning bound is a loss")
}

// slowRoot holds each inventory for a while and records how many ran at once.
type slowRoot struct {
	LogRoot

	hold    time.Duration
	active  atomic.Int32
	highest atomic.Int32
}

func (s *slowRoot) Inventory(row *logroot.Row, sources logroot.Sources) *logroot.Inventory {
	now := s.active.Add(1)
	defer s.active.Add(-1)

	for {
		high := s.highest.Load()
		if now <= high || s.highest.CompareAndSwap(high, now) {
			break
		}
	}

	time.Sleep(s.hold)

	return s.LogRoot.Inventory(row, sources)
}

// Parallel describe_job calls list one job at a time, so a job at the server's limits costs
// one inventory's memory however many calls the limiter lets through; a call that cannot get
// its turn in describeWait is refused as busy.
func TestDescribeListsOneJobAtATime(t *testing.T) {
	h := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWith(t, []string{"node-a"})}})
	slow := &slowRoot{LogRoot: h.server.root, hold: 50 * time.Millisecond}
	h.server.root = slow

	// Long enough that every call gets its turn, however slow the machine.
	defer func(saved time.Duration) { describeWait = saved }(describeWait)
	describeWait = 10 * time.Minute

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			result := h.call(t, "attribution_describe_job", map[string]any{"job": longJob})
			assert.False(t, result.IsError, text(result))
		})
	}

	wg.Wait()
	assert.Equal(t, int32(1), slow.highest.Load(), "one inventory at a time")

	describeWait = 20 * time.Millisecond
	slow.hold = 2 * time.Second

	var busy atomic.Int32

	for range 3 {
		wg.Go(func() {
			if result := h.call(t, "attribution_describe_job", map[string]any{"job": longJob}); result.IsError {
				assert.Equal(t, "busy", errorKind(t, result))
				busy.Add(1)
			}
		})
	}

	wg.Wait()
	assert.Positive(t, busy.Load(), "a call that waits past describeWait is refused")
}

// list_jobs never shows a job directory it could not read as a job with no logs: refused,
// symlinked and not-a-directory job and node directories are warnings and set partial, as
// describe_job does. A job with no logs at all stays clean.
func TestListJobsSaysWhatItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}

	nodes := []string{"node-a", "node-b"}
	h := start(t, setup{files: map[string]string{logroot.ContextsFile: contextsWith(t, nodes)}})

	list := func() JobSummary {
		out := structured[ListJobsOutput](t, h.call(t, "attribution_list_jobs", nil))
		require.Len(t, out.Jobs, 1)

		return out.Jobs[0]
	}

	none := list()
	assert.False(t, none.Partial, "no logs at all is not partial")
	assert.Equal(t, []logroot.Warning{}, none.Warnings)

	applog := mkdirs(t, h.dir, filepath.Join("applog", longJob))
	writeFiles(t, applog, map[string]string{"app.log": "x\n"})
	writeFiles(t, mkdirs(t, h.dir, filepath.Join("syslog", longJob, "node-a")), map[string]string{"s.log": "x\n"})

	readable := list()
	assert.False(t, readable.Partial)
	assert.Equal(t, 1, readable.Applog.Files)
	assert.Equal(t, 1, readable.Syslog.NodeDirsPresent)

	syslog := filepath.Join(h.dir, "syslog", longJob)
	require.NoError(t, os.Chmod(applog, 0))
	require.NoError(t, os.Chmod(syslog, 0))
	t.Cleanup(func() { _ = os.Chmod(applog, 0o755); _ = os.Chmod(syslog, 0o755) })

	denied := list()
	assert.True(t, denied.Partial, "a refused read is never an empty answer")
	assert.Equal(t, []logroot.Warning{{Resource: "applog/" + longJob, Kind: logroot.KindReadError},
		{Resource: "syslog/" + longJob, Kind: logroot.KindReadError}}, denied.Warnings)

	described := structured[DescribeOutput](t, h.call(t, "attribution_describe_job", map[string]any{"job": longJob}))
	assert.True(t, described.Partial, "the two tools agree")
	assert.True(t, described.Job.Partial)
	assert.Equal(t, denied.Warnings, described.Warnings)

	require.NoError(t, os.Chmod(applog, 0o755))
	require.NoError(t, os.Chmod(syslog, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(syslog, "node-a"), filepath.Join(syslog, "node-b")))

	linked := list()
	assert.True(t, linked.Partial)
	assert.Equal(t, []logroot.Warning{{Resource: "syslog/" + longJob + "/node-b", Kind: logroot.KindSymlink}},
		linked.Warnings)
	assert.Equal(t, 1, linked.Syslog.NodeDirsPresent)
	assert.Equal(t, 0, linked.Syslog.NodeDirsMissing, "a symlinked node directory is not missing")
}

// A full page of the longest jobs, each with more unreadable node directories than it shows,
// still fits the result cap.
func TestListJobsWithWarningsFitsTheCap(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}

	nodes := []string{longNode(0), longNode(1), longNode(2), longNode(3)}
	rows := make([]map[string]any, 25)

	for i := range rows {
		id := fmt.Sprintf("%03d", i) + longJob[3:]
		rows[i] = map[string]any{
			"id": id, "attempt_id": strings.Repeat("a", 32), "start_time": "2026-08-06T18:00:00.123456789+05:45",
			"end_time": "2026-08-06T19:00:00.123456789+05:45", "nodes": nodes, "gpus_per_node": 8,
			"state": strings.Repeat("S", 32), "timezone": "America/Argentina/ComodRivadavia",
		}
	}

	encoded, err := json.Marshal(rows)
	require.NoError(t, err)

	h := start(t, setup{files: map[string]string{logroot.ContextsFile: string(encoded)}})

	for _, row := range rows {
		for _, node := range nodes {
			path := filepath.Join(h.dir, "syslog", row["id"].(string), node)
			require.NoError(t, os.MkdirAll(path, 0o755))
			require.NoError(t, os.Chmod(filepath.Dir(path), 0o755))
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.WriteFile(path, nil, 0o644)) // a file where a directory belongs
		}
	}

	result := h.call(t, "attribution_list_jobs", nil)
	out := structured[ListJobsOutput](t, result)
	require.Len(t, out.Jobs, 25)
	assert.Len(t, out.Jobs[0].Warnings, logroot.MaxGlanceWarnings+1)
	assert.LessOrEqual(t, len(raw(t, result)), output.MaxResultBytes)
}

// A loss among the warnings left out past logroot.MaxWarnings reaches pkg/verdict, which marks
// the diagnosis partial; the count of dropped warnings does too.
func TestADroppedLossReachesTheVerdict(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))

	index, _ := h.root.Index()
	row, ok := index.Job("job-xid")
	require.True(t, ok)

	for _, lossDropped := range []bool{true, false} {
		inv := &logroot.Inventory{Row: row, Skipped: map[string]int{}, WarningsDropped: 3, LossDropped: lossDropped}
		in := h.server.projectInput(row, inv, entries.NewConnector(h.server.root, inv), &svcclient.Outcome{},
			&verdict.Response{})

		assert.Equal(t, lossDropped, in.WarningsDroppedLoss)
		assert.Equal(t, 3, in.WarningsDropped)
	}
}
