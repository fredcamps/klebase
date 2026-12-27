package sim_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"strconv"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// seedCount returns how many seeds a randomized test runs: KLEBASE_SEEDS, or 200.
func seedCount(t *testing.T) int {
	t.Helper()
	v := os.Getenv("KLEBASE_SEEDS")
	if v == "" {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("KLEBASE_SEEDS=%q: want a positive integer", v)
	}
	return n
}

// pattern returns n deterministic bytes in 1..251, never zero, so a byte lost to a
// zeroed page cannot match by accident.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i%251) + 1
	}
	return b
}

// create creates name and makes its directory entry durable (Create, then SyncDir),
// as WAL segment creation does, so a power loss puts only the file's bytes at risk.
func create(t *testing.T, fsys sim.FS, name string) sim.File {
	t.Helper()
	f, err := fsys.Create(name)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if err := fsys.SyncDir(); err != nil {
		t.Fatalf("sync dir after creating %s: %v", name, err)
	}
	return f
}

// writeAll writes p to f and fails the test on an error or a short write.
func writeAll(t *testing.T, f sim.File, p []byte) {
	t.Helper()
	n, err := f.Write(p)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n != len(p) {
		t.Fatalf("write: wrote %d of %d bytes", n, len(p))
	}
}

// Spec test 1 (R1, R3, R4): 5,000 synced bytes share page 1 with 3,000 unsynced
// bytes; after a power loss the synced prefix is intact and the size is in [S, W].
func TestMemFSPowerLossKeepsSyncedPrefixOfSharedPage(t *testing.T) {
	const synced, written = 5000, 8000
	data := pattern(written)

	for seed := range uint64(seedCount(t)) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:synced])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[synced:])

		fs.PowerLoss()

		g, err := fs.Open("wal")
		if err != nil {
			t.Fatalf("seed %d: open after power loss: %v", seed, err)
		}
		size, err := g.Size()
		if err != nil {
			t.Fatalf("seed %d: size: %v", seed, err)
		}
		if size < synced || size > written {
			t.Fatalf("seed %d: size %d, want in [%d, %d]", seed, size, synced, written)
		}
		got := make([]byte, synced)
		if _, err := g.ReadAt(got, 0); err != nil {
			t.Fatalf("seed %d: read synced prefix: %v", seed, err)
		}
		if i := firstDiff(got, data[:synced]); i >= 0 {
			t.Fatalf("seed %d: synced byte %d is %#x, want %#x", seed, i, got[i], data[i])
		}
	}
}

// firstDiff returns the first index where a and b differ, or -1 if they are equal.
func firstDiff(a, b []byte) int {
	if bytes.Equal(a, b) {
		return -1
	}
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// Spec test 13 (R17): every method of a File opened before a power loss fails with
// ErrCrashed, the failed call changes nothing, and a handle opened after it works.
func TestMemFSPowerLossKillsStaleHandles(t *testing.T) {
	ops := []struct {
		name string
		call func(f sim.File) error
	}{
		{"Write", func(f sim.File) error { _, err := f.Write([]byte("x")); return err }},
		{"ReadAt", func(f sim.File) error { _, err := f.ReadAt(make([]byte, 1), 0); return err }},
		{"Sync", func(f sim.File) error { return f.Sync() }},
		{"Size", func(f sim.File) error { _, err := f.Size(); return err }},
		{"Close", func(f sim.File) error { return f.Close() }},
	}
	want := []byte("abc")

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			stale := create(t, fs, "wal")
			writeAll(t, stale, want)
			if err := stale.Sync(); err != nil {
				t.Fatalf("sync: %v", err)
			}

			fs.PowerLoss()

			if err := op.call(stale); !errors.Is(err, sim.ErrCrashed) {
				t.Fatalf("%s on stale handle: err = %v, want ErrCrashed", op.name, err)
			}

			fresh, err := fs.Open("wal")
			if err != nil {
				t.Fatalf("open after power loss: %v", err)
			}
			size, err := fresh.Size()
			if err != nil {
				t.Fatalf("size: %v", err)
			}
			if size != int64(len(want)) {
				t.Fatalf("size %d after stale %s, want %d", size, op.name, len(want))
			}
			got := make([]byte, len(want))
			if _, err := fresh.ReadAt(got, 0); err != nil {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("content %q after stale %s, want %q", got, op.name, want)
			}
		})
	}
}

