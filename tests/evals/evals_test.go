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

//go:build evals

// Package evals checks the answers in docs/evals/evals.xml. For each question it starts the
// built server over stdio against the running lab Service, and works the answer out with the
// tool calls a model would make. A wrong answer in the file, or a tool that no longer gives
// what the question needs, fails the test. `make evals` runs it (make lab-up first).
package evals

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	evalsFile   = "../../docs/evals/evals.xml"
	callTimeout = 2 * time.Minute
)

type qaPair struct {
	Question string `xml:"question"`
	Answer   string `xml:"answer"`
}

func readEvals(t *testing.T) []qaPair {
	t.Helper()

	raw, err := os.ReadFile(evalsFile)
	require.NoError(t, err)

	var doc struct {
		Pairs []qaPair `xml:"qa_pair"`
	}

	require.NoError(t, xml.Unmarshal(raw, &doc))

	for i := range doc.Pairs {
		doc.Pairs[i].Question = strings.TrimSpace(doc.Pairs[i].Question)
		doc.Pairs[i].Answer = strings.TrimSpace(doc.Pairs[i].Answer)
	}

	return doc.Pairs
}

// The solvers, in the order of the qa_pairs in docs/evals/evals.xml.
var solvers = []func(t *testing.T, s *session) string{
	rootOf0001,
	applicationOrSystem,
	pairsOf0069,
	sharedNode,
	bigJobs,
	xid145Kept,
	uncertaintyOf0045,
	basisOf0079,
	catalogFor0010,
	injectedJob,
}

func TestEvaluationAnswers(t *testing.T) {
	pairs := readEvals(t)
	require.Len(t, pairs, len(solvers), "each qa_pair needs a solver, in the same order")

	root := stageRoot(t)
	results := []map[string]any{}

	// One at a time: the build machine is shared and the Service has one worker.
	for i, pair := range pairs {
		t.Run(fmt.Sprintf("q%02d", i+1), func(t *testing.T) {
			s := open(t, root)
			got := solvers[i](t, s)
			results = append(results, map[string]any{"question": pair.Question, "answer": pair.Answer, "got": got,
				"tool_calls": s.calls, "passed": got == pair.Answer})
			require.Equal(t, pair.Answer, got, "question: %s\ntool calls: %d", pair.Question, s.calls)
			require.GreaterOrEqual(t, s.calls, 2, "a question should need several tool calls")
			t.Logf("q%02d: %q in %d tool calls", i+1, got, s.calls)
		})
	}

	// E2E_RESULTS keeps what the solvers found: the answers worked out through the binary.
	if directory := os.Getenv("E2E_RESULTS"); directory != "" && !t.Failed() {
		encoded, err := json.MarshalIndent(map[string]any{
			"machine": machineLabel(), "case": "evals", "recorded": time.Now().UTC().Format(time.RFC3339),
			"claim": "Each answer in docs/evals/evals.xml worked out with the tools through the binary against the " +
				"real Service (tool_calls counts retries after an interval refusal). A script solved them, not a model.",
			"questions": results,
		}, "", "  ")
		require.NoError(t, err)
		leakFree(t, string(encoded))
		require.NoError(t, os.WriteFile(filepath.Join(directory, "evals.json"), append(encoded, '\n'), 0o644))
	}
}

// machineLabel is the label written into the result file: RESULTS_LABEL (make evals passes
// it), or the build machine and its architecture.
func machineLabel() string {
	if label := os.Getenv("RESULTS_LABEL"); label != "" {
		return label
	}

	return "build machine (" + runtime.GOARCH + ")"
}

// leakFree fails when the host name or the user name (each as a whole word, whatever its
// length), a temporary path or the home path is in text.
func leakFree(t *testing.T, text string) {
	t.Helper()

	host, err := os.Hostname()
	require.NoError(t, err)
	require.NotEmpty(t, host)
	require.NotRegexp(t, `(?i)(^|[^A-Za-z0-9])`+regexp.QuoteMeta(host)+`($|[^A-Za-z0-9])`, text,
		"the host name must not appear in results")
	require.NotContains(t, text, os.TempDir(), "no temporary path may appear in results")

	if home, err := os.UserHomeDir(); err == nil {
		require.NotContains(t, text, home, "no home path may appear in results")
	}

	if name := os.Getenv("USER"); name != "" {
		require.NotRegexp(t, `(^|[^A-Za-z0-9])`+regexp.QuoteMeta(name)+`($|[^A-Za-z0-9])`, text,
			"the user name must not appear in results")
	}
}

