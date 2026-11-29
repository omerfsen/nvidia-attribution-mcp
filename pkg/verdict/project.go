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
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
)

// PosBase is what the Service's pos counts from: 1 means pos 1 is an observation's first
// entry. One sample on the lab Service pointed that way (docs/build-log.md, step 0); the
// real-Service e2e marker check is where it is pinned.
const PosBase = 1

// The caveats, fixed strings.
const (
	CaveatPassWithoutEvidence     = "pass_without_evidence"
	CaveatBlameFromWorkloadLogs   = "blame_from_workload_logs_only"
	CaveatUnknownOutcome          = "unknown_outcome"
	CaveatUnknownEnum             = "unknown_enum"
	CaveatFilesSkipped            = "files_skipped"
	CaveatFilesCut                = "files_cut"
	CaveatFilesChanged            = "files_changed"
	CaveatObservationsFailed      = "observations_failed"
	CaveatObservationNotProcessed = "observation_not_processed"
	CaveatStorageFull             = "storage_full"
	CaveatNodeOutsideJob          = "node_outside_job"
	CaveatDecisionGraphUnavail    = "decision_graph_unavailable"
	// CaveatDemotedSitesUnavail: the reply was over 16 MiB, so it was fetched again without
	// the demoted (interesting) sites too; demoted_sites counts and symptoms that had only
	// demoted sites are missing, not zero.
	CaveatDemotedSitesUnavail  = "demoted_sites_unavailable"
	CaveatVersionSkew          = "version_skew"
	CaveatCatalogEntryMissing  = "catalog_entry_missing"
	CaveatEvidenceLineUnmapped = "evidence_line_unmapped"
	CaveatNotCached            = "not_cached"
	CaveatNodePairsUnparsed    = "node_pairs_unparsed"
)

// AllCaveats lists every caveat, for the docs and the tool descriptions.
var AllCaveats = []string{
	CaveatPassWithoutEvidence, CaveatBlameFromWorkloadLogs, CaveatUnknownOutcome, CaveatUnknownEnum,
	CaveatFilesSkipped, CaveatFilesCut, CaveatFilesChanged, CaveatObservationsFailed,
	CaveatObservationNotProcessed, CaveatStorageFull, CaveatNodeOutsideJob, CaveatDecisionGraphUnavail,
	CaveatVersionSkew, CaveatCatalogEntryMissing, CaveatEvidenceLineUnmapped, CaveatNotCached,
	CaveatNodePairsUnparsed, CaveatDemotedSitesUnavail,
}

// Evidence status and basis values.
const (
	StatusComplete = "complete"
	StatusPartial  = "partial"
	StatusNone     = "none"

	BasisSchedulerOnly = "scheduler_state_only"
	BasisHostLogs      = "host_logs"
	BasisWorkloadLogs  = "workload_logs_only"
	BasisHostLogsOnly  = "host_logs_only"
)

// The per-source ingestion report statuses (upstream's orchestrator._ingestion_report).
const (
	ReportOK      = "ok"
	ReportPartial = "partial"
	ReportError   = "error"
	ReportEmpty   = "empty"
)

// The observation states this server records (svcclient's).
const (
	ObservationDelivered = "delivered"
	ObservationDuplicate = "duplicate"
	ObservationFailed    = "failed"
)

// Skip kinds that mean this server did not send part of the evidence. "empty" is not one:
// upstream skips empty files too.
var lossKinds = map[string]bool{
	"symlink": true, "not_regular": true, "bad_name": true, "compressed": true, "too_many_files": true,
	"job_cap": true, "read_error": true, "files_changed": true, "too_large_encoded": true,
}

// pairOnlyPrefixes are symptoms that name a pair of nodes, never one (upstream's
// _PAIR_ONLY_SYMPTOM_PREFIXES in connectors/outputs/sqlite/__init__.py).
var pairOnlyPrefixes = []string{"Call to ibv_modify_qp failed"}

// The marker upstream reads blame from in a resourceless site's line. Here it only feeds
// log_text_node_hints, never responsible_nodes.
var responsibleNodeMarker = regexp.MustCompile(`\bresponsible_node=([A-Za-z0-9_.:-]+)`)

