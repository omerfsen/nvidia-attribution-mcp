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

// Package verdict reads the Attribution Service's AttributionResponseV2 and projects it into
// the one View every tool reads. The Service builds the verdict; nothing here recomputes it.
// Decode is strict about the shape, Project is a pure function of the decoded reply and what
// this server sent, and both tools that show a diagnosis render the same View.
package verdict

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
)

// ErrShape is a reply that is not an AttributionResponseV2 this server can read.
var ErrShape = errors.New("the attribution reply is not a readable AttributionResponseV2")

// The enum values of the pinned openapi.json (info.version 2.0.0). Anything else decodes as
// Unknown and adds the caveat unknown_enum. A test compares these with the pinned file.
var (
	TerminalStates     = []string{"Pass", "Fail", "ExpectedFail", "Cancelled"}
	FailureDomains     = []string{"User", "InfraHW", "InfraSW"}
	CancellationActors = []string{"User", "Operator"}
	UncertaintyTypes   = []string{"Aleatoric", "Epistemic"}
	SymptomStatuses    = []string{"bad", "interesting"}
	Sources            = []string{
		"", "slurm_info", "job_keywords", "applog", "syslog", "health_check", "node_metrics",
		"nvlink_metrics", "ib_metrics", "eth_metrics", "network_syslog", "ufmlog", "csp_event",
	}
	NodeTypes   = []string{"UNKNOWN", "EXTRACTION", "FILTER", "SCRUB", "REFINER", "CASCADE_PRUNE", "OUTCOME"}
	Actions     = []string{"UNKNOWN", "CREATED", "MATCHED", "REMOVED", "PRUNED"}
	SiteTypes   = []string{SiteNode, SiteResourceless}
	modelTypeV2 = "AttributionResponseV2"
)

// Unknown stands for an enum value outside the pinned openapi.json.
const Unknown = "unknown"

// The two site types.
const (
	SiteNode         = "NodeSource"
	SiteResourceless = "ResourcelessSource"
)

// Source is AttributionSource.
type Source struct {
	Pos           *int64
	Line          *string
	Rule          *string
	Time          *string
	Source        string
	ObservationID int64
}

// Root is the verdict's root_symptom.
type Root struct {
	CatalogID *string
	Symptom   string
	Source    Source
}

// Site is one NodeSource or ResourcelessSource of a symptom.
type Site struct {
	Node   *string
	Type   string
	Status string
	Source Source
}

// Symptom is one entry of the symptoms object, in the Service's order (sorted by name).
type Symptom struct {
	Name  string
	Sites []Site
}

// GraphNode is DecisionNode.
type GraphNode struct {
	Hostname  *string
	Rule      *string
	Reason    *string
	LineNum   *int64
	Timestamp *string
	ObsSource *string
	ID        string
	Type      string
	Symptom   string
	Action    string
}

// Edge is DecisionEdge.
type Edge struct {
	Parent string
	Child  string
	Type   string
}

// Graph is DecisionGraph.
type Graph struct {
	Nodes []GraphNode
	Edges []Edge
}

// Response is a decoded AttributionResponseV2, with only the fields this server reads.
type Response struct {
	Root               *Root
	UncertaintyType    *string
	Graph              *Graph
	BadPairs           *string
	Outcome            string
	Detail             string
	TerminalStates     []string
	FailureDomains     []string
	CancellationActors []string
	Symptoms           []Symptom
	ObservationContext []int64
	// UnknownEnum: some enum value was outside the pinned openapi.json.
	UnknownEnum bool
}

// wireInt is a JSON number kept as written. encoding/json would also put a quoted number
// into a json.Number; this refuses anything that is not a bare number.
type wireInt string

// UnmarshalJSON keeps a bare JSON number and refuses everything else.
func (w *wireInt) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || (data[0] != '-' && (data[0] < '0' || data[0] > '9')) {
		return errors.New("not a number")
	}

	*w = wireInt(data)

	return nil
}

type wireSource struct {
	ObservationID *wireInt `json:"observation_id"`
	Source        *string  `json:"source"`
	Pos           *wireInt `json:"pos"`
	Line          *string  `json:"line"`
	Rule          *string  `json:"rule"`
	Time          *string  `json:"time"`
}

type wireSite struct {
	Type   *string     `json:"type"`
	Node   *string     `json:"node"`
	Status *string     `json:"status"`
	Source *wireSource `json:"source"`
}

