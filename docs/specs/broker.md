# Spec: message broker, first version (draft)

Status: draft, not approved (2026-12-28) · Milestone: none yet; do not start before M2 is
done · Related: docs/specs/wal.md (frames, recovery), docs/MILESTONES.md "M10" (Watch)

## Goal

A partitioned message log in its own process (`cmd/broker/main.go`) that never loses a
saved message: every
message `Publish` returned an offset for can be fetched, byte for byte and in order,
after any crash the `internal/sim` model allows, until retention deletes it.

## Scope

In the first version:
- direct producers; topics with a fixed number of partitions (1 to 16)
- one machine; one writer and one log per partition
- group commit with two buffers; each topic replies after fsync (`disk`, the default) or
  when a message is accepted (`memory`)
- consumer groups through claims with a time limit; saved consumer offsets
- retention by age and size, whole segments only

Not here: database changes as a producer (needs `Watch`, M10); more than one machine,
replication and Raft; one shared log per machine (only if a benchmark shows fsync is
the limit); automatic partition balancing; changing a topic's partition count or
`confirm`; delivery confirmed per message; transactions across partitions.

## Terms

- **Offset**: a message's number in its partition, from 1, with no gaps.
- **Group**: the messages written as one frame, with one fsync.
- **`saved`**: the last offset known to be on disk; 0 for an empty partition.
- **Accepted**: in the filling buffer, not written yet.
- **Flushing**: in the group being written and synced.
- **Claim**: the right of one consumer to a partition, for one consumer group, until it
  expires. Its **epoch** grows with every new claim.
- **Meta log**: the broker's own log of topics, consumer offsets and claim epochs.

## API (Go names are proposals)

```go
CreateTopic(name, partitions, confirm)   // confirm: disk (default) or memory
Publish(topic, partition, producerID, seq, messages) -> firstOffset   // no offset if memory
Fetch(topic, partition, fromOffset, maxBytes) -> messages, saved
Claim(group, topic, partition, consumerID) -> epoch, nextOffset, ttl
Renew(group, topic, partition, epoch)
Release(group, topic, partition, epoch)
SaveOffset(group, topic, partition, epoch, nextOffset)
```

| Error | Meaning | Send again? |
|---|---|---|
| `ErrBusy` | The buffer is full; nothing was accepted | Yes, later |
| `ErrNotSaved` | Accepted but never written | Yes |
| `ErrUnknown` | The write or fsync failed; it may be saved | Yes, same `seq` |
| `ErrPoisoned` | The partition stopped after such a failure | After a restart |
| `ErrBadSeq` | `seq` is not the producer's next one | No: a client bug |
| `ErrOffsetGone` | Retention deleted that offset; carries the first one left | From that offset |
| `ErrFenced` | The epoch is old or the claim expired | No: claim again |

## Rules

Publish
- P1. The client picks the partition, `hash(key) % partitions`, with one hash function
  fixed by this spec (open question 2). The broker only checks the range.
- P2. One `Publish` is all or nothing: its messages are never split between groups and
  get consecutive offsets. One larger than a frame is rejected.
- P3. Offsets are given in the order the partition accepts messages.
- P4. While one group is flushing, new messages go to the other buffer. When the fsync
  ends, the buffers swap. There is no timer: an idle partition writes at once.
- P5. One frame in flight per partition: a group is written only after the previous
  fsync succeeded. Recovery depends on this (wal.md R5).
- P6. After the fsync, `saved` moves to the group's last offset. A `disk` topic replies
  only then. A `memory` topic replies when the messages are accepted, without an offset,
  because a crash could give that offset to another message. Both use the same write
  path, so P5 and recovery are the same.
- P7. The filling buffer has a size limit. Over it, `Publish` returns `ErrBusy`.
- P8. When a write or fsync fails, the partition is poisoned: flushing messages get
  `ErrUnknown`, accepted ones `ErrNotSaved`, later calls `ErrPoisoned`. A failed fsync
  is never retried. Other partitions keep working. In a `memory` topic the lost messages
  were already confirmed, so producers see only `ErrPoisoned`, on their next call.