// One collectors.bad_pairs item, as the pinned library's _format_bad_pair writes it: a Python
// dict repr with src_node and dst_node first. Anything else is not read.
var badPairItem = regexp.MustCompile(`^\{'src_node': '([A-Za-z0-9._-]{1,253})', 'dst_node': '([A-Za-z0-9._-]{1,253})'` +
	`(?:, '(?:src_ip|src_device|dst_ip|dst_device|src_gid_node|dst_gid_node)': '[^']{0,256}')*\}$`)

var edgeTypePattern = regexp.MustCompile(`^[A-Za-z_]{1,32}$`)

// Observation is one observation this server sent, and the file it came from.
type Observation struct {
	ID        *int64
	Dropped   map[string]int64
	State     string
	Source    string
	Node      string // the job node as the row writes it; "" for applog
	File      string // the display name: a safe name or "(name withheld)"
	NodeIndex int    // -1 for applog
	FileIndex int
	Accepted  int64
}

// Line is a resolved entry: its 1-based line in the window that was sent, and its text.
type Line struct {
	Text   string
	Number int
}

// LineKey names an entry: an index into Input.Observations and the Service's pos.
type LineKey struct {
	Observation int
	Pos         int64
}

// SourceReport is what this server did with one requested source.
type SourceReport struct {
	Skipped        map[string]int // files not sent, by kind
	EntriesDropped map[string]int // lines this server did not send as entries (undated)
	Source         string
	BytesSent      int64
	FilesCut       int
	// Unsent counts files that were ready but never sent, because sending stopped early.
	Unsent int
}

// Warning names one resource that was skipped, cut or not read, and why.
type Warning struct {
	Resource string `json:"resource"`
	Kind     string `json:"kind"`
}

// KindWarningsTruncated is logroot.KindWarningsTruncated, the mark that ends a cut warning
// list; a test checks the two agree.
const KindWarningsTruncated = "warnings_truncated"

// Input is what this server knows besides the Service's reply.
type Input struct {
	Lines        map[LineKey]Line
	StoppedBy    string
	JobNodes     []string
	Sources      []SourceReport
	Observations []Observation
	Warnings     []Warning
	// WarningsDropped counts warnings left out of Warnings past the inventory's bound.
	WarningsDropped int
	// WarningsDroppedLoss: one of those was a loss, not an empty file or a writable directory.
	WarningsDroppedLoss bool
	VersionSkew         bool
	// GraphUnavailable: the verdict was fetched again without the decision graph.
	GraphUnavailable bool
}

// FileRef points at the line in a file this server sent that a site cites. It has this one
// shape in every tool's result.
type FileRef struct {
	NodeIndex *int    `json:"node_index" jsonschema:"the node's index in attribution_describe_job; null for applog"`
	Node      *string `json:"node" jsonschema:"the job node; null for applog"`
	Source    string  `json:"source" jsonschema:"applog or syslog"`
	File      string  `json:"file" jsonschema:"the file name, or (name withheld) when it is not a safe name"`
	FileIndex int     `json:"file_index" jsonschema:"the file's index in its directory, as attribution_describe_job lists it"`
	Line      int     `json:"line" jsonschema:"1-based line in the window this server sent (the file's last MAX_FILE_MIB)"`
}

// SiteView is one site of a symptom.
type SiteView struct {
	Node    *string
	Rule    *string
	Time    *string
	FileRef *FileRef
	Kind    string // node, resourceless or unknown
	Status  string // bad, interesting or unknown
	Source  string
}

// SymptomView is one symptom and its sites.
type SymptomView struct {
	Name         string
	Sites        []SiteView
	BadSites     int
	DemotedSites int
	Root         bool
}

// RootView is the root symptom.
type RootView struct {
	Node    *string
	Rule    *string
	Time    *string
	FileRef *FileRef
	Catalog *catalog.Ref
	Symptom string
	Source  string
}

// Pair is one node pair from collectors.bad_pairs.
type Pair struct {
	Src string `json:"src_node"`
	Dst string `json:"dst_node"`
}

// SourceEvidence is one source's ingestion report.
type SourceEvidence struct {
	EntriesDropped        map[string]int64
	Skipped               map[string]int
	Source                string
	Status                string
	BytesSent             int64
	EntriesAccepted       int64
	FilesSent             int
	FilesCut              int
	ObservationsSent      int
	ObservationsFailed    int
	ObservationsDuplicate int
}

