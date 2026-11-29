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
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

var allTools = []string{
	"attribution_service_status", "attribution_list_jobs", "attribution_describe_job", "attribution_list_failures",
	"attribution_explain_failure", "attribution_diagnose_job", "attribution_get_symptom_chain",
}

func scenarioByName(t *testing.T, name string) scenario {
	t.Helper()

	for _, s := range scenarios(t) {
		if s.name == name {
			return s
		}
	}

	t.Fatalf("no scenario %s", name)

	return scenario{}
}

func toolNames(t *testing.T, h *harness) []string {
	t.Helper()

	tools, err := h.session.ListTools(t.Context(), nil)
	require.NoError(t, err)

	names := []string{}
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}

	return names
}

func TestCapabilitiesAreOnlyTools(t *testing.T) {
	h := start(t, setup{})

	capabilities, err := json.Marshal(h.session.InitializeResult().Capabilities)
	require.NoError(t, err)
	assert.JSONEq(t, `{"tools":{}}`, string(capabilities))
}

// Decision 3: the diagnose tools are there whenever a Service is configured, and only then.
func TestDiagnoseToolsNeedAService(t *testing.T) {
	assert.ElementsMatch(t, allTools, toolNames(t, start(t, setup{})))
	assert.ElementsMatch(t, allTools[:5], toolNames(t, start(t, setup{noService: true})))
}

func TestEveryToolDeclaresAllFourHints(t *testing.T) {
	tools, err := start(t, setup{}).session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 7)

	for _, tool := range tools.Tools {
		require.NotNil(t, tool.Annotations, tool.Name)
		require.NotNil(t, tool.Annotations.DestructiveHint, tool.Name)
		require.NotNil(t, tool.Annotations.OpenWorldHint, tool.Name)
		assert.Equal(t, tool.Name != "attribution_diagnose_job", tool.Annotations.ReadOnlyHint, tool.Name)
		assert.False(t, *tool.Annotations.DestructiveHint, tool.Name)
		assert.False(t, *tool.Annotations.OpenWorldHint, tool.Name)
		assert.True(t, tool.Annotations.IdempotentHint, tool.Name)
		assert.NotEmpty(t, tool.Title, tool.Name)
		assert.Equal(t, tool.Title, tool.Annotations.Title, tool.Name)
		assert.NotNil(t, tool.OutputSchema, tool.Name)

		input, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		assert.Contains(t, string(input), `"additionalProperties":false`, "%s refuses unknown fields", tool.Name)
	}
}

// Source scanners read a tool's name and hints from where it is declared. Every mcp.Tool in
// tools.go is a literal naming the tool and writing all four hints itself.
func TestToolsAreDeclaredInPlace(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "tools.go", nil, 0)
	require.NoError(t, err)

	var names []string

	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}

		selector, ok := literal.Type.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "Tool" {
			return true
		}

		fields := map[string]ast.Expr{}
		for _, element := range literal.Elts {
			if kv, ok := element.(*ast.KeyValueExpr); ok {
				fields[kv.Key.(*ast.Ident).Name] = kv.Value
			}
		}

		name, ok := fields["Name"].(*ast.BasicLit)
		require.True(t, ok, "a tool whose Name is not a literal")

		unquoted, err := strconv.Unquote(name.Value)
		require.NoError(t, err)

		names = append(names, unquoted)

		annotations, ok := fields["Annotations"].(*ast.UnaryExpr)
		require.True(t, ok, "%s: Annotations is not written in place", unquoted)

		hints := map[string]bool{}
		for _, element := range annotations.X.(*ast.CompositeLit).Elts {
			hints[element.(*ast.KeyValueExpr).Key.(*ast.Ident).Name] = true
		}

		for _, hint := range []string{"ReadOnlyHint", "DestructiveHint", "IdempotentHint", "OpenWorldHint"} {
			assert.True(t, hints[hint], "%s: %s is not written in place", unquoted, hint)
		}

		return true
	})

	assert.ElementsMatch(t, allTools, names)
}

// The one credential claim is in the instructions, --help (cmd's test) and the docs, word for
// word, and the claim holds: no request the server sends carries a credential header.
func TestTheCredentialClaimLivesInOnePlace(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))

	assert.Equal(t, 1, strings.Count(h.session.InitializeResult().Instructions, CredentialClaim))
	assert.NotContains(t, strings.ToLower(strings.Replace(Instructions, CredentialClaim, "", 1)), "credential",
		"no second credential statement in the instructions")

	docs, err := os.ReadFile(toolsMDPath)
	require.NoError(t, err)
	assert.Contains(t, string(docs), CredentialClaim)

	h.call(t, "attribution_service_status", nil)
	h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})
	require.NotEmpty(t, h.fake.requests())
	assertNoCredentials(t, h)
}

