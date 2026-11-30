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
	"crypto/sha256"
	"errors"
	"io"
)

// ErrChanged: the file is no longer the one the inventory saw (another inode, another size,
// or other bytes in its window), so it is not sent.
var ErrChanged = errors.New("the file changed since the inventory")

// ErrNotHashed: ReadWindow was given a file the hash pass never read, so there is nothing to
// compare its bytes with. Its kind is read_error.
var ErrNotHashed = errors.New("the file was never hashed")

// ReadError carries the skip kind of a failed read.
type ReadError struct {
	err  error
	Kind string
}

func (e *ReadError) Error() string { return "log file not read: " + e.Kind }

// Unwrap returns the cause, when one is recorded.
func (e *ReadError) Unwrap() error { return e.err }

// Hash reads each file's window once and records its SHA-256, for the cache key and for the
// check at send time. A file that cannot be read is dropped from the inventory with a warning.
func (r *Root) Hash(inv *Inventory) {
	hashOne := func(files []File, counts map[string]int) []File {
		kept := files[:0]

		for _, f := range files {
			data, err := r.readWindow(&f)
			if err != nil {
				inv.skip(counts, f.Resource(inv.Row.JobID), kindOf(err), 1)
				inv.FilesToSend--
				inv.BytesToSend -= f.WindowLen

				continue
			}

			f.SHA256, f.Hashed = sha256.Sum256(data), true
			kept = append(kept, f)
		}

		return kept
	}

	inv.Applog = hashOne(inv.Applog, inv.ApplogSkipped)
	for n := range inv.Nodes {
		inv.Nodes[n].Files = hashOne(inv.Nodes[n].Files, inv.Nodes[n].Skipped)
	}
}

// ReadWindow reads a hashed file's window again for sending, and refuses it (ErrChanged)
// unless it is the same file, the same size and the same bytes as at hash time. A file that
// was never hashed is refused (ErrNotHashed): without the hash, a same-sized replacement that
// got the old inode number back would be read.
func (r *Root) ReadWindow(f *File) ([]byte, error) {
	if !f.Hashed {
		return nil, &ReadError{Kind: KindReadError, err: ErrNotHashed}
	}

	data, err := r.readWindow(f)
	if err != nil {
		return nil, err
	}

	if sha256.Sum256(data) != f.SHA256 {
		return nil, &ReadError{Kind: KindChanged}
	}

	return data, nil
}

func (r *Root) readWindow(f *File) ([]byte, error) {
	file, kind := r.openChecked(f.rel, f.seen)

	switch kind {
	case "":
	case KindNotRegular, KindSymlink:
		return nil, &ReadError{Kind: KindChanged}
	default:
		return nil, &ReadError{Kind: kind}
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, &ReadError{Kind: KindReadError}
	}

	if info.Size() != f.Size {
		return nil, &ReadError{Kind: KindChanged}
	}

	// As the Blueprint's tail read: seek to size - cap, then read. It can start mid-line or
	// mid-character; decoding replaces the broken start.
	data := make([]byte, f.WindowLen)
	if _, err := file.ReadAt(data, f.WindowStart); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &ReadError{Kind: KindChanged}
		}

		return nil, &ReadError{Kind: KindReadError}
	}

	return data, nil
}

func kindOf(err error) string {
	var readError *ReadError
	if errors.As(err, &readError) {
		return readError.Kind
	}

	return KindReadError
}

// KindOf returns the skip kind of a read error.
func KindOf(err error) string { return kindOf(err) }