type wireNode struct {
	NodeID    *string  `json:"node_id"`
	NodeType  *string  `json:"node_type"`
	Hostname  *string  `json:"hostname"`
	Symptom   *string  `json:"symptom"`
	RuleName  *string  `json:"rule_name"`
	Action    *string  `json:"action"`
	Reason    *string  `json:"reason"`
	LineNum   *wireInt `json:"line_num"`
	Timestamp *string  `json:"timestamp"`
	ObsSource *string  `json:"obs_source"`
}

type wireEdge struct {
	ParentID *string `json:"parent_id"`
	ChildID  *string `json:"child_id"`
	EdgeType *string `json:"edge_type"`
}

type wireGraph struct {
	Nodes *[]wireNode `json:"nodes"`
	Edges *[]wireEdge `json:"edges"`
}

type wireVerdict struct {
	RootSymptom *struct {
		Symptom   *string     `json:"symptom"`
		Source    *wireSource `json:"source"`
		CatalogID *string     `json:"catalog_id"`
	} `json:"root_symptom"`
	AttributionOutcome *string    `json:"attribution_outcome"`
	Detail             *string    `json:"detail"`
	TerminalStates     *[]string  `json:"terminal_states"`
	FailureDomains     []string   `json:"failure_domains"`
	CancellationActors []string   `json:"cancellation_actors"`
	UncertaintyType    *string    `json:"uncertainty_type"`
	DecisionGraph      *wireGraph `json:"decision_graph"`
}

type wireResponse struct {
	ModelType          *string                     `json:"model_type"`
	Verdict            *wireVerdict                `json:"verdict"`
	Symptoms           *map[string][]wireSite      `json:"symptoms"`
	ObservationContext *[]wireInt                  `json:"observation_context"`
	Collectors         map[string]*json.RawMessage `json:"collectors"`
}

// Decode reads an AttributionResponseV2 strictly: model_type, verdict.attribution_outcome,
// a non-empty verdict.terminal_states, the symptoms object and the observation_context array
// are required, every ID and position must be an integer in the int64 range, and a site
// needs its source. Unknown keys are ignored (a released API only changes compatibly);
// enum values outside the pinned openapi.json become Unknown and set UnknownEnum.
func Decode(raw []byte) (*Response, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var wire wireResponse
	if err := decoder.Decode(&wire); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrShape, err)
	}

	switch {
	case wire.ModelType == nil || *wire.ModelType != modelTypeV2:
		return nil, fmt.Errorf("%w: model_type", ErrShape)
	case wire.Verdict == nil || wire.Verdict.AttributionOutcome == nil:
		return nil, fmt.Errorf("%w: verdict.attribution_outcome", ErrShape)
	case wire.Verdict.TerminalStates == nil || len(*wire.Verdict.TerminalStates) == 0:
		return nil, fmt.Errorf("%w: verdict.terminal_states", ErrShape)
	case wire.Symptoms == nil:
		return nil, fmt.Errorf("%w: symptoms", ErrShape)
	case wire.ObservationContext == nil:
		return nil, fmt.Errorf("%w: observation_context", ErrShape)
	}

	d := &decoding{}
	out := &Response{
		Outcome: *wire.Verdict.AttributionOutcome, Symptoms: []Symptom{}, ObservationContext: []int64{},
	}

	if wire.Verdict.Detail != nil {
		out.Detail = *wire.Verdict.Detail
	}

	out.TerminalStates = d.enums(*wire.Verdict.TerminalStates, TerminalStates)
	out.FailureDomains = d.enums(wire.Verdict.FailureDomains, FailureDomains)
	out.CancellationActors = d.enums(wire.Verdict.CancellationActors, CancellationActors)

	if wire.Verdict.UncertaintyType != nil {
		value := d.enum(*wire.Verdict.UncertaintyType, UncertaintyTypes)
		out.UncertaintyType = &value
	}

	for _, number := range *wire.ObservationContext {
		out.ObservationContext = append(out.ObservationContext, d.integer(number))
	}

	if root := wire.Verdict.RootSymptom; root != nil {
		if root.Symptom == nil || root.Source == nil {
			return nil, fmt.Errorf("%w: verdict.root_symptom", ErrShape)
		}

		out.Root = &Root{Symptom: *root.Symptom, Source: d.source(root.Source), CatalogID: root.CatalogID}
	}

	names := make([]string, 0, len(*wire.Symptoms))
	for name := range *wire.Symptoms {
		names = append(names, name)
	}

	// The Service sorts symptoms by name (app/v2/models.py, _build_symptoms); a Go map does
	// not keep the order, so sort again the same way (code points, which is UTF-8 byte order).
	sort.Strings(names)

	for _, name := range names {
		symptom := Symptom{Name: name, Sites: []Site{}}

		for _, site := range (*wire.Symptoms)[name] {
			if site.Source == nil || site.Status == nil {
				return nil, fmt.Errorf("%w: a symptom site has no source or status", ErrShape)
			}

			kind := SiteResourceless
			if site.Type != nil {
				kind = d.enum(*site.Type, SiteTypes)
			}

			symptom.Sites = append(symptom.Sites, Site{
				Type: kind, Node: site.Node, Status: d.enum(*site.Status, SymptomStatuses), Source: d.source(site.Source),
			})
		}

		out.Symptoms = append(out.Symptoms, symptom)
	}

	if graph := wire.Verdict.DecisionGraph; graph != nil {
		out.Graph = d.graph(graph)
	}

	if pairs := wire.Collectors["bad_pairs"]; pairs != nil {
		var text string
		if json.Unmarshal(*pairs, &text) == nil {
			out.BadPairs = &text
		}
	}

	if d.err != nil {
		return nil, d.err
	}

	out.UnknownEnum = d.unknown

	return out, nil
}