// Evidence says how much evidence reached the Service.
type Evidence struct {
	Status   string
	Basis    string
	Sources  []SourceEvidence
	Warnings []Warning
	// Total counts every warning, those left out of Warnings and its marker aside.
	Total int
}

// GraphNodeView is one decision node. ID is the Service's, for edges only; it is never shown.
type GraphNodeView struct {
	Rule    *string
	Node    *string
	Time    *string
	FileRef *FileRef
	Reason  *string
	ID      string
	Type    string
	Action  string
	Symptom string
	Index   int
}

// EdgeView is one edge between two node indexes.
type EdgeView struct {
	Type   string
	Parent int
	Child  int
}

// GraphView is the decision graph with indexes in place of the Service's node IDs.
type GraphView struct {
	StageCounts map[string]int
	Nodes       []GraphNodeView
	Edges       []EdgeView
	// Path is node indexes from the first evidence to the OUTCOME node, through the root.
	Path []int
	// PathCut is set when the walk went on past 64 nodes: Path holds the 64 nearest the outcome.
	PathCut bool
}

// View is the one projection every tool reads.
type View struct {
	UncertaintyType    *string
	Root               *RootView
	Graph              *GraphView
	Outcome            string
	TerminalState      string
	SubDomain          string
	Detail             string
	FailureDomains     []string
	CancellationActors []string
	ResponsibleNodes   []string
	LogTextNodeHints   []string
	NodePairs          []Pair
	Symptoms           []SymptomView
	Caveats            []string
	Evidence           Evidence
	OutcomeKnown       bool
	Partial            bool
}

// AddCaveat adds a caveat once, keeping the list sorted.
func (v *View) AddCaveat(caveat string) {
	for _, c := range v.Caveats {
		if c == caveat {
			return
		}
	}

	v.Caveats = append(v.Caveats, caveat)
	sort.Strings(v.Caveats)
}

// Wanted lists, for every observation ID the reply cites, the positions it cites. The caller
// reads those entries again and passes them back in Input.Lines.
// It is linear in the reply: a reply at the 16 MiB cap cites a few hundred thousand positions.
func Wanted(resp *Response) map[int64][]int64 {
	type key struct{ id, pos int64 }

	out := map[int64][]int64{}
	seen := map[key]bool{}

	add := func(s Source) {
		if s.Pos == nil || seen[key{s.ObservationID, *s.Pos}] {
			return
		}

		seen[key{s.ObservationID, *s.Pos}] = true
		out[s.ObservationID] = append(out[s.ObservationID], *s.Pos)
	}

	if resp.Root != nil {
		add(resp.Root.Source)
	}

	for _, symptom := range resp.Symptoms {
		for _, site := range symptom.Sites {
			add(site.Source)
		}
	}

	return out
}

type projector struct {
	in        *Input
	view      *View
	jobNodes  map[string]string // lowercased -> as written
	byID      map[int64]int     // observation ID -> index into in.Observations
	delivered map[int64]bool
}

// Project builds the View from the decoded reply and what this server sent. It reads no file
// and calls nothing: the same inputs always give the same View.
func Project(resp *Response, in *Input) *View {
	p := &projector{
		in: in, jobNodes: map[string]string{}, byID: map[int64]int{}, delivered: map[int64]bool{},
		view: &View{
			Outcome: resp.Outcome, Detail: resp.Detail, UncertaintyType: resp.UncertaintyType,
			FailureDomains: nonNil(resp.FailureDomains), CancellationActors: nonNil(resp.CancellationActors),
			ResponsibleNodes: []string{}, LogTextNodeHints: []string{}, NodePairs: []Pair{},
			Symptoms: []SymptomView{}, Caveats: []string{},
		},
	}

	for _, node := range in.JobNodes {
		p.jobNodes[strings.ToLower(node)] = node
	}

	for i, o := range in.Observations {
		if o.ID == nil || o.State == ObservationFailed {
			continue
		}

		if _, seen := p.byID[*o.ID]; !seen {
			p.byID[*o.ID] = i
		}

		p.delivered[*o.ID] = true
	}

	row, known := TaxonomyFor(resp.Outcome)
	p.view.TerminalState, p.view.SubDomain, p.view.OutcomeKnown = row.TerminalState, row.SubDomain, known

	if !known {
		p.view.AddCaveat(CaveatUnknownOutcome)
	}

	if resp.UnknownEnum {
		p.view.AddCaveat(CaveatUnknownEnum)
	}

	if in.VersionSkew {
		p.view.AddCaveat(CaveatVersionSkew)
	}

	if in.GraphUnavailable || resp.Graph == nil {
		p.view.AddCaveat(CaveatDecisionGraphUnavail)
	}

	// The second fetch drops the demoted sites along with the graph (include_interesting=false).
	if in.GraphUnavailable {
		p.view.AddCaveat(CaveatDemotedSitesUnavail)
	}

	p.symptoms(resp)
	p.root(resp)
	p.blame(resp)
	p.pairs(resp)
	p.evidence(resp)
	p.graph(resp)
	p.passAndBlameCaveats(resp)

	return p.view
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}

	return values
}

