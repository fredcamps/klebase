// Package sequencer is the single writer: it groups client batches, validates
// their stores and conditions against committed state plus the group overlay, appends the
// group to the WAL as one frame and applies it through mvcc. It also moves the GC
// horizon and removes old versions, in small steps between the groups (docs/specs/gc.md).
package sequencer