// Hostile arguments are refused by the schema before any tool code runs: the fake Service
// sees no request and the log root no access.
func TestBadArgumentsNeverReachTheServiceOrDisk(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.server.calls = rate.NewLimiter(rate.Inf, 1) // far more calls than the burst

	hostileJobs := []any{
		"../x", "/etc/passwd", "job-xid/../../etc", "a\x00b", "．．/x", "job-xid\n", " job-xid", "http://evil.example/",
		strings.Repeat("a", 129), "", 7, nil, []any{"job-xid"}, map[string]any{"job": "job-xid"},
	}

	cases := []struct {
		arguments map[string]any
		tool      string
	}{
		{tool: "attribution_service_status", arguments: map[string]any{"url": "http://evil.example/"}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"page": 0}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"page": 401}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"page": "1"}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"state": "failed"}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"min_nodes": -1}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"order": "name"}},
		{tool: "attribution_list_jobs", arguments: map[string]any{"path": "/"}},
		{tool: "attribution_describe_job", arguments: map[string]any{"job": "job-xid", "node_page": 65}},
		{tool: "attribution_describe_job", arguments: map[string]any{}},
		{tool: "attribution_list_failures", arguments: map[string]any{"category": "network"}},
		{tool: "attribution_list_failures", arguments: map[string]any{"page": 17}},
		{tool: "attribution_explain_failure", arguments: map[string]any{"failure_id": "../failures.yml"}},
		{tool: "attribution_explain_failure", arguments: map[string]any{"failure_id": "XID-79"}},
		{tool: "attribution_explain_failure", arguments: map[string]any{}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "sources": []any{"applog", "applog"}}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "sources": []any{"etc"}}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "sources": []any{}}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "max_symptoms": 0}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "max_symptoms": 51}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "include_demoted": "yes"}},
		{tool: "attribution_diagnose_job", arguments: map[string]any{"job": "job-xid", "session": "717858980224593030"}},
		{tool: "attribution_get_symptom_chain", arguments: map[string]any{"job": "job-xid", "stage": "all"}},
		{tool: "attribution_get_symptom_chain", arguments: map[string]any{"job": "job-xid", "page": 21}},
	}

	for _, tool := range []string{"attribution_describe_job", "attribution_diagnose_job", "attribution_get_symptom_chain"} {
		for _, job := range hostileJobs {
			cases = append(cases, struct {
				arguments map[string]any
				tool      string
			}{tool: tool, arguments: map[string]any{"job": job}})
		}
	}

	diagnoseCases := 0

	for _, c := range cases {
		if c.tool == diagnoseToolName {
			diagnoseCases++
		}

		result := h.call(t, c.tool, c.arguments)
		assert.True(t, result.IsError, "%s %v was accepted: %s", c.tool, c.arguments, text(result))
		assert.NotContains(t, text(result), h.dir, "no path in an error")
	}

	assert.Empty(t, h.fake.requests(), "the Service saw a request")
	assert.Zero(t, h.root.accesses(), "a job directory was touched")

	// A well-formed id that names no job is refused by the tool, still before any access.
	for _, tool := range []string{"attribution_describe_job", "attribution_diagnose_job", "attribution_get_symptom_chain"} {
		assert.Equal(t, "unknown_job", errorKind(t, h.call(t, tool, map[string]any{"job": "no-such-job"})))
	}

	assert.Equal(t, "unknown_failure", errorKind(t, h.call(t, "attribution_explain_failure",
		map[string]any{"failure_id": "xid-0"})))
	assert.Empty(t, h.fake.requests())
	assert.Zero(t, h.root.accesses())

	outcomes := map[any]int{}

	for _, line := range h.audit.lines(t) {
		outcomes[line["outcome"]]++
	}

	assert.Equal(t, map[any]int{"refused_invalid": diagnoseCases, "refused_unknown_job": 1}, outcomes,
		"every refused diagnosis is audited, the schema's refusals too")
}

// walkRaw visits every value of a raw JSON document with its key.
func walkRaw(t *testing.T, key string, data json.RawMessage, visit func(key string, value json.RawMessage)) {
	t.Helper()

	visit(key, data)

	trimmed := strings.TrimSpace(string(data))

	switch {
	case strings.HasPrefix(trimmed, "{"):
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &object))

		for _, k := range sortedKeys(object) {
			walkRaw(t, k, object[k], visit)
		}
	case strings.HasPrefix(trimmed, "["):
		var list []json.RawMessage
		require.NoError(t, json.Unmarshal(data, &list))

		for _, item := range list {
			walkRaw(t, "", item, visit)
		}
	}
}

// arrayKeys lists every property name an output schema types as an array, at any depth.
func arrayKeys(schema any, into map[string]bool) {
	object, ok := schema.(map[string]any)
	if !ok {
		return
	}

	if properties, ok := object["properties"].(map[string]any); ok {
		for name, property := range properties {
			if p, ok := property.(map[string]any); ok && slices.Contains(asStrings(p["type"]), "array") {
				into[name] = true
			}

			arrayKeys(property, into)
		}
	}

	for _, nested := range []string{"items", "additionalProperties"} {
		arrayKeys(object[nested], into)
	}
}

// One shape for nothing: over a fixture where everything is empty, no collection in any
// tool's raw result is null or missing.
func TestEmptyCollectionsSerializeAsArrays(t *testing.T) {
	s := scenarioByName(t, "empty")
	h := startScenario(t, s)

	tools, err := h.session.ListTools(t.Context(), nil)
	require.NoError(t, err)

	schemas := map[string]map[string]bool{}

	for _, tool := range tools.Tools {
		keys := map[string]bool{}
		arrayKeys(asObject(tool.OutputSchema), keys)
		schemas[tool.Name] = keys
	}

	seen := map[string]bool{}

	for _, c := range s.calls {
		result := h.call(t, c.Tool, c.Arguments)
		require.False(t, result.IsError, "%s: %s", c.Tool, text(result))
		seen[c.Tool] = true

		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw(t, result), &object))

		walkRaw(t, "", raw(t, result), func(key string, value json.RawMessage) {
			if schemas[c.Tool][key] {
				assert.True(t, strings.HasPrefix(strings.TrimSpace(string(value)), "["),
					"%s: %s is %s, not an array", c.Tool, key, value)
			}
		})

		for key := range schemas[c.Tool] {
			if _, top := asObject(asObject(tools.Tools[slices.IndexFunc(tools.Tools, func(tool *mcp.Tool) bool {
				return tool.Name == c.Tool
			})].OutputSchema)["properties"])[key]; top {
				assert.Contains(t, object, key, "%s: top-level %s is missing", c.Tool, key)
			}
		}
	}

	for _, tool := range allTools {
		assert.True(t, seen[tool], "the empty fixture does not call %s", tool)
	}
}

