package sim_test

import (
	"bytes"
	"errors"
	iofs "io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 19 (R21): without SyncDir, a power loss leaves a renamed file under the old
// name, the new one, both or none, always with its bytes; with SyncDir, only the new one.
func TestMemFSRenameSurvivesOnlyAfterSyncDir(t *testing.T) {
	seen := map[string]int{"old": 0, "new": 0, "new old": 0, "": 0}
	for seed := range uint64(seedCount(t)) {
		for _, syncDir := range []bool{false, true} {
			fs := sim.NewMemFS(seed)
			f := create(t, fs, "old")
			writeAll(t, f, []byte("abc"))
			if err := errors.Join(f.Sync(), fs.SyncDir(), fs.Rename("old", "new")); err != nil {
				t.Fatal(err)
			}
			if syncDir {
				if err := fs.SyncDir(); err != nil {
					t.Fatal(err)
				}
			}
			fs.PowerLoss()

			names := list(t, fs)
			for _, name := range names {
				if got := readAll(t, fs, name); string(got) != "abc" {
					t.Fatalf("seed %d: %s holds %q, want %q", seed, name, got, "abc")
				}
			}
			if !syncDir {
				seen[strings.Join(names, " ")]++
			} else if !slices.Equal(names, []string{"new"}) {
				t.Fatalf("seed %d: after SyncDir: %v, want [new]", seed, names)
			}
		}
	}
	for names, n := range seen {
		if n == 0 || len(seen) != 4 {
			t.Errorf("names %q seen %d times; all: %v", names, n, seen)
		}
	}
}

// Spec R21: a Rename does not Sync the file: its unsynced bytes can still be lost.
func TestMemFSRenameDoesNotSyncTheFile(t *testing.T) {
	lost := 0
	for seed := range uint64(seedCount(t)) {
		fs := sim.NewMemFS(seed)
		writeAll(t, create(t, fs, "old"), pattern(5000))
		if err := errors.Join(fs.Rename("old", "new"), fs.SyncDir()); err != nil {
			t.Fatal(err)
		}
		fs.PowerLoss()
		if !bytes.Equal(readAll(t, fs, "new"), pattern(5000)) {
			lost++
		}
	}
	if lost == 0 {
		t.Error("a renamed file never lost its unsynced bytes")
	}
}

// Spec test 19: MemFS and OSFS rename files in the same way.
func TestRename(t *testing.T) {
	osfs, _ := newOSFS(t)
	for name, fsys := range map[string]sim.FS{"MemFS": sim.NewMemFS(1), "OSFS": osfs} {
		t.Run(name, func(t *testing.T) {
			f := create(t, fsys, "a")
			writeAll(t, f, []byte("one"))
			writeAll(t, create(t, fsys, "b"), []byte("two"))
			if err := fsys.Rename("a", "b"); err != nil { // replaces b
				t.Fatal(err)
			}
			writeAll(t, f, []byte("+")) // the open handle follows the file
			if err := fsys.Rename("b", "b"); err != nil {
				t.Errorf("rename to its own name: %v", err)
			}
			if got := list(t, fsys); !slices.Equal(got, []string{"b"}) {
				t.Errorf("names %v, want [b]", got)
			}
			if got := readAll(t, fsys, "b"); string(got) != "one+" {
				t.Errorf("b holds %q, want %q", got, "one+")
			}
			for _, tc := range []struct {
				from, to string
				want     error
			}{
				{"missing", "c", iofs.ErrNotExist},
				{"missing", "missing", iofs.ErrNotExist},
				{"b", "../c", iofs.ErrInvalid},
				{"..", "c", iofs.ErrInvalid},
			} {
				if err := fsys.Rename(tc.from, tc.to); !errors.Is(err, tc.want) {
					t.Errorf("rename %q to %q = %v, want %v", tc.from, tc.to, err, tc.want)
				}
			}
		})
	}
}
