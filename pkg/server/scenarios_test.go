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
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
)

const (
	scenariosDir = "../../testdata/scenarios"
	corpusDir    = "../../testdata/lab/sample-data"
)

var updateScenarios = flag.Bool("update-scenarios", false, "rewrite each testdata/scenarios/*/expected.json")

// scenarioSetup is the optional setup.json of a scenario.
type scenarioSetup struct {
	// CorpusLogs copies applog/<job_id> and syslog/<job_id> of every row from the staged
	// upstream corpus, so recorded corpus jobs need no copy of their logs.
	CorpusLogs bool  `json:"corpus_logs"`
	CacheMiB   int64 `json:"cache_mib"`
}

type scenarioCall struct {
	Arguments map[string]any `json:"arguments"`
	Tool      string         `json:"tool"`
}

type expectedCall struct {
	Arguments map[string]any  `json:"arguments"`
	Result    json.RawMessage `json:"result,omitempty"`
	Tool      string          `json:"tool"`
	Error     string          `json:"error,omitempty"`
	IsError   bool            `json:"is_error"`
}

type expectedFile struct {
	Calls []expectedCall `json:"calls"`
	// ServiceCalls is every request the fake Service saw, in order, as method and route.
	ServiceCalls []string `json:"service_calls"`
}

type scenario struct {
	script serviceScript
	setup  scenarioSetup
	name   string
	dir    string
	calls  []scenarioCall
}

func scenarios(t *testing.T) []scenario {
	t.Helper()

	entries, err := os.ReadDir(scenariosDir)
	require.NoError(t, err)

	var out []scenario

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		dir := filepath.Join(scenariosDir, entry.Name())
		s := scenario{name: entry.Name(), dir: dir}

		readJSON(t, filepath.Join(dir, "service.json"), &s.script, false)
		readJSON(t, filepath.Join(dir, "calls.json"), &s.calls, false)
		readJSON(t, filepath.Join(dir, "setup.json"), &s.setup, true)

		out = append(out, s)
	}

	require.NotEmpty(t, out)

	return out
}

func readJSON(t *testing.T, path string, into any, optional bool) {
	t.Helper()

	data, err := os.ReadFile(path)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return
	}

	require.NoError(t, err, path)

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(into), path)
}

// startScenario builds the log root from contexts.json, logs/ and, with corpus_logs, the
// corpus directories of every row, and the fake Service from service.json.
func startScenario(t *testing.T, s scenario) *harness {
	t.Helper()

	contexts, err := os.ReadFile(filepath.Join(s.dir, logroot.ContextsFile))
	require.NoError(t, err)

	opts := setup{script: s.script, files: map[string]string{logroot.ContextsFile: string(contexts)}, cacheMiB: s.setup.CacheMiB}

	if _, err := os.Stat(filepath.Join(s.dir, "logs")); err == nil {
		opts.from = filepath.Join(s.dir, "logs")
	}

	h := start(t, opts)

	if s.setup.CorpusLogs {
		index, err := logroot.ParseContexts(contexts, 0)
		require.NoError(t, err)

		for _, row := range index.Rows {
			for _, source := range []string{"applog", "syslog"} {
				from := filepath.Join(corpusDir, source, row.JobID)
				if _, err := os.Stat(from); err == nil {
					copyTree(t, from, filepath.Join(h.dir, source, row.JobID))
				}
			}
		}

		for _, source := range []string{"applog", "syslog"} {
			if _, err := os.Stat(filepath.Join(h.dir, source)); err == nil {
				require.NoError(t, os.Chmod(filepath.Join(h.dir, source), 0o755))
			}
		}
	}

	return h
}

var (
	markerPattern = regexp.MustCompile(`untrusted-text-[0-9a-f]{8}`)
	timePattern   = regexp.MustCompile(`"diagnosed_at":"[^"]*"`)
	agePattern    = regexp.MustCompile(`"age_seconds":[0-9]+`)
	portPattern   = regexp.MustCompile(`"address":"127\.0\.0\.1:[0-9]+"`)
)

// normalize replaces what changes from run to run: the fence marker, the diagnosis time,
// ages and the fake Service's port. It keeps the server's own key order.
func normalize(t *testing.T, data []byte) json.RawMessage {
	t.Helper()

	data = markerPattern.ReplaceAll(data, []byte("untrusted-text-00000000"))
	data = timePattern.ReplaceAll(data, []byte(`"diagnosed_at":"2000-01-01T00:00:00Z"`))
	data = agePattern.ReplaceAll(data, []byte(`"age_seconds":0`))
	data = portPattern.ReplaceAll(data, []byte(`"address":"127.0.0.1:0"`))

	var indented bytes.Buffer
	require.NoError(t, json.Indent(&indented, data, "    ", "  "))

	return indented.Bytes()
}

func runScenario(t *testing.T, s scenario) (*harness, expectedFile) {
	t.Helper()

	h := startScenario(t, s)
	got := expectedFile{Calls: []expectedCall{}}

	for _, c := range s.calls {
		result := h.call(t, c.Tool, c.Arguments)
		item := expectedCall{Tool: c.Tool, Arguments: c.Arguments, IsError: result.IsError}

		if result.IsError {
			item.Error = text(result)
		} else {
			item.Result = normalize(t, raw(t, result))
		}

		got.Calls = append(got.Calls, item)
	}

	got.ServiceCalls = h.fake.routes()

	return h, got
}

