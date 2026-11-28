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

// Package isotime parses and writes the timestamps this server shares with the pinned
// Blueprint: RFC 3339 in ASCII, read the way Python's datetime.fromisoformat reads that
// subset, and written the way datetime.isoformat writes it.
package isotime

import (
	"strconv"
	"time"
)

// The instants an int64 count of nanoseconds since the epoch can hold, which is what the
// Service's entry ts carries. Python has no such limit; a line outside this range is undated.
var (
	minInstant = time.Unix(0, -1<<63+int64(time.Millisecond)).UTC()
	maxInstant = time.Unix(0, 1<<63-1-int64(time.Millisecond)).UTC()
)

// ParseRFC3339 reads YYYY-MM-DD(T|t)HH:MM:SS[.fraction](Z|+HH:MM|-HH:MM), ASCII only.
// Fractions past six digits are truncated to the microsecond, as Python 3.12 does. Every
// field must be in range (no second 60, no hour 24, offsets under 24 hours), and the year
// at least 1. ok is false for anything else, including a naive time with no offset.
func ParseRFC3339(token string) (t time.Time, ok bool) {
	if len(token) < len("2006-01-02T15:04:05Z") {
		return time.Time{}, false
	}

	year, ok1 := digits(token[0:4])
	month, ok2 := digits(token[5:7])
	day, ok3 := digits(token[8:10])
	hour, ok4 := digits(token[11:13])
	minute, ok5 := digits(token[14:16])
	second, ok6 := digits(token[17:19])

	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || token[4] != '-' || token[7] != '-' ||
		(token[10] != 'T' && token[10] != 't') || token[13] != ':' || token[16] != ':' {
		return time.Time{}, false
	}

	rest := token[19:]
	micro := 0

	if rest != "" && rest[0] == '.' {
		end := 1
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}

		fraction := rest[1:end]
		if fraction == "" {
			return time.Time{}, false
		}

		// Pad or truncate to six digits.
		padded := (fraction + "000000")[:6]
		micro, _ = digits(padded)
		rest = rest[end:]
	}

	offset, ok := parseOffset(rest)
	if !ok {
		return time.Time{}, false
	}

	if !validDate(year, month, day) || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}

	zone := time.UTC
	if rest != "Z" {
		zone = time.FixedZone("", offset)
	}

	t = time.Date(year, time.Month(month), day, hour, minute, second, micro*1000, zone)
	if !InNanosecondRange(t) {
		return time.Time{}, false
	}

	return t, true
}

func parseOffset(text string) (seconds int, ok bool) {
	if text == "Z" {
		return 0, true
	}

	if len(text) != len("+00:00") || (text[0] != '+' && text[0] != '-') || text[3] != ':' {
		return 0, false
	}

	hours, ok1 := digits(text[1:3])
	minutes, ok2 := digits(text[4:6])

	if !ok1 || !ok2 || hours > 23 || minutes > 59 {
		return 0, false
	}

	seconds = hours*3600 + minutes*60
	if text[0] == '-' {
		seconds = -seconds
	}

	return seconds, true
}

// digits reads a non-empty run of ASCII digits, at most nine.
func digits(text string) (int, bool) {
	if text == "" || len(text) > 9 {
		return 0, false
	}

	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}

	value, err := strconv.Atoi(text)

	return value, err == nil
}

// Digits is digits for other packages: a non-empty run of at most nine ASCII digits.
func Digits(text string) (int, bool) { return digits(text) }

func validDate(year, month, day int) bool {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return false
	}

	return day <= daysIn(year, time.Month(month))
}

// ValidDate reports whether the calendar date exists (year 1 to 9999, as Python's datetime).
func ValidDate(year int, month time.Month, day int) bool { return validDate(year, int(month), day) }

func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// InNanosecondRange reports whether t fits an int64 count of nanoseconds since the epoch.
func InNanosecondRange(t time.Time) bool {
	return !t.Before(minInstant) && !t.After(maxInstant)
}

// UnixNano is the Blueprint's _unix_ns: whole microseconds since the epoch, times 1000.
func UnixNano(t time.Time) int64 {
	micro := t.UnixMicro()
	return micro * 1000
}

// FormatPython writes t as Python's datetime.isoformat does for an aware datetime with a
// whole-minute offset: YYYY-MM-DDTHH:MM:SS[.ffffff]+HH:MM, and +00:00 for UTC.
func FormatPython(t time.Time) string {
	_, offset := t.Zone()

	layout := "2006-01-02T15:04:05"
	if t.Nanosecond()/1000 != 0 {
		layout += ".000000"
	}

	text := t.Truncate(time.Microsecond).Format(layout)

	sign := byte('+')
	if offset < 0 {
		sign = '-'
		offset = -offset
	}

	text += string(sign) + twoDigits(offset/3600) + ":" + twoDigits(offset%3600/60)
	if seconds := offset % 60; seconds != 0 {
		text += ":" + twoDigits(seconds)
	}

	return text
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}

	return strconv.Itoa(n)
}

// LocalFold0 is datetime(year, month, day, hour, minute, second, tzinfo=loc) in Python:
// a wall time read in loc with fold=0. In an overlap (clocks set back) it is the first
// occurrence; in a gap (clocks set forward) it uses the offset in effect before the
// transition, so 02:30 in a spring-forward gap lands at 03:30 after it. Go's time.Date does
// not promise either choice, so this does not use it for the zone.
func LocalFold0(loc *time.Location, year int, month time.Month, day, hour, minute, second, nanosecond int) time.Time {
	wall := time.Date(year, month, day, hour, minute, second, nanosecond, time.UTC)

	// The offsets in effect a day either side of the wall time cover any single transition.
	_, before := wall.Add(-24 * time.Hour).In(loc).Zone()
	_, after := wall.Add(24 * time.Hour).In(loc).Zone()

	first := wall.Add(-time.Duration(before) * time.Second).In(loc)
	if sameWall(first, wall) {
		return first
	}

	second2 := wall.Add(-time.Duration(after) * time.Second).In(loc)
	if sameWall(second2, wall) {
		return second2
	}

	// In a gap: the offset before the transition.
	return first
}

func sameWall(t, wall time.Time) bool {
	y, mo, d := t.Date()
	h, mi, s := t.Clock()
	wy, wmo, wd := wall.Date()
	wh, wmi, ws := wall.Clock()

	return y == wy && mo == wmo && d == wd && h == wh && mi == wmi && s == ws && t.Nanosecond() == wall.Nanosecond()
}
