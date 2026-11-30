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

package verdict

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pinnedOpenAPI = "../../lab/service/.work/src/service/service-app/openapi.json"

func minimal(extra string) string {
	return `{"model_type":"AttributionResponseV2","verdict":{"attribution_outcome":"Fail InfraHW",` +
		`"terminal_states":["Fail"]` + extra + `},"symptoms":{},"observation_context":[]}`
}

func TestDecodeVerdict(t *testing.T) {
	_, err := Decode([]byte(minimal("")))
	require.NoError(t, err)

	for name, body := range map[string]string{
		"not json":          `{`,
		"v1":                `{"model_type":"AttributionResponseV1","verdict":{},"symptoms":{},"observation_context":[]}`,
		"no model_type":     strings.Replace(minimal(""), `"model_type":"AttributionResponseV2",`, "", 1),
		"no outcome":        `{"model_type":"AttributionResponseV2","verdict":{"terminal_states":["Fail"]},"symptoms":{},"observation_context":[]}`,
		"no terminal":       `{"model_type":"AttributionResponseV2","verdict":{"attribution_outcome":"Pass"},"symptoms":{},"observation_context":[]}`,
		"empty terminal":    `{"model_type":"AttributionResponseV2","verdict":{"attribution_outcome":"Pass","terminal_states":[]},"symptoms":{},"observation_context":[]}`,
		"symptoms null":     strings.Replace(minimal(""), `"symptoms":{}`, `"symptoms":null`, 1),
		"symptoms list":     strings.Replace(minimal(""), `"symptoms":{}`, `"symptoms":[]`, 1),
		"no context":        strings.Replace(minimal(""), `,"observation_context":[]`, "", 1),
		"string id":         strings.Replace(minimal(""), `"observation_context":[]`, `"observation_context":["1"]`, 1),
		"site no source":    strings.Replace(minimal(""), `"symptoms":{}`, `"symptoms":{"x":[{"type":"NodeSource","node":"a","status":"bad"}]}`, 1),
		"root no source":    minimal(`,"root_symptom":{"symptom":"x"}`),
		"graph no edges":    minimal(`,"decision_graph":{"nodes":[]}`),
		"node no id":        minimal(`,"decision_graph":{"nodes":[{"node_type":"OUTCOME","symptom":"","action":"MATCHED"}],"edges":[]}`),
		"outcome is number": strings.Replace(minimal(""), `"Fail InfraHW"`, `7`, 1),
	} {
		_, err := Decode([]byte(body))
		assert.ErrorIs(t, err, ErrShape, name)
	}
}

func TestObservationIDsDecodeAsIntegers(t *testing.T) {
	body := strings.Replace(minimal(""), `"observation_context":[]`,
		`"observation_context":[9223372036854775807,-9223372036854775808,-35375116567369637]`, 1)

	resp, err := Decode([]byte(body))
	require.NoError(t, err)
	assert.Equal(t, []int64{9223372036854775807, -9223372036854775808, -35375116567369637}, resp.ObservationContext)

	for _, bad := range []string{"9223372036854775808", "1.5", "1e3", "-9223372036854775809"} {
		_, err := Decode([]byte(strings.Replace(minimal(""), `"observation_context":[]`, `"observation_context":[`+bad+`]`, 1)))
		assert.ErrorIs(t, err, ErrShape, bad)
	}
}

func TestUnknownEnumsAreUnknown(t *testing.T) {
	resp, err := Decode([]byte(strings.Replace(minimal(`,"failure_domains":["Gremlins"],"uncertainty_type":"Cosmic"`),
		`["Fail"]`, `["Fail","Vanished"]`, 1)))
	require.NoError(t, err)
	assert.True(t, resp.UnknownEnum)
	assert.Equal(t, []string{"Fail", Unknown}, resp.TerminalStates)
	assert.Equal(t, []string{Unknown}, resp.FailureDomains)
	assert.Equal(t, Unknown, *resp.UncertaintyType)

	clean, err := Decode([]byte(minimal("")))
	require.NoError(t, err)
	assert.False(t, clean.UnknownEnum)
	assert.Equal(t, []string{}, clean.FailureDomains, "never nil")
}

