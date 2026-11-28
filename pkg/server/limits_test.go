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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/output"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

// The longest names the log root accepts: a 128-byte job id, 253-byte node names and
// 128-byte safe file names.
var longJob = "j" + strings.Repeat("o", 127)

func longNode(i int) string { return fmt.Sprintf("n%04d", i) + strings.Repeat("x", 248) }

func longFile(i int) string { return fmt.Sprintf("f%03d", i) + strings.Repeat("y", 124) }

func contextsWith(t *testing.T, nodes []string) string {
	t.Helper()

	row := map[string]any{
		"id": longJob, "start_time": "2026-08-06T18:00:00+00:00", "end_time": "2026-08-06T19:00:00+00:00",
		"nodes": nodes, "gpus_per_node": 8, "state": "FAILED", "scheduler": "slurm",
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
