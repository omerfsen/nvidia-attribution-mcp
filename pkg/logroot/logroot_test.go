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
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goodRow = `{"id":"job-1","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z",` +
	`"nodes":["node-a","node-b"],"gpus_per_node":8}`

type fixture struct {
	t   *testing.T
	dir string
}

// newFixture is a log root with contexts.json. t.TempDir follows the umask, and the build
// machine's umask (002) leaves it group-writable, which Open rightly refuses.
func newFixture(t *testing.T, contexts string) *fixture {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o755))

	f := &fixture{t: t, dir: dir}
	f.write(ContextsFile, contexts)

	return f
}

func (f *fixture) path(rel string) string { return filepath.Join(f.dir, filepath.FromSlash(rel)) }

func (f *fixture) write(rel, content string) {
	f.t.Helper()
	require.NoError(f.t, os.MkdirAll(filepath.Dir(f.path(rel)), 0o755))
	require.NoError(f.t, os.WriteFile(f.path(rel), []byte(content), 0o644))
	require.NoError(f.t, os.Chmod(f.path(rel), 0o644))
}

func (f *fixture) mkdir(rel string) {
	f.t.Helper()
	require.NoError(f.t, os.MkdirAll(f.path(rel), 0o755))
}

func (f *fixture) open(opts ...func(*Options)) *Root {
	f.t.Helper()

	options := Options{MaxFileBytes: 1 << 20, MaxJobBytes: 4 << 20}
	for _, o := range opts {
		o(&options)
	}

	root, err := Open(f.dir, options)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = root.Close() })

	return root
}

func (f *fixture) inventory(root *Root) *Inventory {
	f.t.Helper()

	index, _ := root.Index()
	row, ok := index.Job("job-1")
	require.True(f.t, ok)

	return root.Inventory(row, Sources{Applog: true, Syslog: true})
}

func names(files []File) []string {
	out := []string{}
	for _, f := range files {
		out = append(out, f.Display)
	}

	return out
}

func TestOpenRefusals(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "missing"), Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "cannot be read")

	f := newFixture(t, "["+goodRow+"]")
	require.NoError(t, os.Chmod(f.dir, 0o775))
	_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "group- or world-writable")

	require.NoError(t, os.Chmod(f.dir, 0o757))
	_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "group- or world-writable")

	f = newFixture(t, "["+goodRow+"]")
	require.NoError(t, os.Chmod(f.path(ContextsFile), 0o666))
	_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "contexts.json is group- or world-writable")

	for name, content := range map[string]string{
		"not JSON":       "[{",
		"trailing data":  "[] []",
		"a number":       "42",
		"no list":        `{"jobs":[]}`,
		"list not array": `{"contexts":{}}`,
	} {
		f = newFixture(t, content)
		_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
		assert.Error(t, err, name)
	}

	// Over 16 MiB (sparse, so the test writes nothing).
	f = newFixture(t, "[]")
	require.NoError(t, os.Truncate(f.path(ContextsFile), MaxContextsBytes+1))
	_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "over 16 MiB")

	// A symlinked contexts.json is never followed.
	f = newFixture(t, "[]")
	f.write("real.json", "["+goodRow+"]")
	require.NoError(t, os.Remove(f.path(ContextsFile)))
	require.NoError(t, os.Symlink("real.json", f.path(ContextsFile)))
	_, err = Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "symlink")

	// A FIFO as contexts.json does not hang Open.
	f = newFixture(t, "[]")
	require.NoError(t, os.Remove(f.path(ContextsFile)))
	require.NoError(t, syscall.Mkfifo(f.path(ContextsFile), 0o644))

	done := make(chan error, 1)
	go func() {
		_, err := Open(f.dir, Options{MaxFileBytes: 1, MaxJobBytes: 1})
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorContains(t, err, "not a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("Open hung on a FIFO")
	}

	// Both shapes load.
	for _, content := range []string{"[" + goodRow + "]", `{"contexts":[` + goodRow + `],"note":"x"}`, "[]"} {
		f = newFixture(t, content)
		root := f.open()
		index, failed := root.Index()
		assert.False(t, failed)
		assert.LessOrEqual(t, len(index.Rows), 1)
	}
}

func TestWritableWarning(t *testing.T) {
	f := newFixture(t, "[]")
	root := f.open()
	assert.True(t, root.WritableWarning, "the test owns its root, so it can write it")
}

