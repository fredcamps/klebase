# Spec: the catalog and dropped stores (M3)

Status: draft · Milestone: M3 · Source: docs/MILESTONES.md "M3", known issues 2, 4, 6 and 54

## Goal

Stores have names. They can be created, dropped and listed. A write to a store that does not
exist is refused, and the data of a dropped store is removed in small steps.

Not here:
- the RPCs, and batches that name their store (M4a)
- users and grants: store 2 of db 0 (M4b)
- index definitions (after M5)

## Keys

The catalog is store 1 of db 0, so the log, checkpoints and recovery already cover it.

```
'n' name      → id u32     the store with this name
's' id u32    → empty      this store exists; the version of this entry is its creation LSN
'd' id u32    → empty      this store was dropped
'c'           → id u32     the next free id; missing means 1
```

Numbers are big-endian. An entry with any other key or value is `mvcc.ErrCorrupt`. A new kind
of value gets a new first byte.

## API (Go names are proposals)

```go
// in internal/catalog
var ErrNotFound, ErrExists, ErrName error

type Store struct { Name string; ID uint32 }

// Lookup returns the id of the store name in s.
func Lookup(ctx context.Context, s *mvcc.Snapshot, name string) (uint32, error)
// List returns the stores in s, in the order of their names.
func List(ctx context.Context, s *mvcc.Snapshot) ([]Store, error)
// Create and Drop return a batch. It is right only if none of its keys changed after s, so
// the node submits it with UnmodifiedSince(s.LSN()) on each of them.
func Create(ctx context.Context, s *mvcc.Snapshot, name string) (record.Batch, uint32, error)
func Drop(ctx context.Context, s *mvcc.Snapshot, name string) (record.Batch, error)

// in internal/node
func (n *Node) CreateStore(ctx context.Context, name string) (id uint32, err error)
func (n *Node) DropStore(ctx context.Context, name string) error

// in internal/mvcc
// RemoveStore removes up to limit entries of a store, all versions, and publishes the
// result. done means that none is left. Only the writer goroutine may call it.
func (d *DB) RemoveStore(db, store uint32, limit int) (done bool, err error)
```

## Rules

Names and ids
- CT1. A name has 1 to 64 characters of `a-z`, `0-9`, `_` and `-`; otherwise `ErrName`.
- CT2. Ids start at 1 and are never used again. After the last u32, CreateStore fails.

Create and drop
- CT3. Create is one batch: put `n`, `s` and `c`, if none of them changed since the snapshot
  where the name did not exist. An existing name is `ErrExists`.
- CT4. Drop is one batch: delete `n` and `s`, and put `d`, if none of them changed. A missing
  name is `ErrNotFound`.
- CT5. When a condition of CT3 or CT4 is false, the node reads again and retries. After
  `ErrUnknown` it does not retry: the batch may be saved.
- CT6. `Node.Submit` refuses db 0 with `ErrInvalid`, in writes and in conditions. Only the
  node itself writes the catalog.

Commit
- CT7. The sequencer checks every store of db 1 in a batch, in its writes and conditions:
  the key `s` must be live, in the published snapshot or in a batch earlier in the group.
  If not, the batch gets `ErrNotFound` and writes nothing. The rest of the group continues.
- CT8. `UnmodifiedSince(L)` with L below the creation LSN of the store is `ErrAborted`: the
  client read another store with the same name, or none. The other conditions need no rule.
  The LSN in ExpectedVersion is never used twice, and MustNotExist is about the store now.

Reads
- CT9. The catalog is always the current one; only data has history. A read takes one
  snapshot, looks up the name at its newest LSN, and reads the data at X in that same
  snapshot. So a dropped store cannot be read, also not at an old LSN.

Removing the data
- CT10. After a drop is committed, the sequencer removes every entry of the store, also the
  ones above the GC horizon. A snapshot that a reader already holds does not change.
- CT11. One step removes 256 entries at most. Each round does one step at most: of a dropped
  store if there is one, otherwise of GC. So a waiting batch waits for one step at most.
- CT12. Removing is not logged. After a crash, the log or a checkpoint can bring entries
  back. So `d` stays forever, and Open looks at every dropped store again.
- CT13. An error in a step stops the sequencer, like GC (gc.md, GC12).

## Acceptance criteria (one test each, written first)

1. Create, look up and list stores. A second create is `ErrExists`. After a drop, the name is
   gone, and a new store with that name gets another id. The same after a restart (CT2-CT4).
2. Each bad name and each corrupt catalog entry is refused (CT1).
3. Many goroutines create stores at once: different names all succeed with different ids, and
   of one name exactly one succeeds (CT3, CT5).
4. A write to an unknown and to a dropped store is `ErrNotFound`. In one group, a batch after
   the drop is refused and the one before it commits (CT7). Db 0 is refused (CT6).
5. Read at L, drop, create again: a commit with UnmodifiedSince(L) is `ErrAborted` (CT8).
6. After a drop, all entries of the store go, also newer than the horizon, and the stores
   next to it do not change. An older snapshot still reads everything (CT10).
7. During the removal of a large store, a waiting batch commits after one step at most
   (CT11).
8. A GC pass that is inside a store when it is dropped ends correctly (CT10, CT11).
9. The crash loop of `internal/node`, now with creates and drops: no answered create or drop
   is lost, no store shows data of another one, and after the removal a dropped store has no
   entries.

Verification (broken versions, run by hand, not committed)
- Checking stores only in the published snapshot: test 4 fails.
- No creation LSN check: test 5 fails.
- Removing only entries below the horizon: test 6 fails.
- Not looking at dropped stores in Open: test 9 fails.
- Using the id of a dropped store again: tests 1 and 9 fail.

## Decisions

- CT-D1 (2027-01-01): the sequencer looks up the id in the catalog. A list in memory would be
  a second copy that can become wrong.
- CT-D2 (2027-01-01): a clean-up of its own, not a part of the GC pass. It starts at once and
  reads only the dropped store.
- CT-D3 (2027-01-01): a dropped store cannot be read at an old LSN (known issue 4).
- CT-D4 (2027-01-01): a batch names its store, and the creation LSN finds a store that was
  created again (known issue 54). In M4a the server turns the name into an id, once per
  batch; if the store is dropped after that, CT7 refuses the batch.

## Limits (documented, not bugs)

- Every dropped store leaves one small entry forever, and costs one seek in Open.
- Removing a store copies paths of the tree, so it is slower than cutting off a whole branch.
- A drop cannot be undone: the clean-up starts at once. Restoring the database as of a time
  before the drop comes with the archive (M9).
