package sim_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec tests 17 and 18 (R18-R20): after a failed Sync, a later Sync succeeds without
// saving the stale page, so a power loss can lose it. A Rewrite before that Sync saves
// it. The bytes saved before the failure always survive, also on the shared page.
func TestMemFSStalePages(t *testing.T) {
	const page = 4096
	const first, second = page + 100, 3 * page // sizes at the failed and the last Sync
	data := pattern(4 * page)
	for _, rewrite := range []bool{false, true} {
		lost := 0
		for seed := range uint64(seedCount(t)) {
			mem := sim.NewMemFS(seed)
			f := create(t, mem, "f")
			sync := func() {
				t.Helper()
				if err := f.Sync(); err != nil {
					t.Fatalf("sync: %v", err)
				}
			}
			writeAll(t, f, data[:first])
			sync()
			writeAll(t, f, data[first:second])
			mem.SetFaults(sim.FailNth(sim.OpSync, 1))
			if err := f.Sync(); !errors.Is(err, sim.ErrInjected) {
				t.Fatalf("sync = %v, want ErrInjected", err)
			}
			mem.SetFaults(nil)
			if rewrite {
				if err := f.Rewrite(); err != nil {
					t.Fatalf("rewrite: %v", err)
				}
			}
			writeAll(t, f, data[second:]) // starts a new page
			sync()
			if got := readAll(t, mem, "f"); !bytes.Equal(got, data) {
				t.Fatalf("seed %d: reads changed before the power loss", seed)
			}
			mem.PowerLoss()

			got := readAll(t, mem, "f")
			if len(got) != len(data) || !bytes.Equal(got[:first], data[:first]) ||
				!bytes.Equal(got[second:], data[second:]) {
				t.Fatalf("seed %d: bytes of a successful Sync are lost", seed)
			}
			if !bytes.Equal(got, data) {
				lost++
			}
		}
		if rewrite != (lost == 0) {
			t.Errorf("rewrite %v: the stale pages were lost in %d seeds", rewrite, lost)
		}
	}
}

// Spec test 18 (R20): a Write into a stale page makes the whole page normal again.
func TestMemFSWriteIntoAStalePageSavesIt(t *testing.T) {
	data := pattern(200)
	for seed := range uint64(seedCount(t)) {
		mem := sim.NewMemFS(seed)
		f := create(t, mem, "f")
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		writeAll(t, f, data[:100])
		if err := f.Sync(); !errors.Is(err, sim.ErrInjected) {
			t.Fatalf("sync = %v, want ErrInjected", err)
		}
		writeAll(t, f, data[100:])
		if err := f.Sync(); err != nil {
			t.Fatalf("sync: %v", err)
		}
		mem.PowerLoss()
		if got := readAll(t, mem, "f"); !bytes.Equal(got, data) {
			t.Fatalf("seed %d: lost bytes of a page written after the failed Sync", seed)
		}
	}
}

// Spec test 18: on both file systems, Rewrite keeps the bytes, and Write still
// appends. A failed Rewrite returns the error.
func TestRewriteKeepsTheContent(t *testing.T) {
	osfs, _ := newOSFS(t)
	mem := sim.NewMemFS(1)
	data := pattern(10000)
	for name, fsys := range map[string]sim.FS{"OSFS": osfs, "MemFS": mem} {
		f := create(t, fsys, "f")
		writeAll(t, f, data[:9000])
		if err := f.Rewrite(); err != nil {
			t.Fatalf("%s: rewrite: %v", name, err)
		}
		writeAll(t, f, data[9000:])
		if err := f.Close(); err != nil {
			t.Fatalf("%s: close: %v", name, err)
		}
		if got := readAll(t, fsys, "f"); !bytes.Equal(got, data) {
			t.Errorf("%s: content changed, %d bytes, want %d", name, len(got), len(data))
		}
		if err := f.Rewrite(); err == nil {
			t.Errorf("%s: rewrite of a closed file succeeded", name)
		}
	}

	f, err := mem.Open("f")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	mem.SetFaults(sim.FailNth(sim.OpWrite, 1))
	if err := f.Rewrite(); !errors.Is(err, sim.ErrInjected) {
		t.Errorf("rewrite = %v, want ErrInjected", err)
	}
}
