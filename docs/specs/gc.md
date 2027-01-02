# Spec: GC, removing old versions (M3 part 4)

Status: implemented · Milestone: M3 · Source: docs/MILESTONES.md "M3", docs/ARCHITECTURE.md
Tiers 3 and 4, known issues 1, 15, 17, 41 and 56

## Goal

The tree keeps 10 minutes of history and removes older versions in small steps between
commits. GC never changes the result of an allowed read.

## Scope

In: the SetHorizon op, choosing the horizon, removing versions, and `UnmodifiedSince`
below the horizon.

Not here:
- the (LSN, clock time) index for the time slider, and storing it in the checkpoint
  (known issue 27): a separate step of M3. GC never uses it (GC-D3)
- the list of stores, and removing a dropped store, which needs no GC (catalog.md)
- index entries (after M5)

## The horizon op

```
op = [ type u8 = 3 | db_id u32 = 0 | store_id u32 = 0 | horizon u64 ]
```

It is alone in its batch, and its batch is alone in its group. It takes an LSN like any
other batch. Reads below the horizon are refused; the horizon itself can be read.

## API (Go names are proposals)

```go
// in internal/record
const OpSetHorizon OpType = 3 // Op gets a field Horizon uint64, 0 for the other types

// in internal/mvcc
// Collect looks at up to limit entries from cur on, removes the versions that no allowed
// read can see, and publishes the result. It returns where to continue, and done at the end.
func (d *DB) Collect(cur Cursor, limit int) (next Cursor, done bool, err error)
```

`sequencer.Open` gets a parameter `keep`, how long history stays readable. `node.Open` always
passes 10 minutes; tests can pass another time.

## Rules

Which versions go
- GC1. For each key, keep every version above the horizon and the newest one at or below
  it. Every older version goes.
- GC2. If that newest one at or below the horizon is a delete, it goes too, but only after
  every older version of its key is gone. Otherwise a deleted value would come back.
- GC3. For every X from the horizon on, Get and Scan give the same result before, during
  and after GC. A snapshot taken earlier does not change at all.

Moving the horizon
- GC4. Every 10 seconds, the sequencer remembers the pair (LSN of the last client batch,
  now). The new horizon is the LSN of the newest pair that is at least 10 minutes old.
- GC5. The age is measured with Go's monotonic clock (`time.Now`, not the `now` passed to
  Open, which gives the commit time), never with the clock on the wall. So
  setting the clock cannot remove history. After a restart the first pair is (recovered
  LSN, now): history stays for 10 more minutes.
- GC6. A SetHorizon group is written only if the horizon moves up. SetHorizon batches do
  not count as client batches, so an idle database stops writing.
- GC7. The order is as for every group: log, Sync, Apply. A failed save stops the
  sequencer (S6). Nothing is removed before the new horizon is saved and published.
- GC8. Apply returns `ErrCorrupt` for a horizon that goes back or is above the LSN of its
  batch. A client batch with this op is `ErrInvalid`.

Steps
- GC9. A pass over the whole tree starts after the horizon moved, and right after Open if
  the horizon is not 0. One step looks at 64 entries at most, or at 4 for each write of the
  group before it, if that is more (GC-D4). Between two steps, the
  sequencer commits one group with the waiting batches, if there are any. So a group waits
  for one step at most, and busy clients cannot stop a pass.
- GC10. A step can stop inside a key. The cursor remembers that the kept version was seen
  and if a delete still has to go. The horizon does not move during a pass.
- GC11. GC is not logged. After a crash, old versions can be there again, but the horizon
  is not lower, so nobody can read them, and the next pass removes them.
- GC12. An error in a step stops the sequencer: the tree holds something that Apply never
  writes.

Conditions
- GC13. `UnmodifiedSince(L)` with L below the horizon is `mvcc.ErrTooOld`, checked when the
  batch commits: a newer delete may be gone. `ExpectedVersion` and `MustNotExist` do not
  change: a key whose delete was removed does not exist.

## Acceptance criteria (one test each, written first)

1. SetHorizon encodes and decodes. Not alone in its batch or group, or with a database,
   store or key, it is refused by both (record.md rules).
2. Apply publishes the horizon; a lower one, or one above its LSN, is `ErrCorrupt` (GC8).
   It is the same after a restart, from the log and from a checkpoint.
3. Model test: random groups, horizons and steps with limits from 1 to 20. After every
   step, every X from the horizon on reads as in the model, and after a pass exactly the
   versions of GC1 and GC2 are left.
4. A deleted key with more versions than a limit never comes back, after any step (GC2).
5. With a fake clock: no horizon before 10 minutes, then the right one; an idle database
   stops writing; a wall clock that jumps by a day changes nothing (GC4-GC6).
6. During a pass over many entries, a waiting batch commits after one step at most (GC9).
   The step after a large group is larger, so the pass does not fall behind.
7. Conditions below the horizon (GC13). A client batch with SetHorizon is refused (GC8).
8. The crash loop of node.md, now with horizons: reads from the horizon on match the model
   after every crash, and no answered batch is lost.

Verification (broken versions, run by hand, not committed)
- Removing the newest version at or below the horizon: tests 3 and 8 fail.
- Removing the delete first: tests 3 and 4 fail.
- Counting SetHorizon as a client batch: test 5 fails.
- Publishing the horizon before the Sync: test 8 fails.
- Using the wall clock: test 5 fails.

## Decisions

- GC-D1 (2027-01-01): GC before the list of stores.
- GC-D2 (2027-01-01): a step may stop inside a key; the delete goes last.
- GC-D3 (2027-01-01): pairs of LSN and monotonic time every 10 seconds, in memory only. GC
  needs an age, and an age from the wall clock is not safe (issue 41): it can remove too
  much, which nobody can repair. The monotonic clock can only remove too late. The clock
  index for the slider is built separately, also in M3, and GC does not use it.
- GC-D4 (2027-01-02): the step follows the writes. With a fixed step, a small one falls
  behind large groups and memory grows, and a large one makes the p99 of small groups worse.

## Limits (documented, not bugs)

- History is kept for 10 minutes and up to about 10 seconds more.
- After a restart it is kept for 10 more minutes, because the pairs of GC4 are only in
  memory. So a process that always restarts earlier never moves the horizon, and its old
  versions use more and more memory. This is accepted:
  - No current data is lost or wrong. Only old versions stay too long.
  - It is the safe side: too much history costs memory, but history that was removed too
    early cannot come back. The clock on the wall could count across restarts, but it can
    jump (GC5).
  - It repairs itself: one run of a little more than 10 minutes is enough.
  - It is rare. A database that restarts every few minutes has another problem, and that
    one must be fixed first.
- One pass visits the whole tree, also the keys that did not change.
- After a very large group, the next group waits for a large step.
- A reader that holds an old snapshot keeps its memory until it is done.