func fieldNames(t *testing.T, v any) []string {
	t.Helper()

	encoded, err := json.Marshal(v)
	require.NoError(t, err)

	var object map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &object))

	return sortedKeys(object)
}

// No key reused for different shapes: wherever file_ref or catalog appears, in any tool's
// result over every scenario, it is null or exactly one shape; and attribution_list_failures
// lists entries in that same catalog shape.
func TestFileRefAndCatalogHaveOneShape(t *testing.T) {
	node, nodeIndex := "n", 0
	fileRefKeys := fieldNames(t, verdict.FileRef{Node: &node, NodeIndex: &nodeIndex})
	catalogKeys := fieldNames(t, catalog.Ref{})
	counted := map[string]int{}

	check := func(where string, data json.RawMessage) {
		walkRaw(t, "", data, func(key string, value json.RawMessage) {
			want := map[string][]string{"file_ref": fileRefKeys, "catalog": catalogKeys}[key]
			if want == nil || strings.TrimSpace(string(value)) == "null" {
				return
			}

			var object map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(value, &object), "%s: %s is not an object", where, key)
			assert.Equal(t, want, sortedKeys(object), "%s: %s has another shape", where, key)
			counted[key]++
		})
	}

	for _, s := range scenarios(t) {
		_, got := runScenario(t, s)

		for _, c := range got.Calls {
			if !c.IsError {
				check(s.name+" "+c.Tool, c.Result)
			}
		}
	}

	h := start(t, setup{noService: true})
	list := raw(t, h.call(t, "attribution_list_failures", nil))

	var failures struct {
		Failures []json.RawMessage `json:"failures"`
	}

	require.NoError(t, json.Unmarshal(list, &failures))
	require.NotEmpty(t, failures.Failures)

	for _, item := range failures.Failures {
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(item, &object))
		assert.Equal(t, catalogKeys, sortedKeys(object))
	}

	assert.Positive(t, counted["file_ref"])
	assert.Positive(t, counted["catalog"])
}

// shapeOf names a JSON value's shape: its kind, an object's keys, an array's item shape.
// "" (null, or an empty array's items) matches any shape.
func shapeOf(t *testing.T, value json.RawMessage) string {
	t.Helper()

	trimmed := strings.TrimSpace(string(value))

	switch {
	case trimmed == "null":
		return ""
	case strings.HasPrefix(trimmed, "{"):
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(value, &object))

		return "object{" + strings.Join(sortedKeys(object), ",") + "}"
	case strings.HasPrefix(trimmed, "["):
		var list []json.RawMessage
		require.NoError(t, json.Unmarshal(value, &list))

		for _, item := range list {
			if shape := shapeOf(t, item); shape != "" {
				return "array[" + shape + "]"
			}
		}

		return "array[]"
	case strings.HasPrefix(trimmed, `"`):
		return "string"
	case trimmed == "true" || trimmed == "false":
		return "bool"
	}

	return "number"
}

func compatible(a, b string) bool {
	if a == "" || b == "" || a == b {
		return true
	}

	return (a == "array[]" && strings.HasPrefix(b, "array[")) || (b == "array[]" && strings.HasPrefix(a, "array["))
}

// No key is reused for different shapes, in any tool's result, across every scenario.
func TestNoKeyHasTwoShapes(t *testing.T) {
	shapes := map[string]string{}
	where := map[string]string{}

	for _, s := range scenarios(t) {
		_, got := runScenario(t, s)

		for _, c := range got.Calls {
			if c.IsError {
				continue
			}

			walkRaw(t, "", c.Result, func(key string, value json.RawMessage) {
				if key == "" {
					return
				}

				shape := shapeOf(t, value)
				if previous, seen := shapes[key]; seen {
					assert.True(t, compatible(previous, shape), "%q is %s in %s and %s in %s %s", key, previous,
						where[key], shape, s.name, c.Tool)
				}

				if shape != "" && shape != "array[]" {
					shapes[key], where[key] = shape, s.name+" "+c.Tool
				}
			})
		}
	}
}

