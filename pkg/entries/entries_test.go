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
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

func TestDecodeReplaceMatchesPython(t *testing.T) {
	// Python: data.decode("utf-8", errors="replace"), checked in the lab venv.
	for in, want := range map[string]string{
		"plain":                   "plain",
		"\xe2\x82A":               "�A",
		"\xff\xfe":                "��",
		"\xf0\x9f\x98":            "�",
		"\xf0\x9f\x98\x80":        "\U0001F600",
		"\xed\xa0\x80":            "���", // a surrogate: ED then two bytes outside 80-9F
		"\xc0\xaf":                "��",
		"\xe0\x80\xaf":            "���",
		"\xf4\x90\x80\x80":        "����",
		"\x82\xac rest":           "�� rest", // a tail cut mid-character
		"\xef\xbf\xbd":            "�",       // a real U+FFFD stays one
		"a\xe2\x82":               "a�",
		"\xf1\x80\x80":            "�",
		"\xe1\x80\xe1\x80\x80end": "�ကend",
	} {
		assert.Equal(t, want, DecodeReplace([]byte(in)), "%q", in)
	}
}

func TestApplogKeepsEveryPiece(t *testing.T) {
	got, cut := Applog("a\r\nb\n\nc\n", MaxEntries)
	assert.Equal(t, []wire.Entry{{Body: "a\r"}, {Body: "b"}, {Body: ""}, {Body: "c"}, {Body: ""}}, got)
	assert.False(t, cut)

	got, _ = Applog("x\u2028y", MaxEntries)
	assert.Equal(t, []wire.Entry{{Body: "x\u2028y"}}, got)
}

// The cap is applied while splitting, and keeps exactly the pieces strings.Split would
// have kept last.
func TestApplogTail(t *testing.T) {
	for _, text := range []string{"", "\n", "\n\n\n", "a", "a\n", "a\nb", "a\nb\n", "\na\n\nb\n\n", "1\n2\n3\n4\n5"} {
		pieces := strings.Split(text, "\n")

		for limit := 1; limit <= len(pieces)+1; limit++ {
			tail, cut := applogTail(text, limit)

			want := pieces
			if len(pieces) > limit {
				want = pieces[len(pieces)-limit:]
			}

			var got []string

			eachPiece(tail, func(line string) { got = append(got, line) })
			assert.Equal(t, want, got, "%q limit %d", text, limit)
			assert.Equal(t, len(pieces) > limit, cut, "%q limit %d", text, limit)
		}
	}
}

func lines(text string) []string {
	out := []string{}
	eachLine(text, func(line string) { out = append(out, line) })

	return out
}

func TestSplitLines(t *testing.T) {
	assert.Equal(t, []string{"a", "b", "c", "", "d"}, lines("a\nb\r\nc\r\rd"))
	// Python's splitlines would split all of these: U+2028, U+2029, \x1c, U+0085, \v, \f (and a
	// stray 0x85 byte, which is not U+0085 in UTF-8).
	assert.Equal(t, []string{"a\u2028b\u2029c\x1cd\u0085e\x85f\vg\fh"}, lines("a\u2028b\u2029c\x1cd\u0085e\x85f\vg\fh\n"))
	assert.Equal(t, []string{"", ""}, lines("\n\r\n"))
	assert.Empty(t, lines(""))
}

func utc(year int, month time.Month, day, hour, minute, second int) time.Time {
	return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
}

