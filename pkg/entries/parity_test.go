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

package entries

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/isotime"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// The goldens are written by lab/goldens/gen.py with the pinned Blueprint's own functions
// (make goldens). These tests compare this connector with them entry by entry.

const goldens = "../../testdata/goldens"

// exact decodes JSON keeping numbers exact (ts values need all 19 digits).
func exact(t *testing.T, raw []byte) any {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var value any
	require.NoError(t, decoder.Decode(&value))

	return value
}

func readLines(t *testing.T, name string) [][]byte {
	t.Helper()

	file, err := os.Open(filepath.Join(goldens, name))
	require.NoError(t, err)

	defer func() { _ = file.Close() }()

	var lines [][]byte

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)

	for scanner.Scan() {
		lines = append(lines, append([]byte(nil), scanner.Bytes()...))
	}

	require.NoError(t, scanner.Err())

	return lines
}

// upstreamContext drops is_prefiltered: upstream sends its default (false), this server omits it.
func upstreamContext(t *testing.T, value any) any {
	t.Helper()

	context, ok := value.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, context["is_prefiltered"])
	delete(context, "is_prefiltered")

	return context
}

// sent decodes one encoded observation into its context and entries.
func sent(t *testing.T, body []byte) (any, any) {
	t.Helper()

	var observation wire.Observation
	require.NoError(t, json.Unmarshal(body, &observation))

	contextJSON, err := json.Marshal(observation.Context)
	require.NoError(t, err)

	return exact(t, contextJSON), exact(t, []byte(observation.Body))
}

// copyTree copies the corpus job directories into a fresh log root, as regular files.
func copyTree(t *testing.T, from, to string) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relative, _ := filepath.Rel(from, path)
		target := filepath.Join(to, relative)

		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(target, data, 0o644)
	}))
}

// rootDir is a fresh log root. t.TempDir follows the umask, and the build machine's umask
// (002) leaves it group-writable, which logroot.Open rightly refuses.
func rootDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))

	return dir
}

func corpusRoot(t *testing.T) (*logroot.Root, []map[string]any) {
	t.Helper()

	dir := rootDir(t)
	copyTree(t, "../../testdata/lab/sample-data/applog", filepath.Join(dir, "applog"))
	copyTree(t, "../../testdata/lab/sample-data/syslog", filepath.Join(dir, "syslog"))

	rows, err := os.ReadFile(filepath.Join(goldens, "corpus-rows.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, logroot.ContextsFile), rows, 0o644))

	var list []map[string]any
	require.NoError(t, json.Unmarshal(rows, &list))

	root, err := logroot.Open(dir, logroot.Options{MaxFileBytes: 64 << 20, MaxJobBytes: 512 << 20})
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root, list
}

func TestCorpusObservationsMatchTheBlueprint(t *testing.T) {
	root, rows := corpusRoot(t)
	index, _ := root.Index()
	require.Len(t, index.Rows, len(rows), "every corpus row is valid: %v", index.Skipped)

	want := map[string][]map[string]any{}

	for _, line := range readLines(t, "corpus-observations.jsonl") {
		value, ok := exact(t, line).(map[string]any)
		require.True(t, ok)

		job, ok := value["job"].(string)
		require.True(t, ok)

		want[job] = append(want[job], value)
	}

	total := 0

	for _, row := range index.Rows {
		inv := root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})
		root.Hash(inv)
		require.Empty(t, inv.OverJobCap, row.ID)

		connector := NewConnector(root, inv)

		var got []map[string]any

		for {
			item, ok := connector.Next(context.Background())
			if !ok {
				break
			}

			file := connector.Prepared[item.Ref].File
			ctx, entries := sent(t, item.Body)
			got = append(got, map[string]any{
				"source": file.Source, "path": file.RelPath(), "context": ctx, "entries": entries,
			})
		}

		require.Len(t, got, len(want[row.ID]), row.ID)

		for i, observation := range want[row.ID] {
			assert.Equal(t, observation["source"], got[i]["source"], row.ID)
			assert.Equal(t, observation["path"], got[i]["path"], row.ID)
			assert.Equal(t, upstreamContext(t, observation["context"]), got[i]["context"], row.ID)
			assert.Equal(t, observation["entries"], got[i]["entries"], "%s %s", row.ID, observation["path"])
		}

		total += len(got)

		// Every corpus syslog line is dated; nothing is dropped or skipped.
		assert.Empty(t, connector.Reports[wire.SourceSyslog].Dropped, row.ID)
		assert.Empty(t, connector.Warnings, row.ID)
	}

	assert.Equal(t, 326, total)
}