func TestContextsValidation(t *testing.T) {
	base := `"start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":8`

	for reason, row := range map[string]string{
		ReasonNotObject:      `"job-1"`,
		ReasonUnknownKey:     `{"id":"job-1",` + base + `,"srun_cmd":"x"}`,
		ReasonBadID:          `{"id":"../job",` + base + `}`,
		ReasonBadJobID:       `{"id":"job-1","job_id":"a/b",` + base + `}`,
		ReasonBadAttemptID:   `{"id":"job-1","attempt_id":"",` + base + `}`,
		ReasonBadTime:        `{"id":"job-1","start_time":"2026-01-05T11:00:00","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":8}`,
		ReasonBadSpan:        `{"id":"job-1","start_time":"2026-01-05T13:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":8}`,
		ReasonBadNodes:       `{"id":"job-1","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1","N1"],"gpus_per_node":8}`,
		ReasonBadGPUsPerNode: `{"id":"job-1","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":8.0}`,
		ReasonNoGPUsPerNode:  `{"id":"job-1","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"]}`,
		ReasonBadState:       `{"id":"job-1",` + base + `,"state":"FAILED;rm"}`,
		ReasonBadLabel:       `{"id":"job-1",` + base + `,"workload_type":"slurm job"}`,
		ReasonBadScheduler:   `{"id":"job-1",` + base + `,"scheduler":"kai"}`,
		ReasonBadTimezone:    `{"id":"job-1",` + base + `,"timezone":"Mars/Olympus"}`,
		ReasonBadTimeLimit:   `{"id":"job-1",` + base + `,"time_limit":-1}`,
		ReasonBadFailedNode:  `{"id":"job-1",` + base + `,"failed_node":"n2"}`,
		ReasonBadCancelledBy: `{"id":"job-1",` + base + `,"cancelled_by":"a b"}`,
		ReasonBadGPUCount:    `{"id":"job-1",` + base + `,"gpu_count":-2}`,
	} {
		index, err := ParseContexts([]byte("["+row+"]"), 0)
		require.NoError(t, err, reason)
		assert.Empty(t, index.Rows, reason)
		assert.Equal(t, map[string]int{reason: 1}, index.Skipped, reason)
	}

	// More refusals of the same kinds.
	for _, row := range []string{
		`{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2027-01-07T12:00:00Z","nodes":["n1"],"gpus_per_node":8}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":[],"gpus_per_node":8}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["-n"],"gpus_per_node":8}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":65}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],"gpus_per_node":"8"}`,
		`{"id":"j",` + base + `,"scheduler":"runapi"}`,
		`{"id":"j",` + base + `,"timezone":"Local"}`,
		`{"id":"j",` + base + `,"timezone":"../../etc/passwd"}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00+05:30","end_time":"2026-01-05T12:00:00+05:30","nodes":["n1"],"gpus_per_node":8}`,
		`{"id":"j","start_time":"2026-01-05T11:00:00+01:00","end_time":"2026-01-05T12:00:00+02:00","nodes":["n1"],"gpus_per_node":8}`,
		`{"id":7,` + base + `}`,
		`{"id":"` + strings.Repeat("a", 129) + `",` + base + `}`,
	} {
		index, err := ParseContexts([]byte("["+row+"]"), 0)
		require.NoError(t, err)
		assert.Empty(t, index.Rows, row)
	}

	// Duplicated ids refuse every copy.
	index, err := ParseContexts([]byte(`[{"id":"j",`+base+`},{"id":"j",`+base+`},{"id":"k",`+base+`}]`), 0)
	require.NoError(t, err)
	assert.Len(t, index.Rows, 1)
	assert.Equal(t, 2, index.Skipped[ReasonDuplicateID])

	// The setting fills in gpus_per_node.
	index, err = ParseContexts([]byte(`[{"id":"j","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"]}]`), 4)
	require.NoError(t, err)
	require.Len(t, index.Rows, 1)
	assert.Equal(t, 4, index.Rows[0].GPUsPerNode)
	assert.False(t, index.Rows[0].GPUsGiven)
}

