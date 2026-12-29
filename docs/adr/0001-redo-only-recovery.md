# 1. Redo-only recovery, not ARIES

Status: accepted, recorded 2026-12-28. Log replay is built (M1); applying it to the tree
comes in M2 and M3.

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
- Bad: until checkpoints exist (M3), a restart replays the whole log.

## Alternatives

- ARIES: the better choice for pages updated in place by uncommitted transactions, or for
  transactions larger than memory. Klebase has neither.

See: docs/specs/wal.md, Q&A 7.
