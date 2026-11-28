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
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// The escaper gives what encoding/json gives for the same string, HTML escaping off.
func TestJSONStringBodyMatchesEncodingJSON(t *testing.T) {
	pieces := []string{
		"a", " ", "\"", "\\", "/", "<", ">", "&", "\x00", "\x01", "\x07", "\b", "\t", "\n", "\v", "\f", "\r",
		"\x1b", "\x1f", "\x7f", "\u00e9", "\u2027", "\u2028", "\u2029", "\u202a", "\ufffd", "\U0001F600",
		"\x80", "\xc3", "\xe2\x80", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xff",
	}

	random := rand.New(rand.NewPCG(1, 2))

	for range 20000 {
		var b strings.Builder
		for range random.IntN(12) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}

		in := b.String()

		var want bytes.Buffer

		encoder := json.NewEncoder(&want)
		encoder.SetEscapeHTML(false)
		require.NoError(t, encoder.Encode(in))

		quoted := strings.TrimSuffix(want.String(), "\n")
		got := `"` + string(appendJSONStringBody(nil, []byte(in))) + `"`
		require.Equal(t, quoted, got, "%q", in)
	}
}

// reference is the plain construction: the whole entry list, encoded, then encoded again as
// the body string. The streaming writer must give the same bytes.
func reference(t *testing.T, source, node string, data []byte) ([]byte, Prepared) {
	t.Helper()

	r := row(t)
	text := DecodeReplace(data)

	var (
		list     []wire.Entry
		prepared Prepared
	)

	if source == wire.SourceApplog {
		list, prepared.EntriesCut = Applog(text, maxEntries)
	} else {
		list, prepared.Undated, prepared.EntriesCut = Syslog(text, r.End, r.LineZone, node, maxEntries)
	}

	prepared.Entries = len(list)

	encoded, err := wire.Encode(list)
	require.NoError(t, err)

	body, err := wire.Encode(wire.Observation{Context: Context(r, source), Body: string(encoded)})
	require.NoError(t, err)

	prepared.Bytes = len(body)

	return body, prepared
}

func TestObservationMatchesTheListEncoding(t *testing.T) {
	defer func(old int) { maxEntries = old }(maxEntries)

	pieces := []string{
		"2026-01-05T11:30:00Z ", "Jan  5 11:00:00 ", "<34>1 2026-01-05T11:30:00+01:00 ", "[Mon Jan  5 11:00:00 2026] ",
		"\n", "\n", "\r", "\r\n", "x", "kernel: ", "\"", "\\", "<b>&", "\t", "\x00", "\x1b[0m", "\u2028",
		"\u00e9", "\xe2\x82A", "\xff", " ",
	}

	random := rand.New(rand.NewPCG(3, 4))

	for i := range 3000 {
		maxEntries = []int{1, 2, 3, 5, MaxEntries}[i%5]

		var b strings.Builder
		for range random.IntN(30) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}

		data := []byte(b.String())

		for _, source := range []string{wire.SourceApplog, wire.SourceSyslog} {
			for _, node := range []string{"", "Node-A"} {
				want, wantPrepared := reference(t, source, node, data)

				got, prepared, kind := Observation(row(t), source, node, data)
				require.Empty(t, kind)
				require.Equal(t, string(want), string(got), "%s %q limit %d", source, data, maxEntries)
				require.Equal(t, wantPrepared, prepared, "%s %q limit %d", source, data, maxEntries)
			}
		}
	}
}

func TestSyslogEntryCapKeepsTheLastDated(t *testing.T) {
	defer func(old int) { maxEntries = old }(maxEntries)

	maxEntries = 2

	text := "Jan  5 11:00:01 one\nundated\nJan  5 11:00:02 two\n\nJan  5 11:00:03 three\nnope\n"

	body, prepared, kind := Observation(row(t), wire.SourceSyslog, "", []byte(text))
	require.Empty(t, kind)
	assert.True(t, prepared.EntriesCut)
	assert.Equal(t, 2, prepared.Entries)
	assert.Equal(t, 2, prepared.Undated, "undated lines are counted over the whole window")

	var observation wire.Observation
	require.NoError(t, json.Unmarshal(body, &observation))

	var list []wire.Entry
	require.NoError(t, json.Unmarshal([]byte(observation.Body), &list))
	require.Len(t, list, 2)
	assert.Equal(t, "Jan  5 11:00:02 two", list[0].Body)
	assert.Equal(t, "Jan  5 11:00:03 three", list[1].Body)

	// At the limit exactly nothing is cut.
	maxEntries = 3
	_, prepared, _ = Observation(row(t), wire.SourceSyslog, "", []byte(text))
	assert.False(t, prepared.EntriesCut)
	assert.Equal(t, 3, prepared.Entries)
}

func allocated(f func()) uint64 {
	var before, after runtime.MemStats

	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)

	return after.TotalAlloc - before.TotalAlloc
}

// A tenant-written window of 8 MiB (the default MAX_FILE_MIB) made of empty or one-byte lines
// must not cost a list of millions of lines. Every byte allocated while building it is counted
// (not just the peak), and must stay within a small multiple of the window.
func TestHostileWindowsStayBounded(t *testing.T) {
	const window = 8 << 20

	for _, tc := range []struct {
		name, source, unit string
	}{
		{"applog of newlines", wire.SourceApplog, "\n"},
		{"applog of one-byte lines", wire.SourceApplog, "a\n"},
		{"syslog of newlines", wire.SourceSyslog, "\n"},
		{"syslog of one-byte lines", wire.SourceSyslog, "a\n"},
		{"syslog of carriage returns", wire.SourceSyslog, "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte(tc.unit), window/len(tc.unit))

			var (
				prepared Prepared
				kind     string
			)

			total := allocated(func() { _, prepared, kind = Observation(row(t), tc.source, "node-a", data) })

			require.Empty(t, kind)
			t.Logf("%s: %d entries, %d bytes out, %.1f MiB allocated (%.2f x the window)",
				tc.name, prepared.Entries, prepared.Bytes, float64(total)/(1<<20), float64(total)/window)
			assert.LessOrEqual(t, total, uint64(4*window), "allocated %d bytes for a %d-byte window", total, window)
		})
	}
}