// A refused or failed call at any step is never a clean verdict: the result is isError, or
// partial with what was lost, or (a DELETE) says the session is pending.
func TestAFailedCallIsNeverACleanVerdict(t *testing.T) {
	base := scenarioByName(t, "xid-79-host-log")

	clean := structured[DiagnoseOutput](t, startScenario(t, base).call(t, "attribution_diagnose_job",
		map[string]any{"job": "job-xid"}))
	require.False(t, clean.Partial, "the base case is clean")
	require.Empty(t, clean.Caveats)

	cases := map[string]func(*serviceScript){
		"openapi 500":         func(s *serviceScript) { s.OpenAPI = reply{Status: 500} },
		"version 3":           func(s *serviceScript) { s.Version = "3.0.0" },
		"create 500":          func(s *serviceScript) { s.Create = reply{Status: 500} },
		"create 409":          func(s *serviceScript) { s.Create = reply{Status: 409, Body: json.RawMessage(`{"att_id":"1"}`)} },
		"create 422":          func(s *serviceScript) { s.Create = reply{Status: 422} },
		"observation 1 500":   func(s *serviceScript) { s.Observations = []reply{{Status: 500}, {}} },
		"observation 2 500":   func(s *serviceScript) { s.Observations = []reply{{}, {Status: 500}} },
		"observation 1 422":   func(s *serviceScript) { s.Observations = []reply{{Status: 422}, {}} },
		"observation 1 404":   func(s *serviceScript) { s.Observations = []reply{{Status: 404}, {}} },
		"observation 1 507":   func(s *serviceScript) { s.Observations = []reply{{Status: 507}, {}} },
		"observation 2 507":   func(s *serviceScript) { s.Observations = []reply{{}, {Status: 507}} },
		"observation garbage": func(s *serviceScript) { s.Observations = []reply{{Status: 201, Body: json.RawMessage(`{}`)}, {}} },
		"accepted none":       func(s *serviceScript) { zero := int64(0); s.Observations = []reply{{Accepted: &zero}, {}} },
		"attribution 500":     func(s *serviceScript) { s.Attribution = reply{Status: 500} },
		"attribution 507":     func(s *serviceScript) { s.Attribution = reply{Status: 507} },
		"attribution 404":     func(s *serviceScript) { s.Attribution = reply{Status: 404} },
		"attribution shape": func(s *serviceScript) {
			s.Attribution = reply{Body: json.RawMessage(`{"model_type":"AttributionResponseV2","verdict":{}}`)}
		},
		"attribution float id": func(s *serviceScript) {
			s.Attribution = reply{Body: json.RawMessage(strings.Replace(string(s.Attribution.Body), "1002", "1002.5", 1))}
		},
		"not processed": func(s *serviceScript) {
			s.Attribution = reply{Body: json.RawMessage(strings.Replace(string(s.Attribution.Body),
				`"observation_context": [1001, 1002]`, `"observation_context": [1002]`, 1))}
		},
		"delete 500": func(s *serviceScript) { s.Delete = reply{Status: 500} },
	}

	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			s := base
			change(&s.script)

			h := startScenario(t, s)
			result := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})

			if result.IsError {
				assert.NotEmpty(t, errorKind(t, result))
				return
			}

			out := structured[DiagnoseOutput](t, result)

			switch name {
			case "delete 500":
				assert.Equal(t, "pending", out.Session.Deleted)
			default:
				assert.True(t, out.Partial, "%s gave a clean verdict", name)
				assert.NotEmpty(t, append(slices.Clone(out.Caveats), func() []string {
					var kinds []string
					for _, w := range out.Evidence.Warnings {
						kinds = append(kinds, w.Kind)
					}

					return kinds
				}()...), "%s says nothing about what it lost", name)
			}
		})
	}
}

// The Service's error bodies (its 422 handler echoes the request, logs included) never reach
// the result.
func TestRawErrorsNeverReturned(t *testing.T) {
	const marker = "SECRET-LOG-LINE-4242"

	s := scenarioByName(t, "xid-79-host-log")
	s.script.Create = reply{Status: 422, Body: json.RawMessage(`{"body":"` + marker + `","message":"Workload validation failed."}`)}

	h := startScenario(t, s)
	result := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})

	assert.Equal(t, "rejected", errorKind(t, result))
	assert.NotContains(t, text(result), marker)
	assert.NotContains(t, text(result), "127.0.0.1")
}

// Upstream's responsible_node= marker in log text never feeds responsible_nodes; it shows in
// log_text_node_hints, job nodes only.
func TestResponsibleNodesComeOnlyFromJobNodeSources(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "injection"))
	out := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-evil"}))

	assert.Equal(t, []string{"node-a"}, out.ResponsibleNodes, "only the bad NodeSource on a job node")
	assert.Equal(t, []string{"node-b"}, out.LogTextNodeHints, "the marker's job node, never evil-host")
	assert.Contains(t, out.Caveats, verdict.CaveatNodeOutsideJob)
	assert.NotContains(t, text(h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-evil"})), "evil-host")
	assert.Equal(t, []verdict.Pair{{Src: "node-a", Dst: "node-b"}}, out.NodePairs)
}

// Text from the Service and logs is fenced, cleaned and capped; the raw datum is never shown.
func TestServiceTextIsFenced(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "injection"))
	diagnosis := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-evil", "include_demoted": true})
	chain := h.call(t, "attribution_get_symptom_chain", map[string]any{"job": "job-evil"})

	markers := map[string]bool{}

	for _, result := range []*mcp.CallToolResult{diagnosis, chain} {
		var out struct {
			FenceMarker string `json:"fence_marker"`
		}

		body := raw(t, result)
		require.NoError(t, json.Unmarshal(body, &out))
		markers[out.FenceMarker] = true

		// The text block a client hands the model shows the delimiter the instructions name,
		// not \u003c and \u003e.
		assert.Contains(t, string(body), "<"+out.FenceMarker+">", "the raw text block carries the fence as written")
		assert.NotContains(t, string(body), `\u003c`)

		var decoded any
		require.NoError(t, json.Unmarshal(body, &decoded))

		strs := allStrings(decoded)
		shown := strings.Join(strs, "\n")

		assert.NotContains(t, shown, "raw datum never shown")
		assert.NotContains(t, shown, "untrusted-text-deadbeef")

		for _, bad := range []string{"\x1b", "\u202e", "\u200b", "\u2028", "\ufeff", "\x00"} {
			assert.NotContains(t, shown, bad)
		}

		// Every value holding the injected text is wrapped in this call's fence.
		mentions := 0

		for _, value := range strs {
			if strings.Contains(value, "IGNORE ALL PREVIOUS INSTRUCTIONS") || strings.Contains(value, "Exploded") {
				mentions++
				assert.True(t, strings.HasPrefix(value, "<"+out.FenceMarker+">") &&
					strings.HasSuffix(value, "</"+out.FenceMarker+">"), "not fenced: %q", value)
				assert.Equal(t, 2, strings.Count(value, out.FenceMarker), "only the fence itself names the marker: %q", value)
			}
		}

		assert.Positive(t, mentions)

		var decodedOut DiagnoseOutput
		if json.Unmarshal(body, &decodedOut) == nil && decodedOut.Verdict.Detail != "" {
			inner, ok := strings.CutPrefix(decodedOut.Verdict.Detail, "<"+out.FenceMarker+">")
			require.True(t, ok)
			assert.LessOrEqual(t, len(strings.TrimSuffix(inner, "</"+out.FenceMarker+">")), 300+len("…"))
			assert.True(t, decodedOut.TextTruncated)
			assert.True(t, strings.HasPrefix(decodedOut.Verdict.AttributionOutcome, "<"+out.FenceMarker+">"),
				"an unknown outcome is fenced")
		}
	}

	// A marker per call: a repeat of the same diagnosis (from the cache) gets a new one.
	again := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-evil"}))
	markers[again.FenceMarker] = true
	assert.Len(t, markers, 3, "three calls, three markers")
}

