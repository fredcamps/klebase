// Package sequencer is the single writer: it groups client batches, validates
// their conditions against committed state plus the group overlay, appends the
// group to the WAL as one frame, applies it through mvcc, and runs maintenance
// tasks (GC, drop sweeps) and checkpoint marks in small steps.
package sequencer