// Spec tests 2 and 3 (R2, R4): one synced page, then 8 unsynced pages. After a power
// loss each unsynced page is survived, vanished (past the end), zeroed (inside the
// file but read as zeros) or garbled; across all seeds and pages each outcome is
// seen at least once, so MemFS cannot be "too kind" (Q12).
func TestMemFSPowerLossUnsyncedPageOutcomes(t *testing.T) {
	const page = 4096
	const synced, unsynced = page, 8
	data := pattern(synced + unsynced*page)
	n := seedCount(t)
	seen := map[string]int{}

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:synced])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[synced:])

		fs.PowerLoss()

		g, err := fs.Open("wal")
		if err != nil {
			t.Fatalf("seed %d: open after power loss: %v", seed, err)
		}
		size, err := g.Size()
		if err != nil {
			t.Fatalf("seed %d: size: %v", seed, err)
		}
		got := make([]byte, size)
		if _, err := g.ReadAt(got, 0); err != nil {
			t.Fatalf("seed %d: read: %v", seed, err)
		}
		if !bytes.Equal(got[:synced], data[:synced]) {
			t.Fatalf("seed %d: synced page changed", seed)
		}
		for p := 1; p <= unsynced; p++ {
			seen[classify(got, data, p*page, (p+1)*page)]++
		}
	}

	for _, outcome := range []string{"survived", "vanished", "zeroed", "garbled"} {
		if seen[outcome] == 0 {
			t.Errorf("outcome %q never seen in %d pages over %d seeds (seen: %v)",
				outcome, n*unsynced, n, seen)
		}
	}
}

// classify reports what a power loss did to one unsynced page, [start, end) of the
// file: got is the file after the crash, want what was written.
func classify(got, want []byte, start, end int) string {
	end = min(end, len(got))
	if start >= end {
		return "vanished" // the page is past the end of the file
	}
	in := got[start:end]
	switch {
	case bytes.Equal(in, want[start:end]):
		return "survived"
	case bytes.Count(in, []byte{0}) == len(in):
		return "zeroed" // inside the file but read as zeros (R4, spec test 3)
	default:
		return "garbled"
	}
}

// Spec test 12 (R2, D4): a garbled page is torn per 512-byte sector, so across all
// seeds some page inside the file holds a new sector directly followed by a zero
// sector: the start of a frame reached the disk and the rest did not (Q15).
func TestMemFSPowerLossTearsPagesPerSector(t *testing.T) {
	const page, sector = 4096, 512
	const synced, unsynced = page, 8
	data := pattern(synced + unsynced*page)
	n := seedCount(t)
	torn := 0

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:synced])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[synced:])

		fs.PowerLoss()

		g, err := fs.Open("wal")
		if err != nil {
			t.Fatalf("seed %d: open after power loss: %v", seed, err)
		}
		size, err := g.Size()
		if err != nil {
			t.Fatalf("seed %d: size: %v", seed, err)
		}
		got := make([]byte, size)
		if _, err := g.ReadAt(got, 0); err != nil {
			t.Fatalf("seed %d: read: %v", seed, err)
		}
		for p := 1; p <= unsynced; p++ {
			start, end := p*page, (p+1)*page
			if end > len(got) {
				break // only whole pages inside the file
			}
			if newThenZero(got[start:end], data[start:end], sector) {
				torn++
			}
		}
	}

	if torn == 0 {
		t.Errorf("no page with a new sector followed by a zero sector over %d seeds", n)
	}
}

// newThenZero reports whether some sector of page equals the written bytes and the
// sector right after it reads as all zeros.
func newThenZero(page, want []byte, sector int) bool {
	for i := 0; i+2*sector <= len(page); i += sector {
		next := page[i+sector : i+2*sector]
		if bytes.Equal(page[i:i+sector], want[i:i+sector]) &&
			bytes.Count(next, []byte{0}) == sector {
			return true
		}
	}
	return false
}

