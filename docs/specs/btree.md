# Spec: internal/engine and internal/btree, copy-on-write B+tree (M2)

Status: implemented · Milestone: M2 · Source: docs/ARCHITECTURE.md "B+tree", "Engine and MVCC
layers"

## Goal

An in-memory ordered map of bytes. Each change returns a new snapshot; old ones stay
valid and need no locks. It knows nothing about versions, LSNs or stores.

## API (Go names are proposals)

```go
// package engine
type Mutation struct {
	Key, Value []byte
	Delete     bool
	End        []byte // with Delete: remove every key in [Key, End); added in M3
}

type Snapshot interface {
	Get(ctx context.Context, key []byte) (value []byte, ok bool, err error)
	Seek(ctx context.Context, key []byte) Iterator // first key >= key
	Apply(muts []Mutation) (Snapshot, error)
	Release() // does nothing until M6
}

type Iterator interface {
	Next() bool
	Key() []byte
	Value() []byte
	Err() error
}

// package btree
func Empty() engine.Snapshot
```

## Rules

- T1. Immutable: Apply never changes an existing node; every older snapshot still reads
  the same data.
- T2. Apply runs the mutations in order, so the last one for a key wins. Put replaces a
  value; deleting a missing key does nothing. A delete with an End removes a whole
  range and copies only the nodes on the paths to its two ends (catalog.md, CT11).
- T3. Shape: a leaf holds at most 64 entries, an inner node at most 64 children, and all
  leaves have the same depth. A node over the limit splits into two halves.
- T4. No empty nodes: a parent drops a child that becomes empty, and a root with one
  child is replaced by it. Only an empty tree has an empty root. Small nodes are not
  merged.
- T5. Shared bytes: after Apply the caller never changes the keys and values it gave, and
  readers never change what they get.
- T6. The iterator returns keys in ascending order and checks ctx every 64 entries.

## Acceptance criteria (written first)

1. The empty tree: Get finds nothing and Seek returns no entry.
2. Random puts and deletes match a reference model (Get, and Seek from random keys).
3. Old snapshots, checked again after many changes, still match their own model.
4. T3 and T4 hold after every Apply. Tests 2-4 run with nodes of 4 and of 64 entries.
5. Deleting every key, in random order, gives an empty tree again.
6. One Put copies only the nodes on its path and shares all the others.
7. A cancelled ctx stops a scan within 64 entries, and Err returns `ctx.Err()`.
8. Readers run under `-race` while a writer applies changes, with no locks.

## Limits

- A batch copies the path once per mutation; reusing new nodes inside one Apply is a
  later optimisation, if a benchmark shows it matters.
- Keys added in ascending order leave the leaves about half full.

## Decisions

- T-D1 (accepted): 64 per node: 4 levels for a million keys, about 7 KB copied per write.
- T-D2 (accepted): remove empty nodes, do not merge small ones.
- T-D3 (accepted): share bytes; mvcc already builds a new slice for each value.
- T-D4 (accepted): Apply returns an error. In memory it is always nil, but in M6 the tree
  reads pages from disk, and callers will not have to change.
- T-D5 (accepted): a split copies both halves, so neither keeps the other's old values
  in memory.
