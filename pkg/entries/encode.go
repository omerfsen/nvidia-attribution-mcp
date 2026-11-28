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
	"strconv"
	"unicode/utf8"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// observationWriter writes an ObservationV2 straight into one buffer: the context, then each
// entry, escaped twice (once as the entry list's JSON, once as the "body" string), in one
// pass over its text. It gives the bytes wire.Encode(wire.Observation{...}) gives for the
// same entries, without the entry list, the encoded list or its string copy. The caller first
// measures every entry (entryLen), so an observation over the cap is refused before any
// output is allocated, and one under it is allocated once, at its exact size.
type observationWriter struct {
	out []byte
	// head is {"context":<context>,"body":"[ .
	head []byte
	// The entry frames, already escaped for the outer string: a dated entry is
	// datedOpen <ts> bodyOpen <body> datedClose, an undated one undatedOpen <body> undatedClose.
	datedOpen    string
	bodyOpen     string
	datedClose   string
	undatedOpen  string
	undatedClose string
	count        int
}

func newObservationWriter(context []byte, resources []wire.Resource) (*observationWriter, error) {
	outer := func(inner string) string { return string(appendJSONStringBody(nil, []byte(inner))) }

	w := &observationWriter{
		datedOpen:    outer(`{"ts":`),
		bodyOpen:     outer(`,"body":"`),
		datedClose:   outer(`"}`),
		undatedOpen:  outer(`{"body":"`),
		undatedClose: outer(`"}`),
	}

	if resources != nil {
		encoded, err := wire.Encode(resources)
		if err != nil {
			return nil, err
		}

		w.datedClose = outer(`","resources":` + string(encoded) + `}`)
	}

	w.head = append(append(append([]byte{}, `{"context":`...), context...), `,"body":"[`...)

	return w, nil
}

// entryLen is the number of bytes add writes for this entry, not counting its comma.
func (w *observationWriter) entryLen(body string, ts int64, dated bool) int {
	if !dated {
		return len(w.undatedOpen) + doubleEscapedLen(body) + len(w.undatedClose)
	}

	var digits [24]byte

	return len(w.datedOpen) + len(strconv.AppendInt(digits[:0], ts, 10)) + len(w.bodyOpen) +
		doubleEscapedLen(body) + len(w.datedClose)
}

// total is the size of the whole observation for count entries whose entryLen add up to sum.
func (w *observationWriter) total(sum, count int) int {
	return len(w.head) + sum + max(count-1, 0) + len(`]"}`)
}

// start allocates the output at its measured size.
func (w *observationWriter) start(size int) {
	w.out = make([]byte, 0, size)
	w.out = append(w.out, w.head...)
}

// add appends one entry.
func (w *observationWriter) add(body string, ts int64, dated bool) {
	w.count++

	if w.count > 1 {
		w.out = append(w.out, ',')
	}

	if !dated {
		w.out = append(w.out, w.undatedOpen...)
		w.out = appendDoubleEscaped(w.out, body)
		w.out = append(w.out, w.undatedClose...)

		return
	}

	w.out = append(w.out, w.datedOpen...)
	w.out = strconv.AppendInt(w.out, ts, 10)
	w.out = append(w.out, w.bodyOpen...)
	w.out = appendDoubleEscaped(w.out, body)
	w.out = append(w.out, w.datedClose...)
}

// finish closes the observation. kind is non-empty when it must not be sent; the size was
// checked before start, so this only guards a measuring mistake.
func (w *observationWriter) finish() ([]byte, string) {
	w.out = append(w.out, `]"}`...)

	if len(w.out) > maxEncodedBytes {
		return nil, KindTooLargeEncoded
	}

	return w.out, ""
}

// doubleEscaped[c] is what one ASCII byte becomes once escaped as a JSON string and then
// escaped again; "" when it stays as is. lineSeparators holds the same for U+2028 and U+2029.
// Both are built from appendJSONStringBody, so they cannot drift from it.
var (
	doubleEscaped  [utf8.RuneSelf]string
	lineSeparators [2]string
)

func init() {
	twice := func(s string) string {
		return string(appendJSONStringBody(nil, appendJSONStringBody(nil, []byte(s))))
	}

	for c := range utf8.RuneSelf {
		if e := twice(string(rune(c))); len(e) != 1 {
			doubleEscaped[c] = e
		}
	}

	lineSeparators = [2]string{twice("\u2028"), twice("\u2029")}
}

// appendDoubleEscaped appends s as appendJSONStringBody(appendJSONStringBody(s)) would, in
// one pass and with no copy in between.
func appendDoubleEscaped(dst []byte, s string) []byte {
	start := 0

	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if e := doubleEscaped[c]; e != "" {
				dst = append(dst, s[start:i]...)
				dst = append(dst, e...)
				start = i + 1
			}

			i++

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\xef\xbf\xbd"...) // U+FFFD, raw both times
		case r == '\u2028' || r == '\u2029':
			dst = append(dst, s[start:i]...)
			dst = append(dst, lineSeparators[r-'\u2028']...)
		default:
			i += size
			continue
		}

		i += size
		start = i
	}

	return append(dst, s[start:]...)
}

// doubleEscapedLen is len(appendDoubleEscaped(nil, s)), without writing anything.
func doubleEscapedLen(s string) int {
	n := len(s)

	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if e := doubleEscaped[c]; e != "" {
				n += len(e) - 1
			}

			i++

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			n += len("\xef\xbf\xbd") - 1
		case r == '\u2028' || r == '\u2029':
			n += len(lineSeparators[r-'\u2028']) - size
		}

		i += size
	}

	return n
}

const hexDigits = "0123456789abcdef"

// appendJSONStringBody appends s escaped as the inside of a JSON string, exactly as
// encoding/json does with HTML escaping off: '"' and '\\' escaped, \b \f \n \r \t short,
// other control bytes as \u00XX, U+2028 and U+2029 as \u2028 and \u2029, each invalid UTF-8 byte as a
// raw U+FFFD, everything else as is. (The text is decoded with DecodeReplace first, so it
// holds no invalid UTF-8; the case is kept so the escaper equals encoding/json on any input.)
func appendJSONStringBody(dst, s []byte) []byte {
	start := 0

	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}

			dst = append(dst, s[start:i]...)

			switch c {
			case '\\', '"':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xF])
			}

			i++
			start = i

			continue
		}

		r, size := utf8.DecodeRune(s[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\xef\xbf\xbd"...) // U+FFFD, unescaped, as encoding/json writes it
		case r == '\u2028' || r == '\u2029':
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0xF])
		default:
			i += size
			continue
		}

		i += size
		start = i
	}

	return append(dst, s[start:]...)
}
