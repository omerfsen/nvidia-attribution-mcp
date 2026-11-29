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
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/output"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

// Output caps for a diagnosis.
const (
	maxSitesShown = 8
	maxPathShown  = 64
	maxEdgesShown = 200
	// The node lists are bounded so that everything a diagnosis never trims (verdict, root,
	// caveats, evidence) and these lists at their caps fit 64 KiB with names at their longest
	// (253 bytes); TestDiagnosisAtTheServersLimitsFitsTheCap checks it.
	maxResponsibleShown = 32
	maxHintsShown       = 8
	maxPairsShown       = 8
	// Reasons beyond this many in one source's entries_dropped are summed into "other".
	maxReasonsShown = 16
)

// A rule name is shown as is only when it is this plain; anything else is fenced.
var plainRule = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,96}$`)

// renderer fences every piece of Service or log text with one marker for the whole call.
type renderer struct {
	fence *output.Fence
	cut   bool
}

func newRenderer() (*renderer, error) {
	fence, err := output.NewFence()
	if err != nil {
		return nil, err
	}

	return &renderer{fence: fence}, nil
}

func (r *renderer) text(value string) string {
	wrapped, cut := r.fence.Wrap(value, output.MaxServiceTextBytes)
	r.cut = r.cut || cut

	return wrapped
}

func (r *renderer) optionalText(value *string) *string {
	if value == nil {
		return nil
	}

	wrapped := r.text(*value)

	return &wrapped
}

func (r *renderer) rule(value *string) *string {
	if value == nil || plainRule.MatchString(*value) {
		return value
	}

	return r.optionalText(value)
}

// VerdictOut is the verdict.
type VerdictOut struct {
	UncertaintyType    *string  `json:"uncertainty_type" jsonschema:"Aleatoric, Epistemic, unknown, or null when the Service reports none"`
	AttributionOutcome string   `json:"attribution_outcome" jsonschema:"the Service's raw outcome, fenced when it is not one of the 13 known values. terminal_state and sub_domain are derived from it and win: branch on those"`
	TerminalState      string   `json:"terminal_state" jsonschema:"pass, fail, cancelled, expected_failure or unknown. Branch on this, not on attribution_outcome"`
	SubDomain          string   `json:"sub_domain" jsonschema:"hardware, system_software, application, ambiguous, unattributed, workload_owner, operator, expected, artificial, none or unclassified"`
	Detail             string   `json:"detail" jsonschema:"the Service's detail text, fenced, at most 300 bytes"`
	FailureDomains     []string `json:"failure_domains"`
	CancellationActors []string `json:"cancellation_actors"`
}

// RootOut is the root symptom.
type RootOut struct {
	Rule    *string          `json:"rule"`
	Time    *string          `json:"time"`
	Node    *string          `json:"node" jsonschema:"the one job node whose bad node sites cite the root line; null when none does, when two or more do, or for a pair-only symptom (see node_pairs)"`
	FileRef *verdict.FileRef `json:"file_ref" jsonschema:"the line in a file this server sent; null when it is not one or cannot be mapped"`
	Catalog *catalog.Ref     `json:"catalog" jsonschema:"the pinned catalog entry for the root; null when it has none"`
	Symptom string           `json:"symptom" jsonschema:"fenced: symptom names can embed log text"`
	Source  string           `json:"source"`
}

// SiteOut is one site of a symptom.
type SiteOut struct {
	Node    *string          `json:"node" jsonschema:"the job node; null for a resourceless site or a node outside the job"`
	Rule    *string          `json:"rule"`
	Time    *string          `json:"time"`
	FileRef *verdict.FileRef `json:"file_ref"`
	Kind    string           `json:"kind" jsonschema:"node, resourceless or unknown"`
	Status  string           `json:"status" jsonschema:"bad, or interesting (demoted to supporting evidence)"`
	Source  string           `json:"source"`
}

// SymptomOut is one symptom.
type SymptomOut struct {
	Symptom        string    `json:"symptom" jsonschema:"fenced"`
	Sites          []SiteOut `json:"sites" jsonschema:"at most 8"`
	BadSites       int       `json:"bad_sites"`
	DemotedSites   int       `json:"demoted_sites"`
	SitesTotal     int       `json:"sites_total"`
	Root           bool      `json:"root"`
	SitesTruncated bool      `json:"sites_truncated"`
}

// ReasonCount64 is a count by reason.
type ReasonCount64 struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// SourceOut is one source's ingestion report.
type SourceOut struct {
	EntriesDropped        []ReasonCount64       `json:"entries_dropped" jsonschema:"lines not taken as entries, by reason: undated (this server) or the Service's own reasons; at most 16, the rest summed as other"`
	Skipped               []logroot.ReasonCount `json:"skipped" jsonschema:"files not sent, by reason"`
	Source                string                `json:"source"`
	Status                string                `json:"status" jsonschema:"ok, partial, error or empty, as upstream's ingestion report"`
	BytesSent             int64                 `json:"bytes_sent"`
	EntriesAccepted       int64                 `json:"entries_accepted"`
	FilesSent             int                   `json:"files_sent"`
	FilesCut              int                   `json:"files_cut"`
	ObservationsSent      int                   `json:"observations_sent"`
	ObservationsFailed    int                   `json:"observations_failed"`
	ObservationsDuplicate int                   `json:"observations_duplicate"`
}

// EvidenceOut says how much evidence reached the Service.
type EvidenceOut struct {
	Status        string            `json:"status" jsonschema:"complete, partial or none, as upstream's evidence status. It is not the top-level partial: a requested source with no files at all makes this partial while partial stays false, since nothing this server had was lost"`
	Basis         string            `json:"basis" jsonschema:"host_logs (a bad host-log site backs the root symptom or a responsible node), workload_logs_only (no bad host-log site backs it and workload log entries were read), host_logs_only (no bad host-log site backs it and only host logs were read) or scheduler_state_only (no entry was accepted)"`
	Sources       []SourceOut       `json:"by_source"`
	Warnings      []verdict.Warning `json:"warnings" jsonschema:"what was skipped, cut, not sent or not read, by resource and kind: at most 50, then a warnings_truncated mark when more were left out"`
	WarningsTotal int               `json:"warnings_total" jsonschema:"every warning, those left out included; the mark is not counted"`
}

// DiagnoseOutput is attribution_diagnose_job's result.
type DiagnoseOutput struct {
	RootSymptom       *RootOut       `json:"root_symptom" jsonschema:"object or null: null when the Service names no root symptom"`
	Job               string         `json:"job"`
	FenceMarker       string         `json:"fence_marker" jsonschema:"the marker fencing untrusted text in this result"`
	DiagnosedAt       string         `json:"diagnosed_at"`
	Sources           []string       `json:"sources"`
	ResponsibleNodes  []string       `json:"responsible_nodes" jsonschema:"job nodes the Service's bad node sites name: the blame that counts. At most 32, sorted; responsible_nodes_total has the count"`
	LogTextNodeHints  []string       `json:"log_text_node_hints" jsonschema:"job nodes a responsible_node= marker in log text names. Tenant-written and unverified; never blame. responsible_nodes wins. At most 8, sorted"`
	NodePairs         []verdict.Pair `json:"node_pairs" jsonschema:"pairs of job nodes the Service links (collectors.bad_pairs), at most 8"`
	Symptoms          []SymptomOut   `json:"symptoms" jsonschema:"the root symptom first, then the Service's order"`
	Caveats           []string       `json:"caveats" jsonschema:"read before trusting the verdict"`
	Evidence          EvidenceOut    `json:"evidence"`
	Session           SessionOut     `json:"session"`
	Verdict           VerdictOut     `json:"verdict"`
	SymptomsTotal     int            `json:"symptoms_total"`
	ResponsibleTotal  int            `json:"responsible_nodes_total"`
	HintsTotal        int            `json:"log_text_node_hints_total"`
	PairsTotal        int            `json:"node_pairs_total"`
	Partial           bool           `json:"partial" jsonschema:"some evidence was skipped, cut, not sent or not read: the verdict rests on less than the job's logs"`
	ResponsibleCut    bool           `json:"responsible_nodes_truncated" jsonschema:"responsible_nodes lists fewer than responsible_nodes_total"`
	HintsCut          bool           `json:"log_text_node_hints_truncated"`
	PairsCut          bool           `json:"node_pairs_truncated"`
	SymptomsTruncated bool           `json:"symptoms_truncated" jsonschema:"symptoms were cut to max_symptoms or to fit 64 KiB"`
	TextTruncated     bool           `json:"text_truncated" jsonschema:"some fenced text was cut to 300 bytes (shown with a trailing …)"`
	ChainAvailable    bool           `json:"chain_available" jsonschema:"attribution_get_symptom_chain can show this diagnosis's decision graph"`
}

func (r *renderer) sites(sites []verdict.SiteView) []SiteOut {
	out := make([]SiteOut, 0, len(sites))
	for _, site := range sites {
		out = append(out, SiteOut{
			Kind: site.Kind, Status: site.Status, Node: site.Node, Source: site.Source, Rule: r.rule(site.Rule),
			Time: site.Time, FileRef: site.FileRef,
		})
	}

	return out
}

// reasonCounts64 lists counts by reason, sorted. The Service names the reasons, so past
// maxReasonsShown the rest are summed into "other" and the total stays exact.
func reasonCounts64(counts map[string]int64) []ReasonCount64 {
	out := []ReasonCount64{}
	for reason, count := range counts {
		out = append(out, ReasonCount64{Reason: reason, Count: count})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })

	if len(out) <= maxReasonsShown {
		return out
	}

	var other int64

	kept := []ReasonCount64{}

	for _, item := range out {
		if item.Reason == "other" || len(kept) == maxReasonsShown-1 {
			other += item.Count
			continue
		}

		kept = append(kept, item)
	}

	return append(kept, ReasonCount64{Reason: "other", Count: other})
}

// firstN keeps at most n items and says whether it cut.
func firstN[T any](items []T, n int) ([]T, bool) {
	if len(items) <= n {
		return items, false
	}

	return items[:n], true
}

func (s *Server) renderDiagnosis(d *Diagnosis, in DiagnoseInput, session SessionOut, cached bool) (*DiagnoseOutput, error) {
	r, err := newRenderer()
	if err != nil {
		return nil, serviceError("attribution_diagnose_job", err)
	}

	v := d.View
	out := &DiagnoseOutput{
		Job: d.Job, FenceMarker: r.fence.Marker(), DiagnosedAt: d.At.UTC().Format(time.RFC3339), Sources: d.Sources,
		Partial: v.Partial, Symptoms: []SymptomOut{}, Caveats: v.Caveats, Session: session,
		ResponsibleTotal: len(v.ResponsibleNodes), HintsTotal: len(v.LogTextNodeHints), PairsTotal: len(v.NodePairs),
		ChainAvailable: cached && v.Graph != nil,
		Verdict: VerdictOut{
			AttributionOutcome: v.Outcome, TerminalState: v.TerminalState, SubDomain: v.SubDomain,
			UncertaintyType: v.UncertaintyType, FailureDomains: v.FailureDomains, CancellationActors: v.CancellationActors,
			Detail: r.text(v.Detail),
		},
	}

	out.ResponsibleNodes, out.ResponsibleCut = firstN(v.ResponsibleNodes, maxResponsibleShown)
	out.LogTextNodeHints, out.HintsCut = firstN(v.LogTextNodeHints, maxHintsShown)
	out.NodePairs, out.PairsCut = firstN(v.NodePairs, maxPairsShown)

	if !v.OutcomeKnown {
		out.Verdict.AttributionOutcome = r.text(v.Outcome)
	}

	if v.Root != nil {
		out.RootSymptom = &RootOut{
			Symptom: r.text(v.Root.Symptom), Source: v.Root.Source, Rule: r.rule(v.Root.Rule), Time: v.Root.Time,
			Node: v.Root.Node, FileRef: v.Root.FileRef, Catalog: v.Root.Catalog,
		}
	}

	out.Evidence = EvidenceOut{
		Status: v.Evidence.Status, Basis: v.Evidence.Basis, Sources: []SourceOut{},
		Warnings: []verdict.Warning{}, WarningsTotal: v.Evidence.Total,
	}

	for _, w := range v.Evidence.Warnings {
		if len(out.Evidence.Warnings) == maxWarningsShown {
			out.Evidence.Warnings = append(out.Evidence.Warnings,
				verdict.Warning{Resource: "applog+syslog", Kind: logroot.KindWarningsTruncated})

			break
		}

		out.Evidence.Warnings = append(out.Evidence.Warnings, w)
	}

	for _, source := range v.Evidence.Sources {
		out.Evidence.Sources = append(out.Evidence.Sources, SourceOut{
			Source: source.Source, Status: source.Status, BytesSent: source.BytesSent,
			EntriesAccepted: source.EntriesAccepted, FilesSent: source.FilesSent, FilesCut: source.FilesCut,
			ObservationsSent: source.ObservationsSent, ObservationsFailed: source.ObservationsFailed,
			ObservationsDuplicate: source.ObservationsDuplicate, EntriesDropped: reasonCounts64(source.EntriesDropped),
			Skipped: counts(source.Skipped),
		})
	}

	for _, symptom := range v.Symptoms {
		sites := symptom.Sites
		if !in.IncludeDemoted {
			sites = onlyBad(sites)

			if len(sites) == 0 {
				continue
			}
		}

		out.SymptomsTotal++

		if len(out.Symptoms) >= in.MaxSymptoms {
			out.SymptomsTruncated = true
			continue
		}

		item := SymptomOut{
			Symptom: r.text(symptom.Name), Root: symptom.Root, BadSites: symptom.BadSites,
			DemotedSites: symptom.DemotedSites, SitesTotal: len(sites),
		}

		if len(sites) > maxSitesShown {
			sites, item.SitesTruncated = sites[:maxSitesShown], true
		}

		item.Sites = r.sites(sites)
		out.Symptoms = append(out.Symptoms, item)
	}

	fitDiagnosis(out)
	out.TextTruncated = r.cut

	return out, nil
}

func onlyBad(sites []verdict.SiteView) []verdict.SiteView {
	out := []verdict.SiteView{}
	for _, site := range sites {
		if site.Status == "bad" {
			out = append(out, site)
		}
	}

	return out
}

func size(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return output.MaxResultBytes + 1
	}

	return len(raw)
}

// fitDiagnosis trims symptoms, last first, until the result fits 64 KiB, and says so in
// symptoms_truncated. The verdict, root, caveats and evidence are never trimmed: with the
// node lists at their caps they fit on their own, which a test checks at the server's
// limits. Should they not, the node lists are halved, pairs first, each saying so.
func fitDiagnosis(out *DiagnoseOutput) {
	for size(out) > output.MaxResultBytes && len(out.Symptoms) > 0 {
		out.Symptoms, out.SymptomsTruncated = out.Symptoms[:len(out.Symptoms)-1], true
	}

	for size(out) > output.MaxResultBytes {
		switch {
		case len(out.NodePairs) > 0:
			out.NodePairs, out.PairsCut = out.NodePairs[:len(out.NodePairs)/2], true
		case len(out.LogTextNodeHints) > 0:
			out.LogTextNodeHints, out.HintsCut = out.LogTextNodeHints[:len(out.LogTextNodeHints)/2], true
		case len(out.ResponsibleNodes) > 0:
			out.ResponsibleNodes, out.ResponsibleCut = out.ResponsibleNodes[:len(out.ResponsibleNodes)/2], true
		default:
			return
		}
	}
}

// ChainNodeOut is one decision node.
type ChainNodeOut struct {
	Rule     *string          `json:"rule"`
	Node     *string          `json:"node"`
	Time     *string          `json:"time"`
	FileRef  *verdict.FileRef `json:"file_ref"`
	Reason   *string          `json:"reason" jsonschema:"fenced; null when none"`
	NodeType string           `json:"node_type" jsonschema:"EXTRACTION, FILTER, SCRUB, REFINER, CASCADE_PRUNE, OUTCOME or UNKNOWN (also a type outside that enum)"`
	Action   string           `json:"action" jsonschema:"CREATED, MATCHED, REMOVED, PRUNED or UNKNOWN (also an action outside that enum)"`
	Symptom  string           `json:"symptom" jsonschema:"fenced"`
	Index    int              `json:"index" jsonschema:"the node's index in the whole graph; edges and path_to_outcome use it"`
}

// ChainEdgeOut is one edge between two node indexes.
type ChainEdgeOut struct {
	Type   string `json:"type"`
	Parent int    `json:"parent"`
	Child  int    `json:"child"`
}

// StageCount is how many decision nodes one stage made.
type StageCount struct {
	Stage string `json:"stage"`
	Count int    `json:"count"`
}

// ChainOutput is attribution_get_symptom_chain's result.
type ChainOutput struct {
	RootSymptom   *string        `json:"root_symptom_name" jsonschema:"fenced; null when the verdict has no root symptom"`
	Job           string         `json:"job"`
	DiagnosedAt   string         `json:"diagnosed_at"`
	FenceMarker   string         `json:"fence_marker"`
	TerminalState string         `json:"terminal_state" jsonschema:"the same as the diagnosis's"`
	SubDomain     string         `json:"sub_domain"`
	Sources       []string       `json:"sources"`
	PathToOutcome []int          `json:"path_to_outcome" jsonschema:"node indexes from the root evidence to the OUTCOME node, at most 64"`
	Nodes         []ChainNodeOut `json:"nodes" jsonschema:"at most 50 per page"`
	Edges         []ChainEdgeOut `json:"edges" jsonschema:"edges that touch this page's nodes, at most 200"`
	StageCounts   []StageCount   `json:"stage_counts" jsonschema:"over the whole graph"`
	Caveats       []string       `json:"caveats"`
	NodesTotal    int            `json:"nodes_total" jsonschema:"nodes matching stage"`
	Page          int            `json:"page"`
	Pages         int            `json:"pages"`
	Available     bool           `json:"available" jsonschema:"the diagnosis has a decision graph; false when it was fetched without one"`
	Truncated     bool           `json:"truncated" jsonschema:"nodes, edges or the path were cut"`
	TextTruncated bool           `json:"text_truncated" jsonschema:"some fenced text was cut to 300 bytes (shown with a trailing …)"`
}

func (s *Server) handleChain(_ context.Context, _ *mcp.CallToolRequest, in ChainInput) (
	*mcp.CallToolResult, *ChainOutput, error,
) {
	if _, err := s.job(in.Job); err != nil {
		return nil, nil, err
	}

	d, ok, uncached := s.cache.latest(in.Job)

	switch {
	case s.cache.off():
		return nil, nil, refuse("chain_unavailable", "the verdict cache is off (ATTRIBUTION_MCP_CACHE_MIB=0), so "+
			"no decision graph is kept and running attribution_diagnose_job again will not help; its result "+
			"already carries the verdict")
	case uncached:
		return nil, nil, refuse("chain_unavailable", "the diagnosis attribution_diagnose_job last returned for this "+
			"job was too large to cache (caveat not_cached), so its decision graph is not kept; running it again "+
			"will not help")
	case !ok:
		return nil, nil, refuse("no_cached_verdict", "no diagnosis of this job in the last 30 minutes is cached; "+
			"run attribution_diagnose_job first")
	}

	r, err := newRenderer()
	if err != nil {
		return nil, nil, serviceError("attribution_get_symptom_chain", err)
	}

	v := d.View
	out := &ChainOutput{
		Job: d.Job, DiagnosedAt: d.At.UTC().Format(time.RFC3339), FenceMarker: r.fence.Marker(),
		TerminalState: v.TerminalState, SubDomain: v.SubDomain, Sources: d.Sources, PathToOutcome: []int{},
		Nodes: []ChainNodeOut{}, Edges: []ChainEdgeOut{}, StageCounts: []StageCount{}, Caveats: v.Caveats,
		Page: in.Page, Pages: 1,
	}

	if v.Root != nil {
		out.RootSymptom = r.optionalText(&v.Root.Symptom)
	}

	if v.Graph == nil {
		return nil, out, nil
	}

	g := v.Graph
	out.Available = true

	for _, stage := range stages[1:] {
		if count := g.StageCounts[stage]; count > 0 {
			out.StageCounts = append(out.StageCounts, StageCount{Stage: stage, Count: count})
		}
	}

	if len(g.Path) > maxPathShown {
		out.PathToOutcome, out.Truncated = append(out.PathToOutcome, g.Path[len(g.Path)-maxPathShown:]...), true
	} else {
		out.PathToOutcome = append(out.PathToOutcome, g.Path...)
	}

	out.Truncated = out.Truncated || g.PathCut

	var matching []verdict.GraphNodeView

	for _, node := range g.Nodes {
		if in.Stage == stageAll || node.Type == in.Stage {
			matching = append(matching, node)
		}
	}

	out.NodesTotal = len(matching)
	out.Pages = pages(len(matching), chainPerPage)

	if len(matching) > maxChainPages*chainPerPage {
		out.Truncated = true
	}

	onPage := map[int]bool{}

	for i := (in.Page - 1) * chainPerPage; i < len(matching) && i < in.Page*chainPerPage; i++ {
		node := matching[i]
		onPage[node.Index] = true
		out.Nodes = append(out.Nodes, ChainNodeOut{
			Index: node.Index, NodeType: node.Type, Action: node.Action, Symptom: r.text(node.Symptom),
			Rule: r.rule(node.Rule), Node: node.Node, Time: node.Time, FileRef: node.FileRef,
			Reason: r.optionalText(node.Reason),
		})
	}

	for _, edge := range g.Edges {
		if !onPage[edge.Parent] && !onPage[edge.Child] {
			continue
		}

		if len(out.Edges) == maxEdgesShown {
			out.Truncated = true
			break
		}

		out.Edges = append(out.Edges, ChainEdgeOut{Parent: edge.Parent, Child: edge.Child, Type: edge.Type})
	}

	for size(out) > output.MaxResultBytes && len(out.Nodes) > 0 {
		out.Nodes, out.Truncated = out.Nodes[:len(out.Nodes)-1], true
	}

	out.TextTruncated = r.cut

	return nil, out, nil
}
