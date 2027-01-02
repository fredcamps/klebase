# 1. Redo-only recovery, not ARIES

Status: accepted, recorded 2026-12-28. Built: log replay (M1), applying it to
the tree (M2, M3) and starting from a checkpoint (M3).

## Context

After a crash the database must keep every confirmed write and nothing half-done. ARIES,
the classic method, allows uncommitted changes in the data files, so it needs three
passes: analysis, redo and undo.

## Decision

A group is written to the log as one checksummed frame, and only committed groups are
applied to the tree. Recovery replays whole frames in order. There is no undo.

## Consequences

- Good: no undo pass and no compensation records, so less recovery code to get wrong.
- Good: recovery and the replica can share the same apply code.
- Bad: a group must fit in memory and in one 8 MiB frame.
- Bad: a restart takes longer with more log, so checkpoints (M3) limit what it applies. It
  still reads and checks every log file that is left.

## Alternatives

- ARIES: the better choice for pages updated in place by uncommitted transactions, or for
  transactions larger than memory. Klebase has neither.

See: docs/specs/wal.md, Q&A 7.