func TestLineTime(t *testing.T) {
	end := utc(2026, 1, 5, 12, 0, 0)
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	dated := map[string]time.Time{
		"2026-01-05T11:59:03Z node-a kernel: iso":                         utc(2026, 1, 5, 11, 59, 3),
		"  2026-01-05T11:59:03+01:00\tleading space":                      utc(2026, 1, 5, 10, 59, 3),
		"<34>1 2026-01-05T11:59:03Z node-a app - - - rfc5424":             utc(2026, 1, 5, 11, 59, 3),
		"Jan  5 11:59:03 node-a kernel: rfc3164":                          utc(2026, 1, 5, 11, 59, 3),
		"Jan 05 11:59:03 node-a kernel":                                   utc(2026, 1, 5, 11, 59, 3),
		"Jan 005 11:59:03 node-a kernel":                                  utc(2026, 1, 5, 11, 59, 3),
		"Dec 31 23:59:03 node-a kernel: last year":                        utc(2025, 12, 31, 23, 59, 3),
		"Jan  5 12:00:01 node-a kernel: just after the end, so last year": utc(2025, 1, 5, 12, 0, 1),
		"[Mon Jan  5 11:59:03 2026] nvidia-nvlink: dmesg -T":              utc(2026, 1, 5, 11, 59, 3),
		"[Thu Jan 05 11:59:03 2026] weekday is not checked":               utc(2026, 1, 5, 11, 59, 3),
		"[Mon Jan 5 11:59:03 2026] one space":                             utc(2026, 1, 5, 11, 59, 3),
	}
	for line, want := range dated {
		got, ok := LineTime(line, end, time.UTC)
		require.True(t, ok, line)
		assert.True(t, want.Equal(got), "%s: %s", line, got)
	}

	for _, line := range []string{
		"", "   ", "node-a nvrm", "[12345.678901] NVRM: Xid 43", "2026-01-05 node-a kernel: date with no time",
		"2026-01-05T11:59:03 naive", "<34>1 - node-a app - - - nil timestamp", "<34>1 2026-01-05T11:59:03 naive",
		"jan  5 11:59:03 lower-case month", "Jan 32 11:59:03 no such day", "Feb 30 11:59:03 no such day",
		"Jan  5 24:00:00 no such hour", "Jan  5 11:60:00", "Jan  5 11:59:60 leap second", "Jan  5 1:59:03",
		"Jan \uff15 11:59:03 a fullwidth digit", "Jan \u00b2 11:59:03 a superscript", "Jan  0 11:59:03",
		"[Xyz Jan  5 11:59:03 2026] bad weekday", "[Mon Foo  5 11:59:03 2026] bad month",
		"[Mon Feb 30 11:59:03 2026] no such day", "[Mon Jan 00 11:59:03 2026]", "[Mon Jan  5 11:59:61 2026]",
		"[Mon Jan  5 11:59:03 0000] year zero", "Jan  5", "Jan\u00a05 11:59:03 no-break space",
		"\u20282026-01-05T11:59:03Z after a line separator",
	} {
		_, ok := LineTime(line, end, time.UTC)
		assert.False(t, ok, "%q", line)
	}

	// Offsetless times are read in the zone, with fold=0 in a DST gap.
	got, ok := LineTime("Mar  8 02:30:00 gap", utc(2026, 3, 9, 0, 0, 0), newYork)
	require.True(t, ok)
	assert.Equal(t, utc(2026, 3, 8, 7, 30, 0), got.UTC())

	// Feb 29 moves to the previous leap year... only when that is the year before.
	got, ok = LineTime("Feb 29 12:00:00 leap", utc(2025, 3, 1, 0, 0, 0), time.UTC)
	require.True(t, ok)
	assert.Equal(t, utc(2024, 2, 29, 12, 0, 0), got)

	_, ok = LineTime("Feb 29 12:00:00 leap", utc(2027, 3, 1, 0, 0, 0), time.UTC)
	assert.False(t, ok, "neither 2027 nor 2026 has a Feb 29")
}