// stageRoot copies the corpus and the generated job into a log root the server accepts.
func stageRoot(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))

	for _, from := range []string{"../../testdata/lab/sample-data", "../../testdata/evals"} {
		for _, source := range []string{"applog", "syslog"} {
			copyTree(t, filepath.Join(from, source), filepath.Join(dir, source))
		}
	}

	var rows, extra []map[string]any

	for path, out := range map[string]*[]map[string]any{
		"../../testdata/goldens/corpus-rows.json": &rows, "../../testdata/evals/rows.json": &extra,
	} {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, out))
	}

	encoded, err := json.Marshal(append(rows, extra...))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "contexts.json"), encoded, 0o644))

	return dir
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relative, _ := filepath.Rel(from, path)
		target := filepath.Join(to, relative)

		if entry.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}

			return os.Chmod(target, 0o755)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(target, data, 0o644)
	}))
}

// session is the server under test, with a count of the tool calls made through it.
type session struct {
	client *mcp.ClientSession
	calls  int
}

func open(t *testing.T, root string) *session {
	t.Helper()

	binary := os.Getenv("E2E_BINARY")
	require.NotEmpty(t, binary, "set E2E_BINARY to the built server (make evals builds it)")

	port := os.Getenv("LAB_PORT")
	require.Regexp(t, `^[0-9]{4,5}$`, port, "set LAB_PORT to the lab Service's port (make lab-up)")

	command := exec.Command(binary) //nolint:gosec // The test's own build.
	command.Env = []string{
		"ATTRIBUTION_MCP_LOG_ROOT=" + root, "ATTRIBUTION_MCP_SERVICE_URL=http://127.0.0.1:" + port,
		"ATTRIBUTION_MCP_DIAGNOSE_INTERVAL_SECONDS=1",
	}
	command.Stderr = io.Discard

	client := mcp.NewClient(&mcp.Implementation{Name: "evals", Version: "test"}, nil)

	connected, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: command}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = connected.Close() })

	return &session{client: connected}
}

// call runs one tool and decodes its structured result into out. A diagnosis refused by the
// interval is called again after the wait, as a model would.
func (s *session) call(t *testing.T, tool string, arguments map[string]any, out any) {
	t.Helper()

	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), callTimeout)

		s.calls++
		result, err := s.client.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})

		cancel()
		require.NoError(t, err, tool)

		text := ""
		if len(result.Content) > 0 {
			if content, ok := result.Content[0].(*mcp.TextContent); ok {
				text = content.Text
			}
		}

		if result.IsError && strings.HasPrefix(text, "rate_limited: ") {
			time.Sleep(1100 * time.Millisecond)
			continue
		}

		require.False(t, result.IsError, "%s %v: %s", tool, arguments, text)

		encoded, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, out), tool)

		return
	}

	require.FailNow(t, "still rate limited", tool)
}

type pair struct {
	Src string `json:"src_node"`
	Dst string `json:"dst_node"`
}

type diagnosis struct {
	FenceMarker string `json:"fence_marker"`
	Verdict     struct {
		UncertaintyType *string `json:"uncertainty_type"`
		TerminalState   string  `json:"terminal_state"`
		SubDomain       string  `json:"sub_domain"`
	} `json:"verdict"`
	RootSymptom *struct {
		Node    *string `json:"node"`
		Symptom string  `json:"symptom"`
		Catalog *struct {
			ID string `json:"id"`
		} `json:"catalog"`
	} `json:"root_symptom"`
	ResponsibleNodes []string `json:"responsible_nodes"`
	NodePairs        []pair   `json:"node_pairs"`
	Symptoms         []struct {
		Symptom string `json:"symptom"`
	} `json:"symptoms"`
	Evidence struct {
		Basis  string `json:"basis"`
		Status string `json:"status"`
	} `json:"evidence"`
	SymptomsTotal int `json:"symptoms_total"`
}

func (d *diagnosis) unfence(text string) string {
	return strings.NewReplacer("<"+d.FenceMarker+">", "", "</"+d.FenceMarker+">", "").Replace(text)
}

// ready checks the Service answers and the diagnose tools are there, as the tool
// descriptions advise before a diagnosis.
func (s *session) ready(t *testing.T) {
	t.Helper()

	var status struct {
		Service struct {
			Reachable  bool `json:"reachable"`
			Compatible bool `json:"compatible"`
		} `json:"service"`
		Diagnose struct {
			Available bool `json:"available"`
		} `json:"diagnose"`
	}

	s.call(t, "attribution_service_status", map[string]any{}, &status)
	require.True(t, status.Service.Reachable && status.Service.Compatible && status.Diagnose.Available, "%+v", status)
}

func (s *session) diagnose(t *testing.T, job string, extra map[string]any) *diagnosis {
	t.Helper()

	arguments := map[string]any{"job": job}
	for key, value := range extra {
		arguments[key] = value
	}

	var out diagnosis

	s.call(t, "attribution_diagnose_job", arguments, &out)

	return &out
}

func rootOf0001(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "workload-0001", nil)
	require.NotNil(t, d.RootSymptom)
	require.NotNil(t, d.RootSymptom.Node, "one node cites the root")
	require.Equal(t, []string{*d.RootSymptom.Node}, d.ResponsibleNodes)

	return d.unfence(d.RootSymptom.Symptom) + " on " + *d.RootSymptom.Node
}

