// Package mvcc adds versions on top of an engine.Snapshot: visibility at an
// LSN, tombstones, the GC rule and the checkpoint walk. It owns the single
// published snapshot {engine snapshot, lsn, gc_horizon, clock samples} and the one
// Apply(group) used by recovery, the sequencer and the replica. It imports
// record, keys and engine.
package mvcc