// The enum lists are the pinned openapi.json's, so a pin bump that adds a value fails here.
func TestEnumsMatchThePinnedOpenAPI(t *testing.T) {
	data, err := os.ReadFile(pinnedOpenAPI)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("the verified upstream tree is missing (make lab-fetch)")
	}

	require.NoError(t, err)

	var document struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `json:"enum"`
			} `json:"schemas"`
		} `json:"components"`
	}

	require.NoError(t, json.Unmarshal(data, &document))

	for name, ours := range map[string][]string{
		"TerminalState": TerminalStates, "FailureDomain": FailureDomains, "CancellationActor": CancellationActors,
		"UncertaintyType": UncertaintyTypes, "SymptomStatus": SymptomStatuses, "Source": Sources,
		"DecisionNodeType": NodeTypes, "DecisionAction": Actions,
	} {
		assert.Equal(t, document.Components.Schemas[name].Enum, ours, name)
	}
}

func TestTaxonomyHasThe13Rows(t *testing.T) {
	assert.Len(t, taxonomy, 13)

	row, known := TaxonomyFor("Fail InfraSW")
	assert.True(t, known)
	assert.Equal(t, Taxonomy{"fail", "system_software"}, row)

	row, known = TaxonomyFor("Fail Exploded")
	assert.False(t, known)
	assert.Equal(t, Taxonomy{"unknown", "unclassified"}, row, "as taxonomy_for_service_value")

	for outcome, row := range taxonomy {
		assert.Contains(t, TerminalStateValues, row.TerminalState, outcome)
		assert.Contains(t, SubDomainValues, row.SubDomain, outcome)
	}
}

func site(kind, node, status, source string, id int64, pos int64, line string) string {
	nodeField := ""
	if node != "" {
		nodeField = `"node":"` + node + `",`
	}

	return `{"type":"` + kind + `",` + nodeField + `"status":"` + status + `","source":{"observation_id":` +
		jsonInt(id) + `,"source":"` + source + `","pos":` + jsonInt(pos) + `,"line":` + jsonString(line) +
		`,"rule":"r","time":null}}`
}

func jsonInt(v int64) string { b, _ := json.Marshal(v); return string(b) }

func jsonString(v string) string { b, _ := json.Marshal(v); return string(b) }

func project(t *testing.T, symptoms string, in *Input) *View {
	t.Helper()

	resp, err := Decode([]byte(strings.Replace(minimal(""), `"symptoms":{}`, `"symptoms":{`+symptoms+`}`, 1)))
	require.NoError(t, err)

	if in.Lines == nil {
		in.Lines = map[LineKey]Line{}
	}

	return Project(resp, in)
}

// responsible_nodes: bad NodeSource sites on job nodes, minus pair-only symptoms; never the
// marker, never a node outside the job, never a demoted site.
func TestResponsibleNodesComeOnlyFromJobNodeSources(t *testing.T) {
	in := &Input{JobNodes: []string{"Node-A", "node-b", "node-c", "node-d"}}
	v := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 1, 1, "l")+`,`+
		site("NodeSource", "node-c", "interesting", "syslog", 1, 1, "l")+`,`+
		site("NodeSource", "intruder", "bad", "syslog", 1, 1, "l")+`,`+
		site("ResourcelessSource", "", "bad", "applog", 1, 1, "responsible_node=node-d")+`],`+
		`"Call to ibv_modify_qp failed: x":[`+site("NodeSource", "node-b", "bad", "applog", 1, 1, "l")+`]`, in)

	assert.Equal(t, []string{"Node-A"}, v.ResponsibleNodes, "the row's spelling, from the lowercased Service name")
	assert.Equal(t, []string{"node-d"}, v.LogTextNodeHints)
	assert.Contains(t, v.Caveats, CaveatNodeOutsideJob)
}

