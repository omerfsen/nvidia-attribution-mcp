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

// Package lab drives the real lab Service (make lab-up) through the core packages only:
// log root, connector and Service client, no MCP. It checks that the wire shapes this server
// builds are the ones the pinned Service accepts, on the representative corpus jobs. The
// verdicts are compared with the corpus manifest's (sample-jobs.json) expected outcome and
// root symptom.
// Run it with make lab-core. It is not the e2e suite, which goes through the binary.
package lab

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/entries"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

func copyTree(t *testing.T, from, to string) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relative, _ := filepath.Rel(from, path)
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(to, relative), 0o755)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(filepath.Join(to, relative), data, 0o644)
	}))
}

func TestRepresentativeJobsThroughTheRealService(t *testing.T) {
	port, err := strconv.Atoi(os.Getenv("LAB_PORT"))
	require.NoError(t, err, "set LAB_PORT to the lab Service's port")

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	copyTree(t, "../../testdata/lab/sample-data/applog", filepath.Join(dir, "applog"))
	copyTree(t, "../../testdata/lab/sample-data/syslog", filepath.Join(dir, "syslog"))

	rows, err := os.ReadFile("../../testdata/goldens/corpus-rows.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, logroot.ContextsFile), rows, 0o644))

	type expected struct {
		ID      string `json:"id"`
		Outcome string `json:"expected_outcome"`
		Root    string `json:"root_cause_symptom"`
	}

	var representative, full struct {
		Jobs []expected `json:"jobs"`
	}

	raw, err := os.ReadFile("../../testdata/lab/sample-data/representative-jobs.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &representative))
	require.NotEmpty(t, representative.Jobs)

	// The expected values come from sample-jobs.json, the full corpus manifest. At the pin the
	// two manifests disagree on workload-0100 (representative-jobs.json says Fail InfraHW,
	// sample-jobs.json Fail InfraSW, which is what the Service answers); see docs/build-log.md.
	raw, err = os.ReadFile("../../testdata/lab/sample-data/sample-jobs.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &full))

	oracle := map[string]expected{}
	for _, job := range full.Jobs {
		oracle[job.ID] = job
	}

	root, err := logroot.Open(dir, logroot.Options{MaxFileBytes: 8 << 20, MaxJobBytes: 64 << 20})
	require.NoError(t, err)

	defer func() { _ = root.Close() }()

	client, err := svcclient.New(svcclient.Config{
		Host: "127.0.0.1", Port: port, RequestTimeout: 60 * time.Second, CallTimeout: 300 * time.Second,
		UserAgent: "nvidia-attribution-mcp/lab-core",
	})
	require.NoError(t, err)

	index, _ := root.Index()

	for _, listed := range representative.Jobs {
		job := oracle[listed.ID]
		require.Equal(t, listed.ID, job.ID)

		t.Run(job.ID, func(t *testing.T) {
			row, ok := index.Job(job.ID)
			require.True(t, ok)

			inv := root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})
			root.Hash(inv)

			info, err := wire.Encode(entries.Info(row, entries.Agent("lab-core")))
			require.NoError(t, err)

			connector := entries.NewConnector(root, inv)
			out, err := client.Diagnose(context.Background(), svcclient.Plan{Info: info, Next: connector.Next})
			require.NoError(t, err)

			assert.Equal(t, svcclient.SessionDeleted, out.Session)
			assert.Empty(t, out.StoppedBy)

			var accepted int64

			for _, o := range out.Observations {
				assert.Equal(t, svcclient.ObservationDelivered, o.State)
				assert.Empty(t, o.Dropped, "the Service dropped no entry")

				accepted += o.Accepted
			}

			assert.Positive(t, accepted)

			var verdict struct {
				Verdict struct {
					Outcome string `json:"attribution_outcome"`
					Root    *struct {
						Symptom string `json:"symptom"`
					} `json:"root_symptom"`
				} `json:"verdict"`
			}

			require.NoError(t, json.Unmarshal(out.Attribution, &verdict))
			assert.Equal(t, job.Outcome, verdict.Verdict.Outcome)
			require.NotNil(t, verdict.Verdict.Root)
			assert.Equal(t, job.Root, verdict.Verdict.Root.Symptom)

			t.Logf("%s: %d observations, %d entries accepted, %s, root %s", job.ID, len(out.Observations), accepted,
				verdict.Verdict.Outcome, verdict.Verdict.Root.Symptom)
		})
	}
}
