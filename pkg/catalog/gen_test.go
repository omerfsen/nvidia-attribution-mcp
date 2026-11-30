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

package catalog

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	generatedEnums = "enums_gen.go"
	generatedJSON  = "failures.json"
	// The verified upstream tree that make lab-fetch extracts and checks by SHA.
	verifiedTree = "../../lab/service/.work/src/"
	lockFile     = "../../internal/upstream/upstream.lock"
)

var update = flag.Bool("update", false, "rewrite failures.json and enums_gen.go from the pinned failures.yml (make docs)")

// failures.json must be exactly what the pinned failures.yml gives. Needs the verified tree
// (make lab-fetch); without it only the enum check below runs.
func TestFailuresJSONMatchesThePinnedCatalog(t *testing.T) {
	source, err := os.ReadFile(verifiedTree + SourcePath)
	if errors.Is(err, fs.ErrNotExist) {
		if *update {
			t.Fatal("make lab-fetch first: the verified upstream tree is missing")
		}

		t.Skip("the verified upstream tree is missing (make lab-fetch); failures.json is not re-derived")
	}

	require.NoError(t, err)
	assert.Equal(t, lockedBlob(t, SourcePath), gitBlob(source), "failures.yml is not the blob upstream.lock pins")

	want := renderJSON(t, source)

	if *update {
		require.NoError(t, os.WriteFile(generatedJSON, want, 0o644))
	}

	got, err := os.ReadFile(generatedJSON)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got), "failures.json is stale: run make docs")
}

// The tool schemas offer only the values in enums_gen.go, so it must list exactly what the
// embedded catalog uses.
func TestGeneratedEnumsMatchTheCatalog(t *testing.T) {
	if *update {
		// failures.json may have just been rewritten; the embedded copy is the old one.
		data, err := os.ReadFile(generatedJSON)
		require.NoError(t, err)

		entries, err := Parse(data)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(generatedEnums, []byte(renderEnums(entries)), 0o644))

		return
	}

	got, err := os.ReadFile(generatedEnums)
	require.NoError(t, err)
	assert.Equal(t, renderEnums(Entries()), string(got), "enums_gen.go is stale: run make docs")
}

func TestThePinnedCatalog(t *testing.T) {
	assert.Len(t, Entries(), 378, "the catalog at the pin has 378 entries")

	for _, e := range Entries() {
		assert.Equal(t, "verified", e.Verification, e.ID)
		assert.Contains(t, OperationalStates, e.OperationalState(), e.ID)
	}

	entry, ok := Lookup("pyxis-couldnt-start-container")
	require.True(t, ok, "the root-rule fallback must name a real entry")
	assert.Equal(t, "pyxis-couldnt-start-container", entry.ID)

	rule := "UnsquashfsWriteFailed"
	assert.Equal(t, "pyxis-couldnt-start-container", RootID(nil, &rule))

	empty := ""
	explicit := "xid-79"
	assert.Equal(t, "xid-79", RootID(&explicit, &rule))
	assert.Equal(t, "pyxis-couldnt-start-container", RootID(&empty, &rule))
	assert.Empty(t, RootID(nil, nil))
}

func TestListPagesAndFilters(t *testing.T) {
	all := Filter{Category: Any, LikelyOwner: Any, Severity: Any, OperationalState: Any}

	first, total := List(all, 1)
	assert.Equal(t, 378, total)
	assert.Len(t, first, PageSize)

	last, _ := List(all, 16)
	assert.Len(t, last, 378-15*PageSize)

	beyond, _ := List(all, 17)
	assert.NotNil(t, beyond)
	assert.Empty(t, beyond)

	drain := all
	drain.OperationalState = "drain"
	refs, total := List(drain, 1)
	assert.Equal(t, 95, total)

	for _, ref := range refs {
		assert.Equal(t, "drain", ref.OperationalState)
		assert.NotNil(t, ref.RemediationActions)
	}

	none := all
	none.OperationalState = NotDeclared
	_, total = List(none, 1)
	assert.Equal(t, 378-138, total)
}

func renderJSON(t *testing.T, source []byte) []byte {
	t.Helper()

	var document struct {
		Failures []*Entry `yaml:"failures"`
	}

	decoder := yaml.NewDecoder(bytes.NewReader(source))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&document), "failures.yml has a key this server does not know")

	var out bytes.Buffer

	out.WriteString("[\n")

	for i, e := range document.Failures {
		line, err := json.Marshal(e)
		require.NoError(t, err)

		out.Write(line)

		if i < len(document.Failures)-1 {
			out.WriteByte(',')
		}

		out.WriteByte('\n')
	}

	out.WriteString("]\n")

	_, err := Parse(out.Bytes())
	require.NoError(t, err)

	return out.Bytes()
}

func renderEnums(entries []*Entry) string {
	values := func(of func(*Entry) string) []string {
		var out []string

		for _, e := range entries {
			if value := of(e); !slices.Contains(out, value) {
				out = append(out, value)
			}
		}

		slices.Sort(out)

		return out
	}

	states := values(func(e *Entry) string { return e.OperationalState() })

	var out strings.Builder

	out.WriteString("// Code generated by `make docs` from the pinned failures.yml. DO NOT EDIT.\n\n")
	out.WriteString("package catalog\n\n")
	writeList(&out, "Categories lists every category the catalog uses.", "Categories",
		values(func(e *Entry) string { return e.Category }))
	writeList(&out, "LikelyOwners lists every likely_owner the catalog uses.", "LikelyOwners",
		values(func(e *Entry) string { return e.LikelyOwner }))
	writeList(&out, "Severities lists every severity the catalog uses.", "Severities",
		values(func(e *Entry) string { return e.Severity }))
	writeList(&out, "OperationalStates lists every recommended node state, not_declared included.",
		"OperationalStates", states)

	return strings.TrimSuffix(out.String(), "\n")
}

func writeList(out *strings.Builder, doc, name string, values []string) {
	fmt.Fprintf(out, "// %s\nvar %s = []string{\n", doc, name)

	for _, value := range values {
		fmt.Fprintf(out, "\t%s,\n", strconv.Quote(value))
	}

	out.WriteString("}\n\n")
}

func gitBlob(data []byte) string {
	sum := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...))

	return hex.EncodeToString(sum[:])
}

func lockedBlob(t *testing.T, path string) string {
	t.Helper()

	file, err := os.Open(lockFile)
	require.NoError(t, err)

	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[1] == path {
			return fields[0]
		}
	}

	t.Fatalf("upstream.lock does not list %s", path)

	return ""
}