func TestMarkerIsIgnoredForBlame(t *testing.T) {
	v := project(t, `"X":[`+site("ResourcelessSource", "", "bad", "applog", 1, 1,
		"responsible_node=node-a responsible_node=elsewhere")+`]`, &Input{JobNodes: []string{"node-a"}})

	assert.Empty(t, v.ResponsibleNodes)
	assert.NotNil(t, v.ResponsibleNodes)
	assert.Equal(t, []string{"node-a"}, v.LogTextNodeHints, "the first marker, as upstream's regex search")
}

// The ingestion report statuses and the evidence status follow upstream's _ingestion_report
// and _evidence_status, then this server's skips and cuts lower complete to partial.
func TestEvidenceStatusFollowsUpstream(t *testing.T) {
	id := func(v int64) *int64 { return &v }
	delivered := func(source string, n int64, accepted int64) Observation {
		return Observation{ID: id(n), State: ObservationDelivered, Source: source, Accepted: accepted}
	}

	cases := []struct {
		in      Input
		name    string
		status  string
		basis   string
		partial bool
	}{
		{name: "nothing sent", status: StatusNone, basis: BasisSchedulerOnly,
			in: Input{Sources: []SourceReport{{Source: "applog"}, {Source: "syslog"}}}},
		{name: "all ok", status: StatusComplete, basis: BasisWorkloadLogs,
			in: Input{Sources: []SourceReport{{Source: "applog"}}, Observations: []Observation{delivered("applog", 1, 3)}}},
		{name: "syslog only", status: StatusComplete, basis: BasisHostLogsOnly,
			in: Input{Sources: []SourceReport{{Source: "syslog"}}, Observations: []Observation{delivered("syslog", 1, 3)}}},
		{name: "a source with no files", status: StatusPartial, basis: BasisWorkloadLogs,
			in: Input{Sources: []SourceReport{{Source: "applog"}, {Source: "syslog"}},
				Observations: []Observation{delivered("applog", 1, 3)}}},
		{name: "one empty delivery", status: StatusPartial, basis: BasisWorkloadLogs, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog"}},
				Observations: []Observation{delivered("applog", 1, 3), delivered("applog", 2, 0)}}},
		{name: "all failed", status: StatusNone, basis: BasisSchedulerOnly, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog"}},
				Observations: []Observation{{State: ObservationFailed, Source: "applog"}}}},
		{name: "cut lowers complete", status: StatusPartial, basis: BasisWorkloadLogs, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog", FilesCut: 1}}, Observations: []Observation{delivered("applog", 1, 3)}}},
		{name: "a symlink skip lowers complete", status: StatusPartial, basis: BasisWorkloadLogs, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog", Skipped: map[string]int{"symlink": 1}}},
				Observations: []Observation{delivered("applog", 1, 3)}}},
		{name: "an empty file does not", status: StatusComplete, basis: BasisWorkloadLogs,
			in: Input{Sources: []SourceReport{{Source: "applog", Skipped: map[string]int{"empty": 1}}},
				Observations: []Observation{delivered("applog", 1, 3)}}},
		{name: "only the warnings_truncated mark", status: StatusComplete, basis: BasisWorkloadLogs,
			in: Input{Sources: []SourceReport{{Source: "applog"}}, Observations: []Observation{delivered("applog", 1, 3)},
				Warnings: []Warning{{Resource: "syslog/j/n", Kind: "writable_dir"},
					{Resource: "applog+syslog", Kind: KindWarningsTruncated}}, WarningsDropped: 44}},
		{name: "a loss left out past the bound", status: StatusComplete, basis: BasisWorkloadLogs, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog"}}, Observations: []Observation{delivered("applog", 1, 3)},
				Warnings: []Warning{{Resource: "applog+syslog", Kind: KindWarningsTruncated}}, WarningsDropped: 1,
				WarningsDroppedLoss: true}},
		{name: "unsent files fail", status: StatusPartial, basis: BasisWorkloadLogs, partial: true,
			in: Input{Sources: []SourceReport{{Source: "applog", Unsent: 2}}, StoppedBy: "storage_full",
				Observations: []Observation{delivered("applog", 1, 3)}}},
	}

	for _, c := range cases {
		resp, err := Decode([]byte(strings.Replace(minimal(""), `"observation_context":[]`, `"observation_context":[1,2]`, 1)))
		require.NoError(t, err)

		in := c.in
		in.Lines = map[LineKey]Line{}

		v := Project(resp, &in)
		assert.Equal(t, c.status, v.Evidence.Status, c.name)
		assert.Equal(t, c.basis, v.Evidence.Basis, c.name)
		assert.Equal(t, c.partial, v.Partial, "%s: partial (a source with no files is not)", c.name)
	}
}