func TestRowFields(t *testing.T) {
	index, err := ParseContexts([]byte(`[
		{"id":"a","start_time":"2026-01-05T11:00:00-07:00","end_time":"2026-01-05T12:00:00-07:00","nodes":["N1"],
		 "gpus_per_node":2,"scheduler":"static","failed_node":"n1","state":"COMPLETED","name":"x","user_name":"y",
		 "std_out":"/etc/passwd","std_err":null},
		{"id":"b","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n1"],
		 "gpus_per_node":2,"timezone":"America/New_York","scheduler":"kueue","time_limit":0}
	]`), 0)
	require.NoError(t, err)
	require.Len(t, index.Rows, 2)

	a, b := index.Rows[0], index.Rows[1]
	assert.Equal(t, "Etc/GMT+7", a.Timezone, "POSIX signs are inverted")
	assert.Equal(t, TimezoneSourceDerived, a.TimezoneSource)
	assert.Equal(t, "", a.Scheduler, "static is not sent")
	assert.Equal(t, "static", a.SchedulerGiven)
	assert.Equal(t, "n1", *a.FailedNode)
	assert.Equal(t, "COMPLETED", a.State)
	assert.Equal(t, "0", a.AttemptID)
	assert.Equal(t, "a", a.JobID)

	_, offset := time.Date(2026, 1, 5, 0, 0, 0, 0, a.LineZone).Zone()
	assert.Equal(t, -7*3600, offset)

	assert.Equal(t, "America/New_York", b.Timezone)
	assert.Equal(t, TimezoneSourceGiven, b.TimezoneSource)
	assert.Equal(t, "kueue", b.Scheduler)
	assert.Equal(t, int64(0), *b.TimeLimit)
	assert.Equal(t, "UNKNOWN", b.State)
}

func TestTooManyRows(t *testing.T) {
	rows := make([]string, MaxRows+5)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":"j%d","start_time":"2026-01-05T11:00:00Z","end_time":"2026-01-05T12:00:00Z","nodes":["n"],"gpus_per_node":1}`, i)
	}

	index, err := ParseContexts([]byte("["+strings.Join(rows, ",")+"]"), 0)
	require.NoError(t, err)
	assert.Len(t, index.Rows, MaxRows)
	assert.Equal(t, 5, index.Skipped[ReasonTooManyRows])
}

func TestReload(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	now := time.Now()
	root := f.open(func(o *Options) { o.Now = func() time.Time { return now } })

	index, failed := root.Index()
	assert.Len(t, index.Rows, 1)
	assert.False(t, failed)

	two := `[` + goodRow + `,` + strings.Replace(goodRow, `"job-1"`, `"job-2"`, 1) + `]`
	f.write(ContextsFile, two)

	index, _ = root.Index()
	assert.Len(t, index.Rows, 1, "checked at most every 10 s")

	now = now.Add(ReloadInterval)
	index, failed = root.Index()
	assert.Len(t, index.Rows, 2)
	assert.False(t, failed)

	// A failed reload keeps the previous index and says so until a reload works.
	f.write(ContextsFile, "[{broken")
	now = now.Add(ReloadInterval)
	index, failed = root.Index()
	assert.Len(t, index.Rows, 2)
	assert.True(t, failed)

	require.NoError(t, os.Chmod(f.path(ContextsFile), 0o666))
	f.write(ContextsFile, "["+goodRow+"]")
	require.NoError(t, os.Chmod(f.path(ContextsFile), 0o666))
	now = now.Add(ReloadInterval)
	_, failed = root.Index()
	assert.True(t, failed, "a world-writable contexts.json is not loaded")

	require.NoError(t, os.Chmod(f.path(ContextsFile), 0o644))
	now = now.Add(ReloadInterval)
	index, failed = root.Index()
	assert.False(t, failed)
	assert.Len(t, index.Rows, 1)
}

func TestInventoryLayoutAndOrder(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/b.log", "b\n")
	f.write("applog/job-1/a.log", "a\n")
	f.write("applog/job-1/B.log", "B\n")
	f.write("applog/job-1/sub/nested.log", "never read: not recursive\n")
	f.write("syslog/job-1/node-b/syslog.log", "x\n")
	f.write("syslog/job-1/node-z/syslog.log", "not a job node\n")
	f.write("syslog/job-1/stray.log", "not in a node directory\n")

	inv := f.inventory(f.open())

	assert.Equal(t, []string{"B.log", "a.log", "b.log"}, names(inv.Applog), "name byte order")
	assert.Equal(t, 1, inv.ApplogSkipped[KindNotRegular], "the subdirectory")
	require.Len(t, inv.Nodes, 2)
	assert.False(t, inv.Nodes[0].Present)
	assert.True(t, inv.Nodes[1].Present)
	assert.Equal(t, []string{"syslog.log"}, names(inv.Nodes[1].Files))
	assert.Equal(t, 1, inv.Missing["node_dir"])
	assert.Equal(t, 4, inv.FilesToSend)

	var order []string
	for _, file := range inv.Files() {
		order = append(order, file.RelPath())
	}

	assert.Equal(t, []string{"applog/job-1/B.log", "applog/job-1/a.log", "applog/job-1/b.log",
		"syslog/job-1/node-b/syslog.log"}, order)
}

