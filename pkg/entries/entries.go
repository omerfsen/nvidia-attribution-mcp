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
	"regexp"
	"strings"
	"time"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/isotime"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// Applog splits text on "\n" exactly, as the Blueprint's entries_from_text: "\r" is kept,
// and so are empty entries, including the one after a final newline. Only the body is set;
// the Service reads times and ranks itself. At most limit entries are returned, the last
// ones, and cut says whether earlier ones were dropped.
func Applog(text string, limit int) (out []wire.Entry, cut bool) {
	tail, cut := applogTail(text, limit)
	out = make([]wire.Entry, 0, strings.Count(tail, "\n")+1)

	eachPiece(tail, func(line string) { out = append(out, wire.Entry{Body: line}) })

	return out, cut
}

// applogTail returns the end of text that holds its last limit "\n"-separated pieces,
// found by walking back from the end, so a window of newlines costs nothing per line.
func applogTail(text string, limit int) (string, bool) {
	end := len(text)

	for range max(limit, 1) {
		i := strings.LastIndexByte(text[:end], '\n')
		if i < 0 {
			return text, false
		}

		end = i
	}

	return text[end+1:], true
}

// eachPiece calls fn for each piece of text split on "\n", as strings.Split would return
// them, without building the list.
func eachPiece(text string, fn func(string)) {
	for {
		line, rest, found := strings.Cut(text, "\n")
		fn(line)

		if !found {
			return
		}

		text = rest
	}
}

// Syslog returns one entry per dated, non-empty line, each declaring node (as written in
// the row) and the line's time in nanoseconds. undated counts the lines dropped because no
// supported timestamp starts them: they are reported, never guessed. At most limit entries
// are returned, the last dated ones, and cut says whether earlier ones were dropped; undated
// counts the whole text. The entries share one Resources slice.
//
// Lines are split on "\n", "\r\n" and "\r". windowEnd gives the year to a yearless RFC 3164
// time; zone is where an offsetless time (RFC 3164, dmesg -T) is read.
func Syslog(text string, windowEnd time.Time, zone *time.Location, node string, limit int) (
	out []wire.Entry, undated int, cut bool,
) {
	out = []wire.Entry{}
	resources := nodeResources(node)

	undated, cut = syslogLines(text, windowEnd, zone, limit, func(line string, ts int64) {
		out = append(out, wire.Entry{Body: line, TS: &ts, Resources: resources})
	})

	return out, undated, cut
}

func nodeResources(node string) []wire.Resource {
	if node == "" {
		return nil
	}

	return []wire.Resource{{Kind: "node", Hostname: node}}
}

// syslogLines calls emit for the last limit dated lines of text, in order, and counts the
// undated ones. It walks the text twice, keeping nothing but counts: once to count the dated
// lines, then to skip the ones over the limit and emit the rest. No list of lines is built.
func syslogLines(text string, windowEnd time.Time, zone *time.Location, limit int,
	emit func(line string, ts int64),
) (undated int, cut bool) {
	dated, undated := syslogCount(text, windowEnd, zone, nil)

	skip := 0
	if dated > limit {
		skip, cut = dated-limit, true
	}

	syslogEmit(text, windowEnd, zone, skip, emit)

	return undated, cut
}

// syslogCount counts the dated and undated non-empty lines of text, calling each (when not
// nil) for every dated one.
func syslogCount(text string, windowEnd time.Time, zone *time.Location, each func(line string, ts int64)) (
	dated, undated int,
) {
	eachLine(text, func(line string) {
		if line == "" {
			return
		}

		when, ok := LineTime(line, windowEnd, zone)
		if !ok {
			undated++
			return
		}

		dated++

		if each != nil {
			each(line, isotime.UnixNano(when))
		}
	})

	return dated, undated
}

// syslogEmit calls emit for the dated non-empty lines of text after the first skip of them.
func syslogEmit(text string, windowEnd time.Time, zone *time.Location, skip int, emit func(line string, ts int64)) {
	eachLine(text, func(line string) {
		if line == "" {
			return
		}

		when, ok := LineTime(line, windowEnd, zone)

		switch {
		case !ok:
		case skip > 0:
			skip--
		default:
			emit(line, isotime.UnixNano(when))
		}
	})
}

// eachLine calls fn for each line of text split on "\n", "\r\n" and "\r", without building
// the list. A final terminator ends the last line; it does not start an empty one. Python's
// str.splitlines also splits on \v, \f, \x1c-\x1e, \x85, U+2028 and U+2029; this connector
// does not, so a tenant-written message cannot start a new "line" with those.
func eachLine(text string, fn func(string)) {
	start := 0

	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			fn(text[start:i])
			start = i + 1
		case '\r':
			fn(text[start:i])

			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}

			start = i + 1
		}
	}

	if start < len(text) {
		fn(text[start:])
	}
}

