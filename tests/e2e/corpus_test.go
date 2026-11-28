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

//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manifestJob is one job of upstream's sample-jobs.json, the oracle upstream's own e2e
// checks the Blueprint against.
type manifestJob struct {
	ID                string   `json:"id"`
	ExpectedOutcome   string   `json:"expected_outcome"`
	RootCauseSymptom  string   `json:"root_cause_symptom"`
	State             string   `json:"state"`
	EvidenceSource    string   `json:"evidence_source"`
	EvidenceMarker    string   `json:"evidence_marker"`
	EvidencePath      string   `json:"evidence_path"`
	ExpectedBadPairs  *string  `json:"expected_bad_pairs"`
	Nodes             []string `json:"nodes"`
	ResponsibleNodes  []string `json:"responsible_nodes"`
	DiscardedPrefixes []string `json:"discarded_symptom_prefixes"`
}

type manifest struct {
	Constraints struct {
		AssertionWorkloads []string `json:"responsible_node_assertion_workloads"`
		RepeatOffenderNode string   `json:"repeat_offender_node"`
	} `json:"constraints"`
	Jobs []manifestJob `json:"jobs"`
}

func readManifest(t *testing.T) manifest {
	t.Helper()

	raw, err := os.ReadFile(manifestRel)
	require.NoError(t, err)

	var m manifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Len(t, m.Jobs, 118)

	return m
}

type fileRef struct {
	Node      *string `json:"node"`
	NodeIndex *int    `json:"node_index"`
	Source    string  `json:"source"`
	File      string  `json:"file"`
	FileIndex int     `json:"file_index"`
	Line      int     `json:"line"`
}

type pair struct {
	Src string `json:"src_node"`
	Dst string `json:"dst_node"`
}

// diagnosis is the part of attribution_diagnose_job's result the checks read.
type diagnosis struct {
	Job         string `json:"job"`
	FenceMarker string `json:"fence_marker"`
	Verdict     struct {
		UncertaintyType    *string  `json:"uncertainty_type"`
		AttributionOutcome string   `json:"attribution_outcome"`
		TerminalState      string   `json:"terminal_state"`
		SubDomain          string   `json:"sub_domain"`
		FailureDomains     []string `json:"failure_domains"`
	} `json:"verdict"`
	RootSymptom *struct {
		Node    *string  `json:"node"`
		FileRef *fileRef `json:"file_ref"`
		Catalog *struct {
			ID                 string   `json:"id"`
			OperationalState   string   `json:"operational_state"`
			RemediationActions []string `json:"remediation_actions"`
		} `json:"catalog"`
		Symptom string `json:"symptom"`
		Source  string `json:"source"`
	} `json:"root_symptom"`
	ResponsibleNodes []string `json:"responsible_nodes"`
	LogTextNodeHints []string `json:"log_text_node_hints"`
	NodePairs        []pair   `json:"node_pairs"`
	Symptoms         []struct {
		Symptom string `json:"symptom"`
		Root    bool   `json:"root"`
	} `json:"symptoms"`
	Caveats  []string `json:"caveats"`
	Evidence struct {
		Status   string `json:"status"`
		Basis    string `json:"basis"`
		Warnings []struct {
			Resource string `json:"resource"`
			Kind     string `json:"kind"`
		} `json:"warnings"`
	} `json:"evidence"`
	Session struct {
		Deleted string `json:"deleted"`
		Opened  bool   `json:"opened"`
		Cached  bool   `json:"cached"`
	} `json:"session"`
	SymptomsTotal  int  `json:"symptoms_total"`
	Partial        bool `json:"partial"`
	ChainAvailable bool `json:"chain_available"`
}

func (d *diagnosis) rootName() string {
	if d.RootSymptom == nil {
		return ""
	}

	return unfence(d.RootSymptom.Symptom, d.FenceMarker)
}

