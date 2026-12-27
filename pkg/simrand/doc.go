// Package simrand provides randomness for klebase: the Rand interface, the operating
// system's source and a seeded, replayable one. It is public so the BFF can use
// the same interface; the filesystem, clock and network simulation live in
// internal/sim, which re-exports this package's Rand. It imports only the
// standard library.
package simrand
