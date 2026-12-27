package sim

import "github.com/fredcamps/klebase/pkg/simrand"

// Rand is pkg/simrand's source of random bytes, re-exported so engine code needs one
// sim import.
type Rand = simrand.Rand

// OSRand returns the operating system's cryptographic random source.
func OSRand() Rand { return simrand.OSRand() }

// NewSeededRand returns a deterministic Rand: the same seed always gives the same
// bytes (spec R14).
func NewSeededRand(seed uint64) Rand { return simrand.NewSeededRand(seed) }