Repeated sends
- D1. `producerID` is random; `seq` counts that producer's `Publish` calls per partition,
  from 1. Both are stored with the messages.
- D2. A `seq` already saved returns its original offset and writes nothing. One still in
  progress waits for the first call's result. In a `memory` topic an accepted repeat is
  confirmed at once, and a jump to a higher `seq` is allowed: a crash may have lost the
  ones between. In a `disk` topic a jump is `ErrBadSeq`.
- D3. The broker rebuilds the last `seq` of each producer from the log at startup, so it
  recognises repeats only as far back as retention keeps messages.

Fetch
- F1. `Fetch` never returns a message above `saved`, in `disk` and `memory` topics alike.
- F2. An offset below the first kept one is `ErrOffsetGone`; `saved + 1` returns no
  messages.
- F3. `Fetch` needs no claim, so tools can read any partition. It never blocks writes.

Claims and offsets
- C1. A partition has at most one valid claim per consumer group. Expiry uses the
  broker's monotonic clock, never a client's clock.
- C2. Each new claim gets a higher epoch, synced to the meta log before the reply, so an
  epoch is never used twice, even after a restart.
- C3. `Renew` and `SaveOffset` with an old epoch or an expired claim are `ErrFenced`.
- C4. `nextOffset` is the next message to read. It never moves back and never passes
  `saved + 1`. `SaveOffset` replies from memory; the meta log is synced about once per
  second. A crash may move `nextOffset` back, so messages repeat, but never forward.
- C5. A restart ends every claim; consumers claim again.
- C6. Delivery is at least once: a consumer that dies before `SaveOffset`, or outlives
  its claim, causes messages to be processed again. Consumers must allow for that.

Files and recovery
- R1. Frames, CRC, segment header and segment creation follow wal.md, with a body format
  of their own: first offset, time, then the messages with their producer id and seq.
  The header's `fmt` is 128 for a partition and 129 for the meta log; 1 to 127 stay
  reserved for the database. A segment with another `fmt` stops startup, so neither
  program ever reads the other's files.
- R2. A partition is a chain of segments. Only the last may have a torn tail; a bad frame
  or an offset gap anywhere else is corruption, and that partition does not start.
- R3. Before the first append or `Fetch`, recovery rewrites the last segment in place and
  syncs it: after a failed fsync, a plain fsync may persist nothing (ARCHITECTURE.md
  known issue 22). `saved` is then the last recovered offset.
- R4. The index (offset to file position) is in memory and rebuilt at startup.
- R5. Retention deletes whole segments, oldest first, with a directory sync after each,
  and never the last one. It does not wait for slow consumers.
- R6. When the meta log rotates, the new segment starts with a full copy of its state.
  Older segments are deleted only after that copy is synced.

Configuration
- G1. The broker reads `klebase.conf` (`--config`; flags override it) and uses only keys
  that start with `broker.`; an unknown one stops startup. The database ignores
  `broker.*` (its config file arrives in M4a).
- G2. `broker.data_dir` must not be the database's `data_dir`: the broker refuses to start.
- G3. `confirm` is a property of a topic, set by `CreateTopic`, never a config key.

## Testing

- T1. The partition logic starts no goroutines: a test drives it step by step (accept,
  swap, write, sync). Goroutines are a thin layer on top, tested with `-race`. Otherwise
  goroutine order would make a seed impossible to replay.
- T2. Time comes from an injected clock, so claim expiry is deterministic.

## Acceptance criteria (one test each, written first)

1. Published messages are fetched in order, byte for byte, before and after a restart.
2. Before its fsync ends, a message is not visible in any topic; a `disk` producer has no
   reply and a `memory` producer has one without an offset (P6, F1).
3. Messages accepted during an fsync share the next one (P4).
4. A `Publish` is never partly saved, for a crash at any operation (P2).
5. A failed fsync gives `ErrUnknown` to flushing and `ErrNotSaved` to accepted messages,
   and another partition still accepts messages (P8).
6. A full buffer returns `ErrBusy` and changes nothing (P7).
7. A repeated `seq` returns the first offset, also after a restart (D2, D3).
8. Two consumers never hold valid claims on one partition in the same group (C1).
9. A consumer whose claim expired cannot save an offset, also after a restart (C2, C3).
10. A crash at any step of retention or meta log rotation leaves a log that starts, with
    no gap and no synced consumer offset lost (R5, R6).