func pairOnly(symptom string) bool {
	for _, prefix := range pairOnlyPrefixes {
		if strings.HasPrefix(symptom, prefix) {
			return true
		}
	}

	return false
}

// jobNode returns the job node a Service hostname names, as the row writes it.
func (p *projector) jobNode(name *string) (*string, bool) {
	if name == nil || *name == "" {
		return nil, true
	}

	node, ok := p.jobNodes[strings.ToLower(*name)]
	if !ok {
		return nil, false
	}

	return &node, true
}

// fileRef resolves a source to the line this server sent. It returns nil for a source that
// is not one of this server's files, and nil with the evidence_line_unmapped caveat when the
// line cannot be found or does not hold the site's text.
func (p *projector) fileRef(s Source) *FileRef {
	if s.Source != "applog" && s.Source != "syslog" {
		return nil
	}

	index, ok := p.byID[s.ObservationID]
	if !ok || s.Pos == nil {
		p.view.AddCaveat(CaveatEvidenceLineUnmapped)
		return nil
	}

	line, ok := p.in.Lines[LineKey{Observation: index, Pos: *s.Pos}]
	cited := ""

	if s.Line != nil {
		cited = strings.TrimSpace(*s.Line)
	}

	if !ok || cited == "" || !strings.Contains(line.Text, cited) {
		p.view.AddCaveat(CaveatEvidenceLineUnmapped)
		return nil
	}

	o := p.in.Observations[index]
	ref := &FileRef{Source: o.Source, FileIndex: o.FileIndex, File: o.File, Line: line.Number}

	if o.Source == "syslog" {
		node, nodeIndex := o.Node, o.NodeIndex
		ref.Node, ref.NodeIndex = &node, &nodeIndex
	}

	return ref
}

func normalTime(text *string) *string {
	if text == nil {
		return nil
	}

	parsed, err := time.Parse(time.RFC3339Nano, *text)
	if err != nil {
		return nil
	}

	formatted := parsed.UTC().Format(time.RFC3339Nano)

	return &formatted
}

func (p *projector) symptoms(resp *Response) {
	rootName := ""
	if resp.Root != nil {
		rootName = resp.Root.Symptom
	}

	var root []SymptomView

	for _, symptom := range resp.Symptoms {
		view := SymptomView{Name: symptom.Name, Sites: []SiteView{}, Root: symptom.Name == rootName && rootName != ""}

		for _, site := range symptom.Sites {
			kind := "unknown"

			switch site.Type {
			case SiteNode:
				kind = "node"
			case SiteResourceless:
				kind = "resourceless"
			}

			node, inJob := p.jobNode(site.Node)
			if !inJob {
				p.view.AddCaveat(CaveatNodeOutsideJob)
			}

			switch site.Status {
			case "bad":
				view.BadSites++
			case "interesting":
				view.DemotedSites++
			}

			view.Sites = append(view.Sites, SiteView{
				Kind: kind, Status: site.Status, Node: node, Source: site.Source.Source, Rule: site.Source.Rule,
				Time: normalTime(site.Source.Time), FileRef: p.fileRef(site.Source),
			})
		}

		if view.Root {
			root = append(root, view)
			continue
		}

		p.view.Symptoms = append(p.view.Symptoms, view)
	}

	// The root symptom first, then the rest in the Service's order.
	p.view.Symptoms = append(root, p.view.Symptoms...)
}

