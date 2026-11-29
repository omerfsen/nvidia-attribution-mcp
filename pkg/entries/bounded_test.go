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

// The one-pass double escape gives what escaping twice gives, and doubleEscapedLen its length.
func TestDoubleEscapeMatchesEscapingTwice(t *testing.T) {
	pieces := []string{
		"a", " ", "\"", "\\", "/", "<", "&", "\x00", "\x01", "\x07", "\b", "\t", "\n", "\v", "\f", "\r",
		"\x1b", "\x1f", "\x7f", "\u00e9", "\u2027", "\u2028", "\u2029", "\ufffd", "\U0001F600",
		"\x80", "\xc3", "\xe2\x80", "\xff", "\\u2028",
	}

	random := rand.New(rand.NewPCG(5, 6))

	for range 20000 {
		var b strings.Builder
		for range random.IntN(12) {
			b.WriteString(pieces[random.IntN(len(pieces))])
		}

		in := b.String()
		want := appendJSONStringBody(nil, appendJSONStringBody(nil, []byte(in)))

		require.Equal(t, string(want), string(appendDoubleEscaped(nil, in)), "%q", in)
		require.Equal(t, len(want), doubleEscapedLen(in), "%q", in)
	}
}

// A tenant-written window of 8 MiB (the default MAX_FILE_MIB) of any shape costs the decoded
// text plus one output buffer, allocated once at its exact size (at most 48 MiB), and nothing
// when the observation is refused. Every byte allocated while building it is counted, not
// just the peak.
func TestHostileWindowsStayBounded(t *testing.T) {
	if raceEnabled {
		t.Skip("counts memory, which the race detector changes; and a forced collection crashes the Go " +
			"runtime under the amd64 emulation make test-race-amd64 uses (found pointer to free object)")
	}

	const (
		window = 8 << 20
		slack  = 1 << 20 // the context, the frames, the closures
	)

	for _, tc := range []struct {
		name, source, unit, kind string
		oneLine                  bool
	}{
		{name: "applog of newlines", source: wire.SourceApplog, unit: "\n"},
		{name: "applog of one-byte lines", source: wire.SourceApplog, unit: "a\n"},
		{name: "syslog of newlines", source: wire.SourceSyslog, unit: "\n"},
		{name: "syslog of one-byte lines", source: wire.SourceSyslog, unit: "a\n"},
		{name: "syslog of carriage returns", source: wire.SourceSyslog, unit: "\r"},
		{name: "syslog of short RFC 3164 lines", source: wire.SourceSyslog, unit: "Jan 5 11:00:00\n", kind: KindTooLargeEncoded},
		{name: "syslog of short RFC 3339 lines", source: wire.SourceSyslog, unit: "2026-01-05T11:00:00Z\n"},
		{name: "syslog of kernel lines", source: wire.SourceSyslog,
			unit: "Jan  5 11:00:00 node-a kernel: [12345.678901] NVRM: Xid (PCI:0000:3b:00): 79, GPU has fallen off\n"},
		{name: "syslog of dated control bytes", source: wire.SourceSyslog,
			unit: "2026-01-05T11:00:00Z \x01\x01\x01\x01\x01\x01\x01\x01\n", kind: KindTooLargeEncoded},
		{name: "applog line of control bytes", source: wire.SourceApplog, unit: "\x01", oneLine: true, kind: KindTooLargeEncoded},
		{name: "applog line of quotes", source: wire.SourceApplog, unit: "\"", oneLine: true},
		{name: "applog line of invalid bytes", source: wire.SourceApplog, unit: "\xff", oneLine: true},
		{name: "applog of 7-byte control lines", source: wire.SourceApplog, unit: "\x01\x01\x01\x01\x01\x01\n", kind: KindTooLargeEncoded},
		{name: "syslog of dated invalid bytes", source: wire.SourceSyslog, unit: "2026-01-05T11:00:00Z \xff\xff\xff\xff\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte(tc.unit), window/len(tc.unit))
			decoded := len(DecodeReplace(data))

			var (
				body     []byte
				prepared Prepared
				kind     string
			)

			total := allocated(func() { body, prepared, kind = Observation(row(t), tc.source, "node-a", data) })

			require.Equal(t, tc.kind, kind)
			t.Logf("%s: %d entries, %d bytes out, %.1f MiB decoded, %.1f MiB allocated (%.2f x the window)",
				tc.name, prepared.Entries, len(body), float64(decoded)/(1<<20), float64(total)/(1<<20), float64(total)/window)

			bound := decoded + len(body) + slack
			assert.LessOrEqual(t, total, uint64(bound), "allocated %d bytes for a %d-byte window", total, window)
			assert.Equal(t, len(body), cap(body), "the output is allocated once, at its size")
			assert.LessOrEqual(t, len(body), MaxEncodedBytes)
		})
	}
}
