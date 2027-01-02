# Spec: retention, deleting old checkpoints and log segments (M3)

Status: done (2027-01-01) · Milestone: M3 · Source: docs/MILESTONES.md "M3", docs/ARCHITECTURE.md
Tier 4, known issues 16 and 52

## Goal

The disk holds two checkpoints and the log after the older one. Everything else is
deleted, and no crash during a delete stops the next start.

## Scope

In: delete old checkpoints and segments, start a checkpoint early when the log is big, and
let the log start after LSN 1.

Not here:
- a replica that holds segments back (M5+), and an archive (M9)
- a hard limit that stops commits

## API (Go names are proposals)

```go
// in internal/wal
// Open accepts a log without the groups up to from, which a checkpoint already has.
func Open(fs sim.FS, rnd sim.Rand, limit int64, from uint64, replay func(record.Group) error) (*Log, error)
func Segments(fs sim.FS) (int, error)             // how many segment files there are
func RemoveBefore(fs sim.FS, lsn uint64) error    // segments with only older groups

// in internal/checkpoint
func RemoveBefore(fs sim.FS, lsn uint64) error    // checkpoints at a lower LSN
```

`limit` is the segment size. `internal/node` always uses 64 MiB; its tests use less, so
they can rotate often. `sequencer.Open` passes it on.

## Rules

What is deleted
- T1. The floor is the LSN of the older of the two newest checkpoints whose Write returned
  nil in this process (K9). Without two, nothing is deleted.
- T2. Checkpoints below the floor are deleted, also damaged ones.
- T3. A segment is deleted only if the next one starts at or below the floor. So the last
  segment always stays, and the first one that stays holds a saved group.

How
- T4. After each good checkpoint, in the same goroutine: remove checkpoints, then segments,
  oldest first, then one SyncDir. Commits and rotation continue meanwhile.
- T5. An error stops this clean-up and is reported. The database keeps running, and the
  clean-up after the next checkpoint tries again.

Opening a log that does not start at LSN 1
- T6. A segment may start later than the LSN after the previous one (or later than LSN 1,
  for the first) only if it starts at or below from + 1: the checkpoint has everything in
  the hole. Otherwise it is `ErrCorrupt`, as in G4. A segment that starts too early is
  always `ErrCorrupt`. Files before a hole are still read and checked.
- T7. So with every checkpoint damaged and old segments deleted, Open returns
  `wal.ErrCorrupt`. It never starts with an empty or partial database.

Early checkpoint
- T8. Every 10 seconds, count the segment files. With 16 or more (1 GiB), write a
  checkpoint now, unless there are no new commits (N5). One may not be enough: the floor is
  the older checkpoint, so the next count may start a second one.

## Acceptance criteria (one test each, written first)

1. With three segments, RemoveBefore at every LSN removes exactly the files of T3, and
   never the last one. For checkpoints, exactly those below the LSN (T2).
2. A hole that ends at from + 1 opens; one LSN later it is `ErrCorrupt`. The same for a
   log whose first segments are gone. An overlap is always `ErrCorrupt` (T6).
3. Nothing is deleted after the first good checkpoint, and old files are after the second.
   A failed one does not count, and a restart starts from zero again (T1).
4. After a clean-up: with the newest checkpoint damaged, every answered commit is there;
   with both damaged, Open refuses every time (T7).
5. With a fake clock: no early checkpoint with 15 files, one within 10 seconds with 16, and
   no second one without new commits (T8).
6. A failed Remove or SyncDir is reported, commits continue, and the next clean-up removes
   the files (T5).
7. Crash loop of node.md over `KLEBASE_SEEDS` seeds, now with small segments, failed
   Removes and power loss during a clean-up. At least one checkpoint that the log can
   continue from stays good. No answered batch is lost, and holes are seen.

Verification (broken versions, run by hand, not committed)
- Floor = the newest checkpoint: tests 3, 4 and 7 fail.
- Counting a checkpoint whose Write failed: tests 3 and 7 fail.
- No hole allowed: tests 2 and 7 fail.
- Any hole allowed: test 2 fails.
- Deleting the last segment: test 1 fails.

## Decisions

- T-D1 (2027-01-01): one SyncDir after all deletes, and Open accepts a hole that a
  checkpoint covers. After a power loss, each deleted file can come back by itself, and a
  failed SyncDir may never save a delete, so an order of deletes alone is not enough.
- T-D2 (2027-01-01): 1 GiB starts a checkpoint. It is a trigger, not a limit: the log can
  be larger for a while.
- T-D3 (2027-01-01): count files every 10 seconds, instead of a signal from the log. It is
  up to 10 seconds late, but it repairs itself and leaves the commit path alone.

## Limits (documented, not bugs)

- Time travel does not need old segments, but two damaged checkpoints now mean that the
  database does not start. Before this step, the whole log could still rebuild it.
- A process that restarts before its second checkpoint never deletes anything.
- A segment that is missing for another reason, below the checkpoint, is not reported.
- The size is counted in files, so it can be wrong by almost 64 MiB.
- The log has no hard maximum. It grows past 1 GiB while checkpoints fail or are slower than
  the writes. This is accepted, because at a maximum there are only two choices:
  - Delete the oldest segments: never. They can hold the only good copy of saved data.
  - Refuse writes: the same as a full disk, only earlier. It would leave space for the
    checkpoint and avoid a restart, but it needs a new rule in the commit path for a rare
    case.

  So watch the free space of the disk. A full disk stops writes until a restart, but loses no
  saved data (node.md, N10).