func (p *projector) root(resp *Response) {
	if resp.Root == nil {
		return
	}

	r := resp.Root
	view := &RootView{
		Symptom: r.Symptom, Source: r.Source.Source, Rule: r.Source.Rule, Time: normalTime(r.Source.Time),
		FileRef: p.fileRef(r.Source),
	}

	// The root source carries no node: take it from the root symptom's bad node sites that
	// cite the same entry, but only when they name exactly one job node and the symptom is
	// not pair-only. Two nodes citing one line is a pair, which node_pairs carries.
	cited := map[string]bool{}

	for _, symptom := range resp.Symptoms {
		if symptom.Name != r.Symptom {
			continue
		}

		for _, site := range symptom.Sites {
			if site.Type == SiteNode && site.Status == "bad" && sameEntry(site.Source, r.Source) {
				if node, ok := p.jobNode(site.Node); ok && node != nil {
					cited[*node] = true
				}
			}
		}
	}

	if len(cited) == 1 && !pairOnly(r.Symptom) {
		for node := range cited {
			view.Node = &node
		}
	}

	if id := catalog.RootID(r.CatalogID, r.Source.Rule); id != "" {
		entry, ok := catalog.Lookup(id)
		if ok && catalog.IDPattern.MatchString(id) {
			view.Catalog = catalog.RefOf(entry)
		} else {
			p.view.AddCaveat(CaveatCatalogEntryMissing)
		}
	}

	p.view.Root = view
}

func sameEntry(a, b Source) bool {
	return a.ObservationID == b.ObservationID && a.Source == b.Source && a.Pos != nil && b.Pos != nil && *a.Pos == *b.Pos
}

// blame builds responsible_nodes from bad NodeSource sites on job nodes only, and
// log_text_node_hints from the responsible_node= marker in resourceless sites' text.
func (p *projector) blame(resp *Response) {
	nodes, hints := map[string]bool{}, map[string]bool{}

	for _, symptom := range resp.Symptoms {
		if pairOnly(symptom.Name) {
			continue
		}

		for _, site := range symptom.Sites {
			if site.Status != "bad" {
				continue
			}

			switch site.Type {
			case SiteNode:
				if node, ok := p.jobNode(site.Node); ok && node != nil {
					nodes[*node] = true
				}
			case SiteResourceless:
				if site.Source.Line == nil {
					continue
				}

				match := responsibleNodeMarker.FindStringSubmatch(*site.Source.Line)
				if match == nil {
					continue
				}

				if node, ok := p.jobNode(&match[1]); ok && node != nil {
					hints[*node] = true
				} else {
					p.view.AddCaveat(CaveatNodeOutsideJob)
				}
			}
		}
	}

	p.view.ResponsibleNodes = sortedKeys(nodes)
	p.view.LogTextNodeHints = sortedKeys(hints)
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}

	sort.Strings(out)

	return out
}

func (p *projector) pairs(resp *Response) {
	if resp.BadPairs == nil || *resp.BadPairs == "" {
		return
	}

	for _, item := range strings.Split(*resp.BadPairs, "; ") {
		match := badPairItem.FindStringSubmatch(item)
		if match == nil {
			p.view.AddCaveat(CaveatNodePairsUnparsed)
			continue
		}

		src, srcOK := p.jobNode(&match[1])
		dst, dstOK := p.jobNode(&match[2])

		if !srcOK || !dstOK || src == nil || dst == nil {
			p.view.AddCaveat(CaveatNodeOutsideJob)
			continue
		}

		pair := Pair{Src: *src, Dst: *dst}
		if !slices.Contains(p.view.NodePairs, pair) {
			p.view.NodePairs = append(p.view.NodePairs, pair)
		}
	}
}