// readAll opens name and returns its whole content as reads see it.
func readAll(t *testing.T, fsys sim.FS, name string) []byte {
	t.Helper()
	f, err := fsys.Open(name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	size, err := f.Size()
	if err != nil {
		t.Fatalf("size %s: %v", name, err)
	}
	if size == 0 {
		return nil
	}
	got := make([]byte, size)
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return got
}

// Spec test 4 (R1, R4, R5): write 2 pages, Sync, truncate to 1 page and write 1 new
// page. After a power loss page 0 is exact, and across seeds page 1 is seen with its
// old bytes (the truncate reverted) and with its new bytes.
func TestMemFSPowerLossCanRevertUnsyncedTruncate(t *testing.T) {
	const page = 4096
	old := pattern(2 * page)
	fresh := bytes.Repeat([]byte{0xEE}, page)
	n := seedCount(t)
	sawOld, sawNew := 0, 0

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, old)
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		if err := f.Truncate(page); err != nil {
			t.Fatalf("seed %d: truncate: %v", seed, err)
		}
		writeAll(t, f, fresh)

		fs.PowerLoss()

		got := readAll(t, fs, "wal")
		if len(got) < page || len(got) > 2*page {
			t.Fatalf("seed %d: size %d, want in [%d, %d]", seed, len(got), page, 2*page)
		}
		if !bytes.Equal(got[:page], old[:page]) {
			t.Fatalf("seed %d: page 0 changed", seed)
		}
		tail := got[page:]
		switch {
		case len(tail) == 0:
		case bytes.Equal(tail, old[page:len(got)]):
			sawOld++
		case bytes.Equal(tail, fresh[:len(tail)]):
			sawNew++
		}
	}

	if sawOld == 0 {
		t.Errorf("page 1 never came back with its old bytes over %d seeds", n)
	}
	if sawNew == 0 {
		t.Errorf("page 1 never kept its new bytes over %d seeds", n)
	}
}

// Spec test 4 (R5): a Sync after Truncate makes it final, so a power loss always
// leaves exactly the truncated file.
func TestMemFSSyncedTruncateIsFinal(t *testing.T) {
	const page = 4096
	old := pattern(2 * page)

	for seed := range uint64(seedCount(t)) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, old)
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		if err := f.Truncate(page); err != nil {
			t.Fatalf("seed %d: truncate: %v", seed, err)
		}
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync after truncate: %v", seed, err)
		}

		fs.PowerLoss()

		if got := readAll(t, fs, "wal"); !bytes.Equal(got, old[:page]) {
			t.Fatalf("seed %d: got %d bytes, want exactly the first %d", seed, len(got), page)
		}
	}
}

// Spec test 4 (R5): Truncate cannot grow a file in M1.
func TestMemFSTruncateCannotGrow(t *testing.T) {
	fs := sim.NewMemFS(1)
	f := create(t, fs, "wal")
	writeAll(t, f, []byte("abc"))
	if err := f.Truncate(4); !errors.Is(err, iofs.ErrInvalid) {
		t.Fatalf("truncate to a larger size: err = %v, want fs.ErrInvalid", err)
	}
	if got := readAll(t, fs, "wal"); !bytes.Equal(got, []byte("abc")) {
		t.Fatalf("content %q after a failed truncate, want %q", got, "abc")
	}
}

// Spec R5a: what a power loss leaves is durable, so a second power loss without
// writes in between changes nothing.
func TestMemFSSecondPowerLossKeepsWhatTheFirstLeft(t *testing.T) {
	const page = 4096
	data := pattern(9 * page)

	for seed := range uint64(seedCount(t)) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:page])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[page:])

		fs.PowerLoss()
		first := readAll(t, fs, "wal")
		fs.PowerLoss()
		second := readAll(t, fs, "wal")

		if !bytes.Equal(first, second) {
			t.Fatalf("seed %d: second power loss changed the file: %d bytes, then %d",
				seed, len(first), len(second))
		}
	}
}

// Spec test 5 (R6): a created file survives a power loss only after SyncDir. Without
// it the file is present on some seeds and absent on others, even though its data
// was synced; with it, the file is always present with its bytes.
func TestMemFSCreateSurvivesOnlyAfterSyncDir(t *testing.T) {
	n := seedCount(t)
	present, absent := 0, 0
	for seed := range uint64(n) {
		for _, syncDir := range []bool{false, true} {
			fs := sim.NewMemFS(seed)
			f, err := fs.Create("wal")
			if err != nil {
				t.Fatalf("seed %d: create: %v", seed, err)
			}
			writeAll(t, f, []byte("abc"))
			if err := f.Sync(); err != nil {
				t.Fatalf("seed %d: sync: %v", seed, err)
			}
			if syncDir {
				if err := fs.SyncDir(); err != nil {
					t.Fatalf("seed %d: sync dir: %v", seed, err)
				}
			}

			fs.PowerLoss()

			_, err = fs.Open("wal")
			switch {
			case err == nil:
				if got := readAll(t, fs, "wal"); !bytes.Equal(got, []byte("abc")) {
					t.Fatalf("seed %d: content %q, want %q", seed, got, "abc")
				}
				if !syncDir {
					present++
				}
			case errors.Is(err, iofs.ErrNotExist):
				if syncDir {
					t.Fatalf("seed %d: file lost after SyncDir", seed)
				}
				absent++
			default:
				t.Fatalf("seed %d: open: %v", seed, err)
			}
		}
	}
	if present == 0 || absent == 0 {
		t.Errorf("without SyncDir: present %d, absent %d over %d seeds; want both > 0",
			present, absent, n)
	}
}

