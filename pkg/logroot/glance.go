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
	"os"
)

// Glance is a cheap look at one job's directories for a job list: one readdir of the job's
// applog directory and one of its syslog directory. No file is opened.
type Glance struct {
	ApplogFiles     int
	ApplogBytes     int64
	NodeDirsPresent int
	NodeDirsMissing int
}

// maxGlanceEntries bounds how many names one directory listing reads.
const maxGlanceEntries = 4 * MaxNodes

// Glance counts the regular files with usable names directly in applog/<job_id> (with
// their sizes, from readdir and lstat; at most the 64 that would be sent) and which of the
// row's node directories exist in syslog/<job_id>.
func (r *Root) Glance(row *Row) Glance {
	out := Glance{NodeDirsMissing: len(row.Nodes)}
	inv := &Inventory{Row: row, Skipped: map[string]int{}}

	if top, ok := r.openDir(inv, r.root, "applog", "applog", map[string]int{}); ok {
		if job, ok := r.openDir(inv, top, row.JobID, "applog/"+row.JobID, map[string]int{}); ok {
			r.eachEntry(job, func(name string, regular bool) {
				if !regular || out.ApplogFiles >= MaxFilesPerDir {
					return
				}

				if info, err := job.Lstat(name); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
					out.ApplogFiles++
					out.ApplogBytes += info.Size()
				}
			})

			_ = job.Close()
		}

		_ = top.Close()
	}

	nodes := map[string]bool{}
	for _, node := range row.Nodes {
		nodes[node] = true
	}

	if top, ok := r.openDir(inv, r.root, "syslog", "syslog", map[string]int{}); ok {
		if job, ok := r.openDir(inv, top, row.JobID, "syslog/"+row.JobID, map[string]int{}); ok {
			r.eachEntry(job, func(name string, _ bool) {
				if nodes[name] {
					delete(nodes, name)

					if info, err := job.Lstat(name); err == nil && info.IsDir() {
						out.NodeDirsPresent++
						out.NodeDirsMissing--
					}
				}
			})

			_ = job.Close()
		}

		_ = top.Close()
	}

	return out
}

// eachEntry calls fn with each entry of an opened directory that has a good name and is not
// compressed, and whether readdir says it is a regular file (a symlink is not). It reads at
// most maxGlanceEntries names.
func (r *Root) eachEntry(dir *os.Root, fn func(name string, regular bool)) {
	listing, err := dir.Open(".")
	if err != nil {
		return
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

		if errors.Is(err, io.EOF) || err != nil || len(entries) == 0 {
			return
		}
	}
}
