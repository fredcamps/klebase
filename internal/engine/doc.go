// Package engine defines the storage-engine contract: an ordered byte map
// with immutable snapshots (engine.Snapshot), a pure Apply that returns a
// new snapshot, and the Mutation and iterator types. It imports only the
// standard library; internal/btree implements it and internal/mvcc uses it.
// Snapshot.Release is a no-op until Stage 2 (M6), where it lets a reader
// registry free pages; callers pair it with every snapshot from M2 on.
package engine