func TestCorpusCreateBodiesMatchTheBlueprint(t *testing.T) {
	root, _ := corpusRoot(t)
	index, _ := root.Index()

	lines := readLines(t, "corpus-info.jsonl")
	require.Len(t, lines, len(index.Rows))

	for i, line := range lines {
		golden, ok := exact(t, line).(map[string]any)
		require.True(t, ok)

		row := index.Rows[i]
		require.Equal(t, golden["job"], row.ID)

		info := Info(row, Agent("test"))

		nodes, err := info.Workload.Nodes.MarshalJSON()
		require.NoError(t, err)

		sum := sha256.Sum256(nodes)

		encoded, err := wire.Encode(info)
		require.NoError(t, err)

		ours, ok := exact(t, encoded).(map[string]any)
		require.True(t, ok)

		want, ok := golden["info"].(map[string]any)
		require.True(t, ok)

		// The listed differences: agent and username. name is the id in both on the corpus.
		for _, body := range []map[string]any{ours, want} {
			workload, _ := body["workload"].(map[string]any)
			metadata, _ := body["metadata"].(map[string]any)

			delete(workload, "username")
			delete(metadata, "agent")
		}

		workload, _ := ours["workload"].(map[string]any)
		workload["nodes"] = map[string]any{
			"count": json.Number(strconv.Itoa(len(row.Nodes))), "sha256": hex.EncodeToString(sum[:]),
		}

		assert.Equal(t, want, ours, row.ID)
	}
}

type portedFile struct {
	Path       string `json:"path"`
	ContentB64 string `json:"content_b64"`
}

type portedCase struct {
	Timezone     *string         `json:"timezone"`
	Node         *string         `json:"node"`
	MaxBytes     *int64          `json:"max_bytes"`
	Kind         string          `json:"kind"`
	Test         string          `json:"test"`
	Text         string          `json:"text"`
	Source       string          `json:"source"`
	StartTime    string          `json:"start_time"`
	EndTime      string          `json:"end_time"`
	Nodes        []string        `json:"nodes"`
	Files        []portedFile    `json:"files"`
	Entries      json.RawMessage `json:"entries"`
	Observations json.RawMessage `json:"observations"`
}

func TestUpstreamTestInputsMatchTheBlueprint(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(goldens, "ported-cases.json"))
	require.NoError(t, err)

	var cases []portedCase
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.Len(t, cases, 22)

	for _, c := range cases {
		t.Run(c.Test, func(t *testing.T) {
			switch c.Kind {
			case "syslog_text":
				syslogTextCase(t, c)
			case "local_file":
				localFileCase(t, c)
			default:
				t.Fatalf("unknown case kind %q", c.Kind)
			}
		})
	}
}

func syslogTextCase(t *testing.T, c portedCase) {
	end, ok := isotime.ParseRFC3339(c.EndTime)
	require.True(t, ok)

	// The Blueprint's _line_timezone: the context's zone, else end_time's own offset.
	_, offset := end.Zone()
	zone := time.FixedZone("", offset)

	if c.Timezone != nil {
		var err error

		zone, err = time.LoadLocation(*c.Timezone)
		require.NoError(t, err)
	}

	node := ""
	if c.Node != nil {
		node = *c.Node
	}

	got, _, _ := Syslog(c.Text, end, zone, node, MaxEntries)
	compareEntries(t, c.Entries, got)
}

func compareEntries(t *testing.T, want json.RawMessage, got []wire.Entry) {
	t.Helper()

	encoded, err := wire.Encode(got)
	require.NoError(t, err)
	assert.Equal(t, exact(t, want), exact(t, encoded))
}

func localFileCase(t *testing.T, c portedCase) {
	dir := rootDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, c.Source, "12345"), 0o755))

	for _, f := range c.Files {
		data, err := base64.StdEncoding.DecodeString(f.ContentB64)
		require.NoError(t, err)

		path := filepath.Join(dir, filepath.FromSlash(f.Path))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, data, 0o644))
	}

	row := map[string]any{
		"id": "sluid-1", "job_id": "12345", "nodes": c.Nodes, "start_time": c.StartTime, "end_time": c.EndTime,
		"gpus_per_node": 1,
	}
	contexts, err := json.Marshal([]any{row})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, logroot.ContextsFile), contexts, 0o644))

	maxFile := int64(64 << 20)
	if c.MaxBytes != nil {
		maxFile = *c.MaxBytes
	}

	root, err := logroot.Open(dir, logroot.Options{MaxFileBytes: maxFile, MaxJobBytes: 512 << 20})
	require.NoError(t, err)

	defer func() { _ = root.Close() }()

	index, _ := root.Index()
	job, ok := index.Job("sluid-1")
	require.True(t, ok)

	inv := root.Inventory(job, logroot.Sources{Applog: c.Source == "applog", Syslog: c.Source == "syslog"})
	root.Hash(inv)

	connector := NewConnector(root, inv)

	var got []any

	for {
		item, ok := connector.Next(context.Background())
		if !ok {
			break
		}

		file := connector.Prepared[item.Ref].File
		ctx, entries := sent(t, item.Body)
		got = append(got, map[string]any{"path": file.RelPath(), "context": ctx, "entries": entries})
	}

	want, ok := exact(t, c.Observations).([]any)
	require.True(t, ok)

	for _, w := range want {
		observation, _ := w.(map[string]any)
		observation["context"] = upstreamContext(t, observation["context"])
	}

	if len(want) == 0 {
		assert.Empty(t, got)
		return
	}

	assert.Equal(t, want, got)
}
