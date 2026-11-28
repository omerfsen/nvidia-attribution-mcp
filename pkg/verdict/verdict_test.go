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
	"io/fs"
	"os"
	"strings"
	"testing"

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