// pass_without_evidence: a Pass that rests on the scheduler state, or on incomplete evidence.
func TestABadVerdictIsNeverAPass(t *testing.T) {
	pass := strings.Replace(minimal(""), `"Fail InfraHW","terminal_states":["Fail"]`, `"Pass","terminal_states":["Pass"]`, 1)

	resp, err := Decode([]byte(pass))
	require.NoError(t, err)

	v := Project(resp, &Input{Lines: map[LineKey]Line{}, Sources: []SourceReport{{Source: "applog"}}})
	assert.Equal(t, "pass", v.TerminalState)
	assert.Contains(t, v.Caveats, CaveatPassWithoutEvidence)
	assert.False(t, v.Partial, "nothing was lost; there was nothing")

	// The other half: a Pass on evidence that reached the Service only in part. Entries were
	// read, so this is not "nothing to read"; the caveat says the pass is not a clean bill.
	passOn := strings.Replace(pass, `"observation_context":[]`, `"observation_context":[1]`, 1)
	resp, err = Decode([]byte(passOn))
	require.NoError(t, err)

	id := int64(1)
	cut := Project(resp, &Input{Lines: map[LineKey]Line{}, Sources: []SourceReport{{Source: "applog", FilesCut: 1}},
		Observations: []Observation{{ID: &id, State: ObservationDelivered, Source: "applog", Accepted: 3}}})
	assert.Equal(t, StatusPartial, cut.Evidence.Status)
	assert.Equal(t, BasisWorkloadLogs, cut.Evidence.Basis)
	assert.Contains(t, cut.Caveats, CaveatPassWithoutEvidence)
	assert.True(t, cut.Partial)
}

// A file_ref needs the cited line to be there: a line that does not hold the site's text,
// or an observation that is not ours, gives null and evidence_line_unmapped.
func TestFileRefsAreChecked(t *testing.T) {
	one := int64(1)
	in := &Input{
		JobNodes: []string{"node-a"},
		Observations: []Observation{{
			ID: &one, State: ObservationDelivered, Source: "syslog", Node: "node-a", NodeIndex: 0, FileIndex: 2,
			File: "messages", Accepted: 1,
		}},
		Lines: map[LineKey]Line{{Observation: 0, Pos: 3}: {Number: 7, Text: "2026 kernel: Xid 79"}},
	}

	v := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 1, 3, "kernel: Xid 79")+`]`, in)
	require.NotNil(t, v.Symptoms[0].Sites[0].FileRef)
	assert.Equal(t, 7, v.Symptoms[0].Sites[0].FileRef.Line)
	assert.Equal(t, 2, v.Symptoms[0].Sites[0].FileRef.FileIndex)
	assert.NotContains(t, v.Caveats, CaveatEvidenceLineUnmapped)

	for name, s := range map[string]string{
		"other text":   site("NodeSource", "node-a", "bad", "syslog", 1, 3, "kernel: Xid 48"),
		"other pos":    site("NodeSource", "node-a", "bad", "syslog", 1, 4, "kernel: Xid 79"),
		"other id":     site("NodeSource", "node-a", "bad", "syslog", 2, 3, "kernel: Xid 79"),
		"empty line":   site("NodeSource", "node-a", "bad", "syslog", 1, 3, " "),
		"slurm source": site("ResourcelessSource", "", "bad", "slurm_info", 1, 3, "kernel: Xid 79"),
	} {
		v := project(t, `"X":[`+s+`]`, in)
		assert.Nil(t, v.Symptoms[0].Sites[0].FileRef, name)

		if name == "slurm source" {
			assert.NotContains(t, v.Caveats, CaveatEvidenceLineUnmapped, "not one of this server's files")
		} else {
			assert.Contains(t, v.Caveats, CaveatEvidenceLineUnmapped, name)
		}
	}
}

