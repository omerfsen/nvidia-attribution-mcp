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

// Package catalog holds the NVIDIA Attribution failure catalog at the pinned commit,
// compiled into this binary. failures.json is made from upstream's failures.yml by
// `make docs` (gen_test.go), and a test fails when the two drift. The catalog is read, never
// matched against logs: its signal patterns are shown as text and never compiled.
package catalog

import (
	_ "embed" // failures.json
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"sync"
)

// Where the catalog comes from.
const (
	SourcePath     = "blueprint/src/attribution_blueprint/data/failures.yml"
	UpstreamCommit = "6bbb99c05e318435f7b86d0233b1deb73ea0f621"
	// NotDeclared is the operational state of an entry without a recommended_action.
	NotDeclared = "not_declared"
	// Any matches every value of a filter.
	Any = "any"
	// PageSize is how many entries one attribution_list_failures page holds.
	PageSize = 25
)

// IDPattern is what a failure ID looks like; attribution_explain_failure's argument.
var IDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)

//go:embed failures.json
var raw []byte

// Persona is one audience's view of an entry.
type Persona struct {
	Title          string `json:"title" yaml:"title"`
	Summary        string `json:"summary" yaml:"summary"`
	Impact         string `json:"impact" yaml:"impact"`
	Action         string `json:"action" yaml:"action"`
	SupportDetails string `json:"support_details" yaml:"support_details"`
}

// RecommendedAction is the entry's remediation, per upstream's Remediation Action Schema.
type RecommendedAction struct {
	OperationalState   string   `json:"operational_state" yaml:"operational_state"`
	RemediationActions []string `json:"remediation_actions" yaml:"remediation_actions"`
}

// Signal is a pattern the catalog documents. It is text, never a regular expression here.
type Signal struct {
	Kind    string `json:"kind" yaml:"kind"`
	Pattern string `json:"pattern" yaml:"pattern"`
	Note    string `json:"note" yaml:"note"`
	Source  string `json:"source" yaml:"source"`
}

// Reference is a link the entry cites.
type Reference struct {
	Title string `json:"title" yaml:"title"`
	URL   string `json:"url" yaml:"url"`
}

// Entry is one failure as the pinned failures.yml has it. The yaml tags are for the
// generator, which refuses unknown keys so an upstream schema change cannot go unseen.
type Entry struct {
	RecommendedAction *RecommendedAction  `json:"recommended_action" yaml:"recommended_action"`
	Personas          map[string]*Persona `json:"personas" yaml:"personas"`
	ID                string              `json:"id" yaml:"id"`
	Title             string              `json:"title" yaml:"title"`
	Category          string              `json:"category" yaml:"category"`
	LikelyOwner       string              `json:"likely_owner" yaml:"likely_owner"`
	Severity          string              `json:"severity" yaml:"severity"`
	Summary           string              `json:"summary" yaml:"summary"`
	TechnicalDetails  string              `json:"technical_details" yaml:"technical_details"`
	Verification      string              `json:"verification" yaml:"verification"`
	LastReviewed      string              `json:"last_reviewed" yaml:"last_reviewed"`
	Aliases           []string            `json:"aliases" yaml:"aliases"`
	Signals           []Signal            `json:"signals" yaml:"signals"`
	Related           []string            `json:"related" yaml:"related"`
	References        []Reference         `json:"references" yaml:"references"`
}

// OperationalState is the entry's recommended node state, or not_declared.
func (e *Entry) OperationalState() string {
	if e.RecommendedAction == nil || e.RecommendedAction.OperationalState == "" {
		return NotDeclared
	}

	return e.RecommendedAction.OperationalState
}

// RemediationActions is the entry's ordered steps; never nil.
func (e *Entry) RemediationActions() []string {
	if e.RecommendedAction == nil || e.RecommendedAction.RemediationActions == nil {
		return []string{}
	}

	return append([]string{}, e.RecommendedAction.RemediationActions...)
}

// Ref is the one shape a catalog entry has in every tool's result, under the key catalog
// and in attribution_list_failures's list.
type Ref struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title"`
	Category           string   `json:"category"`
	LikelyOwner        string   `json:"likely_owner"`
	Severity           string   `json:"severity"`
	OperationalState   string   `json:"operational_state" jsonschema:"ready, monitor, drain or not_declared"`
	Verification       string   `json:"verification"`
	RemediationActions []string `json:"remediation_actions" jsonschema:"ordered steps, present for drain; [] otherwise"`
}

// RefOf builds the Ref of an entry.
func RefOf(e *Entry) *Ref {
	return &Ref{
		ID: e.ID, Title: e.Title, Category: e.Category, LikelyOwner: e.LikelyOwner, Severity: e.Severity,
		OperationalState: e.OperationalState(), Verification: e.Verification,
		RemediationActions: e.RemediationActions(),
	}
}

type loaded struct {
	byID    map[string]*Entry
	entries []*Entry // sorted by ID
}

var pinned = sync.OnceValue(func() *loaded {
	entries, err := Parse(raw)
	if err != nil {
		panic(fmt.Sprintf("the embedded catalog is broken: %v", err))
	}

	out := &loaded{byID: map[string]*Entry{}, entries: entries}
	for _, e := range entries {
		out.byID[e.ID] = e
	}

	return out
})

// Parse decodes failures.json and sorts it by ID.
func Parse(data []byte) ([]*Entry, error) {
	var entries []*Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}

	seen := map[string]bool{}

	for _, e := range entries {
		if !IDPattern.MatchString(e.ID) || seen[e.ID] {
			return nil, fmt.Errorf("bad or duplicate id %q", e.ID)
		}

		seen[e.ID] = true
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })

	return entries, nil
}

// Entries is every entry, sorted by ID.
func Entries() []*Entry { return pinned().entries }

// Lookup returns one entry by ID.
func Lookup(id string) (*Entry, bool) {
	e, ok := pinned().byID[id]
	return e, ok
}

// rootRuleFallbacks is the one fallback upstream's web UI keeps for roots that predate
// catalog IDs (webui/diagnose.py, _ROOT_RULE_CATALOG_FALLBACKS at the pin).
var rootRuleFallbacks = map[string]string{"UnsquashfsWriteFailed": "pyxis-couldnt-start-container"}

// RootID resolves a root symptom's catalog ID as upstream's web UI does: the explicit
// catalog_id when it is a non-empty string, else the fallback for the root's rule, else "".
func RootID(catalogID *string, rule *string) string {
	if catalogID != nil && *catalogID != "" {
		return *catalogID
	}

	if rule != nil && *rule != "" {
		return rootRuleFallbacks[*rule]
	}

	return ""
}

// Filter selects entries. Each field is a value from its enum, or Any.
type Filter struct {
	Category         string
	LikelyOwner      string
	Severity         string
	OperationalState string
}

func (f Filter) match(e *Entry) bool {
	return (f.Category == Any || f.Category == e.Category) &&
		(f.LikelyOwner == Any || f.LikelyOwner == e.LikelyOwner) &&
		(f.Severity == Any || f.Severity == e.Severity) &&
		(f.OperationalState == Any || f.OperationalState == e.OperationalState())
}

// List returns one page of the entries the filter matches, and how many match in all.
func List(f Filter, page int) (refs []*Ref, total int) {
	refs = []*Ref{}

	for _, e := range Entries() {
		if !f.match(e) {
			continue
		}

		if total >= (page-1)*PageSize && total < page*PageSize {
			refs = append(refs, RefOf(e))
		}

		total++
	}

	return refs, total
}
