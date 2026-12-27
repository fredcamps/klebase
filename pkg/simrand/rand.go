package simrand

import (
	crand "crypto/rand"
	"encoding/binary"
	"math/rand/v2"
)

// Rand is a source of random bytes, with the same contract as io.Reader.
type Rand interface {
	Read(p []byte) (n int, err error)
}

// OSRand returns the operating system's cryptographic random source.
func OSRand() Rand {
	return crand.Reader
}

// NewSeededRand returns a deterministic Rand: the same seed always gives the same
// bytes, so a simulation run replays byte for byte (spec R14).
func NewSeededRand(seed uint64) Rand {
	return NewChaCha8(seed)
}

// NewChaCha8 returns the seeded ChaCha8 generator behind NewSeededRand, for callers
// that need a rand.Source (such as MemFS's crash choices) rather than bytes. The
// seed fills the first 8 bytes of the 32-byte key, big-endian; the rest stay zero,
// so a seed always means the same stream.
func NewChaCha8(seed uint64) *rand.ChaCha8 {
	var key [32]byte
	binary.BigEndian.PutUint64(key[:8], seed)
	return rand.NewChaCha8(key)
}