// root_symptom.node names a node only when exactly one job node's bad sites cite the root
// line and the symptom is not pair-only; otherwise it is null and node_pairs carries it.
func TestRootNodeIsOneNodeOrNull(t *testing.T) {
	rootOf := func(symptom string, sites ...string) *View {
		t.Helper()

		root := `,"root_symptom":{"symptom":` + jsonString(symptom) + `,"source":{"observation_id":1,` +
			`"source":"syslog","pos":3,"line":"l","rule":"r","time":null}}`
		body := strings.Replace(minimal(root), `"symptoms":{}`,
			`"symptoms":{`+jsonString(symptom)+`:[`+strings.Join(sites, ",")+`]}`, 1)

		resp, err := Decode([]byte(body))
		require.NoError(t, err)

		v := Project(resp, &Input{JobNodes: []string{"node-a", "node-b"}, Lines: map[LineKey]Line{}})
		require.NotNil(t, v.Root)

		return v
	}

	one := rootOf("X", site("NodeSource", "node-a", "bad", "syslog", 1, 3, "l"),
		site("NodeSource", "node-a", "bad", "syslog", 1, 3, "l"),
		site("NodeSource", "node-b", "bad", "syslog", 1, 4, "l"))
	require.NotNil(t, one.Root.Node)
	assert.Equal(t, "node-a", *one.Root.Node, "one node cites the root line, twice")

	two := rootOf("X", site("NodeSource", "node-a", "bad", "syslog", 1, 3, "l"),
		site("NodeSource", "node-b", "bad", "syslog", 1, 3, "l"))
	assert.Nil(t, two.Root.Node, "two nodes cite the root line: no single node")

	pair := rootOf("Call to ibv_modify_qp failed: x", site("NodeSource", "node-a", "bad", "syslog", 1, 3, "l"))
	assert.Nil(t, pair.Root.Node, "a pair-only symptom never names one node")

	demoted := rootOf("X", site("NodeSource", "node-a", "interesting", "syslog", 1, 3, "l"))
	assert.Nil(t, demoted.Root.Node, "a demoted site is not blame")
}