// filePath is the log-root path a file_ref names (job_id equals id in the corpus).
func (r *fileRef) filePath(job string) string {
	if r.Source == "syslog" && r.Node != nil {
		return filepath.Join("syslog", job, *r.Node, r.File)
	}

	return filepath.Join(r.Source, job, r.File)
}

var badPair = regexp.MustCompile(`\{'src_node': '([^']+)', 'dst_node': '([^']+)'\}`)

// parsePairs reads the manifest's expected_bad_pairs string, the repr upstream's
// collectors.bad_pairs carries at the pin.
func parsePairs(text string) []pair {
	out := []pair{}
	for _, m := range badPair.FindAllStringSubmatch(text, -1) {
		out = append(out, pair{Src: m[1], Dst: m[2]})
	}

	return out
}

// rootMatch compares the Service's root symptom with the manifest's: equal, or, for the
// XID-31 jobs only, the manifest names the leading part ("XID-31" for "XID-31-MMU_ERR_FLT").
func rootMatch(service, manifest string) string {
	switch {
	case service == manifest:
		return "equal"
	case manifest == "XID-31" && strings.HasPrefix(service, manifest+"-"):
		return "manifest_is_prefix"
	}

	return "different"
}

// otherRootLines are the jobs whose root the Service cites on a line of the evidence file
// that does not hold evidence_marker, each with the text that line must hold instead. For
// 0046-0048 the Service cites the RuntimeError line after the marker line; for 0067 and 0068
// another of the job's eight "Lost connection to GPU" lines, which one changing between
// Service restarts (docs/build-log.md, step 4).
var otherRootLines = map[string]string{
	"workload-0046": "CUDA error: an illegal memory access was encountered",
	"workload-0047": "CUDA error: an illegal memory access was encountered",
	"workload-0048": "CUDA error: an illegal memory access was encountered",
	"workload-0067": "nv-fabricmanager: Lost connection to GPU on nodeId 1, systemGuid 0xaaa, gpuGUID ",
	"workload-0068": "nv-fabricmanager: Lost connection to GPU on nodeId 1, systemGuid 0xaaa, gpuGUID ",
}

// noRefRoots are the jobs whose root the Service builds from the scheduler state
// (slurm_info), so no file line exists.
var noRefRoots = []string{"workload-0065", "workload-0066", "workload-0101", "workload-0111"}

// fileLines are the lines of a staged evidence file, split on "\n" as the applog connector
// splits them (the corpus syslog files have no "\r").
func fileLines(t *testing.T, root, relative string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(root, relative))
	require.NoError(t, err)
	require.NotContains(t, string(data), "\r", relative)

	return strings.Split(string(data), "\n")
}

// markerLine is the first 1-based line of the staged evidence file that holds the manifest's
// marker, or 0.
func markerLine(t *testing.T, root, relative, marker string) int {
	t.Helper()

	for i, line := range fileLines(t, root, relative) {
		if strings.Contains(line, marker) {
			return i + 1
		}
	}

	return 0
}

// rootRef says what the root's file_ref points at: "marker_in_line" (the cited line holds
// evidence_marker), "named_other_line" (one of otherRootLines, and the line holds its text),
// "no_file_ref", "other_file", or "wrong_line" (anything else).
func rootRef(t *testing.T, root string, job manifestJob, r *corpusRow) string {
	t.Helper()

	switch {
	case r.RootFile == "":
		return "no_file_ref"
	case r.RootFile != r.ExpectedFile:
		return "other_file"
	}

	lines := fileLines(t, root, r.RootFile)
	if r.RootLine < 1 || r.RootLine > len(lines) {
		return "wrong_line"
	}

	text := lines[r.RootLine-1]

	switch other, named := otherRootLines[job.ID]; {
	case strings.Contains(text, job.EvidenceMarker):
		return "marker_in_line"
	case named && strings.Contains(text, other):
		return "named_other_line"
	}

	return "wrong_line"
}

