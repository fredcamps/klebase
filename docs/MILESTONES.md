# Klebase Milestones

Each milestone ends with something that runs and a test that proves it.
Design details live in [ARCHITECTURE.md](ARCHITECTURE.md); this file tracks
what gets built, in what order, and how we know it is done. Terms are
explained in the [glossary](GLOSSARY.md). Every milestone's review questions,
with answers, are collected in [Q_and_A.md](Q_and_A.md).

| Milestone | Theme | Target | Status |
|---|---|---|---|
| M0 | Design and repository skeleton | Week 0 | Done |
| M1 | Write-ahead log and crash simulation | 2026-12-30 | Done (2026-12-27) |
| M2 | Copy-on-write B+tree and snapshot reads | 2027-01-05 | Done (2026-12-31) |
| M3 | Sequencer, transactions, GC, checkpoints | No date yet | Done (2027-01-02) |
| M4a | API and Go SDK, one node | After M3 | Not started |
| M4b | Users, grants and sessions | After M4a | Not started |
| M5 | Web IDE, metrics, README, then the demo | After M4b | Not started |
| M5+ | Asynchronous replica first, then secondary and unique indexes | After M5 | Deferred |
| M6 | Stretch: on-disk copy-on-write B+tree | After M5 | Optional |
| M7 | Stretch: Raft-based failover | After M6 and the replica (M5+) | Optional |
| M8 | Stretch: block device page store | After M6 | Optional |
| M9 | Stretch: object-store archive and point-in-time recovery | After M5 (needs only M3) | Optional |
| M10 | Stretch: workload features (DAG orchestrator) | After M5 (Watch needs the replica's log stream, M5+) | Optional |

Demo: at the end of M5, after the Web IDE and the metrics. It gets a date when M3 is
done. (Until 2027-01-01 the plan was a demo of M1 + M2 on 2027-01-05.)

Rule: M1–M5 are the core project, with one node. M5+ and the stretch milestones only start
after M5 ships.

---

## Feature overview

One line per feature. Details and done criteria are in the milestone sections below.

### Core (the parts of M1 to M3 are built)

| Feature | Milestone |
|---|---|
| Checksummed WAL (one segment) with crash recovery (decoder fuzzing in M2) | M1 |
| Simulated filesystem: crashes, torn writes, failed fsyncs, bit flips (`internal/sim`) | M1 |
| Copy-on-write B+tree; order-preserving keys with `db_id ‖ store_id` prefixes | M2 |
| MVCC snapshot reads and time-travel reads | M2 |
| Context-cancellable reads (30 s RPC deadline in M4a) | M2 |
| Single-writer sequencer with group commit | M3 |
| Compare-and-set batches, all-or-nothing | M3 |
| Incremental MVCC garbage collection | M3 |
| Checkpoints, WAL rotation and retention | M3 |
| Opening a data directory: lock, recovery from checkpoint and log (`internal/node`) | M3 |
| Stores: create, drop, list (catalog in the system database) | M3 |
| Connect-RPC API | M4a |
| Auth inside the database: users, PBKDF2 passwords, HMAC session tokens, grants per store | M4b |
| User admin RPCs; the SDK `Session` logs in | M4b |
| Request and connection limits, config file, graceful shutdown | M4a |
| Interactive transactions in the Go SDK (optimistic) | M4a |
| SDK `Insert` (fails if the key exists) and `Update` (fails if it does not) | M4a |
| Web IDE: record editor, time-travel slider | M5 |
| BFF (separate module): UI-shaped `bff.v1` API, HttpOnly sessions, CSP; `--demo` node control | M5 |
| OpenMetrics endpoint and one benchmark | M5 |
| Demo, after the Web IDE and the metrics | M5 |

### After M5

| Feature | Milestone |
|---|---|
| Asynchronous read replica with re-seeding and manual promote; replica token | M5+ |
| Read-your-writes across nodes with `AT_LEAST(token)` | M5+ |
| Web IDE replication panel; Promote in `--demo` | M5+ |
| Secondary and unique indexes, IndexScan | M5+ |
| On-disk copy-on-write B+tree: 4 KB pages, page cache, safe page reuse | M6 |
| Raft-based automatic failover | M7 |
| Stage 2 page store on a raw block device (`O_DIRECT`) | M8 |
| Object-store archive of WAL segments and checkpoints; point-in-time recovery | M9 |
| Workload features: client Watch, logged DeleteRange, cross-store Batches, prefix grants, service accounts, client contract | M10 |
| Kubernetes deployment: StatefulSet, fencing (issue 18), see [DEPLOYMENT.md](DEPLOYMENT.md) | After M5 |

### Deliberately not built

Sharding · bounded-staleness reads · locking transactions · server-side transaction
sessions · range (phantom) validation · built-in TLS and client certificates
(use a proxy) · login by certificate · disk watermarks · PITR (until M9) ·
foreign keys / table relations · engine per store · multiple databases ·
renaming stores · in-process (embedded) client · query language and optimizer ·
buffer manager (until M6).
Reasons: see "Deliberately not built" in [ARCHITECTURE.md](ARCHITECTURE.md).

### Consumer: DAG orchestrator (open, decide after M2)

A separate project may use Klebase as its state store (usable from M4b: until then the
server listens on loopback only, so a client on another host cannot reach it). Not in scope
yet; the Watch and DeleteRange gaps are planned as stretch work in M10.

| Gap | Why the orchestrator needs it | Candidate |
|---|---|---|
| Client change feed: `Watch(store, prefix, from_lsn)`, filtered by grants | Scheduler and workers react to state changes without polling | M10 |
| `DeleteRange` (or prefix delete) inside a store, logged in the WAL (a new op type; the tree can already cut out a range, and `RemoveStore` logs it for a whole store) | The tree is in memory until M6; run history must be deleted; memory frees only after the retention | M10 |
| RangeScan page size and continuation-token shape (paging itself is planned in M4a); the token carries `read_at` and the timeline | Listing thousands of runs page by page; a listing longer than the retention gets `OUT_OF_RANGE` | M4a |

Usable from M4b behind a TLS proxy (M4a if everything runs on one host); polling works
until a Watch exists. The orchestrator handles the rest itself: state encoded in keys
until indexes (M5+, after the replica); heartbeat keys plus CAS for leases; a counter key with
`expected_version` for concurrency limits (no range validation); one node until M5+,
then manual promote until M7.

The orchestrator must:
1. Run tasks at least once, and make them idempotent: a task can run twice after a
   promote (lost acknowledged writes) or after a lease expiry (a stalled worker and its
   replacement overlap); reconcile on "history changed"
2. Keep task logs and outputs out of Klebase, and purge old runs from day one (live
   keys stay in memory until M6; replay after an OOM rebuilds the same tree)
3. Put a scheduler API in front: workers never get WRITE on the store (grants are per
   store, and co-atomic state must share one store)
4. Expire a lease when its version has not changed for T on the observer's monotonic
   clock, never by wall-clock timestamps; restart every timer after any failed read or
   write, a reconnect or a timeline change
5. Put a random attempt id in each task value (never from a counter key, which a
   promote can roll back); re-read on the primary after ABORTED, FAILED_PRECONDITION,
   a timeout or "outcome unknown"
6. Mark a run "creating" until all its Batches commit (1,000 ops per Batch)
7. Claim tasks with lock keys, not row locks (locking transactions are not built). The
   lease protocol is specified and tested in the orchestrator project; it must keep
   these invariants:
   - a claim carries `must_not_exist` on the lock key and `expected_version` on the
     task's state key, so a finished task cannot be claimed again, and writes a fresh
     random attempt id into the lock value; after a re-read of the lock key, ownership
     is decided by that id only
   - every holder Batch carries `expected_version` on the lock key; a finish writes the
     final state and deletes the lock in one Batch
   - the reaper's Batch carries `expected_version` = the lock version it timed, and
     deletes the lock and writes the state with a new attempt id in one Batch
   - the scheduler passes through the worker's {attempt id, lock version, timeline},
     never a version it cached; a re-read version is adopted only if the attempt id
     matches; every handle is dropped on "history changed"
   - ABORTED does not say which condition failed: re-read, never read it as "taken"

---

## M0 — Design and repository skeleton

**Done** (first commit)

- [x] Architecture blueprint (`docs/ARCHITECTURE.md`)
- [x] Go module, `.gitignore`, Claude Code settings
- [x] Commit message template (`.gitmessage`, Conventional Commits);
      enable with `git config commit.template .gitmessage`
- [x] Pull request template (`.github/pull_request_template.md`): what, why,
      design notes, fault scenarios and oracle checks touched, checklist
- [x] Git repository re-initialised and first commit
- [x] `README.md` with a one-paragraph pitch and a link to the architecture
- [x] CI: gofmt, go vet, golangci-lint, go test -race for both modules

---

## M1 — Write-ahead log and crash simulation

**Goal:** a log that never loses an acknowledged record, proven by a
simulated crash loop.

**In plain words:** you build the part that remembers. Every change is written
to a file and confirmed by the disk before anyone is told "saved". A fake disk
then pulls the plug at random moments, 10,000 times, and after each restart the
test checks that nothing that was confirmed went missing.
*Demo:* write 1,000 records, crash mid-write, restart: all confirmed records are
back, and the half-written last one is cleanly cut off.

Deliverables
- [x] `internal/sim` (`FS`, `File`, `OSFS`, `MemFS`) and `pkg/simrand` (`Rand`, `crypto/rand`
      and a seeded source; public for the BFF), so a seed replays byte for byte
- [x] `internal/record`: Group, Batch and Op types, shared by wal, mvcc, sequencer and replica
- [x] `MemFS` crash model: synced bytes always survive; bytes written after the last
      Sync survive as any subset of their pages, in any order, each possibly garbled;
      a page shared with synced bytes loses or garbles only the bytes past the synced
      size; fsync can fail and a write can fail or be short (returns an error; the log
      is poisoned); crash at any operation; bit flips (moved to M2, 2026-12-27:
      M1 tests flip bytes through the FS API); 4 KiB pages; a process restart
      (kill -9, injected only when no Sync has failed since the last simulated power loss)
      is modelled separately from a power loss: unsynced bytes stay readable after a restart but are still not durable;
      create and delete survive a crash only after a Sync of the directory
      (before that, either outcome); a delete then a create of the same name before a
      directory Sync leaves, after a crash, the old file with its old bytes, the new
      file, or no entry (never a mix); after a crash a file's size is anywhere from its
      synced size to its written size, and unpersisted pages inside it read as zeros; an
      unsynced truncate may revert on a crash (the old bytes can reappear)
- [x] `internal/wal` frame format: one frame per group, `[len | crc32c(segment_id‖len‖body) | body]`,
      body = `fmt | first_lsn | commit_unix_ms | batch_count | batches…`;
      batch = `op_count u16 | ops…`;
      op = `type | db_id | store_id | key_len u16 | key | value_len u32 | value`
      (Delete has no `value_len` and no value); `key_len ≥ 1`: the encoder rejects an
      empty key with an error, and a CRC-valid frame with `key_len = 0` is `ErrCorrupt`;
      the smallest body is one constant owned by `internal/record`, used by the `record`
      and `wal` tests;
      big-endian; `len ≤ max_frame_bytes` (8 MiB constant)
- [x] Recovery: an LSN gap is `ErrCorrupt`; truncate only a torn tail; always Sync the
      last segment before recovery returns, truncated or not (a killed process leaves
      unsynced bytes readable in the page cache, and the model adopts a recovered frame);
      a failed Sync there returns the I/O error and nothing is adopted; resync scan with
      candidate checks after a bad frame (bad = len or CRC failure, or a tail shorter than
      the 8-byte len|crc prefix; a len too short to decode is decided by its CRC alone:
      bad if it fails, `ErrCorrupt` if it passes; with len = 0 there is no fmt byte, so
      the scan skips the fmt check and never reads past the frame or EOF); a CRC-valid
      frame that fails to decode is `ErrCorrupt`; a last segment no
      longer than its header is deleted, valid header or not; if no segment is left (or the
      directory is empty), a new one is created through the creation steps (first_lsn 1); refuse to start with `ErrCorrupt` on corruption elsewhere;
      order: truncate a torn tail, then apply the header-only rule (delete and create a
      new segment), then Sync before recovery returns
- [x] `Append(group)`: one frame, one write + one `File.Sync` per group
- [x] Failed write or sync poisons the log; callers get "outcome unknown", never
      "aborted"; oversized frames rejected before any allocation; M1 never retries a
      failed Sync (after a failed Sync, tests restart only through a simulated crash,
      known issue 22)
- [x] Every op carries a type tag (Put = 1, Delete = 2; 3 is reserved for SetHorizon in
      M3); an unknown type, 3 included, a zero batch/op count or `key_len = 0` is `ErrCorrupt`
- [x] Crash-loop seed count from the `KLEBASE_SEEDS` environment variable (200 when unset)
- [x] golangci-lint in CI (approved 2026-12-26)
- [x] One segment file named `<timeline>-<first_lsn>.wal`, with a fixed 29-byte header
      (magic, fmt, timeline, random segment_id, first_lsn, crc32c); segment_id is drawn
      again while crc32c(segment_id ‖ 0x00000000) = 0, so a zero-filled tail always fails
      its CRC; crash-safe creation
      (create, sync file, sync directory); no preallocation; rotation and the 64 MiB cap
      move to M3

Done when
- A crash-loop test over 10,000 seeds never loses an acknowledged record (except a bit
  flip in the last synced frame, see below)
- On seeds without bit flips, recovery never returns `ErrCorrupt`: it either succeeds,
  with the acknowledged frames plus at most one unacknowledged frame, byte for byte,
  or returns an injected I/O error (failed or short write, failed Sync), after which
  the loop crashes and recovers again (never a retried Sync); after each successful
  recovery the reference model adopts a recovered unacknowledged frame as committed
- A tail of 1-7 bytes is a torn tail and is truncated; a zero-filled tail fails its CRC
  and is truncated; a CRC-valid frame with batch_count = 0 is `ErrCorrupt`
- After a simulated process restart (no power loss), recovery Syncs before it returns;
  removing that Sync makes the crash loop fail
- A scripted Rand stub that first returns segment_id 0x000000002AA4D097 (big-endian;
  crc32c of it ‖ len 0 is 0) makes segment creation draw again; the header holds the
  second id
- After the header-only rule, a segment whose parsed name (timeline, first_lsn)
  disagrees with its header is `ErrCorrupt`; in M1 only, so is a second `.wal` file
- A group answered "outcome unknown" is present or absent after recovery as one frame
  (all its batches or none), and only at its assigned LSNs
- Every single-bit flip in a frame is detected as a bad frame (by the length check or the CRC)
- A bit flip in any synced frame except the last is reported as `ErrCorrupt`;
  the last-frame case is documented as undetectable
- A torn tail persisted out of order is truncated; a valid frame after a bad one
  is `ErrCorrupt`
- A frame CRC'd with another segment's id fails its CRC, wherever it is found
- A CRC-valid frame that fails to decode is `ErrCorrupt`, never truncated
- Every single-bit flip in a segment header is detected; a header-only file left by a
  crash or a failed Sync during segment creation is deleted, and a new segment is
  created before the first append
- Deliberately removing the fsync makes the crash-loop test fail
- A unit test shows `len > max_frame_bytes` is rejected before the body is allocated

Concepts to study first
- Torn writes, page cache, what `fsync` guarantees (and macOS `F_FULLFSYNC`)
- Out-of-order page persistence; why one group is one frame
- CRC32C and what a checksum can and cannot detect
- PostgreSQL "fsyncgate" (2018)

Review questions
1. Why does the CRC cover the length field?
2. Why is it safe to truncate everything after the first bad frame?
3. What should happen after `fsync` returns an error, and why not retry?
4. How do you tell a torn tail from corruption in the middle of the log?
5. Why can no log detect a bit flip in its last synced frame?
6. Why does the frame CRC include the segment id, and what does that cost the replica?

---

## M2 — Copy-on-write B+tree and snapshot reads

**Goal:** an in-memory B+tree written from scratch, with MVCC versions and
lock-free snapshot reads.

**In plain words:** you build the part that finds things. Keys are kept sorted
in a tree, and a change never edits a node in place: it copies the path and
makes a new root. Old roots stay valid, so a reader can look at the data "as of
version X" without locks while writes continue.
*Demo:* put `user:42` = "Anna" at version 900 and "Ana" at version 1001;
reading at 950 returns "Anna", reading at 1001 returns "Ana".

Deliverables
- [x] Carried over from M1: fuzz test for the WAL frame decoder (`go test -fuzz`)
- [x] Carried over from M1: CI runs 10,000 crash-loop seeds on every push (the first
      crash loop passes in M1), a short fuzz run, the import check (`depguard`) and a
      job timeout
- [x] Carried over from M1: `MemFS.FlipBit`, and a crash test that flips one bit
- [x] Order-preserving key encoding (`enc()`) in `internal/keys` with `db_id u32 ‖ store_id u32`
      prefixes, newest-version-first ordering (index keys wait for M5+)
- [x] Key-space tag byte after the store prefix (0x01 primary, 0x02 secondary);
      an unknown tag is `ErrCorrupt`
- [x] `internal/engine`: the `engine.Snapshot` interface plus `Mutation` and iterator
      types (Get, Seek, Release, pure Apply returning a new Snapshot); `internal/btree` implements it; nothing
      outside `internal/btree` touches a node
- [x] `internal/mvcc` on top: visibility at X, `mvcc.Snapshot` (Get(ctx), Scan(ctx), LSN,
      GCHorizon, Release)
- [x] `internal/mvcc` publishes `{engine snapshot, lsn, gc_horizon}` as one immutable value
      through its one `atomic.Pointer`, and owns `Apply(group)` (shared later by recovery
      and the replica); `gc_horizon` stays 0 until M3
- [x] Stored values carry a tag byte: 0x01 live, 0x00 tombstone; `Put(K, "")` ≠ `Delete(K)`
- [x] B+tree insert, point lookup, range scan; node split
- [x] Copy-on-write path copying
- [x] Visibility rule: first version of K with `begin_lsn ≤ X`; tombstones
- [x] Each snapshot records its `gc_horizon` (0 until M3); reads above its LSN return a distinct "not yet" error (mapped to RPC codes in M4a)
- [x] The engine iterator behind Scan checks `ctx` every 64 raw entries (versions
      included) and stops with `ctx.Err()`; Get takes `ctx` but need not check it; the reader registry waits for M6
- [x] All integers in keys big-endian
- [x] Reference model (map of versions) for tests

Done when
- Fuzzing the WAL frame decoder finds no panic
- After random crashes and one bit flip, recovery returns `ErrCorrupt` or the exact
  groups expected; only a flip in the last valid frame drops a group without an error
- Get and RangeScan at any X match the reference model over thousands of seeds
- Concurrent readers run under `go test -race` with a writer, with no locks on reads
- Encoding tests prove `enc("a") < enc("ab") < enc("b")` and correct handling of `0x00`
- Encoding tests prove no key of one store sorts inside another store's range
- Get and RangeScan tests run only through the `mvcc.Snapshot` interface
- Imports follow the dependency rules in ARCHITECTURE.md (`depguard` check in CI)

Concepts to study first
- B+tree vs B-tree; node fan-out; split and merge
- Path copying and persistent data structures
- MVCC visibility; snapshot isolation

Review questions
1. Why do length-prefixed keys break range scans?
2. Why can a reader walk an old root without any lock?
3. Why is `end_lsn` not stored?
4. Why does the space tag come after the store prefix, not before it?

---

## M3 — Sequencer, transactions, GC, checkpoints

**Goal:** the single-writer core: group commit, compare-and-set batches,
bounded GC and crash-safe checkpoints.

**In plain words:** you build the part that decides. One goroutine takes all
writes, rejects the ones that conflict, saves the rest with one disk sync per
group, and cleans up old versions a little at a time so writes never stall.
Checkpoints let a restart skip most of the log.
*Demo:* two users edit the same record; the first save wins and the second gets
`ABORTED` and retries.

Deliverables
- [x] Sequencer goroutine with group commit: one frame and one Sync per group of client
      writes (a checkpoint needs no step here: it reads a snapshot)
- [x] Batch rules: conditions checked against the state before the batch;
      duplicate keys → `INVALID_ARGUMENT`; all-or-nothing
- [x] Validation against committed state ∪ writes earlier in the same group
- [x] `applied_lsn` published only after a whole group is applied
- [x] GC in the sequencer, in small steps with a cursor (docs/specs/gc.md, GC9; a dropped store
      needs no steps: docs/specs/catalog.md, CT-D2)
- [x] Sequencer re-checks store liveness at commit; a dropped store → `NOT_FOUND`
- [x] Copy-on-write delete; empty nodes removed, small nodes not merged (done in M2)
- [x] Time index rebuilt from each frame's `commit_unix_ms`, and saved in the checkpoint
- [x] Add the `SetHorizon` WAL op (type 3, reserved since M1): encode, decode, validate
      (zero ids, alone in its batch); `mvcc.Apply` publishes its horizon and errors on one
      that goes backwards or exceeds its batch's LSN
- [x] Reads below a snapshot's `gc_horizon` return `OUT_OF_RANGE`
- [x] MemFS failed-fsync model: after a failed Sync the written bytes stay readable but are
      no longer dirty (a later Sync persists nothing; a rewrite makes them dirty again;
      rewriting a synced byte with the same value leaves it synced); after a crash they
      survive as any subset of their pages, like unsynced bytes (the drive may have
      written some before the error)
- [x] Recovery rewrites (header included) and Syncs the last segment before the first
      append (fsyncgate, known issue 22); test: after a failed Sync and a restart without
      a crash, later acknowledged frames survive a crash; removing the rewrite fails it
      (the failed frame spans a full 4 KiB page of its own, and the test crash drops it)
- [x] `sim.Clock` and deterministic scheduling (evaluate the standard library's
      `testing/synctest`) for group timers and task budgets; full-disk fault; MemFS rename
      survives a crash only after a directory Sync. Result: `testing/synctest` is enough, so
      there is no `sim.Clock`
- [x] `internal/node`: startup recovery, checkpoint writer, WAL retention (known issue 31)
- [x] Lock on the data directory: a second node does not start (docs/specs/node.md, N12)
- [x] Checkpoints with CRC footer; keep two; recovery = checkpoint + WAL replay
- [x] WAL rotation at 64 MiB (create, sync file, sync directory; never
      recycled); recovery across segments (a bad frame in an earlier segment is
      `ErrCorrupt`); a crash or failed Sync during rotation is recovered; lifts the M1
      single-segment rule (the name-equals-header rule stays)
- [x] WAL retention with `max_wal_bytes` (checkpoint LSN is a hard floor); 1 GiB, a constant
- [x] Resolve known design issues 1, 2 (db 0 codec only), 4, 6, 7, 15–17, 27, 31, 41, 42, 44, 45, 52, 54 and 56 in ARCHITECTURE.md before coding
      (issue 15: OUT_OF_RANGE for L < gc_horizon covers only `unmodified_since`; tests:
      a live newest version with begin_lsn < gc_horizon passes `expected_version`; a key
      whose tombstone GC dropped fails `expected_version` (ABORTED) and passes
      `must_not_exist`)
- [x] Catalog in the system database (db_id 0): CreateStore, DropStore, ListStores in
      the one user database (db_id 1); store ids never reused; the drop batch removes
      the data of the store

Done when
- Oracle checks pass: no lost acknowledged write, batches all-or-nothing,
  no double-commit on conflicting CAS, recovery from a corrupt newest checkpoint;
  the M1 "outcome unknown" rule still holds with the sequencer and checkpoints
- Commit p99 does not spike while GC runs
- Oracle check 10: no read crosses stores; dropped data stays invisible
- Oracle check 7: a read at X ≥ gc_horizon gives the same result while GC runs, and a
  fresh snapshot after every GC step matches the model (a key with more versions than
  one GC budget, known issue 56)

Concepts to study first
- Group commit; optimistic concurrency control
- Write skew and why per-key CAS only prevents it for checked keys
- Checkpointing and log truncation

Review questions
1. Two batches in the same group check the same key. What stops both committing?
2. How can a snapshot read see half of a batch, and how is that prevented?
3. Why must GC run inside the sequencer?
4. Why are store ids never reused, and what breaks if they are?

---

## M4a — API and Go SDK

**Goal:** a network API and a Go SDK for one node. The replica comes in M5+.

**In plain words:** you put Klebase on the network. Clients talk to it through the Go SDK.
*Demo:* a Go program runs a transaction over the network; kill and restart the node, and
every answered write is still there.

Deliverables (spec: [specs/api.md](specs/api.md); each part ends with something that runs)

Part 1: one thin path
- [x] `proto/klebase/v1` and the public generated code in `gen/klebase/v1`; CI checks that it is
      up to date; import rules for `internal/server`, `gen` and `pkg/client` (never `internal/`)
- [x] `MustExist` in the sequencer; Get returns the version
- [x] `internal/server`: CreateStore, Batch and Get, with the fixed limits, on HTTP/1.1 and h2c
- [x] `cmd/klebase`: config file with `data_dir` and `listen` (no flags), open, listen on loopback only,
      stop on SIGINT and SIGTERM
- [x] `pkg/client`: `Conn`, `Session` with CreateStore, and `Store` with Put, Update and Get
- [x] Smoke test: write, `kill -9`, start again, read; its own CI job with 100 kills

Part 2: errors and time
- [ ] Delete, Insert and all conditions in the SDK
- [ ] One table of error codes; "saved", "not saved" and "unknown" in the SDK
- [ ] 30 s deadline on every request; a hanging disk gives "unknown" and does not stop reads
- [ ] The process exits after a failed write (issue 37)

Part 3: scans and stores
- [ ] RangeScan in pages at one LSN; SDK Scan and `ScanPrefix`, with a short guide to key design
      (separators, fixed-length numbers)
- [ ] DropStore and ListStores

Part 4: transactions
- [ ] SDK Begin, Get and Scan at one read LSN, buffered writes, Commit as one Batch with
      `unmodified_since`; without writes, Commit sends nothing

Part 5: running it
- [ ] Status (counters, LSNs, (lsn, time) samples and the role only) and Health
- [ ] Settings for the limits in `klebase.conf`
- [ ] Connection limit that leaves room for health checks (issue 35)

Done when
- Oracle check 12 passes (check 11 waits for M4b)

Concepts to study first
- TLS termination at a proxy or sidecar: what it protects and what it leaves open
- Optimistic concurrency control: backward validation

Review questions
1. Why do SDK transactions need no Begin RPC, and what anomaly is still possible?
2. What does a TLS-terminating proxy protect, and what does it leave open?

---

## M4b — Users, grants and sessions

**Goal:** real users with passwords and per-store permissions.

**In plain words:** people log in with a user and password, and Klebase checks on every
call what that user may do. Users live inside the database, so a replica (M5+) will know
them too.
*Demo:* a READ-only user is refused a Put with `PERMISSION_DENIED`; after `LogoutAll`, an
old token gets `UNAUTHENTICATED`.

Deliverables
- [ ] Auth in `internal/auth`: users (never-reused `user_id`) and grants in db 0, PBKDF2
      hashes, HMAC session tokens with `user_id`, `token_epoch` and expiry; admin
      bootstrap from `admin_password_file`; dummy hash for unknown users
- [ ] RPCs: Login, LogoutAll, ChangePassword, WhoAmI, CreateUser, DropUser, ListUsers,
      Grant, Revoke; every other client RPC needs a session token and a grant
- [ ] Login limits on the node: per user and per caller, a cap on concurrent PBKDF2
      checks → `RESOURCE_EXHAUSTED`
- [ ] `hmac_key_file`; secret files readable by group or others → refuse to start
- [ ] SDK: `conn.Login` returns a `Session` holding the token; `sess.Close()` forgets it;
      `sess.LogoutAll`, `WhoAmI`, `ChangePassword` and user admin calls
- [ ] Remove the loopback-only rule from M4a; warn at start when listening on a
      non-loopback address
- [ ] Resolve known design issues 25, 29, 36 (admin file, key length), 40, 43, 46, 47, 48
      (admin) and 58 in ARCHITECTURE.md before coding

Done when
- Oracle check 11 passes
- Revoke, DropUser and LogoutAll take effect on the next call

Concepts to study first
- Password hashing (why slow), HMAC, timing attacks; why secrets never go in flags
- Stateless tokens vs session tables: what revocation costs

Review questions
1. How is a session token checked without a session table, and what does revoking it cost?
2. Why does Login time not reveal whether a user exists?
3. Why does closing a session not revoke its token?

---

## M5 — Web IDE, metrics, README, then the demo

**Goal:** something a newcomer understands in 30 seconds and an engineer
can explore in 5 minutes.

**In plain words:** you make it visible. A small web page shows a record
editor with a conflict button, a time-travel slider, and kill and restart buttons
for the node, so you see it recover. The demo comes last, once the Web IDE and the
metrics work.
*Demo:* the 3-minute video, with a recording of the crash test.

Deliverables
- [ ] Web IDE with two panels: record editor with conflict demo, time-travel slider
      (telemetry numbers from Status; the replication panel comes in M5+)
- [ ] `Dockerfile` (static binary, non-root) and a one-node `docker compose` setup; see
      [DEPLOYMENT.md](DEPLOYMENT.md)
- [ ] BFF as a separate Go module (`bff/`, path `klebase-bff`, joined by `go.work`):
      `bff.v1` (Auth, Records, Timeline, Cluster, Demo) built only on `pkg/client`;
      `__Host-session` cookie (HttpOnly, Secure, SameSite=Strict), Origin check, login
      rate limits; `--demo` runs one node on loopback and adds Kill / Restart for
      superusers
- [ ] XSS defences: strict CSP with Trusted Types; `web/` lint bans `dangerouslySetInnerHTML`;
      tests prove the cookie is HttpOnly and the browser bundle has no `klebase.v1` client
- [ ] `Makefile` and CI run vet and tests in both Go modules
- [ ] `--demo` bootstrap: generates the node's secret files (mode 0600) in its data
      directory, seeds a demo store and user, and prints that user's name and password,
      so one command runs the demo
- [ ] Resolve known design issues 21, 29 (BFF part), 49, 50, 57 and 59 in ARCHITECTURE.md before coding
- [ ] OpenMetrics endpoint via `prometheus/client_golang` (approved dependency, server only)
- [ ] README: pitch, architecture diagram, how to run, guarantees,
      known limitations, "deliberately not built"
- [ ] One benchmark with numbers and the machine it ran on
- [ ] Last, after the Web IDE and the metrics: a recording of the 10,000-seed crash-loop
      test, and the 3-minute demo video

Done when
- A stranger can clone, run one command, and see the demo working
- Every claim in the README is backed by a test or a benchmark

---

## M5+ — Asynchronous replica (after M5, before the indexes)

**Goal:** a read replica that streams the WAL. Moved here from M4a on 2027-01-01, so that
the first demo needs only one node.

**In plain words:** you give Klebase a twin. A second node copies the log as it is written
and answers reads; if the first node dies, you restart the second as the new primary.
*Demo:* write on the primary, read the same version on the replica with
`AT_LEAST(token)`; kill the primary and promote the replica.

Deliverables
- [ ] RPCs WatchWAL, AckWAL and FetchCheckpoint; WatchWAL message limit =
      `max_frame_bytes` + 64 KiB; Connect interceptors for streaming RPCs
- [ ] Replica: stream frames, append to own WAL, `Apply()` (same code as recovery)
- [ ] `sim.Net`: simulated replica link with dropped, delayed and reordered messages
- [ ] `AT_LEAST(token)` reads on the replica; the SDK `Session` keeps its latest token
- [ ] WAL retention cap; `OUT_OF_RANGE` (same history, too old) → replica re-seeds from a
      checkpoint; a different history or a replica ahead of the primary → stop and keep
      the data until an operator restarts it with `--reseed`
- [ ] `internal/replica` reads frames through a `FrameSource` interface: Connect adapter in
      `internal/server`, `sim.Net` in tests
- [ ] Promote = restart the replica with `role = primary` (no promote RPC)
- [ ] Promote starts a new segment with timeline + 1; the replica re-frames shipped
      frames with its own `segment_id`
- [ ] Replica token (`replica_token_file`) for WatchWAL, AckWAL and FetchCheckpoint only,
      compared as SHA-256 digests in constant time
- [ ] Replica publishes `gc_horizon` only from applied `SetHorizon` ops
- [ ] Users on the replica: the same `hmac_key_file` on every node; admin bootstrap on a
      primary only; the replica refuses user authentication past a configurable lag limit
      (off in `--demo`)
- [ ] Web IDE: replication panel; `--demo` runs both nodes and adds Promote; a two-node
      `docker compose` setup
- [ ] Resolve known design issues 9–12, 14, 19, 23, 24, 26, 28, 30, 33, 34, 36 (replica), 37
      (readiness), 39, 44 (replica), 48 (`cluster_id`), 53 and 55 in ARCHITECTURE.md before
      coding

Done when
- The replica's history is always a prefix of the primary's, with dropped,
  delayed and reordered link faults turned on (oracle check 6)
- A replica down longer than WAL retention re-seeds and catches up
- Oracle checks 11 and 12 pass on the primary and the replica
- Revoke, DropUser and LogoutAll take effect on a node's next call once that node has
  applied the change

Concepts to study first
- Log shipping; read-your-writes with causality tokens
- Asynchronous vs synchronous replication trade-offs
- Constant-time comparison

Review questions
1. What data can be lost on failover, and why?
2. Why can a dead replica take down a primary, and how do you prevent it?
3. The primary comes back with an empty disk. Why must the replica not re-seed from it?
4. How does the replica verify a session token it never issued?

---

## M5+ — Secondary indexes (after the replica)

- Resolve known design issues 2 (typed attribute encoding) and 3 (index lifecycle) first
- CreateIndex / DropIndex with never-reused `idx_id` and `created_lsn` in the catalog
- `unique = true` option: a Put whose indexed value already belongs to another live key
  → `ABORTED` (checked by the sequencer against committed state ∪ group overlay)
- Index maintenance on Put; backfill as a maintenance task; GC deletes matching entries
- IndexScan with the attribute-group rule (each row once, constant memory)
- Done when oracle checks 4 and 8 pass

---

## M6 — Stretch: on-disk copy-on-write B+tree

- 4 KB slotted pages, two alternating meta pages
- Pointer-free page cache with clock eviction
- Reader registry fed by `Snapshot.Release()`; freed pages reused only after
  older readers finish
- Same engine interface; M2–M4b tests run unchanged

## M7 — Stretch: Raft-based failover

- Needs the replica (M5+)
- Replace manual promote with consensus (etcd-io/raft; a new dependency, ask first)
- Three nodes: a majority of two is both, so two nodes cannot survive a failure
- Validation moves to apply time, in log order
- Linearizable reads via ReadIndex
- If M7 is not built: semi-synchronous commit as a possible fallback (acknowledge only
  after the replica's AckWAL; one extra round trip per commit; writes stop while the
  replica is down). Open: it protects only what was acknowledged, not what readers on
  the primary already saw (the primary publishes before it acknowledges); decide
  whether publish waits for AckWAL, which conflicts with design decision 5

---

## M8 — Stretch: block device page store

**Goal:** run the Stage 2 page store on a raw block device, without a filesystem in
between.

**In plain words:** instead of keeping its pages in one big file, Klebase writes them
straight to a disk device and skips the operating system's cache.
*Demo:* the same benchmark on a file and on a raw device, with the numbers side by side.

Deliverables
- [ ] `BlockDevice` interface (4 KiB aligned `ReadAt`/`WriteAt`, `Flush`, `Size`):
      file-backed (default), raw device with `O_DIRECT` (not on macOS), simulated (torn pages,
      failed flushes)
- [ ] Aligned buffer pool; the WAL stays a file
- [ ] The M6 tests run unchanged on every implementation

Done when
- The crash-loop test passes on the simulated block device
- One benchmark compares file-backed and raw, on a named machine

Review questions
1. What does `O_DIRECT` remove, and what must the database then do itself?
2. Why does the WAL stay a file?

---

## M9 — Stretch: object-store archive and point-in-time recovery

**Goal:** backups that outlive both nodes, and restoring the database as of any moment
within the archive.

**In plain words:** every finished log file and checkpoint is copied to object storage
(S3 or a local folder). To go back in time, Klebase loads an old checkpoint and replays
the archived log up to the moment you chose.
*Demo:* delete a store by mistake, then restore the database as of one minute earlier.

Deliverables
- [ ] `ObjectStore` interface in `internal/sim`: local directory, simulated (failed Puts, slow
      listing); S3-compatible only after the SDK dependency is approved
- [ ] Archive every finished, synced WAL segment and every checkpoint; retention deletes a
      local segment only after its archive Put succeeded
- [ ] Restore to time T: newest archived checkpoint before T, then archived segments up
      to the last frame with `commit_unix_ms ≤ T`, into a new data directory
- [ ] Bootstrap a new replica from the archive (needs the replica, M5+)
- [ ] Resolve known design issue 32 in ARCHITECTURE.md before coding

Done when
- A crash during any archive step never deletes a segment that is not archived
- Restoring to T gives the same reads as a time-travel read at the LSN for T

Review questions
1. Why can't the live WAL go to object storage?
2. What is your recovery point objective with this archive, and what sets it?

---

## M10 — Stretch: workload features (DAG orchestrator)

**Goal:** remove the Klebase-side limits found for a DAG orchestrator (see "Consumer: DAG
orchestrator"), without changing anything in "Deliberately not built".

**In plain words:** clients can follow changes instead of polling, delete old data in
bulk, update several stores at once, get narrower permissions and long-lived keys, and
write a correct client in any language.

Depends on M4b (grants) and, for Watch, on WatchWAL (M5+); Watch and DeleteRange also touch
M3 GC and checkpoints.

Deliverables
- [ ] Client `Watch(store, prefix, from_lsn)`: WatchWAL frames filtered by store, key prefix
      and the caller's grants; a `from_lsn` below the WAL floor or a timeline change ends the
      stream with a typed error, and the client resyncs with a RangeScan
- [ ] `DeleteRange(store, start, end)`, logged (op type 4 or tombstones: open question;
      a new op type needs a new `fmt` under known issue 20's upgrade rule); recovery and
      the replica replay it like any other op
- [ ] Batches across stores: one Batch may name several stores, grants are checked per
      store, and the "one store per Batch" rule is dropped
- [ ] Grants per key prefix (store + prefix); how overlapping grants combine is an open
      question
- [ ] Service accounts: long-lived API keys in db 0, shown once at creation, each revocable
      on its own
- [ ] Client contract (`docs/CLIENT_CONTRACT.md`): the rules a client outside `pkg/client`
      must follow: transactions as Batch conditions, redirects only to configured addresses
      (known issue 28), `AT_LEAST` tracking, "history changed" (known issue 9), no blind
      retry after "outcome unknown", logging in again, RangeScan continuation

Done when (draft: final once the open questions below are decided)
- While `from_lsn` is at or above the WAL floor and the timeline is unchanged, a watcher
  sees every logged change in its prefix once, in LSN order, across a reconnect, and
  nothing outside its grants; otherwise it gets the typed resync error
- DeleteRange passes the crash loop; a read at X below the delete's LSN still sees the
  deleted keys until GC passes it
- A Batch over two stores is all-or-nothing in the crash loop; a missing grant on either
  store rejects the whole Batch
- A prefix grant cannot read or write outside its prefix (tested at the prefix boundary,
  including keys ending in `0x00` and `0xFF`)
- Revoking one API key leaves the account's other keys working
- A raw-RPC test client written only from the client contract passes the SDK's redirect,
  `AT_LEAST` and "outcome unknown" tests

Open questions (decide before M10 starts)
- DeleteRange and the group overlay: a condition on a key inside a DeleteRange in the
  same group is missed without a range-searchable overlay (not built); likely answer:
  DeleteRange runs alone in its group. Also: one tombstone per key or a range tombstone
- Watch: a resume token (timeline, lsn); one event per Batch or per frame (8 MiB frame vs
  4 MiB message); a Revoke while a stream is open; how a DeleteRange event looks
- Prefix grants: can a narrower grant reduce a wider one? RangeScan, DeleteRange and
  Watch need a range-containment check
- Service accounts: keys need a fast hash (PBKDF2 per RPC is too slow); known issues 10
  and 26 apply to new keys on a lagging replica
- Cross-store Batches: no format change (ops carry store_id); db 0 stores excluded
- Message broker (an idea, not in scope): its own process with partitioned logs
  (docs/specs/broker.md); `Watch` later feeds it database changes

Review questions
1. Why must DeleteRange be logged, when GC is not?
2. What does a cross-store Batch cost, given that every store shares one WAL and one
   sequencer?
3. Why do leases and TTLs stay in the client?

---

## Progress log

| Date | Milestone | Note |
|---|---|---|
| 2026-12-08 | M0 | Architecture reviewed and finalised |
| 2026-12-23 | M0 | BFF and users-in-database redesign; review rounds continued to 2026-12-25 |
| 2026-12-25 | M0 | Seven review rounds since the redesign, five in a row "ready to freeze"; design frozen until M1 passes |
| 2026-12-26 | M0 | Review rounds added known issues 33–59 and M10 (stretch); M1 changes: crash model (process restart), frame layout, empty keys rejected, bad-frame definition, recovery Sync and outcomes, oracle; fuzzing moved to M2 |
| 2026-12-27 | M1 | Done: the crash loop passes 10,000 seeds |
| 2026-12-31 | M2 | Done: tree, versions, scans, fuzzing and bit flips; CI runs 10,000 seeds on every push |
| 2027-01-01 | M3 | Group commit, batch conditions, the rewrite after a failed fsync (issue 22) and log rotation |
| 2027-01-01 | M3 | Checkpoints, recovery and retention in `internal/node`; GC and the clock index |
| 2027-01-02 | M3 | Stores, the fast resync scan, full disk, GC steps that follow the writes, and the directory lock; every box is ticked |
| 2027-01-02 | M3 | Done: one writer with group commit, GC, checkpoints and stores; CI is green |
