// Package sequencer is the single writer: it groups client batches, validates
// their conditions against committed state plus the group overlay, appends the
// group to the WAL as one frame and applies it through mvcc. It also moves the GC
// horizon and removes old versions, in small steps between the groups (docs/specs/gc.md).
// Later in M3 it also runs drop sweeps.
package sequencer