// Spec test 6 (R7): a Remove then a Create of the same name before SyncDir leaves,
// after a power loss, the old file, the new file or no entry, never a mix; across
// seeds all three are seen.
func TestMemFSRemoveThenCreateLeavesOldNewOrNone(t *testing.T) {
	old, fresh := []byte("old-bytes"), []byte("new-bytes")
	n := seedCount(t)
	seen := map[string]int{}

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, old)
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		if err := fs.Remove("wal"); err != nil {
			t.Fatalf("seed %d: remove: %v", seed, err)
		}
		g, err := fs.Create("wal")
		if err != nil {
			t.Fatalf("seed %d: create again: %v", seed, err)
		}
		writeAll(t, g, fresh)
		if err := g.Sync(); err != nil {
			t.Fatalf("seed %d: sync new file: %v", seed, err)
		}

		fs.PowerLoss()

		_, err = fs.Open("wal")
		switch {
		case errors.Is(err, iofs.ErrNotExist):
			seen["none"]++
		case err != nil:
			t.Fatalf("seed %d: open: %v", seed, err)
		default:
			switch got := readAll(t, fs, "wal"); {
			case bytes.Equal(got, old):
				seen["old"]++
			case bytes.Equal(got, fresh):
				seen["new"]++
			default:
				t.Fatalf("seed %d: mixed content %q", seed, got)
			}
		}
	}

	for _, outcome := range []string{"old", "new", "none"} {
		if seen[outcome] == 0 {
			t.Errorf("outcome %q never seen over %d seeds (seen: %v)", outcome, n, seen)
		}
	}
}

// Spec R6 (remove half): without SyncDir a removed file may come back with its old
// bytes after a power loss; with SyncDir it is always gone.
func TestMemFSRemoveSurvivesOnlyAfterSyncDir(t *testing.T) {
	old := []byte("old-bytes")
	n := seedCount(t)
	back, gone := 0, 0

	for seed := range uint64(n) {
		for _, syncDir := range []bool{false, true} {
			fs := sim.NewMemFS(seed)
			f := create(t, fs, "wal")
			writeAll(t, f, old)
			if err := f.Sync(); err != nil {
				t.Fatalf("seed %d: sync: %v", seed, err)
			}
			if err := fs.Remove("wal"); err != nil {
				t.Fatalf("seed %d: remove: %v", seed, err)
			}
			if syncDir {
				if err := fs.SyncDir(); err != nil {
					t.Fatalf("seed %d: sync dir: %v", seed, err)
				}
			}

			fs.PowerLoss()

			_, err := fs.Open("wal")
			switch {
			case err == nil:
				if syncDir {
					t.Fatalf("seed %d: removed file came back after SyncDir", seed)
				}
				if got := readAll(t, fs, "wal"); !bytes.Equal(got, old) {
					t.Fatalf("seed %d: file came back with %q, want %q", seed, got, old)
				}
				back++
			case errors.Is(err, iofs.ErrNotExist):
				if !syncDir {
					gone++
				}
			default:
				t.Fatalf("seed %d: open: %v", seed, err)
			}
		}
	}
	if back == 0 || gone == 0 {
		t.Errorf("without SyncDir: back %d, gone %d over %d seeds; want both > 0",
			back, gone, n)
	}
}

// Remove of a missing name fails with fs.ErrNotExist.
func TestMemFSRemoveMissingFails(t *testing.T) {
	fs := sim.NewMemFS(1)
	if err := fs.Remove("wal"); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("remove missing: err = %v, want fs.ErrNotExist", err)
	}
}

