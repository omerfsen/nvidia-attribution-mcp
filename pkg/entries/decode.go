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

// Package entries is this server's own connector (upstream's R2 allows one): it turns log
// file windows into the Service's entry_timeseries observations, and a contexts.json row
// into the create body. It follows the pinned Blueprint where the corpus and upstream's own
// tests reach, and differs on purpose where listed in docs/build-log.md (strict RFC 3339,
// ASCII-only timestamp parsing, line splitting on \n, \r\n and \r only).
package entries

import (
	"strings"
	"unicode/utf8"
)

// DecodeReplace decodes UTF-8 as Python's bytes.decode("utf-8", errors="replace") does:
// one U+FFFD for each maximal invalid subpart. E2 82 41 becomes U+FFFD then "A", where Go's
// per-byte decoding would give two U+FFFD.
func DecodeReplace(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}

	// Size the result once: each invalid subpart becomes the three bytes of U+FFFD.
	size := 0

	for i := 0; i < len(data); {
		r, n := utf8.DecodeRune(data[i:])
		if r != utf8.RuneError || n > 1 {
			size, i = size+n, i+n
			continue
		}

		size, i = size+utf8.RuneLen(utf8.RuneError), i+maximalSubpart(data[i:])
	}

	var out strings.Builder

	out.Grow(size)

	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r != utf8.RuneError || size > 1 {
			out.Write(data[i : i+size])
			i += size

			continue
		}

		out.WriteRune(utf8.RuneError)
		i += maximalSubpart(data[i:])
	}

	return out.String()
}

// maximalSubpart is the length of the invalid sequence at the start of b: the lead byte and
// the continuation bytes that could still have completed it (Unicode 15, table 3-7).
func maximalSubpart(b []byte) int {
	lead := b[0]

	var need int

	low, high := byte(0x80), byte(0xBF)

	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead == 0xE0:
		need, low = 2, 0xA0
	case lead >= 0xE1 && lead <= 0xEC, lead == 0xEE, lead == 0xEF:
		need = 2
	case lead == 0xED:
		need, high = 2, 0x9F
	case lead == 0xF0:
		need, low = 3, 0x90
	case lead >= 0xF1 && lead <= 0xF3:
		need = 3
	case lead == 0xF4:
		need, high = 3, 0x8F
	default:
		return 1
	}

	n := 1
	for k := 0; k < need && n < len(b); k++ {
		c := b[n]
		if k == 0 && (c < low || c > high) || k > 0 && (c < 0x80 || c > 0xBF) {
			break
		}

		n++
	}

	return n
}
