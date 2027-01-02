# Spec: internal/node, recovery with checkpoints (M3)

Status: done (2027-01-01; N10 to N12 on 2027-01-02) · Milestone: M3 · Source: docs/MILESTONES.md "M3", docs/ARCHITECTURE.md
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

// CreateStore and DropStore: see catalog.md.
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

Full disk
- N10. A commit that does not fit stops the sequencer, as every failed write does (N9). When
  there is space again, only a restart continues the writes. If Open itself needs space and
  there is none, it fails with the error of the disk, and the next Open can work (N-D4).
- N11. An unfinished checkpoint never keeps its space: a failed Write removes it
  (checkpoint.md, K2), and Open removes one from before a crash, before it opens the log.
  If Open cannot remove it, that is reported, and Open continues.

One process
- N12. Open locks the directory before it reads or changes anything. If another node has it,
  Open returns `sim.ErrLocked` and the other node is not disturbed. Close, a failed Open and
  the end of the process release the lock (sim-memfs.md, R23).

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
11. The disk is full during a commit: `ErrUnknown` with the cause, then `ErrStopped` also
   when there is space again. A restart on the full disk opens with every answered commit,
   and commits work when there is space (N10).
12. A checkpoint that does not fit is reported, and commits that need that space still work
   (N6, N11).
13. An unfinished checkpoint and a full disk: Open removes it and can create a segment (N11).
14. The crash loop of gc.md, test 8, also with a full disk, during commits, checkpoints and
   Open (N10, N11).
15. A second Open of a directory in use is `ErrLocked` and changes no file; the first node
   still commits. After its Close, Open works (N12). Test 5 checks a failed Open.

Verification (broken versions, run by hand, not committed)
- Applying no group after the checkpoint: tests 1 and 9 fail.
- Oldest checkpoint first: tests 1 and 3 fail.
- Stopping at a damaged checkpoint: tests 3 and 9 fail.
- Treating every read error as damage: test 4 fails.
- No N4 check: test 5 fails.
- Reporting only GC failures, or only commit failures: test 10 fails.
- Keeping the temporary file after a failed Write: test 12 fails.
- Open does not remove it, or only after opening the log: test 13 fails.

## Decisions

- N-D1 (2027-01-01): read the whole log and skip old groups, instead of not opening old
  segments. It still finds damage in them, and old ones are deleted (retention.md).
- N-D2 (2027-01-01): refuse to start when the log ends before a checkpoint. Known issue 44
  proposed to continue after the checkpoint, but that leaves a hole in the log, so an
  older checkpoint could not be used with it. M5+ decides again for a re-seeded replica.
- N-D3 (2027-01-01): 5 minutes, a constant. Tests control the time with `testing/synctest`,
  so there is no clock parameter.
- N-D4 (2027-01-02): after a full disk, writes need a restart, because recovery already
  repairs a half-written frame. Open does not offer a mode for reads only.
- N-D5 (2027-01-02): a full disk never makes the database delete more. Without space for a
  second good checkpoint, old files stay (retention.md, T1), and somebody must add space.
- N-D6 (2027-01-02): `flock`, not a file with the process id: after `kill -9` the system
  releases the lock, but a file would stay and block the next start. Without a lock, two
  nodes gave the same LSN to two writes, and the log was corrupt at the next Open.

## Limits (documented, not bugs)

- While a checkpoint is being written, it can take the last space from the log. Then writes
  stop until a restart.
- MemFS lets a Rewrite work on a full disk. A file system that copies on write may need space
  for it, and then Open fails until there is some. Not tested on a real disk.
- Opening the log may cut a damaged last frame before N4 refuses to start. The checkpoint
  still has that data, but repair is manual.
- All data, with its old versions, must fit in memory. 1 million keys of 16 bytes with values
  of 100 bytes (111 MiB) used 210 MiB, and up to 370 MiB while loading with Go's default
  `GOGC` (Apple M5). If the system kills the process for its memory, no answered write is
  lost, but the next Open loads the same data again. A lower `GOGC` reduces the peak, not the
  data. After that only more memory helps, until the pages are on disk (M6).
- On some network file systems the lock may not stop a node on another machine
  (docs/DEPLOYMENT.md asks for one volume per node).
