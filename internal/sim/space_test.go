package sim_test

import (
	"errors"
	"syscall"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 20 (R22): a Write stores only the bytes that fit. Deleting and truncating give
// space back, a Rewrite needs none, and a crash does not change the limit.
func TestMemFSFreeSpace(t *testing.T) {
	mem := sim.NewMemFS(1)
	f, other := create(t, mem, "f"), create(t, mem, "other")
	writeAll(t, f, pattern(100))
	writeAll(t, other, pattern(50))
	mem.SetFreeSpace(10)
	wantWrite := func(f sim.File, size, want int) {
		t.Helper()
		n, err := f.Write(pattern(size))
		if n != want || (want < size) != errors.Is(err, syscall.ENOSPC) || want == size && err != nil {
			t.Errorf("write of %d bytes = %d, %v; want %d", size, n, err, want)
		}
	}
	wantWrite(f, 4, 4)
	wantWrite(f, 20, 6)
	wantWrite(other, 1, 0)
	if err := errors.Join(f.Rewrite(), f.Sync(), other.Sync(), mem.SyncDir()); err != nil {
		t.Errorf("rewrite and sync on a full disk: %v", err)
	}
	if err := f.Truncate(107); err != nil {
		t.Fatal(err)
	}
	wantWrite(f, 3, 3)
	if err := mem.Remove("other"); err != nil {
		t.Fatal(err)
	}
	wantWrite(f, 60, 50)
	mem.Restart()
	f, err := mem.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	wantWrite(f, 1, 0)
	mem.SetFreeSpace(-1)
	wantWrite(f, 1000, 1000)
}
