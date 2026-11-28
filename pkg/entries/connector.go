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
	root     WindowReader
	inv      *logroot.Inventory
	Reports  map[string]*SourceReport
	files    []*logroot.File
	Prepared []Prepared
	Warnings []logroot.Warning
	next     int
}

// WindowReader reads a hashed file's window again, refusing a file that changed. *logroot.Root
// is one; tests wrap it to count reads.
type WindowReader interface {
	ReadWindow(f *logroot.File) ([]byte, error)
}

// NewConnector prepares a connector over a hashed inventory.
func NewConnector(root WindowReader, inv *logroot.Inventory) *Connector {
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
// not be sent. The cap of maxEntries is applied while the window is split. Every entry is
// measured before anything is written, so a window that would encode over maxEncodedBytes is
// refused without building any output, and one under it is written once into a buffer of its
// exact size: the memory it costs is the decoded text plus that one buffer (at most
// maxEncodedBytes), whatever the lines are.
func Observation(row *logroot.Row, source, node string, data []byte) ([]byte, Prepared, string) {
	text := DecodeReplace(data)

	var prepared Prepared

	encodedContext, err := wire.Encode(Context(row, source))
	if err != nil {
		return nil, prepared, logroot.KindReadError
	}

	var resources []wire.Resource
	if source != wire.SourceApplog {
		resources = nodeResources(node)
	}

	w, err := newObservationWriter(encodedContext, resources)
	if err != nil {
		return nil, prepared, logroot.KindReadError
	}

	if source == wire.SourceApplog {
		var tail string

		tail, prepared.EntriesCut = applogTail(text, maxEntries)

		sum, count := 0, 0
		eachPiece(tail, func(line string) { sum, count = sum+w.entryLen(line, 0, false), count+1 })

		prepared.Entries = count

		size := w.total(sum, count)
		if size > maxEncodedBytes {
			return nil, prepared, KindTooLargeEncoded
		}

		w.start(size)

		eachPiece(tail, func(line string) { w.add(line, 0, false) })

		return finishObservation(w, prepared)
	}

	// One pass dates and measures every line; a second measures again only when the entry cap
	// cut the first ones.
	sum := 0
	dated, undated := syslogCount(text, row.End, row.LineZone, func(line string, ts int64) {
		sum += w.entryLen(line, ts, true)
	})

	skip := 0
	if dated > maxEntries {
		skip, sum = dated-maxEntries, 0

		syslogEmit(text, row.End, row.LineZone, skip, func(line string, ts int64) { sum += w.entryLen(line, ts, true) })
	}

	prepared.Undated, prepared.EntriesCut, prepared.Entries = undated, skip > 0, dated-skip

	size := w.total(sum, prepared.Entries)
	if size > maxEncodedBytes {
		return nil, prepared, KindTooLargeEncoded
	}

	w.start(size)
	syslogEmit(text, row.End, row.LineZone, skip, func(line string, ts int64) { w.add(line, ts, true) })

	return finishObservation(w, prepared)
}

func finishObservation(w *observationWriter, prepared Prepared) ([]byte, Prepared, string) {
	body, kind := w.finish()
	if kind != "" {
		return nil, prepared, kind
	}

	prepared.Bytes = len(body)

	return body, prepared, ""
}