// leadingFields returns the first three fields of line, split on ASCII space, tab, vertical
// tab and form feed, and how many there are (at most 3). Nothing is allocated.
func leadingFields(line string) (parts [3]string, n int) {
	isSpace := func(c byte) bool {
		return c == ' ' || c == '\t' || c == '\v' || c == '\f' || c == '\n' || c == '\r'
	}

	for i := 0; i < len(line) && n < len(parts); {
		if isSpace(line[i]) {
			i++
			continue
		}

		start := i
		for i < len(line) && !isSpace(line[i]) {
			i++
		}

		parts[n] = line[start:i]
		n++
	}

	return parts, n
}

var (
	rfc5424Header = regexp.MustCompile(`^<[0-9]+>[0-9]+$`)
	rfc3164Time   = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2}$`)
	// `dmesg -T`: "[Mon Sep 13 04:12:01 2026]" at the very start of the line.
	dmesgCtime = regexp.MustCompile(`^\[([A-Z][a-z]{2}) ([A-Z][a-z]{2}) ([ 0-9]?[0-9]) ` +
		`([0-9]{2}):([0-9]{2}):([0-9]{2}) ([0-9]{4})\]`)
	months = map[string]time.Month{
		"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
		"Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12,
	}
	weekdays = map[string]bool{"Mon": true, "Tue": true, "Wed": true, "Thu": true, "Fri": true, "Sat": true, "Sun": true}
)

// LineTime dates a syslog line from its first token, in this order: RFC 3339; an RFC 5424
// header ("<34>1") then RFC 3339; a `dmesg -T` ctime at the start of the line; RFC 3164
// ("Jan  5 11:59:03"), whose year is that of windowEnd in zone, or the year before: the
// latest that is not after windowEnd. Offsetless times are read in zone with Python's
// fold=0 rule. Anything else is undated.
func LineTime(line string, windowEnd time.Time, zone *time.Location) (time.Time, bool) {
	parts, n := leadingFields(line)
	if n == 0 {
		return time.Time{}, false
	}

	if when, ok := isotime.ParseRFC3339(parts[0]); ok {
		return when, true
	}

	if n >= 2 && rfc5424Header.MatchString(parts[0]) {
		if when, ok := isotime.ParseRFC3339(parts[1]); ok {
			return when, true
		}
	}

	if match := dmesgCtime.FindStringSubmatch(line); match != nil {
		// As upstream: a bracketed ctime that does not parse leaves the line undated.
		return dmesgTime(match, zone)
	}

	return rfc3164(parts[:n], windowEnd, zone)
}

func dmesgTime(match []string, zone *time.Location) (time.Time, bool) {
	month, ok := months[match[2]]
	if !ok || !weekdays[match[1]] {
		return time.Time{}, false
	}

	day, ok1 := isotime.Digits(strings.TrimLeft(match[3], " "))
	hour, ok2 := isotime.Digits(match[4])
	minute, ok3 := isotime.Digits(match[5])
	second, ok4 := isotime.Digits(match[6])
	year, ok5 := isotime.Digits(match[7])

	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return time.Time{}, false
	}

	return local(zone, year, month, day, hour, minute, second)
}

func rfc3164(parts []string, windowEnd time.Time, zone *time.Location) (time.Time, bool) {
	if len(parts) < 3 || !rfc3164Time.MatchString(parts[2]) {
		return time.Time{}, false
	}

	month, ok := months[parts[0]]
	if !ok {
		return time.Time{}, false
	}

	day, ok := asciiInt(parts[1])
	if !ok {
		return time.Time{}, false
	}

	hour, _ := isotime.Digits(parts[2][0:2])
	minute, _ := isotime.Digits(parts[2][3:5])
	second, _ := isotime.Digits(parts[2][6:8])

	// No year on the wire: take the latest candidate that has not run past the window end, so
	// a December line read in January lands last year. A date that does not exist that year
	// (Feb 29) moves on to the year before.
	localEnd := windowEnd.In(zone)
	for _, year := range []int{localEnd.Year(), localEnd.Year() - 1} {
		when, ok := local(zone, year, month, day, hour, minute, second)
		if ok && !when.After(windowEnd) {
			return when, true
		}
	}

	return time.Time{}, false
}

// asciiInt reads a non-empty run of ASCII digits of any length, leading zeros allowed.
func asciiInt(text string) (int, bool) {
	trimmed := strings.TrimLeft(text, "0")
	if text == "" || strings.Trim(text, "0123456789") != "" {
		return 0, false
	}

	if trimmed == "" {
		return 0, true
	}

	return isotime.Digits(trimmed)
}

// local is datetime(year, month, day, hour, minute, second, tzinfo=zone): refused when a
// field is out of range, and outside the instants an int64 of nanoseconds can hold.
func local(zone *time.Location, year int, month time.Month, day, hour, minute, second int) (time.Time, bool) {
	if !isotime.ValidDate(year, month, day) || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}

	when := isotime.LocalFold0(zone, year, month, day, hour, minute, second, 0)

	return when, isotime.InNanosecondRange(when)
}