// evidence builds upstream's per-source ingestion reports and evidence status from what this
// server sent, then lowers complete to partial when this server skipped or cut any file.
func (p *projector) evidence(resp *Response) {
	ev := Evidence{Sources: []SourceEvidence{}, Warnings: append([]Warning{}, p.in.Warnings...)}
	processed := map[int64]bool{}

	for _, id := range resp.ObservationContext {
		processed[id] = true
	}

	var allAttempted, accepted, workloadAccepted int64

	lost, statuses := false, []string{}

	for _, report := range p.in.Sources {
		source := SourceEvidence{
			Source: report.Source, BytesSent: report.BytesSent, FilesCut: report.FilesCut,
			Skipped: map[string]int{}, EntriesDropped: map[string]int64{},
		}

		for kind, n := range report.Skipped {
			source.Skipped[kind] = n

			if lossKinds[kind] {
				lost = true
				p.view.AddCaveat(CaveatFilesSkipped)
			}

			if kind == "files_changed" {
				p.view.AddCaveat(CaveatFilesChanged)
			}
		}

		for reason, n := range report.EntriesDropped {
			source.EntriesDropped[reason] += int64(n)
		}

		if report.FilesCut > 0 {
			lost = true
			p.view.AddCaveat(CaveatFilesCut)
		}

		empty := 0

		for _, o := range p.in.Observations {
			if o.Source != report.Source {
				continue
			}

			source.ObservationsSent++

			switch o.State {
			case ObservationDelivered:
				source.FilesSent++
				source.EntriesAccepted += o.Accepted

				if o.Accepted == 0 {
					empty++
				}

				for reason, n := range o.Dropped {
					source.EntriesDropped[serviceReason(reason)] += n
				}

				if o.ID != nil && !processed[*o.ID] {
					p.view.AddCaveat(CaveatObservationNotProcessed)
				}
			case ObservationDuplicate:
				source.FilesSent++
				source.ObservationsDuplicate++
			default:
				source.ObservationsFailed++
			}
		}

		failed := source.ObservationsFailed + report.Unsent
		attempted := source.ObservationsSent + report.Unsent

		if failed > 0 {
			p.view.AddCaveat(CaveatObservationsFailed)
		}

		switch {
		case failed == 0 && empty == 0 && source.EntriesAccepted > 0:
			source.Status = ReportOK
		case source.EntriesAccepted > 0:
			source.Status = ReportPartial
		case failed > 0:
			source.Status = ReportError
		default:
			source.Status = ReportEmpty
		}

		allAttempted += int64(attempted)
		accepted += source.EntriesAccepted

		if source.Source == "applog" {
			workloadAccepted += source.EntriesAccepted
		}

		statuses = append(statuses, source.Status)
		ev.Sources = append(ev.Sources, source)
	}

	// upstream's result._evidence_status, with every collector "ok": this server's own
	// skips are reported per file instead, and lower the status below.
	switch {
	case allAttempted == 0:
		ev.Status = StatusNone
	case allEqual(statuses, ReportOK):
		ev.Status = StatusComplete
	case anyAttemptedOKOrPartial(ev.Sources, p.in.Sources):
		ev.Status = StatusPartial
	default:
		ev.Status = StatusNone
	}

	if p.in.StoppedBy == "storage_full" {
		p.view.AddCaveat(CaveatStorageFull)

		lost = true
	}

	if ev.Status == StatusComplete && lost {
		ev.Status = StatusPartial
	}

	ev.Total = p.in.WarningsDropped
	for _, w := range ev.Warnings {
		if w.Kind != KindWarningsTruncated {
			ev.Total++
		}
	}

	ev.Basis = p.basis(resp, accepted, workloadAccepted)
	p.view.Evidence = ev
}

var serviceReasonPattern = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

// serviceReason keeps a drop reason the Service wrote only when it is a plain identifier.
func serviceReason(reason string) string {
	if serviceReasonPattern.MatchString(reason) {
		return reason
	}

	return "other"
}

func allEqual(values []string, want string) bool {
	for _, v := range values {
		if v != want {
			return false
		}
	}

	return true
}

func anyAttemptedOKOrPartial(sources []SourceEvidence, reports []SourceReport) bool {
	for i, s := range sources {
		if s.ObservationsSent+reports[i].Unsent > 0 && (s.Status == ReportOK || s.Status == ReportPartial) {
			return true
		}
	}

	return false
}

// basis: scheduler_state_only when no entry was accepted; host_logs when the root symptom or
// a responsible node has a bad syslog site; otherwise host_logs_only when no workload (applog)
// entry was accepted, so only host logs were read, and workload_logs_only when one was.
func (p *projector) basis(resp *Response, accepted, workloadAccepted int64) string {
	if accepted == 0 {
		return BasisSchedulerOnly
	}

	responsible := map[string]bool{}
	for _, node := range p.view.ResponsibleNodes {
		responsible[node] = true
	}

	host := p.hostEvidence()

	rootName := ""
	if resp.Root != nil {
		rootName = resp.Root.Symptom

		if host(resp.Root.Source) {
			return BasisHostLogs
		}
	}

	for _, symptom := range resp.Symptoms {
		for _, site := range symptom.Sites {
			if site.Status != "bad" || !host(site.Source) {
				continue
			}

			if symptom.Name == rootName {
				return BasisHostLogs
			}

			if node, ok := p.jobNode(site.Node); ok && node != nil && responsible[*node] && !pairOnly(symptom.Name) {
				return BasisHostLogs
			}
		}
	}

	if workloadAccepted == 0 {
		return BasisHostLogsOnly
	}

	return BasisWorkloadLogs
}

