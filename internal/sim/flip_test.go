package sim_test

import (
	"bytes"
	"errors"
	iofs "io/fs"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 16 (R13): a flip changes exactly one bit, for open handles too, and
// damage to a synced byte survives a power loss.
func TestMemFSFlipBit(t *testing.T) {
	const name, synced = "f", 100
	mem := sim.NewMemFS(1)
	f := create(t, mem, name)
	want := pattern(synced + 10)
	writeAll(t, f, want[:synced])
	if err := f.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
	writeAll(t, f, want[synced:]) // these bytes are not durable
	flip := func(bit int64) {
		t.Helper()
		if err := mem.FlipBit(name, bit); err != nil {
			t.Fatalf("flip bit %d: %v", bit, err)
		}
	}

	flip(8*synced + 1) // an unsynced byte
	flip(8*synced + 1) // the same bit again restores it
	flip(8*42 + 3)
	want[42] ^= 1 << 3
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil {
		t.Fatalf("read through the open handle: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("after the flip, first difference at byte %d", firstDiff(got, want))
	}

	for _, tc := range []struct {
		name string
		bit  int64
		want error
	}{
		{"missing", 0, iofs.ErrNotExist},
		{name, -1, iofs.ErrInvalid},
		{name, 8 * int64(len(want)), iofs.ErrInvalid},
	} {
		if err := mem.FlipBit(tc.name, tc.bit); !errors.Is(err, tc.want) {
			t.Errorf("FlipBit(%q, %d) = %v, want %v", tc.name, tc.bit, err, tc.want)
		}
	}

	mem.PowerLoss()
	if got := readAll(t, mem, name); !bytes.Equal(got[:synced], want[:synced]) {
		t.Fatalf("after a power loss, first difference at byte %d", firstDiff(got, want))
	}
}

// Spec test 16 (R13, R5): a flip damages the durable image too. When a power loss
// reverts an unsynced Truncate, the old bytes come back damaged, never repaired.
func TestMemFSFlipBitDamagesTheDurableImage(t *testing.T) {
	const name, off = "f", 42
	reverted := 0
	for seed := range uint64(seedCount(t)) {
		mem := sim.NewMemFS(seed)
		f := create(t, mem, name)
		original := pattern(100)
		writeAll(t, f, original)
		if err := f.Sync(); err != nil {
			t.Fatalf("sync: %v", err)
		}
		if err := mem.FlipBit(name, 8*off); err != nil {
			t.Fatalf("flip: %v", err)
		}
		if err := f.Truncate(0); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		mem.PowerLoss()

		got := readAll(t, mem, name)
		if len(got) <= off || !bytes.Equal(got[:off], original[:off]) {
			continue // the truncate stayed, or the page is garbled
		}
		reverted++
		if got[off] != original[off]^1 {
			t.Fatalf("seed %d: byte %d is %#x, want the damaged %#x", seed, off, got[off], original[off]^1)
		}
	}
	if reverted == 0 {
		t.Error("no power loss reverted the truncate")
	}
}