// blame_from_workload_logs_only: a responsible node that no bad site on a delivered syslog
// observation names.
func TestBlameFromWorkloadLogsIsFlagged(t *testing.T) {
	one, two := int64(1), int64(2)
	in := &Input{JobNodes: []string{"node-a", "node-b"}, Observations: []Observation{
		{ID: &one, State: ObservationDelivered, Source: "applog", NodeIndex: -1},
		{ID: &two, State: ObservationDelivered, Source: "syslog", Node: "node-a"},
	}}

	applog := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "applog", 1, 1, "l")+`]`, in)
	assert.Equal(t, []string{"node-a"}, applog.ResponsibleNodes)
	assert.Contains(t, applog.Caveats, CaveatBlameFromWorkloadLogs)

	host := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "applog", 1, 1, "l")+`,`+
		site("NodeSource", "node-a", "bad", "syslog", 2, 1, "l")+`]`, in)
	assert.NotContains(t, host.Caveats, CaveatBlameFromWorkloadLogs)

	other := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "applog", 1, 1, "l")+`,`+
		site("NodeSource", "node-b", "bad", "syslog", 2, 1, "l")+`]`, in)
	assert.Contains(t, other.Caveats, CaveatBlameFromWorkloadLogs, "the host log names another node")

	undelivered := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "applog", 1, 1, "l")+`,`+
		site("NodeSource", "node-a", "bad", "syslog", 3, 1, "l")+`]`, in)
	assert.Contains(t, undelivered.Caveats, CaveatBlameFromWorkloadLogs,
		"a syslog site citing an observation this server never sent is not host evidence")
}

// Host-log basis needs a syslog observation this server delivered.
func TestHostBasisNeedsADeliveredSyslogObservation(t *testing.T) {
	one, two := int64(1), int64(2)
	in := &Input{
		JobNodes: []string{"node-a"}, Lines: map[LineKey]Line{},
		Sources: []SourceReport{{Source: "applog"}, {Source: "syslog"}},
		Observations: []Observation{
			{ID: &one, State: ObservationDelivered, Source: "applog", Accepted: 1},
			{ID: &two, State: ObservationDelivered, Source: "syslog", Node: "node-a"},
		},
	}

	ours := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 2, 1, "l")+`]`, in)
	assert.Equal(t, BasisHostLogs, ours.Evidence.Basis)

	notOurs := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 9, 1, "l")+`]`, in)
	assert.Equal(t, BasisWorkloadLogs, notOurs.Evidence.Basis, "a syslog site on an observation never sent")
}

// A walk back from OUTCOME longer than 64 keeps the 64 nearest the outcome and says so.
func TestALongPathIsCutAndSaysSo(t *testing.T) {
	graph := func(n int) *View {
		t.Helper()

		var nodes, edges []string

		for i := range n {
			kind := "EXTRACTION"
			if i == n-1 {
				kind = "OUTCOME"
			}

			nodes = append(nodes, `{"node_id":"n`+jsonInt(int64(i))+`","node_type":"`+kind+`","symptom":"s","action":"Odd"}`)
			if i > 0 {
				edges = append(edges, `{"parent_id":"n`+jsonInt(int64(i-1))+`","child_id":"n`+jsonInt(int64(i))+`","edge_type":"MATCHES"}`)
			}
		}

		resp, err := Decode([]byte(minimal(`,"decision_graph":{"nodes":[` + strings.Join(nodes, ",") + `],"edges":[` +
			strings.Join(edges, ",") + `]}`)))
		require.NoError(t, err)

		return Project(resp, &Input{Lines: map[LineKey]Line{}})
	}

	short := graph(64)
	assert.Len(t, short.Graph.Path, 64)
	assert.False(t, short.Graph.PathCut)

	long := graph(65)
	assert.Len(t, long.Graph.Path, 64)
	assert.True(t, long.Graph.PathCut)
	assert.Equal(t, 64, long.Graph.Path[63], "the outcome end is kept")
	assert.Equal(t, "UNKNOWN", long.Graph.Nodes[0].Action, "an action outside the enum shows as UNKNOWN")
	assert.Equal(t, 65, long.Graph.StageCounts["EXTRACTION"]+long.Graph.StageCounts["OUTCOME"])
}

