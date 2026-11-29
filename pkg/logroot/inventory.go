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
	"path"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// MaxFilesPerDir is how many files are read from one directory, by name order.
const MaxFilesPerDir = 64

const (
	maxNameBytes = 255
	readDirBatch = 256
	withheld     = "(name withheld)"
)

// Names matching this may be shown; any other name shows as "(name withheld)".
var safeName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Upstream reads these as text; they are skipped here on purpose.
var compressedSuffixes = []string{".gz", ".bz2", ".xz", ".zst", ".lz4", ".zip", ".7z"}

// Warning is one thing that was skipped or could not be read. Resource never holds an
// absolute path or an unsafe name.
type Warning struct {
	Resource string `json:"resource"`
	Kind     string `json:"kind"`
}

// File is one file that will be sent: its window is the last MaxFileBytes of it.
type File struct {
	rel         string // path inside the root; never returned
	Source      string
	Node        string // the node as written in the row; "" for applog
	Display     string
	Size        int64
	WindowStart int64
	WindowLen   int64
	NodeIndex   int // -1 for applog
	Index       int // position within its directory, after the skips
	Cut         bool
	SHA256      [32]byte
	seen        seen // what the Lstat showed, for the check at read time
	Hashed      bool
}

// RelPath is the file's path inside the root. It is for tests and the server's log only:
// tools show Display and indexes, never a path.
func (f *File) RelPath() string { return f.rel }

// Resource names the file in a warning.
func (f *File) Resource(jobID string) string {
	if f.Source == wire.SourceApplog {
		return "applog/" + jobID + "/" + f.Display
	}

	return "syslog/" + jobID + "/" + f.Node + "/" + f.Display
}

// NodeDir is one job node's syslog directory.
type NodeDir struct {
	Skipped map[string]int
	Name    string
	Files   []File
	Index   int
	Present bool
}

// Sources says which sources to inventory.
type Sources struct {
	Applog bool
	Syslog bool
}

// Inventory is what a diagnosis of one job would send. It is built from stat and readdir
// only; no file content is read.
type Inventory struct {
	Row           *Row
	ApplogSkipped map[string]int
	// SyslogSkipped counts syslog/ or syslog/<job_id> itself skipped (a symlink, not a
	// directory, unreadable); node directories count in their own NodeDir.Skipped.
	SyslogSkipped map[string]int
	// Skipped counts every skip of the job, by kind, across both sources.
	Skipped  map[string]int
	Applog   []File
	Nodes    []NodeDir
	Warnings []Warning
	// WarningsDropped counts warnings left out of Warnings past MaxWarnings.
	WarningsDropped int
	// LossDropped: a warning left out past MaxWarnings was a loss (see LossKind), so partial
	// holds even when every warning kept is harmless.
	LossDropped bool
	// Missing counts missing directories: applog_dir, syslog_dir, node_dir.
	Missing       map[string]int
	BytesToSend   int64
	FilesToSend   int
	OverJobCap    int
	Sources       Sources
	ApplogPresent bool
	SyslogPresent bool
}

// Files lists every file to send, in sending order: applog by name, then syslog by the
// row's node order and name.
func (inv *Inventory) Files() []*File {
	var out []*File

	for i := range inv.Applog {
		out = append(out, &inv.Applog[i])
	}

	for n := range inv.Nodes {
		for i := range inv.Nodes[n].Files {
			out = append(out, &inv.Nodes[n].Files[i])
		}
	}

	return out
}

// MaxWarnings bounds the warning list of one inventory; WarningsDropped and the skip counts
// stay exact past it.
const MaxWarnings = 256

// KindWarningsTruncated is the last warning when more were dropped.
const KindWarningsTruncated = "warnings_truncated"

// LossKind reports a warning kind that means evidence did not reach the Service: anything but
// an empty file (upstream skips those too), a group- or world-writable directory (reported,
// not refused) and the warnings_truncated mark itself.
func LossKind(kind string) bool {
	return kind != KindEmpty && kind != KindWritableDir && kind != KindWarningsTruncated
}

func (inv *Inventory) warn(resource, kind string) {
	if len(inv.Warnings) < MaxWarnings {
		inv.Warnings = append(inv.Warnings, Warning{Resource: resource, Kind: kind})
		return
	}

	if len(inv.Warnings) == MaxWarnings {
		inv.Warnings = append(inv.Warnings, Warning{Resource: "applog+syslog", Kind: KindWarningsTruncated})
	}

	inv.WarningsDropped++
	inv.LossDropped = inv.LossDropped || LossKind(kind)
}

// Partial reports that something the inventory found means evidence will not reach the
// Service whole: a loss warning, kept or dropped.
func (inv *Inventory) Partial() bool {
	if inv.LossDropped {
		return true
	}

	for _, w := range inv.Warnings {
		if LossKind(w.Kind) {
			return true
		}
	}

	return false
}