type decoding struct {
	err     error
	unknown bool
}

func (d *decoding) fail(what string) {
	if d.err == nil {
		d.err = fmt.Errorf("%w: %s", ErrShape, what)
	}
}

func (d *decoding) enum(value string, known []string) string {
	for _, k := range known {
		if value == k {
			return value
		}
	}

	d.unknown = true

	return Unknown
}

// enums reads a list of enum values once each, in first-seen order, so a list the Service
// repeats cannot grow the result.
func (d *decoding) enums(values, known []string) []string {
	out := make([]string, 0, min(len(values), len(known)+1))
	for _, value := range values {
		if value := d.enum(value, known); !slices.Contains(out, value) {
			out = append(out, value)
		}
	}

	return out
}

// integer reads an int64; a float, an exponent or a value out of range fails the decode.
func (d *decoding) integer(number wireInt) int64 {
	value, err := strconv.ParseInt(string(number), 10, 64)
	if err != nil {
		d.fail("an ID or position is not an int64")
	}

	return value
}

func (d *decoding) source(wire *wireSource) Source {
	if wire.ObservationID == nil || wire.Source == nil {
		d.fail("a source has no observation_id or source")
		return Source{}
	}

	out := Source{
		ObservationID: d.integer(*wire.ObservationID), Source: d.enum(*wire.Source, Sources),
		Line: wire.Line, Rule: wire.Rule, Time: wire.Time,
	}

	if wire.Pos != nil {
		pos := d.integer(*wire.Pos)
		out.Pos = &pos
	}

	return out
}

func (d *decoding) graph(wire *wireGraph) *Graph {
	if wire.Nodes == nil || wire.Edges == nil {
		d.fail("decision_graph has no nodes or edges")
		return nil
	}

	out := &Graph{Nodes: []GraphNode{}, Edges: []Edge{}}

	for _, node := range *wire.Nodes {
		if node.NodeID == nil || node.NodeType == nil || node.Symptom == nil || node.Action == nil {
			d.fail("a decision node misses a required field")
			return nil
		}

		item := GraphNode{
			ID: *node.NodeID, Type: d.enum(*node.NodeType, NodeTypes), Symptom: *node.Symptom,
			Action: d.enum(*node.Action, Actions), Hostname: node.Hostname, Rule: node.RuleName, Reason: node.Reason,
			Timestamp: node.Timestamp, ObsSource: node.ObsSource,
		}

		if node.LineNum != nil {
			line := d.integer(*node.LineNum)
			item.LineNum = &line
		}

		out.Nodes = append(out.Nodes, item)
	}

	for _, edge := range *wire.Edges {
		if edge.ParentID == nil || edge.ChildID == nil || edge.EdgeType == nil {
			d.fail("a decision edge misses a required field")
			return nil
		}

		out.Edges = append(out.Edges, Edge{Parent: *edge.ParentID, Child: *edge.ChildID, Type: *edge.EdgeType})
	}

	return out
}