func TestSyslogCountsUndatedLines(t *testing.T) {
	text := "2026-01-05T11:59:03Z node-a kernel: ok\nno time here\n\n\nJan  5 11:00:00 node-a x\r\nnope"
	got, undated, cut := Syslog(text, utc(2026, 1, 5, 12, 0, 0), time.UTC, "node-a", MaxEntries)
	assert.False(t, cut)

	assert.Equal(t, 2, undated)
	require.Len(t, got, 2)
	assert.Equal(t, "Jan  5 11:00:00 node-a x", got[1].Body)
	assert.Equal(t, int64(1767610800000000000), *got[1].TS)
	assert.Equal(t, []wire.Resource{{Kind: "node", Hostname: "node-a"}}, got[1].Resources)

	none, undated, _ := Syslog("nothing\n", utc(2026, 1, 5, 12, 0, 0), time.UTC, "", MaxEntries)
	assert.Equal(t, []wire.Entry{}, none)
	assert.Equal(t, 1, undated)

	raw, err := wire.Encode(none)
	require.NoError(t, err)
	assert.Equal(t, "[]", string(raw), "an empty list, never null")
}

func row(t *testing.T) *logroot.Row {
	t.Helper()

	index, err := logroot.ParseContexts([]byte(`[{"id":"job-1","start_time":"2026-01-05T11:00:00Z",`+
		`"end_time":"2026-01-05T12:00:00Z","nodes":["Node-A","node-b"],"gpus_per_node":2,"state":"FAILED",`+
		`"workload_type":"slurm","workload_framework":"pytorch","scheduler":"slurm","failed_node":"NODE-A",`+
		`"cancelled_by":"root","time_limit":60,"name":"secret-name","user_name":"alice"}]`), 0)
	require.NoError(t, err)
	require.Len(t, index.Rows, 1)

	return index.Rows[0]
}

func TestInfo(t *testing.T) {
	encoded, err := wire.Encode(Info(row(t), "nvidia-attribution-mcp/test/00"))
	require.NoError(t, err)

	assert.Equal(t, `{"workload":{"time_limit":60,"cancelled_by":"root","failed_node":"node-a","id":"job-1",`+
		`"type":"slurm","status":"FAILED","framework":"pytorch","name":"job-1","username":"",`+
		`"job_start_time":"2026-01-05T11:00:00+00:00","timezone":"UTC","job_end_time":"2026-01-05T12:00:00+00:00",`+
		`"interest_start_time":"2026-01-05T11:00:00+00:00","interest_end_time":"2026-01-05T12:00:00+00:00",`+
		`"scheduler":"slurm","nodes":{"node-a":[0,1],"node-b":[2,3]}},`+
		`"metadata":{"cluster":"","agent":"nvidia-attribution-mcp/test/00","tenant":"","ruleset":""}}`, string(encoded))
	assert.NotContains(t, string(encoded), "secret-name")
	assert.NotContains(t, string(encoded), "alice")
	assert.NotContains(t, string(encoded), "srun_cmd")
	assert.NotContains(t, string(encoded), "parameters")
}

func TestAgentIsUnique(t *testing.T) {
	a, b := Agent("0.1.0"), Agent("0.1.0")
	assert.NotEqual(t, a, b)
	assert.Regexp(t, `^nvidia-attribution-mcp/0\.1\.0/[0-9a-f]{32}$`, a)
}

func TestObservationShape(t *testing.T) {
	r := row(t)

	body, prepared, kind := Observation(r, wire.SourceSyslog, "Node-A", []byte("2026-01-05T11:30:00Z Node-A k: x\nundated\n"))
	require.Empty(t, kind)
	assert.Equal(t, 1, prepared.Entries)
	assert.Equal(t, 1, prepared.Undated)
	assert.Equal(t, `{"context":{"time_interval":{"start":"2026-01-05T11:00:00+00:00","end":"2026-01-05T12:00:00+00:00"},`+
		`"source":"syslog"},"body":"[{\"ts\":1767612600000000000,\"body\":\"2026-01-05T11:30:00Z Node-A k: x\",`+
		`\"resources\":[{\"kind\":\"node\",\"hostname\":\"Node-A\"}]}]"}`, string(body))

	body, _, kind = Observation(r, wire.SourceApplog, "", []byte("a <b> & c\n"))
	require.Empty(t, kind)
	assert.Equal(t, `{"context":{"time_interval":{"start":null,"end":null},"source":"applog"},`+
		`"body":"[{\"body\":\"a <b> & c\"},{\"body\":\"\"}]"}`, string(body))
}