// skip counts n skipped files of a kind and warns once for them on resource.
func (inv *Inventory) skip(counts map[string]int, resource, kind string, n int) {
	if n == 0 {
		return
	}

	counts[kind] += n
	inv.Skipped[kind] += n
	inv.warn(resource, kind)
}

// Inventory lists the files a diagnosis of row would send.
func (r *Root) Inventory(row *Row, sources Sources) *Inventory {
	inv := &Inventory{
		Row: row, Sources: sources, Applog: []File{}, Nodes: []NodeDir{}, Warnings: []Warning{},
		ApplogSkipped: map[string]int{}, SyslogSkipped: map[string]int{}, Skipped: map[string]int{},
		Missing: map[string]int{},
	}

	if sources.Applog {
		var (
			files   = []File{}
			present bool
		)

		// The top directory is checked too: os.Root would follow a symlinked applog/ inside
		// the root, and this server follows no symlink at all. Each level is opened from the
		// one above it, so a later swap of either for a symlink is not followed.
		if top, ok := r.openDir(inv, r.root, "applog", "applog", inv.ApplogSkipped); ok {
			if job, ok := r.openDir(inv, top, row.JobID, "applog/"+row.JobID, inv.ApplogSkipped); ok {
				files, present = r.listDir(inv, job, path.Join("applog", row.JobID), "applog/"+row.JobID, inv.ApplogSkipped)
				_ = job.Close()
			}

			_ = top.Close()
		}

		inv.ApplogPresent = present

		if !present {
			inv.Missing["applog_dir"]++
		}

		for i := range files {
			files[i].Source, files[i].NodeIndex, files[i].Index = wire.SourceApplog, -1, i
		}

		inv.Applog = files
	}

	if sources.Syslog {
		base := path.Join("syslog", row.JobID)

		var job *os.Root

		if top, ok := r.openDir(inv, r.root, "syslog", "syslog", inv.SyslogSkipped); ok {
			job, inv.SyslogPresent = r.openDir(inv, top, row.JobID, "syslog/"+row.JobID, inv.SyslogSkipped)
			_ = top.Close()
		}

		if !inv.SyslogPresent {
			inv.Missing["syslog_dir"]++
		}

		for n, node := range row.Nodes {
			dir := NodeDir{Index: n, Name: node, Files: []File{}, Skipped: map[string]int{}}
			resource := "syslog/" + row.JobID + "/" + node

			if inv.SyslogPresent {
				if nodeRoot, ok := r.openDir(inv, job, node, resource, dir.Skipped); ok {
					var files []File

					files, dir.Present = r.listDir(inv, nodeRoot, path.Join(base, node), resource, dir.Skipped)
					_ = nodeRoot.Close()

					for i := range files {
						files[i].Source, files[i].Node, files[i].NodeIndex, files[i].Index = wire.SourceSyslog, node, n, i
					}

					dir.Files = files
				}
			}

			if !dir.Present {
				inv.Missing["node_dir"]++
			}

			inv.Nodes = append(inv.Nodes, dir)
		}

		if job != nil {
			_ = job.Close()
		}
	}

	r.applyCaps(inv)

	return inv
}

// applyCaps sets each file's window and drops the files that would go over the job total.
func (r *Root) applyCaps(inv *Inventory) {
	var total int64

	keep := func(files []File, counts map[string]int) []File {
		kept := files[:0]

		for _, f := range files {
			f.WindowLen, f.WindowStart = f.Size, 0
			if f.Size > r.opts.MaxFileBytes {
				f.WindowLen, f.WindowStart, f.Cut = r.opts.MaxFileBytes, f.Size-r.opts.MaxFileBytes, true
			}

			if total+f.WindowLen > r.opts.MaxJobBytes {
				inv.OverJobCap++
				inv.skip(counts, f.Resource(inv.Row.JobID), KindJobCap, 1)

				continue
			}

			total += f.WindowLen
			kept = append(kept, f)
		}

		return kept
	}

	inv.Applog = keep(inv.Applog, inv.ApplogSkipped)
	for n := range inv.Nodes {
		inv.Nodes[n].Files = keep(inv.Nodes[n].Files, inv.Nodes[n].Skipped)
	}

	for _, f := range inv.Files() {
		inv.FilesToSend++
		inv.BytesToSend += f.WindowLen
	}
}

// openDir opens name inside parent as a root of its own. The Lstat must show a real
// directory, not a symlink to one, and the opened directory must be the one the Lstat saw
// (same device and inode), since os.Root follows a final symlink. Every later lookup goes
// through the returned root, that is through the opened directory, so a swap of it, or of a
// directory above it, for a symlink after this point redirects nothing.
func (r *Root) openDir(inv *Inventory, parent *os.Root, name, resource string, counts map[string]int) (*os.Root, bool) {
	return r.openDirFrom(inv, parent, name, resource, counts)
}

// dirLookup is the part of *os.Root that openDirFrom uses; a test puts a swap between the
// Lstat and the open.
type dirLookup interface {
	Lstat(name string) (fs.FileInfo, error)
	OpenRoot(name string) (*os.Root, error)
}

