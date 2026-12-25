package sqlite_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// ballast puts some 100 MiB into the file, in a table of the test's own: Erase writes the whole file again, whatever is in it.
func ballast(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, q := range []string{
		`create table ballast(b blob)`,
		`with recursive n(i) as (select 1 union all select i + 1 from n where i < 100) insert into ballast select zeroblob(1048576) from n`,
		`pragma wal_checkpoint(truncate)`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
}

// openFiles names the files of a directory that this process has open.
func openFiles(dir string) (out []string) {
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, fd := range fds {
		if name, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && strings.HasPrefix(name, dir+"/") {
			out = append(out, name)
		}
	}
	return out
}

// Erase makes its copy of the data in a file and not in memory, and the file has no name: it is gone when it is closed, also by a kill.
func TestEraseCopiesThroughAFileWithoutAName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the open files of a process are read from /proc")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQLITE_TMPDIR", tmp)
	d, path := newDriver(t)
	ballast(t, path)
	done := make(chan error)
	go func() {
		_, err := d.Erase(t.Context(), connect.NewRequest(&searchv1alpha1.EraseRequest{}))
		done <- err
	}()
	seen := map[string]bool{}
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
			for _, f := range openFiles(tmp) {
				seen[f] = true
			}
			runtime.Gosched()
		}
	}
	if len(seen) == 0 {
		t.Fatal("Erase opened no temporary file: its copy of the data was in memory")
	}
	for f := range seen {
		if !strings.HasSuffix(f, " (deleted)") {
			// Between the open and the unlink a file has its name for a moment.
			t.Logf("seen with its name: %s", f)
		}
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Error("files are left:", left, err)
	}
	if f := openFiles(tmp); f != nil {
		t.Error("still open:", f)
	}
}