// onlyInHints and outsideJob are the jobs whose responsible nodes differ from the manifest's.
// Upstream puts the node a tenant wrote as responsible_node= in the log text among the
// responsible nodes; this server keeps it apart in log_text_node_hints (owner decision 4).
// For 0073 and 0074 the Service names 127.0.0.1, from the NCCL line, which is not a job node
// and is dropped with node_outside_job.
var (
	onlyInHints = []string{"workload-0043", "workload-0044", "workload-0079", "workload-0080"}
	outsideJob  = []string{"workload-0073", "workload-0074"}
)

// labImage names the lab Service image and its ID, when LAB_IMAGE is set.
func labImage(t *testing.T) map[string]any {
	t.Helper()

	image := os.Getenv("LAB_IMAGE")
	if image == "" {
		return nil
	}

	//nolint:gosec // The lab's own image name.
	id, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", image).Output()
	require.NoError(t, err)

	return map[string]any{"name": image, "id": strings.TrimSpace(string(id)),
		"note": "built locally from the SHA-verified upstream tree by lab/service/build.sh; never published"}
}

func union(a, b []string) []string {
	out := append(append([]string{}, a...), b...)
	sort.Strings(out)

	return slices.Compact(out)
}

// corpusRow is what the result file keeps of one corpus job.
type corpusRow struct {
	Job                      string   `json:"job"`
	ExpectedOutcome          string   `json:"expected_outcome"`
	Outcome                  string   `json:"attribution_outcome"`
	TerminalState            string   `json:"terminal_state"`
	SubDomain                string   `json:"sub_domain"`
	ExpectedRoot             string   `json:"expected_root_symptom"`
	Root                     string   `json:"root_symptom"`
	RootMatch                string   `json:"root_symptom_match"`
	RootSource               string   `json:"root_source"`
	RootFile                 string   `json:"root_file"`
	ExpectedFile             string   `json:"expected_evidence_path"`
	RootRef                  string   `json:"root_file_ref_match"`
	RootLine                 int      `json:"root_line"`
	MarkerLine               int      `json:"evidence_marker_line"`
	ManifestResponsibleNodes []string `json:"manifest_responsible_nodes"`
	ResponsibleNodes         []string `json:"responsible_nodes"`
	LogTextNodeHints         []string `json:"log_text_node_hints"`
	NodePairs                []pair   `json:"node_pairs"`
	EvidenceStatus           string   `json:"evidence_status"`
	EvidenceBasis            string   `json:"evidence_basis"`
	Caveats                  []string `json:"caveats"`
	Session                  string   `json:"session"`
	SymptomsTotal            int      `json:"symptoms_total"`
	DurationMS               int64    `json:"duration_ms"`
}

