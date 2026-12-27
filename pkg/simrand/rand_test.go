package simrand_test

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/fredcamps/klebase/pkg/simrand"
)

// read reads n bytes from r and fails the test unless it fills them all.
func read(t *testing.T, r simrand.Rand, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	got, err := r.Read(b)
	if err != nil || got != n {
		t.Fatalf("read: %d of %d bytes, err %v", got, n, err)
	}
	return b
}

// Spec R14: the same seed always gives the same bytes, also across reads of
// different sizes.
func TestSeededRandReplays(t *testing.T) {
	for _, seed := range []uint64{0, 1, 42, 1 << 63, ^uint64(0)} {
		a, b := simrand.NewSeededRand(seed), simrand.NewSeededRand(seed)
		whole := read(t, a, 1024)
		parts := append(read(t, b, 1), read(t, b, 1023)...)
		if !bytes.Equal(whole, parts) {
			t.Fatalf("seed %d: two generators with the same seed differ", seed)
		}
	}
}

// Different seeds give different streams.
func TestSeededRandDiffersBySeed(t *testing.T) {
	seen := map[string]uint64{}
	for _, seed := range []uint64{0, 1, 2, 256, 1 << 32, 1 << 63, ^uint64(0)} {
		s := string(read(t, simrand.NewSeededRand(seed), 32))
		if prev, ok := seen[s]; ok {
			t.Fatalf("seeds %d and %d give the same bytes", prev, seed)
		}
		seen[s] = seed
	}
}

// The seed layout is part of the replay format: the seed fills the first 8 bytes
// of the key, big-endian, and the rest stay zero. Changing it would make every
// recorded failing seed replay a different run.
func TestSeedLayoutIsPinned(t *testing.T) {
	var key [32]byte
	copy(key[:8], []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08})
	want := rand.NewChaCha8(key)
	got := simrand.NewChaCha8(0x0102030405060708)
	for i := range 4 {
		if g, w := got.Uint64(), want.Uint64(); g != w {
			t.Fatalf("value %d: %#x, want %#x", i, g, w)
		}
	}
}

// NewSeededRand is the byte stream of NewChaCha8 for the same seed.
func TestSeededRandIsChaCha8Stream(t *testing.T) {
	want := make([]byte, 64)
	if _, err := simrand.NewChaCha8(7).Read(want); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := read(t, simrand.NewSeededRand(7), 64); !bytes.Equal(got, want) {
		t.Fatal("NewSeededRand(7) differs from NewChaCha8(7)")
	}
}

// OSRand fills the buffer and is not a fixed-seed stream: two reads differ, and so
// do the first reads of two separate OSRand sources, which a generator seeded the
// same way on each call would repeat (a repeat of 32 random bytes has probability
// 2^-256).
func TestOSRandReads(t *testing.T) {
	r := simrand.OSRand()
	if a, b := read(t, r, 32), read(t, r, 32); bytes.Equal(a, b) {
		t.Fatal("two 32-byte reads from OSRand are equal")
	}
	if a, b := read(t, simrand.OSRand(), 32), read(t, simrand.OSRand(), 32); bytes.Equal(a, b) {
		t.Fatal("two OSRand sources start with the same bytes: a fixed seed?")
	}
}
