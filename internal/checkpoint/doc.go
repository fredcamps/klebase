// Package checkpoint writes and loads checkpoint files: a full, sorted copy of
// the tree at one LSN with a CRC footer, written to a temp file, synced,
// renamed and followed by a directory sync. It imports engine, mvcc and
// internal/sim.
package checkpoint