11. Crash loop over `KLEBASE_SEEDS` seeds, compared with a reference model: random
    publishes, repeats, claims, faults and crashes lose no message at or below `saved`,
    and nothing a `disk` topic confirmed. Consumer offsets may move back, never forward.
12. After a crash loses accepted messages of a `memory` topic, its producers continue with
    their next `seq` (D2).
13. An unknown `broker.*` key, or a `broker.data_dir` equal to `data_dir`, stops startup;
    database keys are ignored (G1, G2).
14. The broker refuses a database segment, and the database a broker segment (R1).

## Limits (documented, not bugs)

- If the machine dies, the broker is down until it is repaired.
- A `memory` topic can lose confirmed messages in a crash or a failed fsync: those still
  in the two buffers.
- Damage at the end of a partition's log can look like a torn tail (wal.md R10).
- Startup reads every segment, so it gets slower as the kept data grows.
- Many partitions on one disk compete for fsyncs.

## Future work: more than one machine (not designed in detail, not in scope)

Direction: like Kafka's KRaft, one Raft group for metadata and plain leader-to-copies
replication for messages. Messages never go through Raft.

- The metadata group holds topics, claims, consumer offsets, and each partition's leader,
  leader number and list of up-to-date copies.
- It gives every new leader a higher leader number. Copies reject writes with an older
  one, so an old leader that wakes up cannot add messages (the same idea as C3).
- `committed` replaces `saved` for `Fetch` and for `disk` replies: the message is on disk
  on every up-to-date copy, and on at least 2.
- A copy that falls behind leaves the list and returns when it has caught up. Only a copy
  on the list can become leader; if none is alive, the partition stops.
- A returning copy removes messages the current leader does not have. This and the leader
  number need a new `fmt` and new recovery rules.
- A broker that is not the leader answers with the leader's address.
- Write speed grows with machines ÷ copies: 3 machines with 3 copies are about as fast as
  one; 6 are about twice as fast.
- A `memory` topic can still lose confirmed messages when its leader dies.

Where the metadata lives (decide after M7): in the Klebase database, so Raft is built only
once but the broker needs the database to choose leaders; or in the broker's own group,
independent but a second Raft setup to run.

Alternatives not chosen:
- One Raft group for all messages: one leader, so writes do not scale.
- Multi-Raft, one group per partition: it ignores a slow copy, but every partition needs
  its own votes, and many groups must work together.

## Open questions

1. How to share the log code. Proposal: move frames, segments and recovery over plain
   bytes out of `internal/wal` when the broker's first test needs them; `TestCrashLoop`
   guards the move.
2. The hash function for P1. It can never change for an existing topic.
3. `sim.FS` is one flat directory. Proposal: file names carry the topic and partition, so
   `internal/sim` does not change.
4. The network API and authentication. Until decided: Go API and tests only.
5. How many producers to remember per partition (D3), and default sizes and times.

## Decisions

- B1 (2026-12-28): direct producers first; `Watch` later, as one more producer.
- B2 (2026-12-28): `confirm` is set per topic, above the log, which always writes and
  syncs the same way. The default is `disk`: `memory` lowers the reply time, not the
  fsync limit, and can lose confirmed messages.
- B3 (2026-12-28): two buffers: one fills while the other is written and synced, so
  producers keep sending and groups grow with the load.
- B4 (2026-12-28): claims with epochs, not a fixed list or automatic balancing.
- B5 (2026-12-28): one log per partition; no factory or adapter over the database's WAL.
- B6 (2026-12-28): entry point `cmd/broker/main.go`, logic in `internal/broker`, both in
  the main module: a separate module cannot import the log code in `internal/`.
- B7 (2026-12-28): `SaveOffset` replies from memory, since a lost offset only repeats
  messages. Claim epochs are still synced before the reply (C2).
- B8 (2026-12-28): one config format and, if wanted, one file for both programs, with the
  prefix `broker.`; data directories are always separate.
