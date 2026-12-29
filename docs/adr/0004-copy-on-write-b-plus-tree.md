# 4. A copy-on-write B+tree, not an LSM tree

Status: accepted, recorded 2026-12-28. In progress (M2, in memory); on disk in M6.

## Context

The engine needs fast lookups, ordered range scans and snapshots that stay readable while
writes continue. In Stage 1 all data is in memory, and the log already makes writes
durable.

## Decision

Use a B+tree that never changes a node in place. A write copies the nodes on its path and
makes a new root; the old root stays valid as a snapshot.

## Consequences

- Good: a lookup follows one path, and a range scan reads neighbouring keys.
- Good: every root is a snapshot, so readers need no locks.
- Good: nothing runs in the background to merge files.
- Bad: each write copies a whole path, which costs memory now and disk writes in M6.
- Bad: on disk (M6), old pages can be reused only after their last reader finishes.

## Alternatives

- LSM tree: writes go to memory and then to sorted files, merged later. It is better for
  heavy writes on data larger than memory. It also offers snapshots, but reads may check
  several files, and compaction needs tuning. Its main advantage is on disk, and Stage 1
  has no tree on disk.
- B+tree changed in place: copies less, but readers then need latches or another way to
  avoid half-made changes.

`internal/engine` hides the tree behind an interface, so an LSM could replace it later.

See: ARCHITECTURE.md design decisions 3 and 6, Q&A 79.