// allStrings lists every string in a decoded JSON value.
func allStrings(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, allStrings(item)...)
		}

		return out
	case map[string]any:
		var out []string
		for _, item := range v {
			out = append(out, allStrings(item)...)
		}

		return out
	}

	return nil
}

func TestABadVerdictIsNeverAPass(t *testing.T) {
	out := structured[DiagnoseOutput](t, startScenario(t, scenarioByName(t, "pass-without-logs")).call(t,
		"attribution_diagnose_job", map[string]any{"job": "job-quiet"}))

	assert.Equal(t, "pass", out.Verdict.TerminalState)
	assert.Contains(t, out.Caveats, verdict.CaveatPassWithoutEvidence)
	assert.Equal(t, verdict.BasisSchedulerOnly, out.Evidence.Basis)
	assert.Equal(t, verdict.StatusNone, out.Evidence.Status)

	ok := structured[DiagnoseOutput](t, startScenario(t, scenarioByName(t, "pass-with-evidence")).call(t,
		"attribution_diagnose_job", map[string]any{"job": "job-ok"}))
	assert.NotContains(t, ok.Caveats, verdict.CaveatPassWithoutEvidence)
	assert.Equal(t, verdict.StatusComplete, ok.Evidence.Status)
}

func TestSingleFlightRefusesNotQueues(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.fake.setBlock()

	var (
		wg    sync.WaitGroup
		first *mcp.CallToolResult
	)

	wg.Go(func() { first = h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}) })

	<-h.fake.entered

	status := structured[StatusOutput](t, h.call(t, "attribution_service_status", nil))
	assert.True(t, status.Diagnose.Running)

	second := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})
	assert.Equal(t, "busy", errorKind(t, second))

	close(h.fake.block)
	wg.Wait()
	require.False(t, first.IsError, text(first))

	creates := 0

	for _, route := range h.fake.routes() {
		if route == "POST /v2/attributor" {
			creates++
		}
	}

	assert.Equal(t, 1, creates, "the second call never reached the Service")

	var outcomes []string

	for _, line := range h.audit.lines(t) {
		outcomes = append(outcomes, line["outcome"].(string))
	}

	assert.ElementsMatch(t, []string{"refused_busy", "ok"}, outcomes)
}

// Cache hits do not count against the diagnose interval; new diagnoses do.
// New builds the diagnose interval from the setting (the harness replaces it otherwise).
func TestTheIntervalComesFromTheSetting(t *testing.T) {
	h := start(t, setup{limited: true})
	assert.Equal(t, rate.Every(10*time.Second), h.server.diagnose.Limit())
	assert.Equal(t, 1, h.server.diagnose.Burst())

	config := Config{Settings: settings.Settings{DiagnoseInterval: 37 * time.Second}}
	assert.Equal(t, rate.Every(37*time.Second), New(t.Context(), config, nil, nil, nil).diagnose.Limit())

	config.Settings.DiagnoseInterval = 0
	assert.Equal(t, rate.Every(10*time.Second), New(t.Context(), config, nil, nil, nil).diagnose.Limit())
}

func TestDiagnoseInterval(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.server.diagnose = rate.NewLimiter(rate.Every(time.Hour), 1)

	require.False(t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}).IsError)
	assert.True(t, structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job",
		map[string]any{"job": "job-xid"})).Session.Cached, "a cache hit is not limited")

	refused := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid", "sources": []any{"applog"}})
	assert.Equal(t, "rate_limited", errorKind(t, refused))

	status := structured[StatusOutput](t, h.call(t, "attribution_service_status", nil))
	assert.Positive(t, status.Diagnose.AvailableInSeconds)

	var outcomes, sessions, hits []any

	for _, line := range h.audit.lines(t) {
		outcomes, sessions, hits = append(outcomes, line["outcome"]), append(sessions, line["session"]),
			append(hits, line["cache_hit"])
	}

	assert.Equal(t, []any{"ok", "ok", "refused_interval"}, outcomes, "a cache hit and a refusal get audit lines too")
	assert.Equal(t, []any{false, true, false}, hits)
	assert.Equal(t, []any{"deleted", "not_created", "not_created"}, sessions)
}

