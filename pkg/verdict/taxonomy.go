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

// Taxonomy is one row of upstream's TAXONOMY_MAP (blueprint/src/attribution_blueprint/
// taxonomy.py at the pin): the fields to branch on, derived from attribution_outcome.
type Taxonomy struct {
	TerminalState string
	SubDomain     string
}

// taxonomy is TAXONOMY_MAP, all 13 rows. An outcome that is not a key maps to the "" row,
// as taxonomy_for_service_value does.
var taxonomy = map[string]Taxonomy{
	"":                               {"unknown", "unclassified"},
	"Pass":                           {"pass", "none"},
	"Fail InfraHW":                   {"fail", "hardware"},
	"Fail InfraSW":                   {"fail", "system_software"},
	"Fail User":                      {"fail", "application"},
	"Fail Multi":                     {"fail", "ambiguous"},
	"Fail MultiCategory":             {"fail", "ambiguous"},
	"Fail Undetermined":              {"fail", "unattributed"},
	"Cancelled by User":              {"cancelled", "workload_owner"},
	"Cancelled by cluster operators": {"cancelled", "operator"},
	"Expected Fail":                  {"expected_failure", "expected"},
	"Artificial":                     {"expected_failure", "artificial"},
	"Incomplete Info":                {"unknown", "unattributed"},
}

// TaxonomyFor maps a Service outcome to its row, and reports whether the outcome is one of
// the 13 known values.
func TaxonomyFor(outcome string) (Taxonomy, bool) {
	row, ok := taxonomy[outcome]
	if !ok {
		return taxonomy[""], false
	}

	return row, true
}

// KnownOutcome reports whether outcome is one of the 13 outcomes of the pinned taxonomy, so
// it may be shown without a fence.
func KnownOutcome(outcome string) bool {
	_, ok := taxonomy[outcome]
	return ok
}

// TerminalStateValues and SubDomainValues are every value TaxonomyFor can give.
var (
	TerminalStateValues = []string{"pass", "fail", "cancelled", "expected_failure", "unknown"}
	SubDomainValues     = []string{
		"none", "hardware", "system_software", "application", "ambiguous", "unattributed",
		"workload_owner", "operator", "expected", "artificial", "unclassified",
	}
)
