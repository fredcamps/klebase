// Package replica reads WAL frames from the primary through a FrameSource
// interface (Connect in internal/server, sim.Net in tests), appends them to
// its own WAL, applies them with the same code as crash recovery and
// re-seeds from a checkpoint when it falls too far behind.
package replica
