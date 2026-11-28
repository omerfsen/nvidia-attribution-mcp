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
	"unicode/utf8"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// observationWriter writes an ObservationV2 straight into one buffer: the context, then each
// entry encoded on its own and appended, already escaped, to the "body" string. It gives the
// bytes wire.Encode(wire.Observation{...}) gives for the same entries, without the entry list,
// the encoded list or its string copy, so a window of a million short lines costs about the
// size of its output.
type observationWriter struct {
	err       error
	enc       *json.Encoder
	resources []wire.Resource
	scratch   bytes.Buffer
	out       []byte
	entry     wire.Entry
	ts        int64
	// listBytes is the length of the encoded entry list (the body before escaping).
	listBytes int
	count     int
	over      bool
}

func newObservationWriter(context []byte, sizeHint int) *observationWriter {
	w := &observationWriter{listBytes: 1}
	w.enc = json.NewEncoder(&w.scratch)
	w.enc.SetEscapeHTML(false)

	w.out = make([]byte, 0, len(context)+sizeHint+32)
	w.out = append(w.out, `{"context":`...)
	w.out = append(w.out, context...)
	w.out = append(w.out, `,"body":"[`...)

	return w
}

// add appends one entry. Past maxEncodedBytes of encoded list nothing more is written; the
// entries are still counted.
func (w *observationWriter) add(body string, ts int64, dated bool) {
	w.count++

	if w.over || w.err != nil {
		return
	}

	w.entry = wire.Entry{Body: body}
	if dated {
		w.ts = ts
		w.entry.TS, w.entry.Resources = &w.ts, w.resources
	}

	w.scratch.Reset()

	if err := w.enc.Encode(&w.entry); err != nil {
		w.err = err
		return
	}

	encoded := bytes.TrimSuffix(w.scratch.Bytes(), []byte("\n"))

	if w.count > 1 {
		w.out = append(w.out, ',')
		w.listBytes++
	}

	w.listBytes += len(encoded)
	if w.listBytes+1 > maxEncodedBytes {
		w.over = true
		return
	}

	w.out = appendJSONStringBody(w.out, encoded)
}

// finish closes the observation. kind is non-empty when it must not be sent.
func (w *observationWriter) finish() ([]byte, string) {
	switch {
	case w.err != nil:
		return nil, logroot.KindReadError
	case w.over || w.listBytes+1 > maxEncodedBytes:
		return nil, KindTooLargeEncoded
	}

	w.out = append(w.out, `]"}`...)

	if len(w.out) > maxEncodedBytes {
		return nil, KindTooLargeEncoded
	}

	return w.out, ""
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