func TestMissingDirectoriesAreCounted(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	inv := f.inventory(f.open())

	assert.Equal(t, map[string]int{"applog_dir": 1, "syslog_dir": 1, "node_dir": 2}, inv.Missing)
	assert.Empty(t, inv.Files())
}

// Hostile fixtures: every planted file is skipped and every skip is reported.
func TestASkippedFileIsNeverSilent(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("outside the root\n"), 0o644))

	f.write("applog/job-1/good.log", "ok\n")
	f.write("applog/job-1/empty.log", "")
	f.write("applog/job-1/old.log.gz", "\x1f\x8b")
	f.write("applog/job-1/old.ZST", "x")
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret"), f.path("applog/job-1/link.log")))
	require.NoError(t, os.Symlink("good.log", f.path("applog/job-1/inside-link.log")))
	require.NoError(t, syscall.Mkfifo(f.path("applog/job-1/fifo.log"), 0o644))
	f.write("applog/job-1/bad\x01name.log", "control character\n")
	f.write("applog/job-1/bad\xffname.log", "invalid UTF-8\n")
	f.write("applog/job-1/spaced name.log", "valid but not shown\n")

	listener, err := net.Listen("unix", f.path("applog/job-1/sock"))
	require.NoError(t, err)

	defer func() { _ = listener.Close() }()

	// A symlinked node directory and a symlinked syslog job directory are not followed.
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "node"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "node", "syslog.log"), []byte("x\n"), 0o644))
	f.mkdir("syslog/job-1")
	require.NoError(t, os.Symlink(filepath.Join(outside, "node"), f.path("syslog/job-1/node-a")))

	inv := f.inventory(f.open())

	assert.Equal(t, []string{"good.log", "(name withheld)"}, names(inv.Applog))
	assert.Equal(t, map[string]int{
		KindEmpty: 1, KindCompressed: 2, KindSymlink: 2, KindNotRegular: 2, KindBadName: 2,
	}, inv.ApplogSkipped)
	assert.Equal(t, 1, inv.Skipped[KindSymlink]-inv.ApplogSkipped[KindSymlink], "the node directory link")
	assert.False(t, inv.Nodes[0].Present)

	kinds := map[string]int{}
	for _, w := range inv.Warnings {
		kinds[w.Kind]++

		assert.NotContains(t, w.Resource, f.dir, "no absolute path")
		assert.NotContains(t, w.Resource, outside)
		assert.NotContains(t, w.Resource, "\x01")
		assert.NotContains(t, w.Resource, "\xff")
	}

	assert.Equal(t, map[string]int{KindEmpty: 1, KindCompressed: 2, KindSymlink: 3, KindNotRegular: 2, KindBadName: 2}, kinds)

	// Nothing from outside the root can be read through the inventory.
	root := f.open()
	root.Hash(inv)

	for _, file := range inv.Files() {
		data, err := root.ReadWindow(file)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "outside the root")
	}
}

func TestSymlinkedJobDirectoryIsNotFollowed(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/other/a.log", "another job's log\n")
	require.NoError(t, os.Symlink("other", f.path("applog/job-1")))

	inv := f.inventory(f.open())
	assert.Empty(t, inv.Applog)
	assert.False(t, inv.ApplogPresent)
	assert.Equal(t, []Warning{{Resource: "applog/job-1", Kind: KindSymlink}}, inv.Warnings[:1])
}

func TestFIFODoesNotHang(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "a\n")
	root := f.open()
	inv := f.inventory(root)
	require.Len(t, inv.Applog, 1)
	root.Hash(inv)
	require.Len(t, inv.Applog, 1)

	// Swap the file for a FIFO after the hash: reading must neither hang nor read it.
	require.NoError(t, os.Remove(f.path("applog/job-1/a.log")))
	require.NoError(t, syscall.Mkfifo(f.path("applog/job-1/a.log"), 0o644))

	done := make(chan error, 1)
	go func() {
		_, err := root.ReadWindow(&inv.Applog[0])
		done <- err
	}()

	select {
	case err := <-done:
		assert.Equal(t, KindChanged, KindOf(err))
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO hung")
	}
}

