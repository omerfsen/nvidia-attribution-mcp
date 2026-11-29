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

// Package logroot reads the log root: contexts.json, applog/<job_id>/<file> and
// syslog/<job_id>/<node>/<file>. Every access goes through one os.Root opened at start, so
// nothing outside the root can be reached. Symlinks are never followed: each name is
// Lstat-ed first and skipped if it is a link, and each file is opened non-blocking and
// checked by fstat to be the same regular file (device and inode) that the Lstat saw, so a
// FIFO, a device or a file swapped after the Lstat is skipped, never read. Every skip
// becomes a counted reason or a {resource, kind} warning.
package logroot

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Fixed limits.
const (
	ContextsFile     = "contexts.json"
	MaxContextsBytes = 16 << 20
	ReloadInterval   = 10 * time.Second
)

// Options are the operator's limits.
type Options struct {
	// Now is the clock for the reload check; time.Now when nil.
	Now func() time.Time
	// DefaultGPUsPerNode applies to rows without gpus_per_node; 0 refuses such rows.
	DefaultGPUsPerNode int
	// MaxFileBytes is the tail window per file.
	MaxFileBytes int64
	// MaxJobBytes is the total per diagnosis.
	MaxJobBytes int64
}

// Root is an open log root. It is safe for concurrent use.
type Root struct {
	root *os.Root
	path string
	opts Options

	mu           sync.Mutex
	index        *Index
	checkedAt    time.Time
	stamp        stamp
	reloadFailed bool

	// WritableWarning: this process could write the root, which it never needs.
	WritableWarning bool
}

type stamp struct {
	mtime time.Time
	size  int64
	dev   uint64
	ino   uint64
}

// Open checks and opens the root and loads contexts.json. It refuses a missing root, a root
// or contexts.json that is group- or world-writable, and a contexts.json that is not a
// regular file, is over 16 MiB or is not valid JSON.
func Open(path string, opts Options) (*Root, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}

	if opts.MaxFileBytes <= 0 || opts.MaxJobBytes <= 0 {
		return nil, errors.New("the file and job byte limits must be positive")
	}

	if path == "" {
		return nil, errors.New("the log root path is empty")
	}

	// Open first, then check what was opened (fstat), so the checks and every later read
	// are about the same directory even if the path is swapped in between.
	// path + "/." opens it as a directory only: a FIFO named by mistake answers "not a
	// directory" at once instead of blocking in open(2).
	opened, err := os.OpenRoot(strings.TrimRight(path, "/") + "/.")
	if err != nil {
		return nil, fmt.Errorf("the log root cannot be read: %w", err)
	}

	if err := checkRootDir(opened); err != nil {
		_ = opened.Close()
		return nil, err
	}

	r := &Root{root: opened, path: path, opts: opts}

	index, current, err := r.loadContexts()
	if err != nil {
		_ = opened.Close()
		return nil, err
	}

	r.index, r.stamp, r.checkedAt = index, current, opts.Now()
	r.WritableWarning = runtime.GOOS != "windows" && syscall.Access(path, 2 /* W_OK */) == nil

	return r, nil
}

func checkRootDir(opened *os.Root) error {
	info, err := opened.Stat(".")
	if err != nil {
		return fmt.Errorf("the log root cannot be read: %w", err)
	}

	if !info.IsDir() {
		return errors.New("the log root is not a directory")
	}

	if writableByOthers(info.Mode()) {
		return errors.New("the log root is group- or world-writable, so anyone could plant a contexts.json; " +
			"remove the group and other write bits")
	}

	return nil
}

// Close releases the root.
func (r *Root) Close() error { return r.root.Close() }

// Index returns the current contexts index. At most every 10 s it checks whether
// contexts.json changed (size, mtime or inode) and reloads it. A failed reload keeps the
// previous index, and reloadFailed stays true until a reload succeeds.
func (r *Root) Index() (index *Index, reloadFailed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.opts.Now()
	if now.Sub(r.checkedAt) < ReloadInterval {
		return r.index, r.reloadFailed
	}

	r.checkedAt = now

	info, err := r.root.Lstat(ContextsFile)
	if err != nil {
		r.reloadFailed = true
		return r.index, true
	}

	if current := stampOf(info); current == r.stamp && !r.reloadFailed {
		return r.index, false
	}

	loaded, current, err := r.loadContexts()
	if err != nil {
		r.reloadFailed = true
		return r.index, true
	}

	r.index, r.stamp, r.reloadFailed = loaded, current, false

	return r.index, false
}