// Every directory in testdata/scenarios is a case: a new one needs no code. Each holds the
// log root (contexts.json, logs/), the fake Service's answers (service.json), the tool calls
// in order (calls.json) and what they return and what the Service saw (expected.json).
// go test ./pkg/server -run TestScenarios -update-scenarios rewrites expected.json.
func TestScenarios(t *testing.T) {
	for _, s := range scenarios(t) {
		t.Run(s.name, func(t *testing.T) {
			h, got := runScenario(t, s)

			encoded, err := json.MarshalIndent(got, "", "  ")
			require.NoError(t, err)

			encoded = append(encoded, '\n')
			path := filepath.Join(s.dir, "expected.json")

			if *updateScenarios {
				require.NoError(t, os.WriteFile(path, encoded, 0o644))
			}

			want, err := os.ReadFile(path)
			require.NoError(t, err, "no expected.json: run with -update-scenarios")
			assert.Equal(t, string(want), string(encoded), "%s changed: check the diff, then -update-scenarios", s.name)

			// Every session this server opened was deleted, or the scenario says why not.
			creates, deletes := 0, 0

			for _, route := range got.ServiceCalls {
				switch route {
				case "POST /v2/attributor":
					creates++
				case "DELETE /v2/attributor/{id}":
					deletes++
				}
			}

			if s.script.Create.Status == 0 || s.script.Create.Status == 201 {
				assert.Equal(t, creates, deletes, "one DELETE for every session")
			}

			assertNoCredentials(t, h)
		})
	}
}

func assertNoCredentials(t *testing.T, h *harness) {
	t.Helper()

	for _, request := range h.fake.requests() {
		for _, header := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
			assert.Empty(t, request.Header.Values(header), "%s sent %s", request.Route, header)
		}
	}
}

// stripFence returns the text inside a fence, so values from two calls can be compared.
func stripFence(value string) string {
	value = markerPattern.ReplaceAllString(value, "untrusted-text-00000000")
	value = strings.TrimPrefix(value, "<untrusted-text-00000000>")

	return strings.TrimSuffix(value, "</untrusted-text-00000000>")
}

// One builder, many views: over every scenario, the diagnosis and the symptom chain of the
// same cached verdict agree on the outcome, the root symptom, the time, and every file_ref
// a decision node shares with a symptom site.
func TestViewsAgree(t *testing.T) {
	checked := 0

	for _, s := range scenarios(t) {
		t.Run(s.name, func(t *testing.T) {
			h, _ := runScenario(t, s)

			index, _ := h.root.Index()

			for _, row := range index.Rows {
				chainResult := h.call(t, "attribution_get_symptom_chain", map[string]any{"job": row.ID})
				if chainResult.IsError {
					continue // not diagnosed in this scenario, or not cached
				}

				first := structured[ChainOutput](t, chainResult)
				arguments := DiagnoseInput{Job: row.ID, Sources: first.Sources, MaxSymptoms: 50, IncludeDemoted: true}

				var full DiagnoseOutput

				// A verdict that lost evidence to the Service is never served from the cache:
				// render the cached one the way a cache hit does.
				if cached, ok, _ := h.server.cache.latest(row.ID); ok && lostToService(cached.View) {
					out, err := h.server.renderDiagnosis(cached, arguments, SessionOut{Cached: true}, true)
					require.NoError(t, err)

					full = *out
				} else {
					full = structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{
						"job": row.ID, "sources": first.Sources, "max_symptoms": 50, "include_demoted": true,
					}))
					require.True(t, full.Session.Cached, "the second view must come from the same cached verdict")
				}

				assert.Equal(t, full.Verdict.TerminalState, first.TerminalState)
				assert.Equal(t, full.Verdict.SubDomain, first.SubDomain)
				assert.Equal(t, full.DiagnosedAt, first.DiagnosedAt)
				assert.Equal(t, full.ChainAvailable, first.Available)

				if full.RootSymptom == nil {
					assert.Nil(t, first.RootSymptom)
				} else {
					require.NotNil(t, first.RootSymptom)
					assert.Equal(t, stripFence(full.RootSymptom.Symptom), stripFence(*first.RootSymptom))
				}

				refs := map[string]bool{}

				for _, symptom := range full.Symptoms {
					for _, site := range symptom.Sites {
						if site.FileRef != nil {
							encoded, _ := json.Marshal(site.FileRef)
							refs[stripFence(symptom.Symptom)+"|"+string(encoded)] = true
						}
					}
				}

				var nodes []ChainNodeOut

				for page := 1; page <= first.Pages; page++ {
					chain := structured[ChainOutput](t, h.call(t, "attribution_get_symptom_chain",
						map[string]any{"job": row.ID, "page": page}))
					nodes = append(nodes, chain.Nodes...)
				}

				for _, node := range nodes {
					if node.FileRef == nil {
						continue
					}

					encoded, _ := json.Marshal(node.FileRef)
					assert.True(t, refs[stripFence(node.Symptom)+"|"+string(encoded)],
						"decision node %d cites a line no site of its symptom cites", node.Index)
				}

				// The path ends at the outcome and starts at the root symptom's evidence.
				if len(first.PathToOutcome) > 0 && full.RootSymptom != nil {
					byIndex := map[int]ChainNodeOut{}
					for _, node := range nodes {
						byIndex[node.Index] = node
					}

					last := byIndex[first.PathToOutcome[len(first.PathToOutcome)-1]]
					assert.Equal(t, "OUTCOME", last.NodeType)
				}

				checked++
			}
		})
	}

	assert.Positive(t, checked, "at least one scenario has a cached diagnosis to compare")
}

// sortedKeys lists an object's keys.
func sortedKeys(object map[string]json.RawMessage) []string {
	out := make([]string, 0, len(object))
	for key := range object {
		out = append(out, key)
	}

	sort.Strings(out)

	return out
}
