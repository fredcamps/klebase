// Package sequencer is the single writer: it groups client batches, validates
// their conditions against committed state plus the group overlay, appends the
// group to the WAL as one frame and applies it through mvcc. Later in M3 it also
// runs maintenance tasks (GC, drop sweeps) in small steps.
package sequencer
