# Spec: internal/sequencer, part 1: group commit (M3)

Status: implemented · Milestone: M3 · Source: docs/ARCHITECTURE.md Tier 3, ADR 0005

## Goal

One goroutine orders every write, saves it in the log, makes it visible, then answers.
Writes that wait during one fsync share the next one.

## API (Go names are proposals)

```go
func Open(fs sim.FS, rnd sim.Rand, now func() time.Time, segmentLen int64, keep time.Duration,
	db *mvcc.DB) (*Sequencer, error) // keep: how long history stays readable (gc.md)
func (s *Sequencer) Submit(ctx context.Context, b record.Batch, conds ...Condition) (lsn uint64, err error)
func (s *Sequencer) Close() error
```

## Rules

- S1. Open applies the groups in the log that db does not have yet, then starts the
  goroutine. db is empty or comes from a checkpoint. If the log ends before db, or db ends
  inside a group, Open returns `wal.ErrCorrupt` (node.md, N3 and N4).
- S2. Submit refuses a bad batch alone, before it joins a group: no ops, an op that
  record rejects, a batch too big for one frame, or the same key twice (ErrInvalid).
- S3. A group is every batch waiting when the previous group ends. No timer. A batch
  that would pass the frame limits starts the next group.
- S4. Order: assign LSNs, wal.Append, mvcc.Apply, answer each batch with its LSN.
- S5. commit_unix_ms = max(previous, now), also after a restart.
- S6. If Append or Apply fails, every batch of the group gets ErrUnknown and the
  sequencer stops. Any other batch gets ErrStopped: it was certainly not written.
- S7. ctx cancels a Submit only before its batch is accepted. After that, Submit waits
  for the real answer.
- S8. Close finishes the accepted batches, then closes the log. Later Submits get
  ErrStopped. If the sequencer stopped because of GC (gc.md), Close returns the
  cause, because no client was waiting for it. Wait returns the cause of any failure as
  soon as the sequencer has stopped, and nil after Close.
- S9. Submit may run from many goroutines. Once it returns, the caller may reuse the
  batch's bytes.

## Acceptance criteria (written first)

1. A submitted batch is readable at its LSN when Submit returns, and after a reopen.
2. Batches that wait during a slow Sync become one group: one frame, one Sync.
3. Each bad batch of S2 gets ErrInvalid; good batches beside it still commit.
4. Batches that together pass a frame limit are split into groups and all commit.
5. A failed write or Sync gives ErrUnknown to its group, ErrStopped to the rest, and
   publishes nothing.
6. A ctx cancelled before acceptance writes nothing; cancelled later, Submit still
   returns the LSN.
7. Close while clients submit: every Submit returns, and each LSN answered is there
   after a reopen.
8. commit_unix_ms never goes back when the clock does, also across a reopen.
9. Crash loop over `KLEBASE_SEEDS` seeds: after each crash, db holds every answered
   batch, and each ErrUnknown group completely or not at all.

## Decisions

- S-D1 (2027-01-01): no timer (closes known issue 8).
- S-D2 (2027-01-01): cancel only before acceptance.
- S-D3 (2027-01-01): Open replays the log; internal/node chooses the checkpoint (node.md).

## Limits

- Conditions are in conditions.md, stores in catalog.md, GC in gc.md, checkpoints in node.md.
- A disk that hangs also holds every accepted Submit, and Close. A Submit that is not
  accepted yet can still be cancelled (S7), and reads continue. The sequencer cannot stop a
  hanging Sync, and it must not say that the write failed: it may be saved later. In M4a the
  server stops waiting after a deadline and answers "outcome unknown".
