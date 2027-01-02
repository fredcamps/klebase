# Spec: batch conditions in internal/sequencer, part 2: transactions (M3)

Status: implemented · Milestone: M3 · Source: docs/ARCHITECTURE.md "Batch rules", ADR 0003

## Goal

A batch can say what it expects. The sequencer checks it just before it writes, so no
checked change is lost, and nobody holds a lock.

## API (Go names are proposals)

```go
type Condition struct {
	Check         Check  // UnmodifiedSince, MustNotExist, ExpectedVersion or MustExist
	DBID, StoreID uint32
	Key           []byte
	LSN           uint64 // not used by MustNotExist and MustExist
}

func (s *Sequencer) Submit(ctx context.Context, b record.Batch, conds ...Condition) (
	lsn uint64, err error)

// in internal/mvcc: the newest version of a key; 0 if it has none
func (s *Snapshot) Newest(ctx context.Context, db, store uint32, key []byte) (
	lsn uint64, live bool, err error)
```

## Rules

- C1. Conditions are checked against the state before the batch: the published snapshot
  plus the batches accepted earlier in the same group (the overlay).
- C2. With n the newest version of the key:
  - UnmodifiedSince(L) needs n <= L, and a delete counts as a version;
  - MustNotExist needs no version, or a delete as the newest one;
  - ExpectedVersion(v) needs n = v and a live value;
  - MustExist needs a live value.
- C3. If one condition is false, the batch gets ErrAborted, writes nothing and uses no
  LSN. The rest of the group continues. A group with no accepted batch is not written.
- C4. ErrInvalid: an unknown check, an empty or too long key, or UnmodifiedSince(L) with
  L above the published LSN. A batch with conditions but no writes stays ErrInvalid.
- C5. Conditions are not in the log: recovery replays accepted batches unchecked.
- C6. If a lookup fails, the group is not written, its batches get ErrStopped, and the
  sequencer stops.
- C7. UnmodifiedSince(L) with L below the GC horizon gets `mvcc.ErrTooOld`, checked when
  the batch commits: a newer delete may be gone (gc.md, GC13). Only that batch is refused.
  For a new key, use MustNotExist: UnmodifiedSince(0) fails once the horizon has moved.

## Acceptance criteria (written first)

1. The demo: two clients read at one LSN and save; the first commits, the second gets
   ErrAborted, reads again and commits.
2. Each condition against a key that never existed, is live, was rewritten or deleted.
3. In one group: of two saves of a key, one commits; a delete then an insert both do. An
   update after an insert commits, and an update after a delete does not.
4. One false condition among several writes nothing; the other batches get LSNs without
   a gap; a group of only aborted batches writes no frame.
5. A batch's own writes do not change its conditions.
6. Each case of C4 gets ErrInvalid, and the sequencer keeps running.
7. Guard key: two clients scan a room and insert a booking. Without a condition both
   commit (the phantom). With UnmodifiedSince on the guard key, one gets ErrAborted.
8. Clients that add 1 to one counter, and retry on ErrAborted, lose no update (`-race`).
9. Random batches and conditions over `KLEBASE_SEEDS` seeds match a reference model.
10. The sequencer's crash loop also uses random conditions: an aborted batch never comes
    back, and after recovery conditions give the right answer on the recovered data.

## Decisions

- C-D1 (2027-01-01): all three conditions; they share one lookup.
- C-D2 (2027-01-01): an overlay map, so a popular key gets many saves per fsync.
- C-D3 (2027-01-01): no condition-only batches before the SDK needs them (M4a).
- C-D4 (2027-01-01): guard keys for phantoms. Later option: check a range against the
  keys of recent commits.
- C-D5 (2027-01-02): MustExist, for Update in the SDK (api.md, A-D7). With ExpectedVersion,
  Update would need a read first, and would fail after any other change of the key.

## Limits

- Write skew and phantoms are possible on keys and ranges that carry no condition. The
  database gives no error, because it does not know what the client read. The client can
  prevent both:

  | Problem | Example | Solution in the client |
  |---|---|---|
  | Write skew | Two doctors both see two on call, and both go off call | `UnmodifiedSince(L)` on every key it read, with L the LSN of the read |
  | Phantom | A booking appears in a room after you read its bookings | A guard key: every writer of the range also writes it, with `UnmodifiedSince(L)` on it (test 7) |

  The Go SDK (M4a) will add the condition for every key that a transaction reads with Get or
  writes. Ranges still need a guard key, and it works only if every writer uses it.
  Checking ranges in the sequencer would delay all commits, because it is the only writer.
- A client that waits longer than the history is kept must read again, also if nobody
  changed its keys (C7).
