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
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// sentEntries decodes the entries an observation body holds.
func sentEntries(t *testing.T, body []byte) []wire.Entry {
	t.Helper()

	var observation wire.Observation
	require.NoError(t, json.Unmarshal(body, &observation))

	var list []wire.Entry
	require.NoError(t, json.Unmarshal([]byte(observation.Body), &list))

	return list
}

// Every entry the connector sends is found again at its index, with the same text, and on the
// line it came from; with and without the entry cap.
func TestEntryLinesFindWhatWasSent(t *testing.T) {
	r := row(t)

	cases := map[string]string{
		"applog": "first\n\nthird \xe2\x82A\r\nfourth\n",
		"syslog": "2026-01-05T11:00:01Z a\nno time here\n\n2026-01-05T11:00:02Z b\r2026-01-05T11:00:03Z c\r\n" +
			"Jan  5 11:00:04 host d\n",
	}

	for _, limit := range []int{MaxEntries, 2} {
		maxEntries = limit

		for source, text := range cases {
			body, _, kind := Observation(r, source, "Node-A", []byte(text))
			require.Empty(t, kind)

			sent := sentEntries(t, body)
			indexes := make([]int, len(sent)+1)

			for i := range indexes {
				indexes[i] = i
			}

			found := EntryLines(r, source, []byte(text), indexes)
			require.Len(t, found, len(sent), "%s limit %d: one line per entry, none past the end", source, limit)

			for i, entry := range sent {
				assert.Equal(t, entry.Body, found[i].Text, "%s limit %d entry %d", source, limit, i)
			}
		}
	}

	maxEntries = MaxEntries

	applog := EntryLines(r, wire.SourceApplog, []byte(cases["applog"]), []int{0, 2, 3})
	assert.Equal(t, map[int]Line{0: {Number: 1, Text: "first"}, 2: {Number: 3, Text: "third �A\r"},
		3: {Number: 4, Text: "fourth"}}, applog)

	syslog := EntryLines(r, wire.SourceSyslog, []byte(cases["syslog"]), []int{0, 1, 2, 3})
	assert.Equal(t, map[int]Line{
		0: {Number: 1, Text: "2026-01-05T11:00:01Z a"}, 1: {Number: 4, Text: "2026-01-05T11:00:02Z b"},
		2: {Number: 5, Text: "2026-01-05T11:00:03Z c"}, 3: {Number: 6, Text: "Jan  5 11:00:04 host d"},
	}, syslog, "undated and empty lines count as lines but are not entries")

	maxEntries = 2
	defer func() { maxEntries = MaxEntries }()

	cut := EntryLines(r, wire.SourceApplog, []byte("a\nb\nc\nd"), []int{0, 1})
	assert.Equal(t, map[int]Line{0: {Number: 3, Text: "c"}, 1: {Number: 4, Text: "d"}}, cut,
		"with the cap, entry 0 is the first kept piece")
}

// A cited line is a copy: holding it does not keep the decoded window alive. Each window here
// decodes to 24 MiB (every byte invalid becomes U+FFFD), and eight cited lines are kept.
func TestEntryLinesDoNotPinTheWindow(t *testing.T) {
	if raceEnabled {
		t.Skip("counts memory, which the race detector changes; and a forced collection crashes the Go " +
			"runtime under the amd64 emulation make test-race-amd64 uses (found pointer to free object)")
	}

	r := row(t)

	window := func(source string) []byte {
		data := bytes.Repeat([]byte{0xff}, 8<<20)
		line := "2026-01-05T11:00:01Z cited\n"
		copy(data[len(data)-len(line):], line)
		data[len(data)-len(line)-1] = '\n'

		return data
	}

	var kept []map[int]Line

	runtime.GC()

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := range 8 {
		source := wire.SourceApplog
		if i%2 == 1 {
			source = wire.SourceSyslog
		}

		data := window(source)
		index := 0

		if source == wire.SourceApplog {
			index = 1
		}

		found := EntryLines(r, source, data, []int{index})
		require.Len(t, found, 1, source)
		require.Equal(t, "2026-01-05T11:00:01Z cited", found[index].Text, source)
		kept = append(kept, found)
	}

	runtime.GC()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	grown := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	assert.Less(t, grown, int64(4<<20), "eight kept lines must not hold their 24 MiB windows: the heap grew %d MiB",
		grown>>20)
	runtime.KeepAlive(kept)
}