// Each swap below keeps the size and the bytes, so the size and hash checks pass and only
// the device and inode comparison in openChecked can refuse it. The original is renamed away,
// never deleted, so the new file cannot reuse its inode number (ext4 hands a freed inode
// number straight back).
func TestSwapAfterLstatIsRefused(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "real\n")
	f.write("applog/job-2/planted", "real\n") // another job's file: same size, same bytes
	root := f.open()
	inv := f.inventory(root)
	require.Len(t, inv.Applog, 1)
	root.Hash(inv)
	require.Len(t, inv.Applog, 1)

	file := inv.Applog[0]
	require.Equal(t, "a.log", file.Display)

	moveAway := func() { require.NoError(t, os.Rename(f.path("applog/job-1/a.log"), f.path("applog/job-1/a.orig"))) }
	moveBack := func() { require.NoError(t, os.Rename(f.path("applog/job-1/a.orig"), f.path("applog/job-1/a.log"))) }

	// A symlink to the other job's file: os.Root follows it, and the inode check refuses it.
	moveAway()
	require.NoError(t, os.Symlink("../job-2/planted", f.path("applog/job-1/a.log")))

	_, err := root.ReadWindow(&file)
	assert.Equal(t, KindChanged, KindOf(err), "symlink to a same-sized file")

	// The original back in place reads: the refusals above are not a read that always fails.
	require.NoError(t, os.Remove(f.path("applog/job-1/a.log")))
	moveBack()

	data, err := root.ReadWindow(&file)
	require.NoError(t, err)
	assert.Equal(t, "real\n", string(data))

	// Another regular file with the same bytes, written while the original still exists.
	moveAway()
	f.write("applog/job-1/a.log", "real\n")

	_, err = root.ReadWindow(&file)
	assert.Equal(t, KindChanged, KindOf(err), "another inode")

	// The same file, other bytes after the hash: refused at send.
	f.write("applog/job-1/b.log", "same\n")
	inv = f.inventory(root)
	root.Hash(inv)
	require.NoError(t, os.WriteFile(f.path("applog/job-1/b.log"), []byte("SAME\n"), 0o644))

	found := false

	for _, candidate := range inv.Applog {
		if candidate.Display == "b.log" {
			found = true
			_, err := root.ReadWindow(&candidate)
			assert.Equal(t, KindChanged, KindOf(err))
		}
	}

	assert.True(t, found, "b.log is in the inventory")
}

// A file that grew after the hash keeps the bytes of its old window, so only the size
// comparison notices it.
func TestGrownFileIsRefused(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "first\n")
	root := f.open()
	inv := f.inventory(root)
	root.Hash(inv)
	require.Len(t, inv.Applog, 1)

	file, err := os.OpenFile(f.path("applog/job-1/a.log"), os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = file.WriteString("second\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())

	_, err = root.ReadWindow(&inv.Applog[0])
	assert.Equal(t, KindChanged, KindOf(err))
}

// A file that was never hashed has nothing to compare at send time, so it is not read.
func TestUnhashedFileIsRefused(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "a\n")
	root := f.open()
	inv := f.inventory(root)
	require.Len(t, inv.Applog, 1)

	_, err := root.ReadWindow(&inv.Applog[0])
	require.ErrorIs(t, err, ErrNotHashed)
	assert.Equal(t, KindReadError, KindOf(err))
}

// The listing and the child Lstats go through the opened directories, so a job directory
// (or applog/ itself) swapped for a symlink after it was opened is not followed.
func TestListingStaysInTheOpenedDirectory(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "mine\n")
	f.write("applog/job-2/a.log", "other job\n")
	f.write("elsewhere/job-1/a.log", "elsewhere\n")
	root := f.open()
	inv := &Inventory{Skipped: map[string]int{}, Warnings: []Warning{}}

	top, ok := root.openDir(inv, root.root, "applog", "applog", map[string]int{})
	require.True(t, ok)

	defer func() { _ = top.Close() }()

	job, ok := root.openDir(inv, top, "job-1", "applog/job-1", map[string]int{})
	require.True(t, ok)

	defer func() { _ = job.Close() }()

	// Swap the job directory for a link to another job, and applog/ for a link elsewhere.
	require.NoError(t, os.Rename(f.path("applog/job-1"), f.path("applog/job-1.orig")))
	require.NoError(t, os.Symlink("job-2", f.path("applog/job-1")))
	require.NoError(t, os.Rename(f.path("applog"), f.path("applog.orig")))
	require.NoError(t, os.Symlink("elsewhere", f.path("applog")))

	files, present := root.listDir(inv, job, "applog/job-1", "applog/job-1", map[string]int{})
	require.True(t, present)
	require.Len(t, files, 1)
	assert.Equal(t, int64(len("mine\n")), files[0].Size, "the opened job-1, not job-2 or elsewhere")
	assert.Empty(t, inv.Warnings)

	// A lookup through the opened applog/ still finds the original job-1 (now job-1.orig).
	_, ok = root.openDir(inv, top, "job-1.orig", "applog/job-1.orig", map[string]int{})
	assert.True(t, ok)
}

