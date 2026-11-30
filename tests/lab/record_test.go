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

//go:build lab

package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/entries"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

var record = flag.Bool("record", false, "write testdata/scenarios/corpus-*/ from the real lab Service (make lab-record)")

// The corpus jobs recorded as scenarios: the four representative jobs, plus 0069 (a pair-only
// root symptom with bad_pairs) and 0079 (blame through a responsible_node= marker only).
var recordedJobs = []string{
	"workload-0001", "workload-0004", "workload-0010", "workload-0100", "workload-0069", "workload-0079",
}

// TestRecordCorpusScenarios runs each job through the core packages against the real lab
// Service and writes the Service's answers, in sending order, as a scenario the unit tests
// replay with the fake Service. Observation IDs are not stable across Service restarts, so
// the recording keeps the ones this run got, and the verdict that cites them.
func TestRecordCorpusScenarios(t *testing.T) {
	if !*record {
		t.Skip("run with -record (make lab-record)")
	}

	port, err := strconv.Atoi(os.Getenv("LAB_PORT"))
	require.NoError(t, err, "set LAB_PORT to the lab Service's port")

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	copyTree(t, "../../testdata/lab/sample-data/applog", filepath.Join(dir, "applog"))
	copyTree(t, "../../testdata/lab/sample-data/syslog", filepath.Join(dir, "syslog"))

	rowsRaw, err := os.ReadFile("../../testdata/goldens/corpus-rows.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, logroot.ContextsFile), rowsRaw, 0o644))

	var rows []map[string]any
	require.NoError(t, json.Unmarshal(rowsRaw, &rows))

	byID := map[string]map[string]any{}
	for _, row := range rows {
		byID[row["id"].(string)] = row
	}

	root, err := logroot.Open(dir, logroot.Options{MaxFileBytes: 8 << 20, MaxJobBytes: 64 << 20})
	require.NoError(t, err)

	defer func() { _ = root.Close() }()

	client, err := svcclient.New(svcclient.Config{
		Host: "127.0.0.1", Port: port, RequestTimeout: 60 * time.Second, CallTimeout: 300 * time.Second,
		UserAgent: "nvidia-attribution-mcp/lab-record",
	})
	require.NoError(t, err)

	index, _ := root.Index()

	for _, job := range recordedJobs {
		row, ok := index.Job(job)
		require.True(t, ok, job)

		inv := root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})
		root.Hash(inv)

		info, err := wire.Encode(entries.Info(row, entries.Agent("lab-record")))
		require.NoError(t, err)

		connector := entries.NewConnector(root, inv)
		out, err := client.Diagnose(context.Background(), svcclient.Plan{Info: info, Next: connector.Next})
		require.NoError(t, err, job)
		require.Equal(t, svcclient.SessionDeleted, out.Session, job)

		type observation struct {
			Dropped  map[string]int64 `json:"dropped,omitempty"`
			ID       *int64           `json:"id,omitempty"`
			Accepted *int64           `json:"accepted,omitempty"`
			Status   int              `json:"status"`
		}

		var observations []observation

		for _, o := range out.Observations {
			accepted := o.Accepted
			item := observation{Status: o.Status, ID: o.ObservationID, Accepted: &accepted}

			if len(o.Dropped) > 0 {
				item.Dropped = o.Dropped
			}

			observations = append(observations, item)
		}

		script := map[string]any{
			"version":      out.Version,
			"observations": observations,
			"attribution":  map[string]json.RawMessage{"body": out.Attribution},
		}

		scenario := filepath.Join("../../testdata/scenarios", "corpus-"+job)
		require.NoError(t, os.MkdirAll(scenario, 0o755))

		writeJSON(t, filepath.Join(scenario, "service.json"), script)
		writeJSON(t, filepath.Join(scenario, logroot.ContextsFile), []any{byID[job]})
		writeJSON(t, filepath.Join(scenario, "setup.json"), map[string]bool{"corpus_logs": true})
		writeJSON(t, filepath.Join(scenario, "calls.json"), []map[string]any{
			{"tool": "attribution_diagnose_job", "arguments": map[string]any{"job": job}},
			{"tool": "attribution_get_symptom_chain", "arguments": map[string]any{"job": job}},
		})

		t.Logf("%s: %d observations, %d bytes of verdict", job, len(observations), len(out.Attribution))
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()

	var buffer bytes.Buffer

	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	require.NoError(t, encoder.Encode(v))
	require.NoError(t, os.WriteFile(path, buffer.Bytes(), 0o644))
}