// Spec test 7 (R8): after a process restart old handles die, but every written byte
// and every unsynced create stay readable; they are still not durable, so a power
// loss afterwards can lose them as if the restart never happened.
func TestMemFSRestartKeepsUnsyncedStateReadableButNotDurable(t *testing.T) {
	const page = 4096
	data := pattern(9 * page)
	n := seedCount(t)
	lostBytes, lostCreate := 0, 0

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:page])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[page:])
		g, err := fs.Create("new") // no SyncDir: the name is not durable
		if err != nil {
			t.Fatalf("seed %d: create new: %v", seed, err)
		}
		writeAll(t, g, []byte("abc"))

		if err := fs.Restart(); err != nil {
			t.Fatalf("seed %d: restart: %v", seed, err)
		}

		if _, err := f.Size(); !errors.Is(err, sim.ErrCrashed) {
			t.Fatalf("seed %d: old handle after restart: err = %v, want ErrCrashed", seed, err)
		}
		if got := readAll(t, fs, "wal"); !bytes.Equal(got, data) {
			t.Fatalf("seed %d: after restart got %d bytes, want all %d", seed, len(got), len(data))
		}
		if got := readAll(t, fs, "new"); !bytes.Equal(got, []byte("abc")) {
			t.Fatalf("seed %d: unsynced create after restart: %q, want %q", seed, got, "abc")
		}

		fs.PowerLoss()

		got := readAll(t, fs, "wal")
		if len(got) < page || !bytes.Equal(got[:page], data[:page]) {
			t.Fatalf("seed %d: synced page lost after restart then power loss", seed)
		}
		if len(got) < len(data) {
			lostBytes++
		}
		if _, err := fs.Open("new"); errors.Is(err, iofs.ErrNotExist) {
			lostCreate++
		}
	}

	if lostBytes == 0 || lostCreate == 0 {
		t.Errorf("power loss after restart: lost bytes %d, lost create %d over %d seeds; "+
			"want both > 0 (the restart must not make anything durable)", lostBytes, lostCreate, n)
	}
}

// Spec test 8 (R9, R11): a failed Sync returns the error and leaves the durable image
// unchanged: the bytes stay readable, a restart is refused until the next power loss,
// and a power loss can still lose them.
func TestMemFSFailedSyncLeavesDurableImage(t *testing.T) {
	const page = 4096
	data := pattern(2 * page)
	n := seedCount(t)
	lost := 0

	for seed := range uint64(n) {
		fs := sim.NewMemFS(seed)
		f := create(t, fs, "wal")
		writeAll(t, f, data[:page])
		if err := f.Sync(); err != nil {
			t.Fatalf("seed %d: sync: %v", seed, err)
		}
		writeAll(t, f, data[page:])
		fs.SetFaults(sim.FailNth(sim.OpSync, 1))
		if err := f.Sync(); !errors.Is(err, sim.ErrInjected) {
			t.Fatalf("seed %d: failing sync: err = %v, want ErrInjected", seed, err)
		}
		fs.SetFaults(nil)

		if got := readAll(t, fs, "wal"); !bytes.Equal(got, data) {
			t.Fatalf("seed %d: after a failed sync got %d bytes, want all %d readable",
				seed, len(got), len(data))
		}
		if err := fs.Restart(); !errors.Is(err, sim.ErrRestartAfterFailedSync) {
			t.Fatalf("seed %d: restart after failed sync: err = %v, want "+
				"ErrRestartAfterFailedSync", seed, err)
		}

		fs.PowerLoss()

		got := readAll(t, fs, "wal")
		if len(got) < page || !bytes.Equal(got[:page], data[:page]) {
			t.Fatalf("seed %d: synced page lost after a failed sync", seed)
		}
		if len(got) < len(data) {
			lost++
		}
		if err := fs.Restart(); err != nil {
			t.Fatalf("seed %d: restart after power loss: %v", seed, err)
		}
	}

	if lost == 0 {
		t.Errorf("power loss after a failed sync never lost bytes over %d seeds: "+
			"the failed sync made them durable", n)
	}
}