// hostEvidence reports whether a source cites a syslog observation this server delivered.
// Only those count as host evidence: a Service that cites one it never got is not taken at
// its word.
func (p *projector) hostEvidence() func(Source) bool {
	delivered := map[int64]bool{}

	for _, o := range p.in.Observations {
		if o.ID != nil && o.State == ObservationDelivered && o.Source == "syslog" {
			delivered[*o.ID] = true
		}
	}

	return func(source Source) bool { return source.Source == "syslog" && delivered[source.ObservationID] }
}

func (p *projector) passAndBlameCaveats(resp *Response) {
	v := p.view
	if v.TerminalState == "pass" && (v.Evidence.Basis == BasisSchedulerOnly || v.Evidence.Status != StatusComplete) {
		v.AddCaveat(CaveatPassWithoutEvidence)
	}

	// A responsible node that no bad site on a delivered syslog observation names rests on
	// workload logs alone: the same check evidence.basis uses.
	hostBlamed := map[string]bool{}
	host := p.hostEvidence()

	for _, symptom := range resp.Symptoms {
		if pairOnly(symptom.Name) {
			continue
		}

		for _, site := range symptom.Sites {
			if site.Status != "bad" || site.Type != SiteNode || !host(site.Source) {
				continue
			}

			if node, ok := p.jobNode(site.Node); ok && node != nil {
				hostBlamed[*node] = true
			}
		}
	}

	for _, node := range v.ResponsibleNodes {
		if !hostBlamed[node] {
			v.AddCaveat(CaveatBlameFromWorkloadLogs)
			break
		}
	}

	// Partial means evidence this server had did not reach the Service whole: a warning
	// other than an empty file (upstream skips those too) or a writable directory, kept or
	// left out past the bound (the warnings_truncated mark itself is no loss), or a loss
	// caveat. A job with no logs at all is not partial; evidence says none.
	for _, w := range v.Evidence.Warnings {
		if w.Kind != "empty" && w.Kind != "writable_dir" && w.Kind != KindWarningsTruncated {
			v.Partial = true
		}
	}

	if p.in.WarningsDroppedLoss {
		v.Partial = true
	}

	// A source whose sent evidence did not all land (a failed observation, or one the
	// Service took no entry from) is partial too.
	for _, source := range v.Evidence.Sources {
		if source.ObservationsSent > 0 && source.Status != ReportOK {
			v.Partial = true
		}
	}

	for _, caveat := range v.Caveats {
		switch caveat {
		case CaveatFilesSkipped, CaveatFilesCut, CaveatFilesChanged, CaveatObservationsFailed,
			CaveatObservationNotProcessed, CaveatStorageFull:
			v.Partial = true
		}
	}
}

func (p *projector) graph(resp *Response) {
	if resp.Graph == nil {
		return
	}

	g := &GraphView{StageCounts: map[string]int{}, Nodes: []GraphNodeView{}, Edges: []EdgeView{}, Path: []int{}}
	index := map[string]int{}
	sites := indexSites(resp)

	for i, node := range resp.Graph.Nodes {
		if _, dup := index[node.ID]; !dup {
			index[node.ID] = i
		}

		host, _ := p.jobNode(node.Hostname)

		// A type or action outside the enum decodes as unknown; show it as upstream's own
		// UNKNOWN, so stage_counts and the stage filter see it.
		kind, action := node.Type, node.Action
		if kind == Unknown {
			kind = "UNKNOWN"
		}

		if action == Unknown {
			action = "UNKNOWN"
		}

		g.StageCounts[kind]++
		g.Nodes = append(g.Nodes, GraphNodeView{
			Index: i, ID: node.ID, Type: kind, Action: action, Symptom: node.Symptom, Rule: node.Rule,
			Node: host, Time: normalTime(node.Timestamp), Reason: node.Reason, FileRef: p.graphRef(sites, node),
		})
	}

	for _, edge := range resp.Graph.Edges {
		parent, okParent := index[edge.Parent]
		child, okChild := index[edge.Child]

		if !okParent || !okChild {
			continue
		}

		kind := edge.Type
		if !edgeTypePattern.MatchString(kind) {
			kind = "other"
		}

		g.Edges = append(g.Edges, EdgeView{Parent: parent, Child: child, Type: kind})
	}

	g.Path, g.PathCut = path(g, resp)
	p.view.Graph = g
}

