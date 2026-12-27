package sim_test

import (
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// list calls fsys.List and fails the test on an error.
func list(t *testing.T, fsys sim.FS) []string {
	t.Helper()
	names, err := fsys.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return names
}

// Spec test 15: MemFS lists its names sorted, and creates and removes show at once,
// before SyncDir.
func TestMemFSListIsSortedAndCurrent(t *testing.T) {
	fsys := sim.NewMemFS(1)
	if names := list(t, fsys); len(names) != 0 {
		t.Fatalf("empty MemFS lists %v", names)
	}
	for _, name := range []string{"b", "c", "a"} {
		if _, err := fsys.Create(name); err != nil { // no SyncDir: still listed
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if names := list(t, fsys); !slices.Equal(names, []string{"a", "b", "c"}) {
		t.Fatalf("after creates: %v, want [a b c]", names)
	}
	if err := fsys.Remove("b"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if names := list(t, fsys); !slices.Equal(names, []string{"a", "c"}) {
		t.Fatalf("after remove: %v, want [a c]", names)
	}
}

// Spec test 15: the returned slice is the caller's; changing it changes nothing.
func TestMemFSListReturnsACopy(t *testing.T) {
	fsys := sim.NewMemFS(1)
	create(t, fsys, "a")
	names := list(t, fsys)
	names[0] = "changed"
	if again := list(t, fsys); !slices.Equal(again, []string{"a"}) {
		t.Fatalf("second list: %v, want [a]", again)
	}
}

// Spec test 15 (R6, R7): after a power loss a name is listed exactly when Open
// finds it, whichever outcome the crash chose.
func TestMemFSListAgreesWithOpenAfterPowerLoss(t *testing.T) {
	for seed := range seedCount(t) {
		fsys := sim.NewMemFS(uint64(seed))
		create(t, fsys, "durable")
		create(t, fsys, "removed")
		if _, err := fsys.Create("unsynced"); err != nil {
			t.Fatalf("seed %d: create: %v", seed, err)
		}
		if err := fsys.Remove("removed"); err != nil {
			t.Fatalf("seed %d: remove: %v", seed, err)
		}
		fsys.PowerLoss()

		names := list(t, fsys)
		for _, name := range []string{"durable", "removed", "unsynced"} {
			_, err := fsys.Open(name)
			opened := err == nil
			if err != nil && !errors.Is(err, iofs.ErrNotExist) {
				t.Fatalf("seed %d: open %s: %v", seed, name, err)
			}
			if listed := slices.Contains(names, name); listed != opened {
				t.Fatalf("seed %d: %s listed %v but opens %v (list %v)", seed, name, listed, opened, names)
			}
		}
		if !slices.Contains(names, "durable") {
			t.Fatalf("seed %d: a durable name is missing: %v", seed, names)
		}
	}
}

// Spec test 14: OSFS lists regular files sorted, skips a subdirectory, and drops a
// removed name.
func TestOSFSList(t *testing.T) {
	fsys, dir := newOSFS(t)
	if names := list(t, fsys); len(names) != 0 {
		t.Fatalf("empty dir lists %v", names)
	}
	for _, name := range []string{"b", "a"} {
		f := create(t, fsys, name)
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if names := list(t, fsys); !slices.Equal(names, []string{"a", "b"}) {
		t.Fatalf("list %v, want [a b]", names)
	}
	if err := fsys.Remove("a"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if names := list(t, fsys); !slices.Equal(names, []string{"b"}) {
		t.Fatalf("after remove: %v, want [b]", names)
	}
}

// Spec OSFS: List of a root that was deleted returns an error, not an empty list.
func TestOSFSListOfMissingRootFails(t *testing.T) {
	fsys, dir := newOSFS(t)
	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove root: %v", err)
	}
	if _, err := fsys.List(); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
}
