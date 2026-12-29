# 5. One writer and one log for the database

Status: accepted, recorded 2026-12-28. The log is built (M1); the sequencer comes in M3.

## Context

A Batch may change any keys together, and a snapshot must show one clear moment for the
whole database. Both need one order for all writes.

## Decision

One goroutine, the sequencer, checks, numbers, logs and applies every write, for every
store. There is one log and one LSN sequence.

## Consequences

- Good: no races between writes, and a Batch is atomic because it is inside one frame.
- Good: "as of LSN 100" means the same thing for every store and for the replica.
- Good: group commit shares one fsync between many Batches, so one writer does not mean
  one fsync per write.
- Bad: write speed is limited by one machine, and more nodes do not raise it.
- Bad: slow work in the sequencer delays every write.

## Alternatives

- Several writers with locks or latches: use more cores, but need far more care to stay
  correct. The fsync is expected to be the limit before the CPU is.
- Sharding: raises write speed, but a Batch across shards needs two-phase commit, and there
  is no longer one order. Listed as "deliberately not built".

See: ARCHITECTURE.md design decisions 1 and 8, Q&A 78.
