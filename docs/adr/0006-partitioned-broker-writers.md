# 6. One writer per partition in the broker

Status: proposed, 2026-12-28. The broker is a draft; nothing is built.

## Context

Messages with different keys rarely need a common order, and consumers should be able to
work in parallel. The reasons for one order in the database (ADR 5) do not apply.

## Decision

A topic is split into a fixed number of partitions. Each has its own writer, log and
offsets, and never depends on another partition. The client picks one by hashing the key.

## Consequences

- Good: consumers work in parallel, and a failed fsync stops one partition only.
- Good: partitions can move to other disks or machines later, and only then does write
  speed really grow. On one disk they compete for the same fsyncs.
- Bad: order is kept only inside a partition, so related messages must share a key.
- Bad: messages cannot be published to two partitions atomically.
- Bad: the number of partitions is fixed, because changing it moves keys and breaks order.

## Alternatives

- One log for all messages: total order, but no parallel consumers and no way to spread.
- One log shared by all partitions of a machine: fewer fsyncs, but one failure stops them
  all. Reconsider if a benchmark shows that fsync is the limit.
- Messages as keys in the database: atomic with the data, but limited by its single writer.

See: docs/specs/broker.md, rules P1 to P8 and decision B5.
