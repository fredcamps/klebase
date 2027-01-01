# Spec: the clock index (M3)

Status: done (2027-01-01) · Milestone: M3 · Source: docs/MILESTONES.md "M3", known issues 1, 27 and 41

## Goal

Answer "which LSN was the newest one at 14:05:04?", also after a restart. Reads use LSNs;
people use time. The time slider of the Web IDE (M5) needs the answer.

Not here:
- the age of history for GC: that is the monotonic clock (gc.md, GC5)
- the RPC that returns the samples (Status, M4a)
- restoring a database as of a time: it reads the times in the log (M9)

## Samples

A sample is `(LSN, second)`: this was the newest LSN at the end of this second. There is one
for each second with a commit, and none for the others.

```
commits   950 @ 14:05:01.2   951 @ 14:05:01.9   981 @ 14:05:02.4
samples   (951, 14:05:01)    (981, 14:05:02)
```

The second is `commit_unix_ms / 1000`, rounded down. The commit time never goes back
(sequencer.md, S5).

## API

```go
// in internal/mvcc

// Sample says that LSN was the newest one at the end of the second Unix.
type Sample struct {
	LSN  uint64
	Unix int64
}

// Samples returns the samples that can still be read, oldest first. The last one is s
// itself. The caller must not change them.
func (s *Snapshot) Samples() []Sample

// LSNAt returns the newest LSN at the end of the second unix.
func (s *Snapshot) LSNAt(unix int64) (uint64, error)

func Restore(empty engine.Snapshot, gcHorizon uint64, samples []Sample,
	entries engine.Iterator) (*DB, error) // the LSN is the one of the last sample
```

## Rules

Samples
- I1. Apply adds them, in the same step as the data. A group in the same second as the
  newest sample replaces that one; a group in a later second adds one. A group whose second
  is lower is `ErrCorrupt`: the sequencer never writes that.
- I2. A published snapshot never changes, and neither do its samples. Commits do not copy
  the whole list.
- I3. Samples below the GC horizon go when the horizon moves, because their LSN cannot be
  read anymore. A SetHorizon group gets a sample like any other group.

LSNAt
- I4. The answer is the LSN of the newest sample whose second is not after the one asked
  for. A second without commits gives the one before it; a future one gives the newest LSN.
- I5. Before the first sample: LSN 0, the empty database, if the horizon is 0; otherwise
  `ErrTooOld`.

Checkpoint (checkpoint.md)
- I6. The format becomes 2. The header has the samples in place of the LSN:
  `[ magic u32 | fmt u8 | gc_horizon u64 | count u32 | count × (lsn u64, unix i64) | entry… ]`.
  The LSN is the one of the last sample, and it must match the file's name.
- I7. Read returns `ErrCorrupt` for format 1, a count of 0, samples that are not in strict
  order of LSN and second, or a sample below the horizon. It does not reserve memory for
  the count before it has read the samples.
- I8. After a restart, a checkpoint plus the rest of the log gives exactly the samples that
  the database had before.

## Acceptance criteria (one test each, written first)

1. Several groups in one second give one sample with the last LSN. An older snapshot keeps
   its own samples (I1, I2).
2. LSNAt in a second with commits, without commits, in the future, before the first commit,
   and below the horizon (I4, I5).
3. Model test: random groups, times and horizons. After every group, LSNAt for every second
   matches a plain list of all commits (I1, I3-I5).
4. The bytes of a small format 2 file are exactly the expected ones; each case of I7 is
   `ErrCorrupt`.
5. After a restart from a checkpoint, and from the log alone, the samples are the same as
   before (I8).
6. Both crash loops of `internal/node` also compare the samples after every restart.

Verification (broken versions, run by hand, not committed)
- Keeping the first LSN of a second in place of the last: tests 1, 2 and 3 fail.
- A GC step that does not carry the samples over: tests 1 and 3 fail.
- Not removing samples below the horizon: tests 2 and 3 fail.
- A checkpoint without the older samples: tests 5 and 6 fail, and so does checkpoint.md
  test 1.

## Decisions

- CI-D1 (2027-01-01): one sample per second. One per group would cost about 10 MB for 10
  minutes at 1,000 groups per second; this costs about 10 KB.
- CI-D2 (2027-01-01): inside the checkpoint, with the same checksum. A separate file could
  disagree with it. Format 1 is not read anymore: nobody has data in it.
- CI-D3 (2027-01-01): a jump of the computer's clock is accepted, see the limits.

## Limits (documented, not bugs)

- If the clock jumps ahead and is then corrected, commits get the same second until the real
  time catches up: LSNAt is not useful for that period. No data is lost, and reads by LSN
  are not affected.
- The answer is exact only for whole seconds.
- The list grows by 16 bytes per second with commits until the horizon moves. A process that
  always restarts within 10 minutes never moves it (gc.md, limits).