// Spec test 9 (R10): a failed write stores only the first keep bytes, clamped to
// [0, len(p)], and returns (keep, err).
func TestMemFSShortWriteStoresOnlyReportedBytes(t *testing.T) {
	cases := []struct {
		keep int
		want string
	}{
		{keep: -1, want: ""},
		{keep: 0, want: ""},
		{keep: 3, want: "abc"},
		{keep: 99, want: "abcdef"},
	}
	for _, c := range cases {
		fs := sim.NewMemFS(1)
		f := create(t, fs, "wal")
		fs.SetFaults(func(op sim.Op, n int) (int, error) {
			if op == sim.OpWrite {
				return c.keep, sim.ErrInjected
			}
			return 0, nil
		})
		n, err := f.Write([]byte("abcdef"))
		if !errors.Is(err, sim.ErrInjected) {
			t.Fatalf("keep %d: err = %v, want ErrInjected", c.keep, err)
		}
		if n != len(c.want) {
			t.Fatalf("keep %d: n = %d, want %d", c.keep, n, len(c.want))
		}
		fs.SetFaults(nil)
		if got := readAll(t, fs, "wal"); string(got) != c.want {
			t.Fatalf("keep %d: content %q, want %q", c.keep, got, c.want)
		}
	}
}

// FailNth fails only the nth call of its op and lets every other call run.
func TestFailNthFailsOnlyTheNthCall(t *testing.T) {
	h := sim.FailNth(sim.OpSync, 2)
	for i, want := range []bool{false, false, true, false} {
		op := sim.OpSync
		if i == 0 {
			op = sim.OpWrite // other ops are not counted
		}
		_, err := h(op, 0)
		if got := errors.Is(err, sim.ErrInjected); got != want {
			t.Fatalf("call %d (%v): failed = %v, want %v", i, op, got, want)
		}
	}
}

// replayScenario runs a fixed sequence on a MemFS with the given seed that reaches
// every random choice (unsynced pages, torn sectors, a truncate, an unsynced create,
// a remove then create, two power losses and a restart) and returns what each name
// holds at the end.
func replayScenario(t *testing.T, seed uint64) map[string]string {
	t.Helper()
	const page = 4096
	data := pattern(9 * page)
	fs := sim.NewMemFS(seed)

	a, err := fs.Create("a") // never dir-synced: the name itself is at risk
	if err != nil {
		t.Fatalf("seed %d: create a: %v", seed, err)
	}
	writeAll(t, a, data[:3*page])

	w := create(t, fs, "wal")
	writeAll(t, w, data[:page])
	if err := w.Sync(); err != nil {
		t.Fatalf("seed %d: sync wal: %v", seed, err)
	}
	writeAll(t, w, data[page:5*page])
	if err := w.Truncate(3 * page); err != nil {
		t.Fatalf("seed %d: truncate wal: %v", seed, err)
	}
	writeAll(t, w, data[:2*page])

	z := create(t, fs, "z")
	writeAll(t, z, data[:page])
	if err := z.Sync(); err != nil {
		t.Fatalf("seed %d: sync z: %v", seed, err)
	}
	if err := fs.Remove("z"); err != nil {
		t.Fatalf("seed %d: remove z: %v", seed, err)
	}
	z2, err := fs.Create("z")
	if err != nil {
		t.Fatalf("seed %d: create z again: %v", seed, err)
	}
	writeAll(t, z2, data[page:2*page])

	fs.PowerLoss()
	if err := fs.Restart(); err != nil {
		t.Fatalf("seed %d: restart: %v", seed, err)
	}
	if w2, err := fs.Open("wal"); err == nil {
		writeAll(t, w2, data[:page])
	}
	fs.PowerLoss()

	return state(t, fs, "a", "wal", "z")
}

// state returns, for each name, "missing" or "file:" followed by its bytes.
func state(t *testing.T, fsys sim.FS, names ...string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(names))
	for _, name := range names {
		_, err := fsys.Open(name)
		switch {
		case errors.Is(err, iofs.ErrNotExist):
			out[name] = "missing"
		case err != nil:
			t.Fatalf("open %s: %v", name, err)
		default:
			out[name] = "file:" + string(readAll(t, fsys, name))
		}
	}
	return out
}

// Spec test 10 (R14): the same seed and operations give the same bytes after every
// crash, and among 100 other seeds at least one differs, so the seed is used.
func TestMemFSReplaysBySeed(t *testing.T) {
	for seed := range uint64(seedCount(t)) {
		if first, second := replayScenario(t, seed), replayScenario(t, seed); !maps.Equal(first, second) {
			t.Fatalf("seed %d: two runs differ", seed)
		}
	}
	base := replayScenario(t, 0)
	for seed := uint64(1); seed <= 100; seed++ {
		if !maps.Equal(replayScenario(t, seed), base) {
			return
		}
	}
	t.Fatalf("seeds 1-100 all end like seed 0: the seed is not used")
}

