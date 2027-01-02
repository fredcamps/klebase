package sim_test

import (
	"errors"
	iofs "io/fs"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 21: one lock at a time, on both file systems (R23).
func TestLock(t *testing.T) {
	osfs, dir := newOSFS(t)
	again, err := sim.NewOSFS(dir) // as another process would
	if err != nil {
		t.Fatal(err)
	}
	mem := sim.NewMemFS(1)
	for name, fsys := range map[string][2]sim.FS{"OSFS": {osfs, again}, "MemFS": {mem, mem}} {
		t.Run(name, func(t *testing.T) {
			first, err := fsys[0].Lock()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fsys[1].Lock(); !errors.Is(err, sim.ErrLocked) {
				t.Errorf("second lock = %v, want ErrLocked", err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			second, err := fsys[1].Lock()
			if err != nil {
				t.Fatalf("lock after close: %v", err)
			}
			if err := first.Close(); !errors.Is(err, iofs.ErrClosed) {
				t.Errorf("close again = %v, want ErrClosed", err)
			}
			if _, err := fsys[0].Lock(); !errors.Is(err, sim.ErrLocked) {
				t.Errorf("lock after the old one closed again = %v, want ErrLocked", err)
			}
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Spec test 21: a crash releases the lock, and the old one cannot release the new one (R23).
func TestMemFSCrashReleasesTheLock(t *testing.T) {
	mem := sim.NewMemFS(1)
	for name, crash := range map[string]func(){"power loss": mem.PowerLoss, "restart": mem.Restart} {
		t.Run(name, func(t *testing.T) {
			old, err := mem.Lock()
			if err != nil {
				t.Fatal(err)
			}
			crash()
			lock, err := mem.Lock()
			if err != nil {
				t.Fatalf("lock after a crash: %v", err)
			}
			if err := old.Close(); !errors.Is(err, iofs.ErrClosed) {
				t.Errorf("close of the old lock = %v, want ErrClosed", err)
			}
			if _, err := mem.Lock(); !errors.Is(err, sim.ErrLocked) {
				t.Errorf("lock = %v, want ErrLocked", err)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
