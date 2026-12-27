// Package simrand provides randomness for klebase behind one interface, Rand
// (the io.Reader contract):
//
//   - OSRand: the operating system's cryptographic source, for real runs.
//   - NewSeededRand: a deterministic stream for simulation tests; the same seed
//     always gives the same bytes, so a failing run replays exactly.
//   - NewChaCha8: the same seeded generator as a rand.Source, for callers that
//     need numbers rather than bytes (MemFS's crash choices).
//
// The seed layout is part of the replay format: the seed fills the first 8 bytes
// of the 32-byte ChaCha8 key, big-endian, and the rest stay zero. Changing it would
// make every recorded seed replay a different run.
//
// Seeded streams are predictable to anyone who knows the seed: never use them for
// tokens, salts or production segment ids; use OSRand.
//
// The package is public so the BFF can share the Rand interface; the filesystem,
// clock and network simulation live in internal/sim, which re-exports Rand. It
// imports only the standard library.
package simrand
