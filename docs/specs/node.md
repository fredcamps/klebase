# Spec: internal/node, recovery with checkpoints (M3)

Status: done (2027-01-01) · Milestone: M3 · Source: docs/MILESTONES.md "M3", docs/ARCHITECTURE.md
Tier 4, known issues 31 and 44

## Goal

A restart loads the newest good checkpoint and applies only the log after it. A running
database writes a new checkpoint every 5 minutes.

## Scope

In: open and close a database directory, choose a checkpoint, the checkpoint timer; the
change in `internal/sequencer` that lets it open a database that is not empty.

Not here:
- deleting old checkpoints and log segments, and a checkpoint when the log is large
  (retention.md)
- garbage collection, the time index and the catalog (M3 part 4)
- a replica whose log starts after a checkpoint (M5+)

## API (Go names are proposals)

```go
// Open recovers the database in fs and starts it. empty is the engine to load it into.
// Damaged checkpoints and failed writes are reported to log.
func Open(fs sim.FS, rnd sim.Rand, empty engine.Snapshot, log *slog.Logger) (*Node, error)

func (n *Node) Submit(ctx context.Context, b record.Batch, conds ...sequencer.Condition) (uint64, error)
func (n *Node) Snapshot() *mvcc.Snapshot
func (n *Node) Close() error
```

## Rules

Recovery
- N1. Try the checkpoints from `checkpoint.List`, newest first, and load the first good
  one. With none, start from an empty database at LSN 0.
- N2. A checkpoint that is `checkpoint.ErrCorrupt` is reported with its LSN, and the next
  older one is tried. Any other error stops Open: the file may be good.
- N3. Then open the log. Every segment is still read and checked (N-D1). A group that
  ends at or below the checkpoint's LSN is not applied, but its commit time still counts,
  so commit times never go back. A group that starts at or below it and ends above it is
  `wal.ErrCorrupt`: a checkpoint is always taken between two groups.
- N4. The log must reach the LSN of every listed checkpoint, also of a damaged one. If it
  ends earlier, Open returns `wal.ErrCorrupt`: a checkpoint holds only groups that were
  saved in the log, so saved data is missing (N-D2).

Checkpoint timer
- N5. Every 5 minutes, write the current snapshot, unless its LSN is the one that was
  loaded or last written. One goroutine does this, so only one Write runs at a time
  (K4). Commits continue during a Write.
- N6. A failed Write is reported, and the next tick tries again with the newest snapshot.
  The database keeps running: the log still has everything.

Close
- N7. Close stops the timer, cancels a running Write, waits for it, and then closes the
  sequencer. It writes no last checkpoint. A second Close returns the same result.
- N8. When Open fails, no goroutine and no file stays open.

Failures
- N9. If the sequencer stops because of a failure (sequencer.md S6, gc.md GC12), it is
  reported once, with the cause, when it happens. Reads continue; writes need a restart. A
  normal Close reports nothing.

## Changes in internal/sequencer

- `Open` accepts a database at any LSN, not only an empty one, and follows N3.
- After the replay, the log must end at the LSN of the database; if not, `wal.ErrCorrupt`.
  This is N4 for the checkpoint that was loaded. `internal/node` checks the damaged ones.

## Acceptance criteria (one test each, written first)

1. After a checkpoint and more commits, Open gives the same answers at every LSN as before,
   and the next commit gets the next LSN (N1, N3).
2. Only the groups after the checkpoint are applied (N3). A group across the checkpoint's
   LSN is refused, and the commit time does not go back when every group is skipped.
3. With the newest checkpoint damaged, the older one is used; with all damaged, the whole
   log. Each damaged one is reported once (N1, N2).
4. A read error in the newest checkpoint stops Open and is not `ErrCorrupt` (N2).
5. A log that ends before the loaded checkpoint, or before a damaged newer one, is
   refused, and refused again by the next Open (N4).
6. With a fake clock: no checkpoint before 5 minutes, one at 5, none at 10 without new
   commits, one at 15 after a commit (N5).
7. A failed Write is reported, commits continue, and the next tick writes one (N6).
8. Close during a Write returns, leaves no goroutine, and the next Open works (N7, N8).
9. Crash loop over `KLEBASE_SEEDS` seeds: random commits, ticks, faults, crashes, and
   flipped bits in the newest checkpoint. No answered batch is lost, and every LSN reads
   as in the model.
10. A failed Sync of a commit, and one of a new horizon, are each reported once before
   Close, with the cause. Later batches get `ErrStopped`, and reads still work (N9).

Verification (broken versions, run by hand, not committed)
- Applying no group after the checkpoint: tests 1 and 9 fail.
- Oldest checkpoint first: tests 1 and 3 fail.
- Stopping at a damaged checkpoint: tests 3 and 9 fail.
- Treating every read error as damage: test 4 fails.
- No N4 check: test 5 fails.
- Reporting only GC failures, or only commit failures: test 10 fails.

## Decisions

- N-D1 (2027-01-01): read the whole log and skip old groups, instead of not opening old
  segments. It still finds damage in them, and old ones are deleted (retention.md).
- N-D2 (2027-01-01): refuse to start when the log ends before a checkpoint. Known issue 44
  proposed to continue after the checkpoint, but that leaves a hole in the log, so an
  older checkpoint could not be used with it. M5+ decides again for a re-seeded replica.
- N-D3 (2027-01-01): 5 minutes, a constant. Tests control the time with `testing/synctest`,
  so there is no clock parameter.

## Limits (documented, not bugs)

- Opening the log may cut a damaged last frame before N4 refuses to start. The checkpoint
  still has that data, but repair is manual.
- Two processes can open the same directory: there is no lock yet.