// swapOnLstat runs swap right after each Lstat.
type swapOnLstat struct {
	*os.Root
	swap func()
}

func (s *swapOnLstat) Lstat(name string) (fs.FileInfo, error) {
	info, err := s.Root.Lstat(name)
	s.swap()

	return info, err
}

// A directory swapped for a symlink between its Lstat and its open is refused: the opened
// directory is not the one the Lstat saw.
func TestDirectorySwappedBeforeOpenIsRefused(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "mine\n")
	f.write("applog/job-2/a.log", "other\n")
	root := f.open()

	parent, err := root.root.OpenRoot("applog")
	require.NoError(t, err)

	defer func() { _ = parent.Close() }()

	swapping := &swapOnLstat{Root: parent, swap: func() {
		require.NoError(t, os.Rename(f.path("applog/job-1"), f.path("applog/job-1.orig")))
		require.NoError(t, os.Symlink("job-2", f.path("applog/job-1")))
	}}

	inv := &Inventory{Skipped: map[string]int{}, Warnings: []Warning{}}
	counts := map[string]int{}

	_, ok := root.openDirFrom(inv, swapping, "job-1", "applog/job-1", counts)
	assert.False(t, ok)
	assert.Equal(t, 1, counts[KindNotRegular])
}

// A directory swapped for a FIFO between its Lstat and its open is refused at once: the open
// must not block waiting for a writer.
func TestDirectorySwappedForFIFOBeforeOpenDoesNotHang(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "mine\n")
	root := f.open()

	parent, err := root.root.OpenRoot("applog")
	require.NoError(t, err)

	defer func() { _ = parent.Close() }()

	swapping := &swapOnLstat{Root: parent, swap: func() {
		require.NoError(t, os.Rename(f.path("applog/job-1"), f.path("applog/job-1.orig")))
		require.NoError(t, syscall.Mkfifo(f.path("applog/job-1"), 0o644))
	}}

	// A writer that never comes would leave a blocked open stuck for good; this one unblocks
	// it after the deadline so the test process can still end.
	t.Cleanup(func() {
		if w, err := os.OpenFile(f.path("applog/job-1"), os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})

	inv := &Inventory{Skipped: map[string]int{}, Warnings: []Warning{}}
	counts := map[string]int{}
	done := make(chan bool, 1)

	go func() {
		_, ok := root.openDirFrom(inv, swapping, "job-1", "applog/job-1", counts)
		done <- ok
	}()

	select {
	case ok := <-done:
		assert.False(t, ok)
		assert.Equal(t, 1, counts[KindNotRegular])
	case <-time.After(5 * time.Second):
		t.Fatal("opening a directory swapped for a FIFO hung")
	}
}

// With no seam: a loop flips a node directory between a directory and a FIFO while
// inventories run. None may hang.
func TestNodeDirectoryFlippingWithFIFODoesNotHang(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("syslog/job-1/node-a.dir/a.log", "a\n")
	require.NoError(t, syscall.Mkfifo(f.path("syslog/job-1/node-a.fifo"), 0o644))
	root := f.open()
	index, _ := root.Index()
	row, ok := index.Job("job-1")
	require.True(t, ok)

	node, asDir, asFIFO := f.path("syslog/job-1/node-a"), f.path("syslog/job-1/node-a.dir"), f.path("syslog/job-1/node-a.fifo")
	stop := make(chan struct{})
	flipped := make(chan struct{})

	go func() {
		defer close(flipped)

		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}

			// node-a is a directory on even turns and a FIFO on odd ones.
			away := asDir
			if i%2 == 1 {
				away = asFIFO
			}

			_ = os.Rename(away, node)
			_ = os.Rename(node, away)
		}
	}()

	// Unblock any open stuck on the FIFO, so a failing run still ends.
	t.Cleanup(func() {
		for _, p := range []string{node, asFIFO} {
			if w, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = w.Close()
			}
		}
	})

	done := make(chan int, 1)
	go func() {
		calls := 0
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); calls++ {
			root.Inventory(row, Sources{Syslog: true})
		}
		done <- calls
	}()

	select {
	case calls := <-done:
		close(stop)
		<-flipped
		assert.Positive(t, calls)
	case <-time.After(10 * time.Second):
		t.Fatal("an inventory hung on a node directory swapped for a FIFO")
	}
}

