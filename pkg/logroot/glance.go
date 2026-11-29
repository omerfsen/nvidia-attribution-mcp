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

package logroot

import (
	"errors"
	"io"
	"io/fs"
	"os"
)

// Glance is a cheap look at one job's directories for a job list: one readdir of the job's
// applog directory and one Lstat per node directory. No file is opened.
type Glance struct {
	// Warnings are what could not be read or was refused: at most MaxGlanceWarnings, then a
	// warnings_truncated mark. Harmless kinds (an empty file, a writable directory) are left
	// out; describe_job lists those.
	Warnings        []Warning
	ApplogFiles     int
	ApplogBytes     int64
	NodeDirsPresent int
	NodeDirsMissing int
	// Partial: something could not be read, so the counts are not the job's whole logs.
	Partial bool
}

// MaxGlanceWarnings bounds the warnings one job shows in a job list.
const MaxGlanceWarnings = 2

// maxGlanceEntries bounds how many names the applog listing reads.
const maxGlanceEntries = 4 * MaxNodes

// Glance counts the regular files with usable names directly in applog/<job_id> (with
// their sizes, from readdir and lstat; at most the 64 that would be sent) and which of the
// row's node directories exist in syslog/<job_id>. A directory that exists but cannot be
// read, or is a symlink or not a directory, is a warning and makes the glance partial: it is
// never counted as missing in silence.
func (r *Root) Glance(row *Row) Glance {
	out := Glance{NodeDirsMissing: len(row.Nodes), Warnings: []Warning{}}
	inv := &Inventory{Row: row, Skipped: map[string]int{}}

	if top, ok := r.openDir(inv, r.root, "applog", "applog", map[string]int{}); ok {
		resource := "applog/" + row.JobID
		if job, ok := r.openDir(inv, top, row.JobID, resource, map[string]int{}); ok {
			if !r.eachEntry(job, func(name string, regular bool) {
				if !regular || out.ApplogFiles >= MaxFilesPerDir {
					return
				}

				if info, err := job.Lstat(name); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
					out.ApplogFiles++
					out.ApplogBytes += info.Size()
				}
			}) {
				inv.warn(resource, KindReadError)
			}

			_ = job.Close()
		}

		_ = top.Close()
	}

	if top, ok := r.openDir(inv, r.root, "syslog", "syslog", map[string]int{}); ok {
		resource := "syslog/" + row.JobID
		if job, ok := r.openDir(inv, top, row.JobID, resource, map[string]int{}); ok {
			for _, node := range row.Nodes {
				info, err := job.Lstat(node)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}

				// It exists: present, or a warning, never missing.
				out.NodeDirsMissing--

				switch {
				case err != nil:
					inv.warn(resource+"/"+node, KindReadError)
				case info.Mode()&fs.ModeSymlink != 0:
					inv.warn(resource+"/"+node, KindSymlink)
				case !info.IsDir():
					inv.warn(resource+"/"+node, KindNotRegular)
				default:
					out.NodeDirsPresent++
				}
			}

			_ = job.Close()
		}

		_ = top.Close()
	}

	for _, w := range inv.Warnings {
		if !LossKind(w.Kind) {
			continue
		}

		out.Partial = true

		if len(out.Warnings) == MaxGlanceWarnings {
			out.Warnings = append(out.Warnings, Warning{Resource: "applog+syslog", Kind: KindWarningsTruncated})
			break
		}

		out.Warnings = append(out.Warnings, w)
	}

	out.Partial = out.Partial || inv.LossDropped

	return out
}

// eachEntry calls fn with each entry of an opened directory that has a good name and is not
// compressed, and whether readdir says it is a regular file (a symlink is not). It reads at
// most maxGlanceEntries names, and reports false when the listing could not be read.
func (r *Root) eachEntry(dir *os.Root, fn func(name string, regular bool)) bool {
	listing, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = listing.Close() }()

	seen := 0

	for seen < maxGlanceEntries {
		entries, err := listing.ReadDir(readDirBatch)
		for _, entry := range entries {
			seen++

			name := entry.Name()
			if !goodName(name) {
				continue
			}

			_, kind := classify(entry)
			fn(name, kind == "")
		}

		switch {
		case errors.Is(err, io.EOF), err == nil && len(entries) == 0:
			return true
		case err != nil:
			return false
		}
	}

	return true
}
