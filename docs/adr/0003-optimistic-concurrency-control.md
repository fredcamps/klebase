# 3. Optimistic concurrency control, not locks

Status: accepted, recorded 2026-12-28. Not built yet (Batch conditions in M3, SDK
transactions in M4a).

## Context

Two clients can read the same key and both write it back. One of them must lose, or an
update disappears. One sequencer applies every write (ADR 5), so nothing may make it wait
for a client.

## Decision

Clients read from a snapshot without locks and send their writes as one Batch with
conditions, such as "this key still has version 7". The sequencer checks them when it
commits the Batch. If one is false, nothing is written and the client tries again.

## Consequences

- Good: no locks, so no deadlocks, no lock manager and no waiting for a slow client.
- Good: the server keeps no transaction state between requests.
- Bad: with many conflicts on one key, work is thrown away and repeated.
- Bad: write skew is possible unless the client also adds conditions on the keys it read,
  and phantoms (new keys in a range) are not detected.

## Alternatives

- Pessimistic control (two-phase locking): better when conflicts are frequent, because
  clients wait instead of repeating work. A lock held by a slow client would stall others.

Multi-versioning (MVCC) is a separate decision: it lets readers work without waiting. It
can be combined with either kind of control; PostgreSQL uses it with row locks.

See: Q&A 55 to 59.
