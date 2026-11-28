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

package isotime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRFC3339(t *testing.T) {
	// The values Python 3.12's datetime.fromisoformat gives for the same tokens (after the
	// Blueprint's replace("Z", "+00:00")), checked in the lab venv.
	for token, want := range map[string]string{
		"2026-01-05T11:59:03Z":             "2026-01-05T11:59:03+00:00",
		"2026-01-05T11:59:03+00:00":        "2026-01-05T11:59:03+00:00",
		"2026-01-05t11:59:03Z":             "2026-01-05T11:59:03+00:00",
		"2026-01-05T11:59:03.123456789Z":   "2026-01-05T11:59:03.123456+00:00",
		"2026-01-05T11:59:03.5-07:00":      "2026-01-05T11:59:03.500000-07:00",
		"2026-01-05T11:59:03+23:59":        "2026-01-05T11:59:03+23:59",
		"2024-02-29T00:00:00+05:30":        "2024-02-29T00:00:00+05:30",
		"0001-01-01T00:00:00Z":             "",
		"2026-01-05T11:59:03.000001+01:00": "2026-01-05T11:59:03.000001+01:00",
	} {
		got, ok := ParseRFC3339(token)
		if want == "" {
			assert.False(t, ok, "%s is outside the int64 nanosecond range", token)
			continue
		}

		require.True(t, ok, token)
		assert.Equal(t, want, FormatPython(got), token)
	}

	// Refused here. Python accepts some of them (week dates, a comma, a naive time, an empty
	// fraction, a +05 offset); this connector reads RFC 3339 only and counts the rest undated.
	for _, token := range []string{
		"2026-01-05T11:59:03", "2026-01-05", "2026-01-05 11:59:03Z", "2026-01-05T11:59:03z",
		"2026-01-05T11:59:03,5Z", "2026-01-05T11:59:03.Z", "2026-01-05T11:59:03+05", "2026-01-05T11:59:03+0500",
		"2026-01-05T11:59:03+05:30:15", "2026-01-05T11:59:60Z", "2026-01-05T24:00:00Z", "2026-02-29T00:00:00Z",
		"2026-13-01T00:00:00Z", "0000-01-05T11:59:03Z", "2026-W02-1T11:59:03Z", "2026-01-05T11:59:03+24:00",
		"２０２６-01-05T11:59:03Z", "2026-01-05T11:59:03Z junk", "2026-01-05T11:59:03.12a",
	} {
		_, ok := ParseRFC3339(token)
		assert.False(t, ok, token)
	}
}

func TestUnixNanoIsWholeMicroseconds(t *testing.T) {
	when, ok := ParseRFC3339("2026-01-05T11:59:03.123456789Z")
	require.True(t, ok)
	assert.Equal(t, int64(1767614343123456000), UnixNano(when))

	before := time.Date(1969, 12, 31, 23, 59, 59, 999_999_000, time.UTC)
	assert.Equal(t, int64(-1000), UnixNano(before))
}

func TestFormatPython(t *testing.T) {
	assert.Equal(t, "2026-08-09T03:52:00+00:00", FormatPython(time.Date(2026, 8, 9, 3, 52, 0, 0, time.UTC)))
	assert.Equal(t, "2026-08-09T03:52:00.000100-09:30",
		FormatPython(time.Date(2026, 8, 9, 3, 52, 0, 100_999, time.FixedZone("", -(9*3600+1800)))))
}

// Expected values from Python: datetime(..., tzinfo=ZoneInfo("America/New_York")).
func TestLocalFold0(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	// Spring forward: 02:30 does not exist; fold=0 uses the offset before (-05:00).
	gap := LocalFold0(newYork, 2026, time.March, 8, 2, 30, 0, 0)
	assert.Equal(t, time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC), gap.UTC())

	// Fall back: 01:30 happens twice; fold=0 is the first (-04:00).
	overlap := LocalFold0(newYork, 2026, time.November, 1, 1, 30, 0, 0)
	assert.Equal(t, time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), overlap.UTC())

	plain := LocalFold0(newYork, 2026, time.January, 5, 3, 30, 0, 0)
	assert.Equal(t, time.Date(2026, 1, 5, 8, 30, 0, 0, time.UTC), plain.UTC())

	fixed := LocalFold0(time.FixedZone("", 3600), 2026, time.January, 5, 3, 30, 0, 0)
	assert.Equal(t, time.Date(2026, 1, 5, 2, 30, 0, 0, time.UTC), fixed.UTC())
}