func (r *Root) loadContexts() (*Index, stamp, error) {
	info, err := r.root.Lstat(ContextsFile)
	if err != nil {
		return nil, stamp{}, fmt.Errorf("%s cannot be read in the log root: %w", ContextsFile, err)
	}

	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, stamp{}, fmt.Errorf("%s is a symlink, which is never followed", ContextsFile)
	case !info.Mode().IsRegular():
		return nil, stamp{}, fmt.Errorf("%s is not a regular file", ContextsFile)
	case writableByOthers(info.Mode()):
		return nil, stamp{}, fmt.Errorf("%s is group- or world-writable; remove those write bits", ContextsFile)
	case info.Size() > MaxContextsBytes:
		return nil, stamp{}, fmt.Errorf("%s is over %d MiB", ContextsFile, MaxContextsBytes>>20)
	}

	file, kind := r.openChecked(ContextsFile, seenOf(info))
	if kind != "" {
		return nil, stamp{}, fmt.Errorf("%s could not be opened safely (%s)", ContextsFile, kind)
	}
	defer func() { _ = file.Close() }()

	raw, err := io.ReadAll(io.LimitReader(file, MaxContextsBytes+1))
	if err != nil {
		return nil, stamp{}, fmt.Errorf("%s cannot be read: %w", ContextsFile, err)
	}

	if len(raw) > MaxContextsBytes {
		return nil, stamp{}, fmt.Errorf("%s is over %d MiB", ContextsFile, MaxContextsBytes>>20)
	}

	index, err := ParseContexts(raw, r.opts.DefaultGPUsPerNode)
	if err != nil {
		return nil, stamp{}, err
	}

	return index, stampOf(info), nil
}

func stampOf(info fs.FileInfo) stamp {
	s := stamp{mtime: info.ModTime(), size: info.Size()}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		s.dev, s.ino = uint64(sys.Dev), sys.Ino //nolint:unconvert // Dev is uint64 on linux, not everywhere
	}

	return s
}

// writableByOthers is the group or other write bit. Windows reports every file as open to
// all, so the check is skipped there (and the docs say so).
func writableByOthers(mode fs.FileMode) bool {
	return runtime.GOOS != "windows" && mode.Perm()&0o022 != 0
}

// Skip kinds for files and directories.
const (
	KindSymlink      = "symlink"
	KindNotRegular   = "not_regular"
	KindBadName      = "bad_name"
	KindCompressed   = "compressed"
	KindTooManyFiles = "too_many_files"
	KindEmpty        = "empty"
	KindJobCap       = "job_cap"
	KindReadError    = "read_error"
	KindChanged      = "files_changed"
	KindWritableDir  = "writable_dir"
)

// seen is what an Lstat showed of a file or directory, kept to check later opens against.
// It is much smaller than the fs.FileInfo it comes from, which an inventory holds per file.
type seen struct {
	stamp   stamp
	regular bool
	dir     bool
}

func seenOf(info fs.FileInfo) seen {
	return seen{stamp: stampOf(info), regular: info.Mode().IsRegular(), dir: info.IsDir()}
}

// openChecked opens name for reading without blocking, and checks by fstat that it is the
// same regular file (or directory) the Lstat saw. os.Root follows a final symlink even with
// O_NOFOLLOW (seen on Go 1.27.4), so the device and inode comparison is what refuses a
// name swapped for a link after the Lstat. It returns a skip kind instead of an error.
func (r *Root) openChecked(name string, want seen) (*os.File, string) {
	file, err := r.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, KindSymlink
		}

		return nil, KindReadError
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, KindReadError
	}

	got := stampOf(info)
	sameKind := info.Mode().IsRegular() == want.regular && info.IsDir() == want.dir

	if !sameKind || (!info.Mode().IsRegular() && !info.IsDir()) || want.stamp.dev != got.dev ||
		want.stamp.ino != got.ino {
		_ = file.Close()
		return nil, KindNotRegular
	}

	return file, ""
}