func TestEntryCap(t *testing.T) {
	defer func(old int) { maxEntries = old }(maxEntries)

	maxEntries = 3

	body, prepared, kind := Observation(row(t), wire.SourceApplog, "", []byte("1\n2\n3\n4\n5"))
	require.Empty(t, kind)
	assert.True(t, prepared.EntriesCut)
	assert.Equal(t, 3, prepared.Entries)

	var observation wire.Observation
	require.NoError(t, json.Unmarshal(body, &observation))
	assert.Equal(t, `[{"body":"3"},{"body":"4"},{"body":"5"}]`, observation.Body, "the last ones are kept")
}

func TestEncodedObservationCap(t *testing.T) {
	defer func(old int) { maxEncodedBytes = old }(maxEncodedBytes)

	maxEncodedBytes = 64

	_, _, kind := Observation(row(t), wire.SourceApplog, "", []byte(strings.Repeat("x", 100)))
	assert.Equal(t, KindTooLargeEncoded, kind)

	// Several entries and a cap above the envelope: at the observation's own size it goes
	// whole; one byte under, it is refused, never sent with its last entry cut away.
	long := strings.Repeat("\"", 200)
	data := []byte("2026-01-05T11:00:01Z a\n2026-01-05T11:00:02Z b\n2026-01-05T11:00:03Z c\n" +
		"2026-01-05T11:00:04Z d\n2026-01-05T11:00:05Z " + long + "\n")

	for _, source := range []string{wire.SourceApplog, wire.SourceSyslog} {
		maxEncodedBytes = MaxEncodedBytes
		want, _ := reference(t, source, "node-a", data)

		maxEncodedBytes = len(want)
		got, prepared, kind := Observation(row(t), source, "node-a", data)
		require.Empty(t, kind, source)
		assert.Equal(t, string(want), string(got), source)
		assert.Contains(t, string(got), strings.Repeat(`\\\"`, 200), "%s: the long entry is there", source)
		assert.Equal(t, len(want), prepared.Bytes, source)

		maxEncodedBytes = len(want) - 1
		got, _, kind = Observation(row(t), source, "node-a", data)
		assert.Equal(t, KindTooLargeEncoded, kind, source)
		assert.Nil(t, got, source)
	}
}

// A file that changes between the hash pass and sending is skipped, with a warning.
func TestChangedFileIsSkippedAtSend(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "applog", "job-1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "applog", "job-1", "a.log"), []byte("one\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "applog", "job-1", "b.log"), []byte("two\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, logroot.ContextsFile), []byte(`[{"id":"job-1",`+
		`"start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":1}]`), 0o644))

	root, err := logroot.Open(dir, logroot.Options{MaxFileBytes: 1 << 20, MaxJobBytes: 1 << 20})
	require.NoError(t, err)

	defer func() { _ = root.Close() }()

	index, _ := root.Index()
	inv := root.Inventory(index.Rows[0], logroot.Sources{Applog: true})
	root.Hash(inv)

	// Same size, other bytes.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "applog", "job-1", "a.log"), []byte("ONE\n"), 0o644))

	connector := NewConnector(root, inv)

	item, ok := connector.Next(context.Background())
	require.True(t, ok)
	assert.Equal(t, "applog/job-1/b.log", connector.Prepared[item.Ref].File.RelPath())

	_, ok = connector.Next(context.Background())
	assert.False(t, ok)
	assert.Equal(t, []logroot.Warning{{Resource: "applog/job-1/a.log", Kind: logroot.KindChanged}}, connector.Warnings)
	assert.Equal(t, 1, connector.Reports[wire.SourceApplog].Skipped[logroot.KindChanged])
}
