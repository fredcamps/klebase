package sim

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
	return newChaCha8(seed)
}

// newChaCha8 builds the seeded generator shared by NewSeededRand and MemFS. The
// seed fills the first 8 bytes of the 32-byte key, big-endian; the rest stay zero.
func newChaCha8(seed uint64) *rand.ChaCha8 {
	var key [32]byte
	binary.BigEndian.PutUint64(key[:8], seed)
	return rand.NewChaCha8(key)
}