// Every corpus job diagnosed once through the binary against the real Service, cache off,
// one a second, and checked against upstream's own oracle (as .ci/run-end-to-end-tests.sh
// does for the Blueprint) and then against this server's own additional claims.
func TestCorpusAgainstUpstreamsOracle(t *testing.T) {
	m := readManifest(t)
	root := stageRoot(t, true)
	started := time.Now()
	before := readMetrics(t)

	// docker-proxy (uid 0) holds the lab's published port; see docs/test-results.
	ownerUID := os.Getenv("E2E_SERVICE_UID")
	if ownerUID == "" {
		ownerUID = "0"
	}

	var stderr safeBuffer

	command := serverCommand(t, root, withService(t, map[string]string{
		"ATTRIBUTION_MCP_CACHE_MIB": "0", "ATTRIBUTION_MCP_SERVICE_UID": ownerUID,
	}))
	command.Stderr = &stderr
	session := connect(t, command)

	status, _ := call(t, session, "attribution_service_status", nil)
	statusOut := asMap(t, status)
	service := statusOut["service"].(map[string]any)
	require.Equal(t, true, service["reachable"], "%v", service)
	require.Equal(t, "2.0.0", service["version"])
	require.Equal(t, "passed", service["owner_check"])
	require.InDelta(t, 118, statusOut["log_root"].(map[string]any)["valid_jobs"], 0)

	// The job list, through list_jobs, must be the manifest's.
	listed := []string{}

	for page := 1; ; page++ {
		result, _ := call(t, session, "attribution_list_jobs", map[string]any{"page": page})

		var out struct {
			Jobs []struct {
				Job string `json:"job"`
			} `json:"jobs"`
			Pages int `json:"pages"`
		}

		decode(t, result, &out)

		for _, job := range out.Jobs {
			listed = append(listed, job.Job)
		}

		if page >= out.Pages {
			break
		}
	}

	ids := []string{}
	for _, job := range m.Jobs {
		ids = append(ids, job.ID)
	}

	require.Equal(t, ids, listed)

	rows := []corpusRow{}
	views := map[string]*diagnosis{}
	full := map[string]map[string]any{}
	var last time.Time

	for _, job := range m.Jobs {
		// One new diagnosis a second is this run's interval; wait it out rather than be refused.
		if wait := time.Second + 50*time.Millisecond - time.Since(last); wait > 0 {
			time.Sleep(wait)
		}

		last = time.Now()
		arguments := map[string]any{"job": job.ID, "max_symptoms": 50}
		result, took := call(t, session, "attribution_diagnose_job", arguments)
		require.False(t, result.IsError, "%s: %s", job.ID, message(result))

		var d diagnosis
		decode(t, result, &d)
		views[job.ID] = &d

		switch job.ID {
		case "workload-0001", "workload-0004", "workload-0069", "workload-0079", "workload-0101":
			full[job.ID] = record(t, "attribution_diagnose_job", arguments, result, took)
		}

		r := corpusRow{
			Job: job.ID, ExpectedOutcome: job.ExpectedOutcome, Outcome: d.Verdict.AttributionOutcome,
			TerminalState: d.Verdict.TerminalState, SubDomain: d.Verdict.SubDomain,
			ExpectedRoot: job.RootCauseSymptom, Root: d.rootName(),
			ExpectedFile:             strings.TrimPrefix(job.EvidencePath, "docs/sample-data/static/"),
			ManifestResponsibleNodes: job.ResponsibleNodes, ResponsibleNodes: d.ResponsibleNodes,
			LogTextNodeHints: d.LogTextNodeHints, NodePairs: d.NodePairs, EvidenceStatus: d.Evidence.Status,
			EvidenceBasis: d.Evidence.Basis, Caveats: d.Caveats, Session: d.Session.Deleted,
			SymptomsTotal: d.SymptomsTotal, DurationMS: took.Milliseconds(),
		}

		r.RootMatch = rootMatch(r.Root, job.RootCauseSymptom)
		r.MarkerLine = markerLine(t, root, r.ExpectedFile, job.EvidenceMarker)

		if d.RootSymptom != nil {
			r.RootSource = d.RootSymptom.Source

			if ref := d.RootSymptom.FileRef; ref != nil {
				r.RootFile, r.RootLine = ref.filePath(job.ID), ref.Line
			}
		}

		r.RootRef = rootRef(t, root, job, &r)

		rows = append(rows, r)
		t.Logf("%s: %s, root %q, %d ms", job.ID, r.Outcome, r.Root, r.DurationMS)
	}

	require.NoError(t, session.Close())

	// Upstream's oracle, check for check.
	oracle := map[string]any{}
	outcomes := map[string]int{}
	mismatches := []string{}
	withNodes := 0

	for i, job := range m.Jobs {
		r := rows[i]
		outcomes[r.Outcome]++

		if r.Outcome != job.ExpectedOutcome {
			mismatches = append(mismatches, job.ID+": "+r.Outcome+", want "+job.ExpectedOutcome)
		}

		if len(union(r.ResponsibleNodes, r.LogTextNodeHints)) > 0 {
			withNodes++
		}
	}

	assert.Empty(t, mismatches, "outcomes")
	assert.Equal(t, map[string]int{
		"Fail InfraHW": 70, "Fail MultiCategory": 27, "Fail InfraSW": 14, "Fail User": 5, "Fail Undetermined": 2,
	}, outcomes)
	oracle["outcomes"] = map[string]any{"counts": outcomes, "mismatches": mismatches, "jobs": len(rows)}

	// Upstream's responsible nodes are the bad node sites plus the responsible_node= marker in
	// the log text. This server keeps the two apart (owner decision 4), so upstream's value is
	// their union; responsible_nodes alone is compared below, under this server's claims.
	nodeChecks := []map[string]any{}

	for _, id := range m.Constraints.AssertionWorkloads {
		job := m.Jobs[slices.IndexFunc(m.Jobs, func(j manifestJob) bool { return j.ID == id })]
		d := views[id]
		got := union(d.ResponsibleNodes, d.LogTextNodeHints)
		assert.Equal(t, union(job.ResponsibleNodes, nil), got, "%s responsible nodes, upstream's method", id)
		nodeChecks = append(nodeChecks, map[string]any{
			"job": id, "manifest": job.ResponsibleNodes, "responsible_nodes": d.ResponsibleNodes,
			"log_text_node_hints": d.LogTextNodeHints, "union": got, "equal": slices.Equal(union(job.ResponsibleNodes, nil), got),
		})
	}

	oracle["responsible_node_assertion_workloads"] = nodeChecks

	cascade := []map[string]any{}
	pairs := []map[string]any{}

	for _, job := range m.Jobs {
		d := views[job.ID]

		for _, prefix := range job.DiscardedPrefixes {
			require.LessOrEqual(t, d.SymptomsTotal, 50, "%s: every symptom must be listed to check a pruned one", job.ID)

			kept := []string{}
			for _, s := range d.Symptoms {
				if name := unfence(s.Symptom, d.FenceMarker); strings.HasPrefix(name, prefix) {
					kept = append(kept, name)
				}
			}

			assert.Empty(t, kept, "%s keeps a %s symptom", job.ID, prefix)
			cascade = append(cascade, map[string]any{"job": job.ID, "discarded_prefix": prefix, "kept": kept,
				"symptoms_listed": len(d.Symptoms), "symptoms_total": d.SymptomsTotal})
		}

		if job.ExpectedBadPairs != nil {
			want := parsePairs(*job.ExpectedBadPairs)
			require.NotEmpty(t, want)
			assert.Equal(t, want, d.NodePairs, "%s node pairs", job.ID)
			pairs = append(pairs, map[string]any{"job": job.ID, "manifest_bad_pairs": *job.ExpectedBadPairs,
				"node_pairs": d.NodePairs, "equal": slices.Equal(want, d.NodePairs)})
		}
	}

	require.NotEmpty(t, cascade)
	require.NotEmpty(t, pairs)
	oracle["discarded_symptoms"] = cascade
	oracle["bad_pairs"] = pairs

	assert.Positive(t, withNodes, "at least one run names responsible nodes")
	oracle["runs_naming_nodes"] = withNodes

	log := serviceLogSince(t, started.Add(-time.Second))
	badLines := []string{}

	for _, line := range strings.Split(log, "\n") {
		for _, bad := range []string{"500 Internal Server Error", "exceptions must derive", "IncompatibleObservation",
			"ingest_observation failed"} {
			if strings.Contains(line, bad) {
				badLines = append(badLines, bad)
			}
		}
	}

	assert.Empty(t, badLines, "the Service log has ingestion errors")
	oracle["service_log_read"] = log != ""
	oracle["service_log_errors"] = badLines

	// This server's own claims, beyond upstream's oracle.
	ours := map[string]any{}
	fileMismatch, notComplete, notDeleted := []string{}, []string{}, []string{}
	rootMatches, refMatches := map[string]int{}, map[string]int{}
	rootNotEqual, refNotMarker := []map[string]any{}, []map[string]any{}
	nodeDifferences, nodeMismatches := []map[string]any{}, []string{}
	offender := []string{}

	for i, job := range m.Jobs {
		r := rows[i]

		rootMatches[r.RootMatch]++
		refMatches[r.RootRef]++

		if r.RootMatch != "equal" {
			rootNotEqual = append(rootNotEqual, map[string]any{"job": job.ID, "manifest": job.RootCauseSymptom,
				"service": r.Root, "match": r.RootMatch})
		}

		if r.RootRef != "marker_in_line" {
			refNotMarker = append(refNotMarker, map[string]any{"job": job.ID, "match": r.RootRef,
				"root_source": r.RootSource, "root_file": r.RootFile, "root_line": r.RootLine,
				"evidence_path": r.ExpectedFile, "evidence_marker_line": r.MarkerLine})
		}

		// The root's cited line holds evidence_marker; or the job is one of otherRootLines and
		// the line holds the text named there; or the job is one of the four whose root the
		// Service built from slurm_info, with no file_ref. Anything else fails.
		refOK := false

		switch r.RootRef {
		case "marker_in_line", "named_other_line":
			refOK = r.RootSource == "applog" || r.RootSource == "syslog"
		case "no_file_ref":
			refOK = r.RootSource == "slurm_info" && slices.Contains(noRefRoots, job.ID)
		}

		if !refOK || r.RootMatch == "different" || r.MarkerLine == 0 ||
			(r.RootMatch == "manifest_is_prefix") != (job.RootCauseSymptom == "XID-31") ||
			(slices.Contains(noRefRoots, job.ID) && r.RootRef != "no_file_ref") {
			fileMismatch = append(fileMismatch, job.ID)
		}

		if r.EvidenceStatus != "complete" {
			notComplete = append(notComplete, job.ID+": "+r.EvidenceStatus)
		}

		if r.Session != "deleted" {
			notDeleted = append(notDeleted, job.ID+": "+r.Session)
		}

		// Responsible nodes equal the manifest's, except for the six jobs named above, each
		// pinned to what owner decision 4 or node_outside_job gives.
		manifestNodes := union(job.ResponsibleNodes, nil)
		nodesOK, reason := slices.Equal(manifestNodes, union(r.ResponsibleNodes, nil)), ""

		switch {
		case slices.Contains(onlyInHints, job.ID):
			reason = "only_in_log_text_node_hints"
			nodesOK = len(manifestNodes) > 0 && len(r.ResponsibleNodes) == 0 &&
				slices.Equal(manifestNodes, union(r.LogTextNodeHints, nil))
		case slices.Contains(outsideJob, job.ID):
			reason = "service_named_a_node_outside_the_job"
			nodesOK = len(manifestNodes) > 0 && len(r.ResponsibleNodes) == 0 && len(r.LogTextNodeHints) == 0 &&
				slices.Contains(r.Caveats, "node_outside_job")
		}

		if !nodesOK {
			nodeMismatches = append(nodeMismatches, job.ID)
		}

		if reason != "" || !nodesOK {
			nodeDifferences = append(nodeDifferences, map[string]any{
				"job": job.ID, "manifest": job.ResponsibleNodes, "responsible_nodes": r.ResponsibleNodes,
				"log_text_node_hints": r.LogTextNodeHints, "reason": reason, "as_pinned": nodesOK,
			})
		}

		if job.ID >= "workload-0101" && job.ID <= "workload-0120" &&
			!slices.Contains(r.ResponsibleNodes, m.Constraints.RepeatOffenderNode) {
			offender = append(offender, job.ID)
		}
	}

	assert.Empty(t, fileMismatch, "root symptom and root file_ref agree with the manifest, or are the named exceptions")
	assert.Equal(t, map[string]int{"equal": 100, "manifest_is_prefix": 18}, rootMatches, "root symptoms")
	assert.Empty(t, notComplete, "evidence complete")
	assert.Empty(t, notDeleted, "every session deleted")
	assert.Empty(t, offender, "workload-0101 to workload-0120 all name node-0101")
	assert.Empty(t, nodeMismatches, "responsible nodes equal the manifest's, or the pinned decision-4 and node_outside_job values")

	ours["root_symptom_matches"] = rootMatches
	ours["root_symptom_not_equal"] = rootNotEqual
	ours["root_file_ref_matches"] = refMatches
	ours["root_file_ref_not_on_marker_line"] = refNotMarker
	ours["unexplained"] = fileMismatch
	ours["evidence_not_complete"] = notComplete
	ours["sessions_not_deleted"] = notDeleted
	ours["repeat_offender_missing"] = offender
	ours["responsible_node_differences_from_manifest"] = nodeDifferences
	ours["responsible_node_mismatches"] = nodeMismatches

	// Leak proof: every session this run opened was deleted, seen from the Service's side.
	// The counters are read before the test's own DELETEs below, so a session the server
	// left behind shows in both checks, each on its own.
	after := readMetrics(t)
	lines := audits(t, stderr.String())
	ok := 0
	stillThere := []string{}

	for _, a := range lines {
		require.Equal(t, "ok", a.Outcome, "%+v", a)
		require.Equal(t, "deleted", a.Session, "%+v", a)
		require.NotEmpty(t, a.AttributorID)

		ok++

		if code := deleteStatus(t, a.AttributorID); code != 404 {
			stillThere = append(stillThere, a.Job)
		}
	}

	sent := 0

	for _, a := range lines {
		sent += a.Sent
	}

	assert.Equal(t, 118, ok, "one audit line per diagnosis")
	assert.Empty(t, stillThere, "a final DELETE of every audited ID answers 404")
	assert.Equal(t, 118, after.since(before, creates), "creates")
	assert.Equal(t, after.since(before, creates), after.since(before, deletes), "every 2xx create has a 2xx DELETE")
	assert.Equal(t, 118, after.since(before, attributions), "attributions")
	assert.Equal(t, sent, after.since(before, observations), "every observation sent answered 2xx")

	leak := map[string]any{
		"audit_lines_ok": ok, "final_delete_not_404": stillThere,
		"service_2xx_creates": after.since(before, creates), "service_2xx_deletes": after.since(before, deletes),
		"service_2xx_attributions": after.since(before, attributions),
		"service_2xx_observations": after.since(before, observations), "observations_sent_by_audit": sent,
	}

	var total time.Duration
	for _, r := range rows {
		total += time.Duration(r.DurationMS) * time.Millisecond
	}

	save(t, "corpus", "All 118 corpus jobs, diagnosed once each through the binary on stdio against the real "+
		"Service 2.0.0, cache off; each row is this server's answer beside the corpus manifest's.", map[string]any{
		"settings": map[string]any{"interval_seconds": 1, "cache_mib": 0, "service_uid": ownerUID, "max_symptoms": 50},
		"jobs":     rows, "diagnose_ms_total": total.Milliseconds(),
	})
	save(t, "corpus-oracle", "Upstream's own end-to-end oracle (.ci/run-end-to-end-tests.sh at the pin) applied to "+
		"this server's answers.", map[string]any{"checks": oracle})
	save(t, "corpus-ours", "This server's own claims over the same run, beyond upstream's oracle.", map[string]any{"checks": ours})
	save(t, "corpus-leaks", "Every session opened was deleted: the audit lines, a final DELETE of each ID, and the "+
		"Service's own request counters.", map[string]any{"checks": leak})

	server := statusOut["server"].(map[string]any)
	save(t, "summary", "The run these files come from.", map[string]any{
		"server_version": server["version"], "server_upstream_commit": server["upstream_commit"],
		"service_version": service["version"], "service_image": labImage(t), "service_owner_check": service["owner_check"],
		"service_uid_checked": ownerUID, "go": runtime.Version(), "goarch": runtime.GOARCH,
		"corpus_jobs": len(rows), "corpus_run_seconds": int(time.Since(started).Seconds()),
	})

	for id, saved := range full {
		save(t, "diagnose-"+id, "One full attribution_diagnose_job result from the corpus run.", saved)
	}
}