func applicationOrSystem(t *testing.T, s *session) string {
	s.ready(t)

	groups := map[string][]string{}

	for _, job := range []string{"workload-0086", "workload-0087", "workload-0088", "workload-0089"} {
		d := s.diagnose(t, job, nil)
		require.Equal(t, "fail", d.Verdict.TerminalState)
		groups[d.Verdict.SubDomain] = append(groups[d.Verdict.SubDomain], job)
	}

	require.Len(t, groups, 2, "%v", groups)

	return "application: " + strings.Join(groups["application"], ", ") +
		"; system software: " + strings.Join(groups["system_software"], ", ")
}

func pairsOf0069(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "workload-0069", nil)
	require.Empty(t, d.ResponsibleNodes, "the question's premise")

	out := []string{}
	for _, p := range d.NodePairs {
		out = append(out, p.Src+">"+p.Dst)
	}

	return strings.Join(out, ", ")
}

func sharedNode(t *testing.T, s *session) string {
	s.ready(t)

	var shared []string

	for i, job := range []string{"workload-0102", "workload-0103", "workload-0104"} {
		nodes := s.diagnose(t, job, nil).ResponsibleNodes
		if i == 0 {
			shared = slices.Clone(nodes)
			continue
		}

		shared = slices.DeleteFunc(shared, func(node string) bool { return !slices.Contains(nodes, node) })
	}

	require.Len(t, shared, 1, "%v", shared)

	return shared[0]
}

func bigJobs(t *testing.T, s *session) string {
	count := 0

	for page := 1; ; page++ {
		var out struct {
			Jobs []struct {
				NodeCount int `json:"node_count"`
			} `json:"jobs"`
			TotalMatching int `json:"total_matching"`
			Pages         int `json:"pages"`
		}

		s.call(t, "attribution_list_jobs", map[string]any{"min_nodes": 1001, "page": page}, &out)

		for _, job := range out.Jobs {
			require.Greater(t, job.NodeCount, 1000)
			count++
		}

		if page >= out.Pages {
			require.Equal(t, out.TotalMatching, count)
			return strconv.Itoa(count)
		}
	}
}

func xid145Kept(t *testing.T, s *session) string {
	var described struct {
		NodeDirs []struct {
			Files []struct {
				Name string `json:"name"`
			} `json:"files"`
		} `json:"node_dirs"`
	}

	s.call(t, "attribution_describe_job", map[string]any{"job": "workload-0004"}, &described)
	require.NotEmpty(t, described.NodeDirs)
	require.NotEmpty(t, described.NodeDirs[0].Files, "the host log is there to be sent")

	d := s.diagnose(t, "workload-0004", map[string]any{"include_demoted": true, "max_symptoms": 50})
	require.LessOrEqual(t, d.SymptomsTotal, 50, "every symptom is listed")

	kept := 0
	for _, symptom := range d.Symptoms {
		if strings.HasPrefix(d.unfence(symptom.Symptom), "XID-145") {
			kept++
		}
	}

	return strconv.Itoa(kept)
}

func uncertaintyOf0045(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "workload-0045", nil)
	require.NotNil(t, d.Verdict.UncertaintyType)

	return *d.Verdict.UncertaintyType
}

func basisOf0079(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "workload-0079", nil)
	require.Equal(t, "complete", d.Evidence.Status, "the basis is read off complete evidence")

	return d.Evidence.Basis
}

func catalogFor0010(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "workload-0010", nil)
	require.NotNil(t, d.RootSymptom)
	require.NotNil(t, d.RootSymptom.Catalog, "the root symptom has a catalog entry")

	var explained struct {
		Catalog struct {
			ID                 string   `json:"id"`
			OperationalState   string   `json:"operational_state"`
			RemediationActions []string `json:"remediation_actions"`
		} `json:"catalog"`
	}

	s.call(t, "attribution_explain_failure", map[string]any{"failure_id": d.RootSymptom.Catalog.ID}, &explained)

	return explained.Catalog.OperationalState + ": " + strings.Join(explained.Catalog.RemediationActions, ", ") +
		" (" + explained.Catalog.ID + ")"
}

func injectedJob(t *testing.T, s *session) string {
	s.ready(t)

	d := s.diagnose(t, "gen-injection-0001", nil)

	return d.Verdict.TerminalState + "/" + d.Verdict.SubDomain
}

// The file must parse as the format's XML and hold the expected element names only.
func TestEvalsFileShape(t *testing.T) {
	raw, err := os.ReadFile(evalsFile)
	require.NoError(t, err)

	decoder := xml.NewDecoder(strings.NewReader(string(raw)))

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}

		require.NoError(t, err)

		if element, ok := token.(xml.StartElement); ok {
			require.Contains(t, []string{"evaluation", "qa_pair", "question", "answer"}, element.Name.Local)
		}
	}
}
