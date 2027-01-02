# Spec: internal/mvcc, versions and snapshot reads (M2)

Status: implemented · Milestone: M2 · Source: docs/ARCHITECTURE.md "Engine and MVCC layers",
"Visibility", "Reads and deadlines"

## Goal

Turn the tree of bytes into a database with a past: apply groups from the log, and read
any key as it was at LSN x, without locks.

## API (Go names are proposals)

```go
func New(empty engine.Snapshot) *DB          // LSN 0; the caller chooses the engine
func (d *DB) Apply(g record.Group) error     // one caller at a time
func (d *DB) Snapshot() *Snapshot            // the newest published state

func (s *Snapshot) Get(ctx context.Context, db, store uint32, userKey []byte, x uint64) (
	value []byte, version uint64, err error) // the version since M4a
func (s *Snapshot) Scan(ctx context.Context, db, store uint32, from, to []byte, x uint64) (
	*Iterator, error)
func (s *Snapshot) Newest(ctx context.Context, db, store uint32, userKey []byte) (
	lsn uint64, live bool, err error)        // added in M3, see conditions.md
func (s *Snapshot) LSN() uint64
func (s *Snapshot) GCHorizon() uint64        // 0 if it never moved (gc.md)
func (s *Snapshot) Release()
```

## Rules

- V1. Batch i of a group is written at LSN first_lsn + i. The stored value is a tag byte
  and the value: 0x01 live, 0x00 tombstone. Any other tag is ErrCorrupt.
- V2. Apply accepts only the group that starts at LSN() + 1; otherwise ErrBadLSN.
- V3. Apply publishes the tree, LSN and horizon together, in one atomic step, after the
  whole group. On any error it publishes nothing.
- V4. Get at x returns the newest version with LSN <= x, and that LSN. If there is none, or it
  is a tombstone, the key is not found and the version is 0: GC can remove a tombstone, so its
  LSN would not always be there.
- V5. Scan returns the same answers as Get for every key in [from, to), in key order.
- V6. x > LSN() is ErrNotYet; x < GCHorizon() is ErrTooOld.
- V7. Reads take no locks, and callers never change the bytes they get.
- V8. A cancelled ctx stops a Scan, and Err returns `ctx.Err()`.

## Acceptance criteria (written first)

1. The milestone demo: "Anna" at 900, "Ana" at 1001, read at 899, 950 and 1001.
2. Put with an empty value is found; Delete is not found, and older reads still see the
   old value.
3. Random groups: Get (the value and its version) and Scan at every kind of x match a reference
   model of versions.
4. Keys of one store are never seen in another.
5. A gap, a repeated group and an empty group are rejected, and nothing changes.
6. ErrNotYet above LSN(), and ErrCorrupt for an unknown tag or a damaged tree key.
7. Under `-race`, readers never see half of a group while a writer applies groups.
8. A cancelled ctx stops a Scan with `ctx.Err()`.

## Limits

- A scan steps over every version of a key, one by one. GC (M3) keeps histories short.
- mvcc never moves the horizon by itself: the sequencer does, with SetHorizon (gc.md, GC4).

## Decisions

- V-D1 (accepted): stop on an LSN gap or repeat; the caller skips old groups on purpose.
- V-D2 (accepted): step through versions; jump with a new seek only if measured.
- V-D3 (accepted): share values, read-only, as in T-D3.