// A log root path that names a FIFO is refused at once, not waited on.
func TestOpenFIFORootDoesNotHang(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root")
	require.NoError(t, syscall.Mkfifo(path, 0o644))

	t.Cleanup(func() {
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := Open(path, Options{MaxFileBytes: 1, MaxJobBytes: 1})
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorContains(t, err, "cannot be read")
	case <-time.After(5 * time.Second):
		t.Fatal("Open hung on a FIFO root")
	}

	_, err := Open("", Options{MaxFileBytes: 1, MaxJobBytes: 1})
	assert.ErrorContains(t, err, "empty")
}

func TestTooManyFiles(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	for i := range 300 {
		f.write(fmt.Sprintf("applog/job-1/f%03d.log", i), "x\n")
	}

	inv := f.inventory(f.open(func(o *Options) { o.MaxJobBytes = 1 << 30 }))
	require.Len(t, inv.Applog, MaxFilesPerDir)
	assert.Equal(t, "f000.log", inv.Applog[0].Display)
	assert.Equal(t, "f063.log", inv.Applog[MaxFilesPerDir-1].Display)
	assert.Equal(t, 300-MaxFilesPerDir, inv.ApplogSkipped[KindTooManyFiles])
	assert.Equal(t, []Warning{{Resource: "applog/job-1", Kind: KindTooManyFiles}}, inv.Warnings,
		"one warning for the directory, however many trims the listing took")
}

// Past MaxWarnings the mark alone does not make a job partial: only a dropped warning that is
// a loss does. 300 writable or empty node directories lose nothing.
func TestDroppedHarmlessWarningsAreNotALoss(t *testing.T) {
	inv := &Inventory{Skipped: map[string]int{}}
	for i := range 300 {
		inv.warn(fmt.Sprintf("syslog/job-1/n%d", i), KindWritableDir)
	}

	require.Len(t, inv.Warnings, MaxWarnings+1)
	assert.Equal(t, KindWarningsTruncated, inv.Warnings[MaxWarnings].Kind)
	assert.False(t, inv.Partial(), "nothing was lost")

	inv.warn("syslog/job-1/n0/link.log", KindSymlink)
	assert.True(t, inv.Partial(), "a dropped symlink skip is a loss")
}

func TestHugeFilesAreTailCapped(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/huge.log", "")

	// A sparse 3 GiB file with a known tail.
	file, err := os.OpenFile(f.path("applog/job-1/huge.log"), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("\nTAIL\n"), 3<<30-6)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	root := f.open()
	inv := f.inventory(root)
	require.Len(t, inv.Applog, 1)

	huge := inv.Applog[0]
	assert.True(t, huge.Cut)
	assert.Equal(t, int64(1<<20), huge.WindowLen)
	assert.Equal(t, int64(3<<30-1<<20), huge.WindowStart)

	root.Hash(inv)

	data, err := root.ReadWindow(&inv.Applog[0])
	require.NoError(t, err)
	assert.Len(t, data, 1<<20)
	assert.True(t, strings.HasSuffix(string(data), "\nTAIL\n"))
}

func TestJobByteCap(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", strings.Repeat("a", 600))
	f.write("applog/job-1/b.log", strings.Repeat("b", 600))
	f.write("syslog/job-1/node-a/s.log", strings.Repeat("s", 300))

	inv := f.inventory(f.open(func(o *Options) { o.MaxFileBytes, o.MaxJobBytes = 1000, 1000 }))

	assert.Equal(t, []string{"a.log"}, names(inv.Applog))
	assert.Equal(t, []string{"s.log"}, names(inv.Nodes[0].Files), "a later, smaller file still fits")
	assert.Equal(t, 1, inv.OverJobCap)
	assert.Equal(t, int64(900), inv.BytesToSend)
	assert.Contains(t, inv.Warnings, Warning{Resource: "applog/job-1/b.log", Kind: KindJobCap})
}

func TestWritableJobDirectoryIsAWarning(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "a\n")
	require.NoError(t, os.Chmod(f.path("applog/job-1"), 0o777))

	inv := f.inventory(f.open())
	assert.Len(t, inv.Applog, 1, "read, not refused")
	assert.Contains(t, inv.Warnings, Warning{Resource: "applog/job-1", Kind: KindWritableDir})
}

func TestUnreadableFileIsAWarning(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a 000 file")
	}

	f := newFixture(t, "["+goodRow+"]")
	f.write("applog/job-1/a.log", "a\n")
	require.NoError(t, os.Chmod(f.path("applog/job-1/a.log"), 0o000))

	root := f.open()
	inv := f.inventory(root)
	require.Len(t, inv.Applog, 1, "stat works; the read fails")

	root.Hash(inv)
	assert.Empty(t, inv.Applog)
	assert.Contains(t, inv.Warnings, Warning{Resource: "applog/job-1/a.log", Kind: KindReadError})
	assert.Equal(t, 0, inv.FilesToSend)
}

