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
	"strings"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// Limits on what is sent (design B5).
const (
	// MaxEntries per observation; above it the last ones are kept.
	MaxEntries = 1_000_000
	// MaxEncodedBytes per encoded observation; a larger one is skipped.
	MaxEncodedBytes = 48 << 20
)

// maxEntries and maxEncodedBytes are the limits; tests lower them.
var (
	maxEntries      = MaxEntries
	maxEncodedBytes = MaxEncodedBytes
)

// Skip and drop kinds the connector adds.
const (
	KindTooLargeEncoded = "too_large_encoded"
	DropUndated         = "undated"
)

// Prepared is one observation the connector built, at the index an Item's Ref names.
type Prepared struct {
	File *logroot.File
	// Entries is how many entries were sent; Undated how many syslog lines had no time.
	Entries    int
	Undated    int
	Bytes      int
	EntriesCut bool
}

// SourceReport counts one source's files and lines.
type SourceReport struct {
	Skipped map[string]int
	// Dropped counts lines dropped here, by reason (undated).
	Dropped   map[string]int
	Source    string
	Prepared  int
	FilesCut  int
	BytesRead int64
}

// Connector yields one encoded observation per file of an inventory, in sending order,
// reading each file only when it is asked for the next one. Its Next is a svcclient.Plan's
// Next.
type Connector struct {
	root     *logroot.Root
	inv      *logroot.Inventory
	Reports  map[string]*SourceReport
	files    []*logroot.File
	Prepared []Prepared
	Warnings []logroot.Warning
	next     int
}

// NewConnector prepares a connector over a hashed inventory.
func NewConnector(root *logroot.Root, inv *logroot.Inventory) *Connector {
	c := &Connector{
		root: root, inv: inv, files: inv.Files(), Prepared: []Prepared{}, Warnings: []logroot.Warning{},
		Reports: map[string]*SourceReport{},
	}

	for _, source := range []string{wire.SourceApplog, wire.SourceSyslog} {
		c.Reports[source] = &SourceReport{Source: source, Skipped: map[string]int{}, Dropped: map[string]int{}}
	}

	return c
}

// Next builds the next observation, skipping (with a warning) any file that changed since
// it was hashed, can no longer be read, or encodes to more than 48 MiB.
func (c *Connector) Next(ctx context.Context) (svcclient.Item, bool) {
	for c.next < len(c.files) {
		if ctx.Err() != nil {
			return svcclient.Item{}, false
		}

		file := c.files[c.next]
		c.next++

		report := c.Reports[file.Source]

		body, prepared, kind := c.build(file)
		if kind != "" {
			report.Skipped[kind]++
			c.Warnings = append(c.Warnings, logroot.Warning{Resource: file.Resource(c.inv.Row.JobID), Kind: kind})

			continue
		}

		report.Prepared++
		report.BytesRead += file.WindowLen

		if file.Cut || prepared.EntriesCut {
			report.FilesCut++
		}

		if prepared.Undated > 0 {
			report.Dropped[DropUndated] += prepared.Undated
		}

		c.Prepared = append(c.Prepared, prepared)

		return svcclient.Item{Ref: len(c.Prepared) - 1, Body: body}, true
	}

	return svcclient.Item{}, false
}

func (c *Connector) build(file *logroot.File) ([]byte, Prepared, string) {
	data, err := c.root.ReadWindow(file)
	if err != nil {
		return nil, Prepared{}, logroot.KindOf(err)
	}

	body, prepared, kind := Observation(c.inv.Row, file.Source, file.Node, data)
	prepared.File = file

	return body, prepared, kind
}

// Observation encodes one file window as an ObservationV2. kind is non-empty when it must
// not be sent. The cap of maxEntries is applied while the window is split, and entries are
// encoded one at a time into the output, so memory stays near the window and output sizes
// whatever the lines are.
func Observation(row *logroot.Row, source, node string, data []byte) ([]byte, Prepared, string) {
	text := DecodeReplace(data)

	var prepared Prepared

	encodedContext, err := wire.Encode(Context(row, source))
	if err != nil {
		return nil, prepared, logroot.KindReadError
	}

	if source == wire.SourceApplog {
		var tail string

		tail, prepared.EntriesCut = applogTail(text, maxEntries)

		// Each piece encodes to at least {\"body\":\"\"}, plus a comma, plus its own bytes.
		pieces := strings.Count(tail, "\n") + 1
		w := newObservationWriter(encodedContext, min(len(tail)+pieces*len(`{\"body\":\"\"},`), maxEncodedBytes))

		eachPiece(tail, func(line string) { w.add(line, 0, false) })

		return finishObservation(w, prepared)
	}

	w := newObservationWriter(encodedContext, min(len(text), maxEncodedBytes))
	w.resources = nodeResources(node)

	prepared.Undated, prepared.EntriesCut = syslogLines(text, row.End, row.LineZone, maxEntries,
		func(line string, ts int64) { w.add(line, ts, true) })

	return finishObservation(w, prepared)
}

func finishObservation(w *observationWriter, prepared Prepared) ([]byte, Prepared, string) {
	prepared.Entries = w.count

	body, kind := w.finish()
	if kind != "" {
		return nil, prepared, kind
	}

	prepared.Bytes = len(body)

	return body, prepared, ""
}
