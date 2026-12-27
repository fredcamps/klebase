package sim_test

import (
	"errors"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// newOSFS returns an OSFS rooted at a fresh temporary directory, and that directory.
func newOSFS(t *testing.T) (*sim.OSFS, string) {
	t.Helper()
	dir := t.TempDir()
	fsys, err := sim.NewOSFS(dir)
	if err != nil {
		t.Fatalf("new osfs: %v", err)
	}
	return fsys, dir
}

// Spec test 14: the File and FS operations work on the real filesystem, and Write
// appends at the current end, also after a Truncate.
func TestOSFSRoundTrip(t *testing.T) {
	fsys, _ := newOSFS(t)
	f := create(t, fsys, "wal")
	writeAll(t, f, []byte("abcdef"))
	if err := f.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if err := f.Truncate(3); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if size, err := f.Size(); err != nil || size != 3 {
		t.Fatalf("size after truncate = %d, %v; want 3, nil", size, err)
	}
	writeAll(t, f, []byte("XY"))
	if err := f.Sync(); err != nil {
		t.Fatalf("sync after append: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if got := readAll(t, fsys, "wal"); string(got) != "abcXY" {
		t.Fatalf("content %q, want %q", got, "abcXY")
	}

	if err := fsys.Remove("wal"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := fsys.SyncDir(); err != nil {
		t.Fatalf("sync dir after remove: %v", err)
	}
	if _, err := fsys.Open("wal"); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("open after remove: err = %v, want fs.ErrNotExist", err)
	}
}

// Spec test 14: a created file is readable and writable by its owner only.
func TestOSFSCreatesPrivateFiles(t *testing.T) {
	fsys, dir := newOSFS(t)
	f := create(t, fsys, "wal")
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode %o, want 600", perm)
	}
}

// Spec test 14: OSFS returns the same errors as MemFS (spec test 11).
func TestOSFSErrorContracts(t *testing.T) {
	open := func(t *testing.T) (*sim.OSFS, sim.File) {
		t.Helper()
		fsys, _ := newOSFS(t)
		f := create(t, fsys, "wal")
		writeAll(t, f, []byte("abc"))
		t.Cleanup(func() {
			if err := f.Close(); err != nil && !errors.Is(err, iofs.ErrClosed) {
				t.Errorf("close: %v", err)
			}
		})
		return fsys, f
	}
	empty := func(t *testing.T) *sim.OSFS {
		t.Helper()
		fsys, _ := newOSFS(t)
		return fsys
	}
	buf := make([]byte, 1)

	cases := []struct {
		name string
		call func(t *testing.T) error
		want error
	}{
		{"create existing", func(t *testing.T) error { fsys, _ := open(t); _, err := fsys.Create("wal"); return err }, iofs.ErrExist},
		{"open missing", func(t *testing.T) error { _, err := empty(t).Open("wal"); return err }, iofs.ErrNotExist},
		{"remove missing", func(t *testing.T) error { return empty(t).Remove("wal") }, iofs.ErrNotExist},
		{"create empty name", func(t *testing.T) error { _, err := empty(t).Create(""); return err }, iofs.ErrInvalid},
		{"create with slash", func(t *testing.T) error { _, err := empty(t).Create("a/b"); return err }, iofs.ErrInvalid},
		{"open with slash", func(t *testing.T) error { _, err := empty(t).Open("a/b"); return err }, iofs.ErrInvalid},
		{"remove with slash", func(t *testing.T) error { return empty(t).Remove("a/b") }, iofs.ErrInvalid},
		{"create .", func(t *testing.T) error { _, err := empty(t).Create("."); return err }, iofs.ErrInvalid},
		{"open .", func(t *testing.T) error { _, err := empty(t).Open("."); return err }, iofs.ErrInvalid},
		{"remove .", func(t *testing.T) error { return empty(t).Remove(".") }, iofs.ErrInvalid},
		{"create ..", func(t *testing.T) error { _, err := empty(t).Create(".."); return err }, iofs.ErrInvalid},
		{"open ..", func(t *testing.T) error { _, err := empty(t).Open(".."); return err }, iofs.ErrInvalid},
		{"remove ..", func(t *testing.T) error { return empty(t).Remove("..") }, iofs.ErrInvalid},
		{"write after close", func(t *testing.T) error {
			_, f := open(t)
			if err := f.Close(); err != nil {
				return err
			}
			_, err := f.Write(buf)
			return err
		}, iofs.ErrClosed},
		{"read negative offset", func(t *testing.T) error { _, f := open(t); _, err := f.ReadAt(buf, -1); return err }, iofs.ErrInvalid},
		{"read at end", func(t *testing.T) error { _, f := open(t); _, err := f.ReadAt(buf, 3); return err }, io.EOF},
		{"truncate negative", func(t *testing.T) error { _, f := open(t); return f.Truncate(-1) }, iofs.ErrInvalid},
		{"truncate larger", func(t *testing.T) error { _, f := open(t); return f.Truncate(4) }, iofs.ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.call(t); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

// Spec test 14: NewOSFS needs an existing directory.
func TestNewOSFSRejectsMissingDirOrFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := sim.NewOSFS(filepath.Join(dir, "missing")); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("missing dir: err = %v, want fs.ErrNotExist", err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := sim.NewOSFS(file); !errors.Is(err, iofs.ErrInvalid) {
		t.Fatalf("file instead of dir: err = %v, want fs.ErrInvalid", err)
	}
}
