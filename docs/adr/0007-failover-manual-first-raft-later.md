# 7. Manual failover first, Raft later

Status: manual promote accepted (M4a); Raft proposed (M7, optional). Nothing is built.
Recorded 2026-12-28.

## Context

If the primary dies, another node must take over without two nodes accepting writes at
once (split brain). Doing that automatically needs agreement between nodes.

## Decision

First, an asynchronous replica that an operator promotes by hand. Later, if M7 is built,
replace this with Raft on three nodes: they elect a leader, and a write is confirmed when
a majority has it on disk.

## Consequences

Manual promote:
- Good: simple, and a write does not wait for the network.
- Bad: writes stop until someone acts, and the last confirmed writes can be lost.

Raft:
- Good: a few seconds of pause and no confirmed write lost when one node of three dies.
- Bad: at least three nodes and one more network round trip per write.
- Bad: a valid frame is no longer always a committed one, so recovery rules change.
- It does not raise write speed: every node stores the same log.

## Alternatives

- Confirm only after the replica has the write (semi-synchronous): loses less, but writes
  stop while the replica is down, and promotion is still manual.
- Automatic failover with two nodes: not safe. If they lose contact, neither can know
  whether the other is alive.

Two-phase commit is not an alternative. It makes different data on different nodes change
together; Raft keeps copies of the same data equal. Klebase would need it only for a Batch
across shards, which are not built (ADR 5).

See: ARCHITECTURE.md design decision 5, MILESTONES.md M4a and M7.
