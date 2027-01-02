# Spec: the catalog and dropped stores (M3)

Status: done (2027-01-02) · Milestone: M3 · Source: docs/MILESTONES.md "M3", known issues 2, 4, 6 and 54

## Goal

Stores have names. They can be created, dropped and listed. A write to a store that does not
exist is refused, and a drop removes the data of its store.

Not here:
- the RPCs, and batches that name their store (M4a)
- users and grants: store 2 of db 0 (M4b)
- index definitions (after M5)

## Keys

The catalog is store 1 of db 0, so the log, checkpoints and recovery already cover it.

```
'n' name      → id u32     the store with this name
's' id u32    → empty      this store exists; the version of this entry is its creation LSN
'c'           → id u32     the next free id; missing means 1
```

Numbers are big-endian. An entry with any other key or value is `mvcc.ErrCorrupt`. A new kind
of value gets a new first byte.

## Log record

A new op, type 4, removes everything in one store. It has no key and no value:

```
op = [ type u8 = 4 | db_id u32 | store_id u32 ]
```

It is never the only op of its batch: the catalog entry goes in the same batch. So the
smallest group stays 33 bytes (`record.MinBodyLen`). In db 0 it is `ErrCorrupt`.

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

// in internal/engine: one more field in Mutation
type Mutation struct {
	Key, Value []byte
	Delete     bool
	End        []byte // with Delete: remove every key in [Key, End)
}

// in internal/record
OpRemoveStore OpType = 4
```

## Rules

Names and ids
- CT1. A name has 1 to 64 characters of `a-z`, `0-9`, `_` and `-`; otherwise `ErrName`.
- CT2. Ids start at 1 and are never used again. After the last u32, CreateStore fails.

Create and drop
- CT3. Create is one batch: put `n`, `s` and `c`, if none of them changed since the snapshot
  where the name did not exist. An existing name is `ErrExists`.
- CT4. Drop is one batch: delete `n` and `s`, and `RemoveStore`, if `n` and `s` did not change.
  A missing name is `ErrNotFound`.
- CT5. When a condition of CT3 or CT4 is false, the node reads again and retries. After
  `ErrUnknown` it does not retry: the batch may be saved.
- CT6. `Node.Submit` refuses every db except 1, in writes and in conditions, and
  `RemoveStore`, with `ErrInvalid`. Only the node itself writes the catalog and removes stores.

Commit
- CT7. The sequencer checks every store of db 1 in a batch, in its writes and conditions:
  the key `s` must be live, in the published snapshot or in a batch earlier in the group.
  If not, the batch gets `ErrNotFound` and writes nothing. The rest of the group continues.
  A `RemoveStore` is not checked: the conditions of CT4 guard it, so a lost race is
  `ErrAborted` and the node retries (CT5).
- CT8. `UnmodifiedSince(L)` with L below the creation LSN of the store is `ErrAborted`: the
  client read another store with the same name, or none. The other conditions need no rule.
  The LSN in ExpectedVersion is never used twice, and MustNotExist is about the store now.

Reads
- CT9. The catalog is always the current one; only data has history. A read takes one
  snapshot, looks up the name at its newest LSN, and reads the data at X in that same
  snapshot. So a dropped store cannot be read, also not at an old LSN.

Removing the data
- CT10. Apply removes every entry of the store in the same step as the rest of the batch: all
  versions, also the ones above the GC horizon and the ones from earlier in the same group.
  The ops of a group keep their order. A snapshot that a reader already holds does not change.
- CT11. The tree removes a range by copying only the nodes on the paths to its two ends. The
  rules for its shape stay the same (btree.md, T3 and T4).
- CT12. The removal is in the log, so recovery repeats it at the same LSN. A checkpoint from
  before the drop has the data, and the log after it has the drop.
- CT13. A GC pass can be inside the store when it is dropped. It goes on with the next key,
  and deleting a key that is gone does nothing (btree.md, T2).

## Acceptance criteria (one test each, written first)

1. Create, look up and list stores. A second create is `ErrExists`. After a drop, the name is
   gone, and a new store with that name gets another id. The same after a restart (CT2-CT4).
2. Each bad name and each corrupt catalog entry is refused (CT1).
3. Many goroutines create stores at once: different names all succeed with different ids, and
   of one name exactly one succeeds (CT3, CT5).
4. A write to an unknown and to a dropped store is `ErrNotFound`. In one group, a batch after
   the drop is refused and the one before it commits (CT7). Db 0 and db 2 are refused (CT6).
5. Read at L, drop, create again: a commit with UnmodifiedSince(L) is `ErrAborted` (CT8).
6. After a drop, no entry of the store is left, also newer than the horizon or from the same
   group, and the stores next to it do not change. An older snapshot still reads everything
   (CT10).
7. Random trees and ranges, with nodes of 4 and of 64 entries, match a reference model, keep
   their shape, and do not change older trees. Removing a store from a large tree copies only
   the nodes on two paths (CT11).
8. A GC pass that is inside a store when it is dropped ends correctly (CT13).
9. The exact bytes of a RemoveStore. A RemoveStore that is alone in its batch, or in db 0, is
   refused by the encoder and the decoder. The fuzz tests of the record also cover it.
10. The crash loop of `internal/node`, now with creates and drops: no answered create or drop
    is lost, no store shows data of another one, and after every recovery a dropped store has
    no entries (CT12).

Verification (broken versions, run by hand, not committed)
- Checking stores only in the published snapshot: test 4 fails.
- No creation LSN check: test 5 fails.
- Removing only entries below the horizon: test 6 fails.
- A drop that only changes the catalog: tests 6 and 10 fail.
- A range that ends one key too early, or too late: tests 6 and 7 fail.
- Using the id of a dropped store again: test 1 fails.

## Decisions

- CT-D1 (2027-01-01): the sequencer looks up the id in the catalog. A list in memory would be
  a second copy that can become wrong.
- CT-D2 (2027-01-01): one cut in the log, in place of a clean-up in small steps. A prototype
  removed 1,000,000 entries in 0.003 ms; steps of 256 entries took 434 ms. The clean-up would
  also need a mark for every dropped store forever, because a restart can bring the data back.
- CT-D3 (2027-01-01): a dropped store cannot be read at an old LSN (known issue 4).
- CT-D4 (2027-01-01): a batch names its store, and the creation LSN finds a store that was
  created again (known issue 54). In M4a the server turns the name into an id, once per
  batch; if the store is dropped after that, CT7 refuses the batch.

## Limits (documented, not bugs)

- A drop frees no memory while a reader holds an older snapshot.
- In M6 the tree is on disk, and the pages of the store must be marked as free one by one.
  That can be a background task; the cut itself stays one step.
- A drop cannot be undone: the data goes in the same step. Restoring the database as of a time
  before the drop comes with the archive (M9).