// siteKey is what a decision node and a site must share: symptom, position and source.
type siteKey struct {
	symptom string
	source  string
	pos     int64
}

// indexSites groups every site that has a position by siteKey, so each decision node looks
// up its candidates instead of walking every site: the time stays linear in the reply.
func indexSites(resp *Response) map[siteKey][]Site {
	out := map[siteKey][]Site{}

	for _, symptom := range resp.Symptoms {
		for _, site := range symptom.Sites {
			if site.Source.Pos != nil {
				key := siteKey{symptom: symptom.Name, source: site.Source.Source, pos: *site.Source.Pos}
				out[key] = append(out[key], site)
			}
		}
	}

	return out
}

// graphRef finds the site a decision node stands for: same symptom, rule, source and
// position, and the same node when the decision node names one. Only one distinct match
// counts; otherwise the node gets no file_ref.
func (p *projector) graphRef(sites map[siteKey][]Site, node GraphNode) *FileRef {
	if node.LineNum == nil || node.ObsSource == nil {
		return nil
	}

	var found *FileRef

	for _, site := range sites[siteKey{symptom: node.Symptom, source: *node.ObsSource, pos: *node.LineNum}] {
		if !sameRule(site.Source.Rule, node.Rule) {
			continue
		}

		if node.Hostname != nil && (site.Node == nil || !strings.EqualFold(*site.Node, *node.Hostname)) {
			continue
		}

		ref := p.quietRef(site.Source)
		if ref == nil {
			continue
		}

		if found != nil && !sameRef(found, ref) {
			return nil
		}

		found = ref
	}

	return found
}

// quietRef is fileRef without adding a caveat: a graph node with no file is not a fault.
func (p *projector) quietRef(s Source) *FileRef {
	caveats := append([]string{}, p.view.Caveats...)
	ref := p.fileRef(s)
	p.view.Caveats = caveats

	return ref
}

func sameRef(a, b *FileRef) bool {
	return a.Source == b.Source && a.FileIndex == b.FileIndex && a.Line == b.Line && a.File == b.File &&
		equalInt(a.NodeIndex, b.NodeIndex)
}

func equalInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}

	return *a == *b
}

func sameRule(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}

	return *a == *b
}

// path walks back from the OUTCOME node, preferring the parent that is the root symptom, and
// returns the indexes from the first evidence to the outcome. At most 64: when the walk goes
// on past that, it keeps the 64 nearest the outcome and says so.
func path(g *GraphView, resp *Response) ([]int, bool) {
	const maxPath = 64

	outcome := -1

	for _, node := range g.Nodes {
		if node.Type == "OUTCOME" {
			if outcome >= 0 {
				return []int{}, false // more than one outcome: no single path
			}

			outcome = node.Index
		}
	}

	if outcome < 0 {
		return []int{}, false
	}

	rootName := ""
	if resp.Root != nil {
		rootName = resp.Root.Symptom
	}

	parents := map[int][]int{}
	for _, edge := range g.Edges {
		parents[edge.Child] = append(parents[edge.Child], edge.Parent)
	}

	walk, seen := []int{outcome}, map[int]bool{outcome: true}

	for current := outcome; len(walk) <= maxPath; {
		candidates := parents[current]
		next := -1

		for _, parent := range candidates {
			if !seen[parent] && g.Nodes[parent].Symptom == rootName && rootName != "" {
				next = parent
				break
			}
		}

		if next < 0 && len(candidates) == 1 && !seen[candidates[0]] {
			next = candidates[0]
		}

		if next < 0 {
			break
		}

		walk, seen[next], current = append(walk, next), true, next
	}

	cut := len(walk) > maxPath
	if cut {
		walk = walk[:maxPath]
	}

	for i, j := 0, len(walk)-1; i < j; i, j = i+1, j-1 {
		walk[i], walk[j] = walk[j], walk[i]
	}

	return walk, cut
}