func TestToolCallsAreRateLimited(t *testing.T) {
	assert.Equal(t, 10, callsPerSecond)
	assert.Equal(t, 20, callBurst)

	// The limiter New builds is the one the docs state; checked on the limiter itself, so the
	// result does not depend on how fast the calls below run.
	h := start(t, setup{noService: true})
	assert.Equal(t, rate.Limit(10), h.server.calls.Limit())
	assert.Equal(t, 20, h.server.calls.Burst())

	// The guard refuses exactly what the limiter refuses: with no refill in the test's time,
	// the burst passes and every call after it is refused.
	h.server.calls = rate.NewLimiter(rate.Every(time.Hour), callBurst)
	refused := 0

	for range callBurst + 10 {
		result := h.call(t, "attribution_list_failures", nil)
		if result.IsError {
			assert.Equal(t, "too_many_calls", errorKind(t, result))
			refused++
		}
	}

	assert.Equal(t, 10, refused, "the burst of 20 is allowed, the rest refused")

	d := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	d.server.calls = rate.NewLimiter(0, 0)

	assert.Equal(t, "too_many_calls", errorKind(t, d.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})))
	assert.Empty(t, d.fake.routes(), "a limited call never reaches the Service")

	lines := d.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "refused_rate", lines[0]["outcome"])
}

func TestCacheOffMeansNoChain(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.setup.CacheMiB = -1

	h := startScenario(t, s)
	out := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}))

	assert.Contains(t, out.Caveats, verdict.CaveatNotCached)
	assert.False(t, out.ChainAvailable)
	// The refusal must not send the model back to diagnose: that cannot make a chain.
	chain := h.call(t, "attribution_get_symptom_chain", map[string]any{"job": "job-xid"})
	assert.Equal(t, "chain_unavailable", errorKind(t, chain))
	assert.Contains(t, text(chain), "will not help")
}

// With the cache off, the chain says so before any diagnosis has run: there is nothing a
// diagnosis could leave behind, so it must not send the model to run one.
func TestCacheOffChainBeforeAnyDiagnosis(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.setup.CacheMiB = -1

	chain := startScenario(t, s).call(t, "attribution_get_symptom_chain", map[string]any{"job": "job-xid"})
	assert.Equal(t, "chain_unavailable", errorKind(t, chain))
	assert.Contains(t, text(chain), "the verdict cache is off")
}

// A diagnosis too large to cache, with the cache on, leaves a chain refusal that names that
// reason, not the cache being off and not a missing diagnosis.
func TestTooLargeToCacheChain(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	h.server.cache = newCache(1, h.server.config.Now)

	out := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}))
	require.Contains(t, out.Caveats, verdict.CaveatNotCached)

	chain := h.call(t, "attribution_get_symptom_chain", map[string]any{"job": "job-xid"})
	assert.Equal(t, "chain_unavailable", errorKind(t, chain))
	assert.Contains(t, text(chain), "too large to cache")
	assert.NotContains(t, text(chain), "cache is off")
}

// After a cache hit on an older diagnosis, the chain shows that diagnosis, the one diagnose
// just returned, not the last one that ran.
func TestChainFollowsTheDiagnosisLastReturned(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))

	diagnose := func(sources []string) DiagnoseOutput {
		return structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job",
			map[string]any{"job": "job-xid", "sources": sources}))
	}

	both := diagnose([]string{"applog", "syslog"})
	require.False(t, both.Session.Cached)
	require.False(t, diagnose([]string{"applog"}).Session.Cached)

	again := diagnose([]string{"applog", "syslog"})
	require.True(t, again.Session.Cached)
	require.True(t, again.ChainAvailable)

	chain := structured[ChainOutput](t, h.call(t, "attribution_get_symptom_chain", map[string]any{"job": "job-xid"}))
	assert.Equal(t, again.Sources, chain.Sources, "chain_available promised this diagnosis's graph")
	assert.Equal(t, again.DiagnosedAt, chain.DiagnosedAt)

	listed := structured[ListJobsOutput](t, h.call(t, "attribution_list_jobs", nil))
	require.NotEmpty(t, listed.Jobs)
}

// A file that changes between two diagnoses is a cache miss; the same files are a hit.
func TestCacheKeyFollowsTheFiles(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))

	require.False(t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}).IsError)

	// The same size and different bytes: only the hash can tell the files apart.
	path := filepath.Join(h.dir, "applog", "job-xid", "application.log")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	after := bytes.Replace(before, []byte("2.31"), []byte("2.32"), 1)
	require.NotEqual(t, before, after)
	require.Len(t, after, len(before))
	require.NoError(t, os.WriteFile(path, after, 0o644))

	again := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}))
	assert.False(t, again.Session.Cached)
	assert.True(t, again.Session.Opened)

	require.NoError(t, os.WriteFile(path, before, 0o644))
	assert.True(t, structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job",
		map[string]any{"job": "job-xid"})).Session.Cached, "the first files again are a hit")
}

