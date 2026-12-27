package sim_test

import (
	"bytes"
	"os"
	"strconv"
	"testing"

	"github.com/fredcamps/klebase/pkg/sim"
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
		f, err := fs.Create("wal")
		if err != nil {
			t.Fatalf("seed %d: create: %v", seed, err)
		}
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