func TestLogRootConfinement(t *testing.T) {
	// A job_id cannot leave the root: the pattern refuses separators and dot-dot, and
	// os.Root refuses any escape the inventory might still try.
	for _, id := range []string{"../x", "a/b", ".hidden", "/etc", "a\\b", "", "x\x00"} {
		assert.False(t, JobPattern.MatchString(id), id)
	}

	f := newFixture(t, "["+goodRow+"]")
	root := f.open()

	_, err := root.root.Open("../" + filepath.Base(f.dir))
	assert.Error(t, err)

	_, err = root.root.Open("/etc/passwd")
	assert.Error(t, err)
}

func TestManyWarningsAreBounded(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.mkdir("applog/job-1")

	for i := range MaxWarnings + 20 {
		require.NoError(t, os.Symlink("x", f.path(fmt.Sprintf("applog/job-1/l%04d", i))))
	}

	inv := f.inventory(f.open())
	assert.Len(t, inv.Warnings, MaxWarnings+1)
	assert.Equal(t, KindWarningsTruncated, inv.Warnings[MaxWarnings].Kind)
	assert.Equal(t, MaxWarnings+20, inv.ApplogSkipped[KindSymlink], "counts stay exact")
}

func TestSymlinkedTopDirectoryIsNotFollowed(t *testing.T) {
	f := newFixture(t, "["+goodRow+"]")
	f.write("elsewhere/job-1/a.log", "a\n")
	require.NoError(t, os.Symlink("elsewhere", f.path("applog")))
	require.NoError(t, os.Symlink("elsewhere", f.path("syslog")))

	inv := f.inventory(f.open())
	assert.Empty(t, inv.Files())
	assert.False(t, inv.ApplogPresent)
	assert.False(t, inv.SyslogPresent)
	assert.Contains(t, inv.Warnings, Warning{Resource: "applog", Kind: KindSymlink})
	assert.Contains(t, inv.Warnings, Warning{Resource: "syslog", Kind: KindSymlink})

	// Counted by source too, so a diagnosis says files_skipped, not just a warning.
	assert.Equal(t, map[string]int{KindSymlink: 1}, inv.ApplogSkipped)
	assert.Equal(t, map[string]int{KindSymlink: 1}, inv.SyslogSkipped)
}

// What a contexts.json under the 16 MiB cap costs to load is bounded by a row, not by the
// file: shapes that decoded into a 0.5 to 0.9 GiB tree as a whole cost a small part of that
// now, and the row cap counts what it leaves out.
func TestContextsCostIsBoundedByARow(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("scans 16 MiB files five times; too slow under the race detector's emulation")
	}

	fill := func(open, item, closing string) []byte {
		n := (MaxContextsBytes - len(open) - len(closing)) / (len(item) + 1)
		return []byte(open + strings.Repeat(item+",", n-1) + item + closing)
	}

	for name, raw := range map[string][]byte{
		"objects": fill("[", `{"a":{}}`, "]"),
		"lists":   fill("[", `[]`, "]"),
		"one row": fill(`[{"nodes":[`, `[]`, `]}]`),
		"wrapped": fill(`{"contexts":[`, `{}`, `]}`),
		"numbers": fill("[", `1`, "]"),
	} {
		require.LessOrEqual(t, len(raw), MaxContextsBytes, name)

		runtime.GC()

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		index, err := ParseContexts(raw, 0)

		runtime.ReadMemStats(&after)
		require.NoError(t, err, name)

		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("%s: allocated %d MiB, skipped %v", name, allocated>>20, index.Skipped)
		assert.Less(t, allocated, uint64(64<<20), name)
		assert.Empty(t, index.Rows, name)
	}

	index, err := ParseContexts(fill("[", `1`, "]"), 0)
	require.NoError(t, err)
	assert.Equal(t, MaxRows, index.Skipped[ReasonNotObject])
	assert.Positive(t, index.Skipped[ReasonTooManyRows])

	index, err = ParseContexts(fill(`[{"nodes":[`, `[]`, `]}]`), 0)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{ReasonRowTooLarge: 1}, index.Skipped)

	for _, bad := range []string{`[1,2`, `[1] x`, `{"contexts":1}`, `{"other":[]}`, `{"contexts":[],"contexts":[]}`, `7`} {
		_, err := ParseContexts([]byte(bad), 0)
		assert.Error(t, err, bad)
	}
}