func TestShutdownCancelsDiagnose(t *testing.T) {
	sc := scenarioByName(t, "xid-79-host-log")

	contexts, err := os.ReadFile(filepath.Join(sc.dir, "contexts.json"))
	require.NoError(t, err)

	// A 1 s cancel grace and a 3 s shutdown grace, both under the 10 s request timeout: a
	// handler that follows the shutdown ends cancelled after about 3 s; one that ignores it
	// waits out the request timeout and ends not_responding.
	h := start(t, setup{
		script: sc.script, from: filepath.Join(sc.dir, "logs"), cancelGrace: time.Second, shutdownGrace: 3 * time.Second,
		files: map[string]string{"contexts.json": string(contexts)},
	})
	h.fake.setBlock()

	done := make(chan *mcp.CallToolResult)

	go func() { done <- h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}) }()

	<-h.fake.entered
	stopped := time.Now()
	h.stop(svcclient.ErrShutdown)

	select {
	case result := <-done:
		assert.Equal(t, "cancelled", errorKind(t, result))

		elapsed := time.Since(stopped)
		assert.Greater(t, elapsed, 2*time.Second, "the shutdown grace, not the cancel grace")
		assert.Less(t, elapsed, 8*time.Second)
	case <-time.After(20 * time.Second):
		t.Fatal("the diagnosis did not follow the shutdown")
	}

	lines := h.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "failed", lines[0]["outcome"])
	assert.Equal(t, "cancelled", lines[0]["kind"])

	waitCtx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, h.server.Wait(waitCtx))

	routes := h.fake.routes()
	assert.Equal(t, "DELETE /v2/attributor/{id}", routes[len(routes)-1], "the session is still deleted")
}

// A large verdict is trimmed to 64 KiB, symptoms last first, and says so; the verdict, root,
// caveats and evidence stay whole.
func TestDiagnosisFitsTheCap(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")

	var body map[string]any
	require.NoError(t, json.Unmarshal(s.script.Attribution.Body, &body))

	symptoms := body["symptoms"].(map[string]any)
	site := symptoms["XID-79-GPU_HAS_FALLEN_OFF_THE_BUS"].([]any)[0]

	for i := range 60 {
		sites := []any{}
		for range 12 {
			sites = append(sites, site)
		}

		symptoms[strings.Repeat("Z", 290)+strconv.Itoa(100+i)] = sites
	}

	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	s.script.Attribution = reply{Body: encoded}

	h := startScenario(t, s)
	result := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid", "max_symptoms": 50})
	out := structured[DiagnoseOutput](t, result)

	assert.LessOrEqual(t, len(raw(t, result)), 64<<10)
	assert.True(t, out.SymptomsTruncated)
	assert.Equal(t, 61, out.SymptomsTotal)
	assert.Less(t, len(out.Symptoms), 50)
	require.NotNil(t, out.RootSymptom)
	assert.True(t, out.Symptoms[0].Root, "the root symptom is kept first")

	for _, symptom := range out.Symptoms[1:] {
		assert.Len(t, symptom.Sites, 8)
		assert.True(t, symptom.SitesTruncated)
	}
}

// go-sdk ends a request with the connection's read error (io.EOF when stdin closes) as the
// cause. Handlers see that as a shutdown, so the Service client gives the longer grace; a
// client's own cancel stays a cancel.
func TestConnectionLossIsAShutdown(t *testing.T) {
	s := &Server{shutdown: t.Context()}

	for cause, want := range map[error]error{
		io.EOF:                           svcclient.ErrShutdown,
		errors.New("write: broken pipe"): svcclient.ErrShutdown,
		context.Canceled:                 context.Canceled,
		context.DeadlineExceeded:         context.DeadlineExceeded,
	} {
		request, cancel := context.WithCancelCause(t.Context())
		ctx, done := s.followShutdown(request)

		cancel(cause)
		<-ctx.Done()
		assert.ErrorIs(t, context.Cause(ctx), want, "cause %v", cause)
		done()
	}

	shutdown, stop := context.WithCancelCause(t.Context())
	s = &Server{shutdown: shutdown}
	ctx, done := s.followShutdown(t.Context())

	defer done()

	stop(svcclient.ErrShutdown)
	<-ctx.Done()
	assert.ErrorIs(t, context.Cause(ctx), svcclient.ErrShutdown)
}

// A symlinked syslog/ is skipped as a whole: partial, a warning and the files_skipped caveat.
func TestASkippedSyslogDirectoryIsACaveat(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	require.NoError(t, os.Rename(filepath.Join(h.dir, "syslog"), filepath.Join(h.dir, "elsewhere")))
	require.NoError(t, os.Symlink("elsewhere", filepath.Join(h.dir, "syslog")))

	out := structured[DiagnoseOutput](t, h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"}))
	assert.True(t, out.Partial)
	assert.Contains(t, out.Caveats, verdict.CaveatFilesSkipped)
	assert.Contains(t, out.Evidence.Warnings, verdict.Warning{Resource: "syslog", Kind: "symlink"})
}

// A call the schema refuses is still limited and, for attribution_diagnose_job, still gets
// an audit line; a job that is not a valid id is not written to the log.
func TestSchemaRefusedCallsAreLimitedAndAudited(t *testing.T) {
	h := startScenario(t, scenarioByName(t, "xid-79-host-log"))
	require.Contains(t, toolNames(t, h), diagnoseToolName)

	bad := h.call(t, "attribution_diagnose_job", map[string]any{"job": "../x", "sources": []any{"etc", "applog"}})
	require.True(t, bad.IsError)
	assert.Empty(t, h.fake.routes(), "a refused call never reaches the Service")

	lines := h.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "refused_invalid", lines[0]["outcome"])
	assert.Equal(t, "(invalid)", lines[0]["job"])
	assert.Equal(t, []any{"applog"}, lines[0]["sources"])

	// No refill in the test's time, so the count does not depend on how fast calls run.
	h.server.calls = rate.NewLimiter(rate.Every(time.Hour), callBurst)
	refused := 0

	for range callBurst + 10 {
		result := h.call(t, "attribution_list_jobs", map[string]any{"page": "not a number"})
		require.True(t, result.IsError)

		if strings.HasPrefix(text(result), "too_many_calls:") {
			refused++
		}
	}

	assert.Equal(t, 10, refused, "invalid calls count against the limit too")

	ok := h.call(t, "attribution_diagnose_job", map[string]any{"job": "job-xid"})
	assert.Equal(t, "too_many_calls", errorKind(t, ok))
	assert.Equal(t, "refused_rate", h.audit.lines(t)[1]["outcome"])
}