// The projection stays linear in the reply: 20,000 sites and 20,000 decision nodes that all
// share one symptom took 3 s on the build machine when each node walked every site, and
// take tens of milliseconds with the sites indexed. The bound leaves a wide margin.
func TestProjectionStaysLinear(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 7 MiB reply")
	}

	const n = 20000

	sites, nodes, edges := []string{}, []string{}, []string{}

	for i := range n {
		sites = append(sites, fmt.Sprintf(`{"type":"NodeSource","node":"node-a","status":"bad","source":`+
			`{"observation_id":2,"source":"syslog","pos":%d,"line":"l","rule":"r","time":null}}`, i))
		nodes = append(nodes, fmt.Sprintf(`{"node_id":"n%d","node_type":"EXTRACTION","symptom":"X","rule_name":"r",`+
			`"action":"CREATED","line_num":%d,"obs_source":"syslog","hostname":"node-a"}`, i, i))

		if i > 0 {
			edges = append(edges, fmt.Sprintf(`{"parent_id":"n%d","child_id":"n%d","edge_type":"x"}`, i-1, i))
		}
	}

	body := `{"model_type":"AttributionResponseV2","verdict":{"attribution_outcome":"Fail InfraHW",` +
		`"terminal_states":["Fail"],"decision_graph":{"nodes":[` + strings.Join(nodes, ",") + `],"edges":[` +
		strings.Join(edges, ",") + `]}},"symptoms":{"X":[` + strings.Join(sites, ",") + `]},"observation_context":[]}`

	resp, err := Decode([]byte(body))
	require.NoError(t, err)

	id := int64(2)
	in := &Input{JobNodes: []string{"node-a"}, Lines: map[LineKey]Line{}, Observations: []Observation{
		{ID: &id, State: ObservationDelivered, Source: "syslog", Node: "node-a"},
	}}

	start := time.Now()
	view := Project(resp, in)
	elapsed := time.Since(start)

	budget := time.Second
	if raceEnabled {
		budget = 5 * time.Minute // a quadratic projection would still take hours there
	}

	t.Logf("reply %d bytes, projected in %v", len(body), elapsed)
	require.NotNil(t, view.Graph)
	assert.Len(t, view.Graph.Nodes, n)
	assert.Less(t, elapsed, budget)
}

// Wanted stays linear too: 160,000 distinct positions in one observation, about what a reply
// at the 16 MiB cap can cite. Quadratic, this took tens of seconds under the single-flight lock.
func TestWantedStaysLinear(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 13 MiB reply")
	}

	const n = 160000

	sites := make([]string, 0, n)
	for i := range n {
		sites = append(sites, fmt.Sprintf(`{"status":"bad","source":{"observation_id":2,"source":"syslog","pos":%d}}`, i))
	}

	resp, err := Decode([]byte(`{"model_type":"AttributionResponseV2","verdict":{"attribution_outcome":"Fail InfraHW",` +
		`"terminal_states":["Fail"]},"symptoms":{"X":[` + strings.Join(sites, ",") + `]},"observation_context":[]}`))
	require.NoError(t, err)

	budget := 2 * time.Second
	if raceEnabled {
		budget = 60 * time.Second
	}

	start := time.Now()
	wanted := Wanted(resp)
	elapsed := time.Since(start)

	t.Logf("%d positions in %v", n, elapsed)
	assert.Len(t, wanted[2], n)
	assert.Less(t, elapsed, budget)
}

// A verdict fetched again without the graph also lost its demoted sites: the reply says so,
// so demoted_sites 0 does not read as "the Service demoted nothing".
func TestARefetchSaysTheDemotedSitesAreGone(t *testing.T) {
	v := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 1, 1, "l")+`]`,
		&Input{JobNodes: []string{"node-a"}, GraphUnavailable: true})
	assert.Contains(t, v.Caveats, CaveatDecisionGraphUnavail)
	assert.Contains(t, v.Caveats, CaveatDemotedSitesUnavail)

	whole := project(t, `"X":[`+site("NodeSource", "node-a", "bad", "syslog", 1, 1, "l")+`]`,
		&Input{JobNodes: []string{"node-a"}})
	assert.NotContains(t, whole.Caveats, CaveatDemotedSitesUnavail, "a reply that never had a graph kept its sites")
}
