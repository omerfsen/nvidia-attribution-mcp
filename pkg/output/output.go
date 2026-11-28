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

// Package output makes text from the Attribution Service and from logs safe to hand to a
// model: it strips control and format characters, caps sizes and says when it cut, and fences
// untrusted text with a marker chosen at random for each tool call. Taken from
// nvidia-health-validation-mcp's pkg/output, with the marker this server's design names.
package output

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Caps on what goes back to the caller (design B9, outputs).
const (
	// MaxServiceTextBytes caps one piece of text from the Service: a symptom name, the
	// verdict's detail, a decision node's reason.
	MaxServiceTextBytes = 300
	// MaxResultBytes caps one tool result's structured content, as JSON.
	MaxResultBytes = 64 << 10
	// MaxCatalogResultBytes caps attribution_explain_failure.
	MaxCatalogResultBytes = 16 << 10

	truncationSuffix = "…"
	markerPrefix     = "untrusted-text-"
)

// Clean removes control characters (C0 except tab, DEL, C1), format characters (bidi
// controls, zero-width characters), variation selectors and the other default-ignorable
// characters (Hangul fillers among them), private-use characters and line or paragraph separators,
// so text cannot drive a terminal or reorder what a reader sees. Newlines become spaces. It
// then cuts the text to limit bytes on a rune boundary and reports whether it cut.
func Clean(text string, limit int) (string, bool) {
	text = strings.ToValidUTF8(text, "")

	var out strings.Builder

	out.Grow(min(len(text), limit+len(truncationSuffix)))

	for _, r := range text {
		switch {
		case r == '\t':
			out.WriteRune(r)
		case r == '\n', r == '\r':
			out.WriteRune(' ')
		case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r),
			unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r),
			unicode.Is(unicode.Co, r), r == utf8.RuneError,
			unicode.Is(unicode.Variation_Selector, r), unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r):
			continue
		default:
			out.WriteRune(r)
		}

		// Stop early on huge input; the cut below still reports it.
		if out.Len() > limit+utf8.UTFMax {
			break
		}
	}

	cleaned, cut := Cut(out.String(), limit)
	if !cut && out.Len() > limit {
		cut = true
	}

	return cleaned, cut
}

// Cut keeps at most limit bytes of text, on a rune boundary, and reports whether it cut.
func Cut(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}

	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}

	return text[:end] + truncationSuffix, true
}

// Fence wraps untrusted text in a marker chosen at random for one tool call, so the text
// cannot close the fence itself.
type Fence struct {
	marker string
}

// NewFence picks a new random marker: untrusted-text- and 8 hex characters.
func NewFence() (*Fence, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return nil, fmt.Errorf("reading random bytes: %w", err)
	}

	return &Fence{marker: markerPrefix + hex.EncodeToString(random)}, nil
}

// Marker is the fence's name, given to the caller so it knows where data starts and ends.
func (f *Fence) Marker() string { return f.marker }

// Anything that looks like a marker, this call's or another, is replaced inside fenced text,
// so the text can neither close its fence nor open a fake one.
var markerLike = regexp.MustCompile(`(?i)untrusted-text-[0-9a-z]*`)

// Wrap cleans and caps text, then fences it. It reports whether the text was cut.
func (f *Fence) Wrap(text string, limit int) (string, bool) {
	cleaned, cut := Clean(text, limit)
	cleaned = markerLike.ReplaceAllString(cleaned, "[marker removed]")

	return "<" + f.marker + ">" + cleaned + "</" + f.marker + ">", cut
}

// Unwrap returns the text inside a fence made by any Fence, and whether s was fenced. Tests
// and the docs use it to compare fenced values across calls, whose markers differ.
func Unwrap(s string) (string, bool) {
	match := fenced.FindStringSubmatch(s)
	if match == nil || match[1] != match[3] {
		return s, false
	}

	return match[2], true
}

var fenced = regexp.MustCompile(`^<(untrusted-text-[0-9a-f]{8})>(.*)</(untrusted-text-[0-9a-f]{8})>$`)