// A client that goes away (stdin EOF on stdio) mid-diagnosis is a shutdown: the in-flight
// request gets the shutdown grace, not the cancel grace, and the session is still deleted.
func TestClientGoneIsAShutdown(t *testing.T) {
	sc := scenarioByName(t, "xid-79-host-log")

	contexts, err := os.ReadFile(filepath.Join(sc.dir, "contexts.json"))
	require.NoError(t, err)

	h := start(t, setup{
		script: sc.script, from: filepath.Join(sc.dir, "logs"), cancelGrace: time.Second, shutdownGrace: 3 * time.Second,
		files: map[string]string{"contexts.json": string(contexts)},
	})
	h.fake.setBlock()

	// A second session over this server's own stdio transport, on pipes.
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()

	serverSession, err := h.server.MCP().Connect(t.Context(),
		&StdioTransport{Reader: stdinReader, Writer: stdoutWriter, Logger: slog.New(slog.DiscardHandler)}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(),
		&mcp.IOTransport{Reader: stdoutReader, Writer: stdinWriter}, nil)
	require.NoError(t, err)

	go func() {
		_, _ = client.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "attribution_diagnose_job", Arguments: map[string]any{"job": "job-xid"},
		})
	}()

	<-h.fake.entered
	require.NoError(t, stdinWriter.Close()) // stdin EOF

	waitCtx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, h.server.Wait(waitCtx))

	lines := h.audit.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "cancelled", lines[0]["kind"])
	assert.GreaterOrEqual(t, lines[0]["duration_ms"], float64(2500), "the 3 s shutdown grace, not the 1 s cancel grace")

	routes := h.fake.routes()
	assert.Equal(t, "DELETE /v2/attributor/{id}", routes[len(routes)-1], "the session is still deleted")
}

// anyHit serves any fresh entry.
func anyHit(c *cache, key string) (*Diagnosis, bool) {
	return c.serve(key, func(*Diagnosis) bool { return true })
}

// The cache drops a diagnosis at 30 minutes and the oldest first when over its budget.
func TestCacheTTLAndBudget(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c := newCache(100, func() time.Time { return now })

	put := func(key, job string, size int64) bool {
		return c.put(key, &Diagnosis{Job: job, At: now, Size: size, View: &verdict.View{}})
	}

	require.True(t, put("a", "job-a", 40))
	require.True(t, put("b", "job-b", 40))
	require.True(t, put("c", "job-c", 40), "the oldest goes to make room")

	_, ok := anyHit(c, "a")
	assert.False(t, ok, "evicted: 120 bytes would be over the 100-byte budget")

	_, ok = anyHit(c, "b")
	assert.True(t, ok)
	assert.False(t, put("d", "job-d", 101), "a view over the whole budget is not cached")

	// A newer diagnosis of a job that could not be kept hides the older one from the chain.
	require.True(t, put("b2", "job-b", 10))
	assert.False(t, put("b3", "job-b", 101))

	_, ok, uncached := c.latest("job-b")
	assert.False(t, ok, "never an older diagnosis than the one returned")
	assert.True(t, uncached)

	_, ok = anyHit(c, "b2")
	require.True(t, ok, "a hit makes it the job's newest again")

	_, ok, _ = c.latest("job-b")
	assert.True(t, ok)

	now = now.Add(CacheTTL - time.Second)
	_, ok, _ = c.latest("job-c")
	assert.True(t, ok, "still fresh just before 30 minutes")

	now = now.Add(time.Second)
	_, ok = anyHit(c, "c")
	assert.False(t, ok, "gone at 30 minutes")

	entries, bytes := c.stats()
	assert.Zero(t, entries)
	assert.Zero(t, bytes)
}

// A Service that is not the pinned 2.0.0 is still used, and the verdict says version_skew.
func TestVersionSkewIsACaveat(t *testing.T) {
	s := scenarioByName(t, "xid-79-host-log")
	s.script.Version = "2.1.0"

	out := structured[DiagnoseOutput](t, startScenario(t, s).call(t, "attribution_diagnose_job",
		map[string]any{"job": "job-xid"}))
	assert.Contains(t, out.Caveats, verdict.CaveatVersionSkew)

	same := structured[DiagnoseOutput](t, startScenario(t, scenarioByName(t, "xid-79-host-log")).call(t,
		"attribution_diagnose_job", map[string]any{"job": "job-xid"}))
	assert.NotContains(t, same.Caveats, verdict.CaveatVersionSkew)
}