func (r *Root) openDirFrom(inv *Inventory, parent dirLookup, name, resource string, counts map[string]int) (*os.Root, bool) {
	info, err := parent.Lstat(name)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false
	case err != nil:
		inv.skip(counts, resource, KindReadError, 1)
		return nil, false
	case info.Mode()&fs.ModeSymlink != 0:
		inv.skip(counts, resource, KindSymlink, 1)
		return nil, false
	case !info.IsDir():
		inv.skip(counts, resource, KindNotRegular, 1)
		return nil, false
	}

	if writableByOthers(info.Mode()) {
		inv.warn(resource, KindWritableDir)
	}

	// name + "/." makes name a middle component, which os.Root opens with O_DIRECTORY, so a
	// directory swapped for a FIFO after the Lstat fails at once with "not a directory"
	// instead of blocking in open(2) until a writer comes. os.Root still follows a symlink
	// swapped in there, so the device and inode comparison below stays.
	dir, err := parent.OpenRoot(name + "/.")
	if err != nil {
		kind := KindReadError
		if errors.Is(err, syscall.ENOTDIR) {
			kind = KindNotRegular
		}

		inv.skip(counts, resource, kind, 1)

		return nil, false
	}

	opened, err := dir.Stat(".")
	if err != nil {
		_ = dir.Close()

		inv.skip(counts, resource, KindReadError, 1)

		return nil, false
	}

	if want, got := stampOf(info), stampOf(opened); !opened.IsDir() || want.dev != got.dev || want.ino != got.ino {
		_ = dir.Close()

		inv.skip(counts, resource, KindNotRegular, 1)

		return nil, false
	}

	return dir, true
}

// listDir lists the regular files directly in the opened directory dir (rel inside the root),
// non-recursively, and stats the first 64 by name bytes. present is false when the directory
// cannot be read.
func (r *Root) listDir(inv *Inventory, dir *os.Root, rel, resource string, counts map[string]int) (files []File, present bool) {
	files = []File{}

	listing, err := dir.Open(".")
	if err != nil {
		inv.skip(counts, resource, KindReadError, 1)
		return files, false
	}
	defer func() { _ = listing.Close() }()

	var names []string

	// Names past the 64 smallest, counted as they are trimmed and warned about once.
	tooMany := 0

	for {
		entries, err := listing.ReadDir(readDirBatch)
		for _, entry := range entries {
			if name, kind := classify(entry); kind != "" {
				inv.skip(counts, resource+"/"+displayName(entry.Name()), kind, 1)
			} else {
				names = append(names, name)
				// Keep memory bounded: only the 64 smallest names can be read.
				if len(names) > 4*MaxFilesPerDir {
					sort.Strings(names)
					tooMany += len(names) - MaxFilesPerDir
					names = names[:MaxFilesPerDir]
				}
			}
		}

		if errors.Is(err, io.EOF) || (err == nil && len(entries) == 0) {
			break
		}

		if err != nil {
			inv.warn(resource, KindReadError)
			break
		}
	}

	sort.Strings(names)

	if len(names) > MaxFilesPerDir {
		tooMany += len(names) - MaxFilesPerDir
		names = names[:MaxFilesPerDir]
	}

	inv.skip(counts, resource, KindTooManyFiles, tooMany)

	for _, name := range names {
		child := rel + "/" + name
		display := displayName(name)

		info, err := dir.Lstat(name)

		switch {
		case err != nil:
			inv.skip(counts, resource+"/"+display, KindReadError, 1)
		case info.Mode()&fs.ModeSymlink != 0:
			inv.skip(counts, resource+"/"+display, KindSymlink, 1)
		case !info.Mode().IsRegular():
			inv.skip(counts, resource+"/"+display, KindNotRegular, 1)
		case info.Size() == 0:
			inv.skip(counts, resource+"/"+display, KindEmpty, 1) // upstream skips empty files too
		default:
			files = append(files, File{seen: seenOf(info), rel: child, Display: display, Size: info.Size()})
		}
	}

	return files, true
}

// classify returns the name of a regular file worth reading, or why the entry is skipped.
// The type comes from readdir; each kept name is Lstat-ed again before it is used.
func classify(entry fs.DirEntry) (string, string) {
	name := entry.Name()
	if !goodName(name) {
		return "", KindBadName
	}

	switch mode := entry.Type(); {
	case mode&fs.ModeSymlink != 0:
		return "", KindSymlink
	case !mode.IsRegular():
		return "", KindNotRegular
	}

	lower := strings.ToLower(name)
	for _, suffix := range compressedSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return "", KindCompressed
		}
	}

	return name, ""
}

// goodName is valid UTF-8, at most 255 bytes, with no control characters.
func goodName(name string) bool {
	if name == "" || len(name) > maxNameBytes || !utf8.ValidString(name) {
		return false
	}

	for _, r := range name {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}

	return true
}

func displayName(name string) string {
	if safeName.MatchString(name) {
		return name
	}

	return withheld
}