// Spec test 11: every error path returns its documented error, and none panics.
func TestMemFSErrorContracts(t *testing.T) {
	open := func(t *testing.T) (*sim.MemFS, sim.File) {
		t.Helper()
		fs := sim.NewMemFS(1)
		f := create(t, fs, "wal")
		writeAll(t, f, []byte("abc"))
		return fs, f
	}
	closed := func(t *testing.T) sim.File {
		t.Helper()
		_, f := open(t)
		if err := f.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		return f
	}
	buf := make([]byte, 1)
	readEOF := func(f sim.File, off int64) error {
		n, err := f.ReadAt(buf, off)
		if n != 0 {
			return fmt.Errorf("read %d bytes, want 0", n)
		}
		return err
	}

	cases := []struct {
		name string
		call func(t *testing.T) error
		want error
	}{
		{"write after close", func(t *testing.T) error { _, err := closed(t).Write(buf); return err }, iofs.ErrClosed},
		{"read after close", func(t *testing.T) error { _, err := closed(t).ReadAt(buf, 0); return err }, iofs.ErrClosed},
		{"sync after close", func(t *testing.T) error { return closed(t).Sync() }, iofs.ErrClosed},
		{"size after close", func(t *testing.T) error { _, err := closed(t).Size(); return err }, iofs.ErrClosed},
		{"truncate after close", func(t *testing.T) error { return closed(t).Truncate(0) }, iofs.ErrClosed},
		{"close twice", func(t *testing.T) error { return closed(t).Close() }, iofs.ErrClosed},
		{"create empty name", func(t *testing.T) error { _, err := sim.NewMemFS(1).Create(""); return err }, iofs.ErrInvalid},
		{"create with slash", func(t *testing.T) error { _, err := sim.NewMemFS(1).Create("a/b"); return err }, iofs.ErrInvalid},
		{"open empty name", func(t *testing.T) error { _, err := sim.NewMemFS(1).Open(""); return err }, iofs.ErrInvalid},
		{"open with slash", func(t *testing.T) error { _, err := sim.NewMemFS(1).Open("a/b"); return err }, iofs.ErrInvalid},
		{"remove empty name", func(t *testing.T) error { return sim.NewMemFS(1).Remove("") }, iofs.ErrInvalid},
		{"remove with slash", func(t *testing.T) error { return sim.NewMemFS(1).Remove("a/b") }, iofs.ErrInvalid},
		{"create .", func(t *testing.T) error { _, err := sim.NewMemFS(1).Create("."); return err }, iofs.ErrInvalid},
		{"open .", func(t *testing.T) error { _, err := sim.NewMemFS(1).Open("."); return err }, iofs.ErrInvalid},
		{"remove .", func(t *testing.T) error { return sim.NewMemFS(1).Remove(".") }, iofs.ErrInvalid},
		{"create ..", func(t *testing.T) error { _, err := sim.NewMemFS(1).Create(".."); return err }, iofs.ErrInvalid},
		{"open ..", func(t *testing.T) error { _, err := sim.NewMemFS(1).Open(".."); return err }, iofs.ErrInvalid},
		{"remove ..", func(t *testing.T) error { return sim.NewMemFS(1).Remove("..") }, iofs.ErrInvalid},
		{"create existing", func(t *testing.T) error { fs, _ := open(t); _, err := fs.Create("wal"); return err }, iofs.ErrExist},
		{"open missing", func(t *testing.T) error { _, err := sim.NewMemFS(1).Open("wal"); return err }, iofs.ErrNotExist},
		{"remove missing", func(t *testing.T) error { return sim.NewMemFS(1).Remove("wal") }, iofs.ErrNotExist},
		{"read negative offset", func(t *testing.T) error { _, f := open(t); _, err := f.ReadAt(buf, -1); return err }, iofs.ErrInvalid},
		{"truncate negative", func(t *testing.T) error { _, f := open(t); return f.Truncate(-1) }, iofs.ErrInvalid},
		{"read at end", func(t *testing.T) error { _, f := open(t); return readEOF(f, 3) }, io.EOF},
		{"read past end", func(t *testing.T) error { _, f := open(t); return readEOF(f, 10) }, io.EOF},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.call(t); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}
