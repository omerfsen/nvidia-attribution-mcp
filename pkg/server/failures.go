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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/output"
)

// CatalogSource says where the compiled-in catalog comes from.
type CatalogSource struct {
	Path    string `json:"path" jsonschema:"the file in the upstream repository"`
	Commit  string `json:"commit"`
	Entries int    `json:"entries"`
}

// ListFailuresOutput is attribution_list_failures's result.
type ListFailuresOutput struct {
	Failures      []*catalog.Ref `json:"failures" jsonschema:"each in the same shape as catalog in a diagnosis"`
	CatalogSource CatalogSource  `json:"catalog_source"`
	TotalMatching int            `json:"total_matching"`
	Page          int            `json:"page"`
	Pages         int            `json:"pages"`
}

func catalogSource() CatalogSource {
	return CatalogSource{Path: catalog.SourcePath, Commit: catalog.UpstreamCommit, Entries: len(catalog.Entries())}
}

func (s *Server) handleListFailures(_ context.Context, _ *mcp.CallToolRequest, in ListFailuresInput) (
	*mcp.CallToolResult, *ListFailuresOutput, error,
) {
	refs, total := catalog.List(catalog.Filter{
		Category: in.Category, LikelyOwner: in.LikelyOwner, Severity: in.Severity, OperationalState: in.OperationalState,
	}, in.Page)

	return nil, &ListFailuresOutput{
		Failures: refs, CatalogSource: catalogSource(), TotalMatching: total, Page: in.Page,
		Pages: pages(total, catalog.PageSize),
	}, nil
}

// TenantSRE is the tenant SRE persona of an entry.
type TenantSRE struct {
	Title          string `json:"title"`
	Summary        string `json:"summary"`
	Impact         string `json:"impact"`
	Action         string `json:"action"`
	SupportDetails string `json:"support_details"`
}

// ExplainOutput is attribution_explain_failure's result.
type ExplainOutput struct {
	Catalog          *catalog.Ref        `json:"catalog" jsonschema:"the entry, in the same shape as in a diagnosis"`
	TenantSRE        *TenantSRE          `json:"tenant_sre" jsonschema:"null when the entry has none"`
	CatalogSource    CatalogSource       `json:"catalog_source"`
	Summary          string              `json:"summary"`
	TechnicalDetails string              `json:"technical_details"`
	LastReviewed     string              `json:"last_reviewed"`
	Aliases          []string            `json:"aliases"`
	Signals          []catalog.Signal    `json:"signals" jsonschema:"documented patterns, as text; this server never matches them"`
	Related          []string            `json:"related" jsonschema:"ids of related entries"`
	References       []catalog.Reference `json:"references"`
	Truncated        bool                `json:"truncated" jsonschema:"some text was cut to fit 16 KiB"`
}

func unknownFailure() error {
	return refuse("unknown_failure", "the catalog has no entry with this id; attribution_list_failures lists them")
}

// Text caps for one catalog entry, tried in order until the result fits 16 KiB.
var catalogTextCaps = []int{4096, 2048, 1024, 512, 256}

func (s *Server) handleExplainFailure(_ context.Context, _ *mcp.CallToolRequest, in ExplainFailureInput) (
	*mcp.CallToolResult, *ExplainOutput, error,
) {
	entry, ok := catalog.Lookup(in.FailureID)
	if !ok {
		return nil, nil, unknownFailure()
	}

	var out *ExplainOutput

	for _, limit := range catalogTextCaps {
		out = explain(entry, limit)

		if raw, err := json.Marshal(out); err == nil && len(raw) <= output.MaxCatalogResultBytes {
			return nil, out, nil
		}
	}

	// Still too big: drop the lists, which are the only unbounded part left.
	out.Signals, out.References, out.Aliases, out.Truncated = []catalog.Signal{}, []catalog.Reference{}, []string{}, true

	return nil, out, nil
}

// explain builds the entry with each text cleaned and cut to limit bytes. The catalog is
// compiled into this server from the pinned commit, so its text is not fenced.
func explain(entry *catalog.Entry, limit int) *ExplainOutput {
	cut := false
	clean := func(text string, cap int) string {
		cleaned, was := output.Clean(text, cap)
		cut = cut || was

		return cleaned
	}

	out := &ExplainOutput{
		Catalog: catalog.RefOf(entry), CatalogSource: catalogSource(), Summary: clean(entry.Summary, limit),
		TechnicalDetails: clean(entry.TechnicalDetails, limit), LastReviewed: clean(entry.LastReviewed, 32),
		Aliases: []string{}, Signals: []catalog.Signal{}, Related: []string{}, References: []catalog.Reference{},
	}

	for _, alias := range entry.Aliases {
		out.Aliases = append(out.Aliases, clean(alias, 256))
	}

	for _, signal := range entry.Signals {
		out.Signals = append(out.Signals, catalog.Signal{
			Kind: clean(signal.Kind, 64), Pattern: clean(signal.Pattern, 512), Note: clean(signal.Note, 256),
			Source: clean(signal.Source, 256),
		})
	}

	for _, related := range entry.Related {
		if catalog.IDPattern.MatchString(related) {
			out.Related = append(out.Related, related)
		}
	}

	for _, reference := range entry.References {
		out.References = append(out.References, catalog.Reference{
			Title: clean(reference.Title, 256), URL: clean(reference.URL, 512),
		})
	}

	if persona := entry.Personas["tenant_sre"]; persona != nil {
		out.TenantSRE = &TenantSRE{
			Title: clean(persona.Title, 256), Summary: clean(persona.Summary, limit), Impact: clean(persona.Impact, limit),
			Action: clean(persona.Action, limit), SupportDetails: clean(persona.SupportDetails, limit),
		}
	}

	out.Truncated = cut

	return out
}
