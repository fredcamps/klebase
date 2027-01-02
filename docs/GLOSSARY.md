# Klebase Glossary

Short, plain explanations of the technical words used in the Klebase docs.
Each entry has a one- or two-sentence meaning and a small example, usually
taken from Klebase itself. Terms are grouped by topic; within a group they
are in reading order, not alphabetical.

The exact rules live in [ARCHITECTURE.md](ARCHITECTURE.md). If this page and
the architecture ever disagree, the architecture wins.

**Groups:** [Storage and durability](#storage-and-durability) ·
[Log and recovery](#log-and-recovery) · [Trees and keys](#trees-and-keys) ·
[MVCC and transactions](#mvcc-and-transactions) ·
[Background work and indexes](#background-work-and-indexes) · [Errors](#errors) ·
[Replication](#replication) · [Testing](#testing) ·
[Network and API](#network-and-api) · [Security and sessions](#security-and-sessions) ·
[Deployment](#deployment) ·
[Stage 2: the on-disk tree](#stage-2-the-on-disk-tree-m6)

---

## Storage and durability

**Durable.** Data that survives a power loss. Data that is only in memory,
including the operating system's memory, is not durable yet.
*Example:* a write is durable in Klebase only after its frame has been synced
to disk.

**Page cache.** Memory where the operating system keeps file data before
(and after) it reaches the disk. A `write()` usually only copies bytes into
the page cache.
*Example:* `write()` returns in microseconds; the bytes may stay only in RAM
for several seconds.

**Page.** The unit the OS and the disk work in, usually 4 KiB. A crash can
save some pages of a write and lose others.
*Example:* an 8 KiB write is two pages; after a crash you may find only the
second one on disk.

**fsync / `File.Sync`.** Asks the OS to push a file's data from the page cache
to the disk and wait until it is there. It is slow (often milliseconds),
which is why Klebase syncs once per group of writes, not once per write.
*Example:* Klebase answers "saved" to a client only after `File.Sync` returns
without error.

**F_FULLFSYNC.** On macOS, plain `fsync` can leave data in the drive's own
cache. `F_FULLFSYNC` also flushes that cache. Go's `File.Sync` uses it on
macOS.
*Example:* on a MacBook, only `F_FULLFSYNC` really survives pulling the plug.

**Lost (lying) fsync.** An fsync that returns success although the data is not
durable, for example because a drive cache was not flushed. Unlike a *failed*
fsync, which returns an error, a running program cannot see it; only a test that
cuts the power can (see [deployment](DEPLOYMENT.md#choosing-and-testing-the-disk)).
Klebase survives failed fsyncs (it poisons the log) but not lost ones, and says so.
*Example:* a cheap SSD acknowledges a flush from its volatile cache; after a
power cut the last acknowledged writes are gone.

**Directory sync.** Creating, deleting or renaming a file changes the
*directory*, and that change needs its own sync. Without it, a new file can
vanish after a crash even though its content was synced.
*Example:* Klebase creates a segment, syncs the file, then syncs the
directory, and only then writes frames to it.

**Block storage.** A disk seen as a long row of fixed-size blocks, each
addressed by its number (LBA). It knows nothing about files; a filesystem
is built on top of it. Local SSDs, AWS EBS volumes and Kubernetes block
volumes are block storage.
*Example:* Klebase never talks to the blocks itself. Its data directory sits
on a filesystem, and in production that filesystem should sit on block
storage that honours `fsync`.

**File storage.** Data addressed by path and offset, through a filesystem:
create, write, sync, rename. Klebase uses only this, through `internal/sim`'s
`FS` interface. A network filesystem (NFS, SMB) is file storage served over
the network, and its `fsync` is often weaker than a local disk's.
*Example:* the WAL is the file `00000001-0000000000000001.wal`; Klebase
appends frames at its end and syncs it.

**Object storage.** Whole objects stored under a key, read and replaced as
a unit, with no partial writes and no `fsync` (S3, GCS). It cannot hold a
live WAL.
*Example:* in the M9 stretch, Klebase copies every finished WAL segment and
checkpoint to S3, so it can restore the database as of an earlier time.

**Archive / point-in-time recovery (PITR).** Copies of finished log files and
checkpoints kept elsewhere, used to rebuild the database as of any moment they
cover. Planned as the M9 stretch.
*Example:* load the checkpoint from 09:00, then replay the archived log up to
09:42, the minute before a store was dropped by mistake.

**Block storage vs Klebase pages.** Klebase's 4 KiB pages are file offsets,
not device blocks. MemFS models them because a real disk saves data in
sectors and pages, so a crash can keep some pages of a write and lose
others. The Stage 2 tree (M6) stores 4 KB pages in one file, at page id ×
4 KB.

**`O_DIRECT`.** A flag (Linux, FreeBSD) that skips the page cache, so writes
go straight to the device. Klebase does not use it until the M8 stretch
(macOS has no `O_DIRECT`), so every write passes through the page cache and
only `fsync` makes it durable.

**Torn write.** A write that was only partly saved when power was lost.
*Example:* Klebase writes an 8 KiB frame and the power dies; after reboot
the first 4 KiB is on disk and the rest reads as zeros.

**Bit flip.** A single bit on disk changes by itself (worn media, cosmic
rays, firmware bugs). A checksum detects it.
*Example:* the byte `0x41` ("A") silently becomes `0x43` ("C"). In tests,
`MemFS.FlipBit` does this on purpose.

**fsyncgate.** A 2018 discovery (from PostgreSQL) that after a failed fsync
Linux marks the pages "clean", so a later fsync succeeds without writing
them. Retrying fsync is therefore not safe.
*Example:* Klebase never retries a failed sync: it stops writing, and on
restart it rewrites the last segment before syncing again.

**Crash model.** The list of things a crash is assumed to be able to do. Tests
simulate exactly this list.
*Example:* Klebase assumes synced bytes never change, but unsynced pages may
be lost, garbled or saved in any order.

**Power loss.** The machine stops at once: memory, the page cache and every
unsynced write are gone, and only what reached the disk remains. MemFS's
`PowerLoss` simulates it.
*Example:* a frame written but not synced may be whole, half there or missing
after the power comes back.

**Process restart (`kill -9`).** The process dies but the machine keeps
running, so the page cache survives: every written byte stays readable, yet
nothing new became durable. A later power loss can still lose it.
*Example:* after `kill -9` the WAL reads its last unsynced frame back intact;
that is why recovery must Sync before it returns.

**Synced size / written size (S / W).** S is the file size at the last
successful Sync; W is the size reads see now. Bytes between them are
readable but not durable.
*Example:* write 5,000 bytes, Sync, write 3,000 more: S = 5,000, W = 8,000.

**Durable image.** The file's bytes as of the last successful Sync, which is
what the disk holds. It can differ from what reads see, for example after
an unsynced Truncate.
*Example:* after Sync of 8 KiB and Truncate to 4 KiB, reads see 4 KiB but the
durable image still holds 8 KiB.

**Low size / exact prefix (L / P).** L is the smallest size a file had since
its last Sync (a Truncate lowers it); P = min(L, S) is the prefix no write
has touched since then, so a power loss keeps it exactly. Without a
Truncate, L = P = S.
*Example:* Sync at 8 KiB, Truncate to 4 KiB, append 2 KiB: L = 4 KiB, so only
the first 4 KiB are certain to survive.

**Shared page.** The page that holds both the last synced bytes and the first
unsynced ones, when S is not a multiple of 4 KiB. A power loss may change
only its bytes past S.
*Example:* with S = 5,000, page 1 (bytes 4,096 to 8,191) is shared; bytes
4,096 to 4,999 must survive.

**Sector.** The 512-byte unit a disk writes as a whole: after a power loss a
sector holds its old or its new bytes, never half of each (the atomic sector
write assumption). A 4 KiB page is 8 sectors, so a page can be torn at
sector boundaries.
*Example:* a small frame's first sector reached the disk and the next did
not: a valid length followed by zeros.

**Short write.** A write that stores only part of its buffer and returns an
error with the number of bytes it wrote.
*Example:* `Write` of 6 bytes returns `(3, err)`; the file grew by 3 bytes, and
the caller must treat the log as poisoned.

**Unlink semantics.** Removing a file deletes only its name; a process that
still has the file open keeps reading and writing it until it closes it.
MemFS and OSFS both behave this way.
*Example:* after `Remove("wal")` an open handle to the old segment still works,
but `Open("wal")` fails.

**Buffer manager.** The part of a disk-based database that keeps hot pages in
memory and decides which to evict. Klebase has none in Stage 1, because the
tree lives in memory; Stage 2 (M6) adds a page cache with clock eviction.
*Example:* PostgreSQL's shared buffers are its buffer manager.

**Lock manager.** The part of a database that grants and queues locks on rows
or pages, and detects deadlocks. Klebase has none: one writer applies every
change, readers use immutable snapshots, and conflicts are found at commit.
*Example:* two Klebase transactions on the same key never wait; the second to
commit gets `ABORTED`.

**Query optimizer.** The part of a SQL database that picks how to run a query:
which index, which join order. Klebase has none, because every request is
already a plan (a point or a range on one store).
*Example:* `RangeScan("users", "a", "m")` has exactly one way to run.

**Directory lock (`flock`).** Klebase locks its data directory when it opens it,
so a second process gets an error and touches nothing. The system releases the
lock when the process ends, also after `kill -9`.
*Example:* without it, two processes gave LSN 1002 to two different writes, and
the log was corrupt at the next start.

---

## Log and recovery

**WAL (write-ahead log).** An append-only file where every change is written
*before* it is applied anywhere else. After a crash, replaying the log
rebuilds the state.
*Example:* `Put("user:42", "Ana")` is first appended to the WAL; only after
the sync does the tree change.
In Klebase (`internal/wal`, M1): `Append` writes one group as one frame with one
write and one Sync; `Open` recovers the log, rewrites and Syncs its last
segment, then replays it. The crash loop proves no acknowledged group is
lost over 10,000 seeds.

**Frame.** One record in the WAL: `[length | checksum | body]`. In Klebase, one
frame holds one whole group of batches.
*Example:* 50 client writes that wait during one fsync become one frame.

**Segment.** One WAL file, at most 64 MiB. When the next frame does not fit, the
log rotates: it starts a new segment.
*Example:* `00000001-0000000000000001.wal` = timeline 1, first LSN 1.

**Segment header.** The fixed 29 bytes at the start of a segment (magic
number, format, timeline, random `segment_id`, first LSN, checksum).
*Example:* if the header is torn, recovery deletes the file and creates a
fresh segment.

**CRC32C (checksum).** A 4-byte fingerprint of some bytes. If any bit
changes, the fingerprint almost certainly changes too.
*Example:* recovery recomputes each frame's CRC; a mismatch means the frame
is torn or damaged.

**LSN (log sequence number).** A counter that gives every committed batch a
unique, increasing number. It doubles as a version number and a point in
time.
*Example:* the batch that wrote "Ana" got LSN 1001; reading "at LSN 1000"
shows the data from just before it.

**Group commit.** Collecting many writes and saving them with one fsync, so
the slow sync is shared.
*Example:* 1 fsync for 50 writes instead of 50 fsyncs: the same safety at a
fraction of the cost.

**Torn tail.** A damaged frame at the very end of the log, with nothing valid
after it. It was being written when the crash hit, so it was never
acknowledged, and it is safe to cut off.
*Example:* recovery sees a CRC mismatch on the last frame and truncates the
file there.

**Bad frame.** A frame that fails its length check or CRC, or is cut off before
its 8-byte prefix. It may be a torn write. Compare a *corrupt* frame, which passed
its CRC, so it was written intact but cannot be decoded.
*Example:* a frame cut short by a crash is bad; a CRC-valid frame with
`batch_count = 0` is corrupt.

**Acknowledged write.** A group whose `Append` returned nil: its Sync succeeded,
so it is durable. Recovery must always bring it back.
*Example:* the crash loop's model keeps the list of acknowledged groups and fails
if one is missing after any crash.

**Outcome unknown.** The answer for a group whose write or Sync failed: it may or
may not be on disk. After recovery it is present as one whole frame at its LSNs,
or absent, never half there.
*Example:* a Sync fails, the client hears "outcome unknown", and after a restart
the group is either all there or gone.

**Header-only segment.** A segment no longer than its 29-byte header: an
unfinished creation, or what is left after its only frame was torn. Recovery
deletes it and creates a new one, even if the header is valid, because it holds
no data and may never have been synced.

**Corruption (`ErrCorrupt`).** Damage that cannot be explained by a crash:
a bad frame with a valid frame after it, a gap in LSNs, or a frame whose
checksum is fine but whose content makes no sense. Klebase refuses to start
rather than guess.
*Example:* frame 7 is damaged but frame 8 is fine: frame 7 was synced, so
an acknowledged write was lost and Klebase stops with `ErrCorrupt`.

**Recovery / replay.** At startup, reading the log from the last checkpoint
and applying every valid frame again.
*Example:* after `kill -9`, Klebase replays frames 1 to 1001 and serves
"Ana" again.

**ARIES.** The classic recovery method for databases that update pages in place
(IBM, 1992). Uncommitted changes may reach the data files, so after a crash it
works in three passes: *analysis* (what was in progress?), *redo* (repeat every
logged change) and *undo* (roll back transactions that never committed). Klebase
needs only redo: a group is written to the log as one whole frame, and
uncommitted data never reaches the tree.
*Example:* a transaction changed a page on disk and then the power failed before
its commit. ARIES must undo that change; in Klebase it could not have got there.

**Resync scan.** After a bad frame, scanning the rest of the segment to make
sure no valid frame follows. That is how a torn tail is told apart from
corruption.

**Poisoned log.** After a failed write or sync, the log refuses all further
writes until a restart, because the state of the disk is unknown.
*Example:* clients get `UNAVAILABLE` (see *Outcome unknown*), never "aborted",
because the frame may in fact be on disk.

**Timeline.** A number in each segment that increases when a replica is
promoted. It keeps two histories from being mixed up after a failover.
*Example:* a promoted replica writes timeline 2, so the old primary's
timeline-1 frames after the split are recognised as a different history.

**Time index / `commit_unix_ms`.** Every frame stores the wall-clock time of
its commit. Klebase keeps one (LSN, time) pair for each second with a commit, in
memory and in the checkpoint. The list turns "10 minutes ago" into an LSN.
*Example:* the slider asks for "3 minutes ago"; the time index answers
"LSN 950".

**`max_wal_bytes` (retention cap).** The log size that starts a checkpoint
early: 1 GiB. It is not a hard maximum: a segment that the older checkpoint
still needs is never deleted. With a replica (M5+), segments that only a slow
replica needs are deleted over this size; that replica then re-seeds.

**Preallocation.** Creating a file at its full size in advance. Klebase never
does it, so the end of the file is always the end of the log and no old,
still-valid frame can hide after it.

**Re-framing.** The replica recomputes each received frame's checksum with
its *own* segment id before appending it, because the CRC includes the
segment id.

**Sentinel error / `errors.Is`.** A fixed error value that callers test for.
Each Klebase package has its own, and wrapping keeps the match working.
*Example:* `errors.Is(err, wal.ErrCorrupt)` is true even when the error came
from the record decoder inside the WAL.

---

## Trees and keys

**B+tree.** A sorted tree where all data sits in the leaves and inner nodes
only guide the search. It supports fast lookups *and* fast range scans.
*Example:* finding `user:42` among a million keys takes about 3–4 node
visits.

**Copy-on-write / path copying.** Never changing a node in place. To change a
leaf, copy it, then copy its parent to point at the copy, and so on up to a
new root.
*Example:* one Put copies about 4 nodes; the old root still describes the
old tree, untouched.

**Root.** The top node of the tree. With copy-on-write, each root is a
complete, frozen version of the whole tree.

**Snapshot.** A frozen view of the data at one moment (one LSN). Readers use
it without locks because nobody changes it.
*Example:* a long scan sees the data as of LSN 1000 even while writes 1001
to 1500 commit.

**Order-preserving encoding (`enc`).** Turning keys into bytes so that byte
order equals the order you want, which is what makes range scans work.
*Example:* `enc("a") = 61 00 01` sorts before `enc("ab") = 61 62 00 01`, as
"a" sorts before "ab".

**Key prefix.** Bytes put in front of every key to keep groups of keys apart.
Klebase uses `db_id ‖ store_id ‖ space`.
*Example:* every key of store 7 starts with `00000001 00000007 01`, so the
whole store is one contiguous range, and dropping it cuts out one range.

**Space tag.** One byte after the store prefix that separates primary
records (`0x01`) from index entries (`0x02`, after M5).

**Big-endian.** Writing numbers most significant byte first, so their byte
order matches their numeric order.
*Example:* 256 = `00 00 01 00`, which sorts after 255 = `00 00 00 ff`.

**`^begin_lsn` (inverted LSN).** The version's LSN with all bits flipped, put
at the end of the key, so that newer versions sort *first*.
*Example:* versions at LSN 1001 and 900 of the same key are stored with
1001 before 900, so "newest version ≤ X" is a single seek.

**Store.** A named group of keys, like a table. Each store is one contiguous
key range inside the single tree.
*Example:* store "users" holds `user:42`; store "orders" holds `order:7`.
The same key in two stores never collides.

**Catalog.** The list of stores (name → id), kept in the
tree itself, so it is logged, versioned and replicated like normal data.

**System database (db 0).** The hidden part of the tree where the catalog
lives. No store name can point at it, so clients cannot read or change it
directly.

**Mutation.** One raw change handed to the tree: "set these bytes to these
bytes" or "delete these bytes". The tree does not know about versions.

**Seek / iterator.** Seek jumps to the first key ≥ a given key; the iterator
then walks forward in sorted order. Range scans and "newest version ≤ X" are
both built on it.
*Example:* `Seek("user:42" + ^950)` lands on the newest version of
`user:42` at or below LSN 950.

**Node split / fan-out / underfull node.** Fan-out is how many children a node
has. When a node is full it splits in two. An underfull node is one left
small after deletes; Klebase does not merge them, but removes a node that
becomes empty.

**Persistent data structure.** A structure where every change produces a new
version and old versions stay usable. Klebase's copy-on-write tree is one.

**Publishing with `atomic.Pointer`.** Making a new snapshot visible to readers
in one atomic step. Root, LSN, horizon and clock samples are swapped together, so a reader
can never see a new root with an old LSN.

---

## MVCC and transactions

**MVCC (multi-version concurrency control).** Keeping several versions of
each key instead of overwriting, so that readers and the writer never block
each other.
*Example:* `user:42` holds "Ana" at LSN 1001 and "Anna" at LSN 1500; a
reader at 1200 sees "Ana".

**Version / `begin_lsn`.** The LSN at which a version was written. A version
stays visible until the next newer version of the same key.

**Tombstone.** A marker version that means "deleted at this LSN". The old
versions stay readable for time travel.
*Example:* `Delete("user:42")` at LSN 1600 writes a tombstone; a read at
1700 says "not found", a read at 1550 still sees "Anna".

**Visibility rule.** The version of key K seen at X is the newest version
whose `begin_lsn ≤ X`; if that is a tombstone, the key does not exist at X.

**Time-travel read.** Reading the data as it was at an earlier LSN or time.
*Example:* the Web IDE slider moved to "5 minutes ago" re-renders every view
as of that moment.

**Snapshot isolation.** Every transaction reads from one snapshot, so it never
sees half of another transaction's changes.

**Horizon / `gc_horizon`.** The oldest LSN you can still read. Reading below
it returns `OUT_OF_RANGE` (`mvcc.ErrTooOld` in the code), because GC may have
deleted versions that the read needs. It only moves forward.
*Example:* with the horizon at 250, a read at 250 works and a read at 249
fails.

**Retention.** How long history is kept: 10 minutes. It decides when the
horizon moves.
*Example:* a read of 15 minutes ago fails with `OUT_OF_RANGE`.

**GC (garbage collection of versions).** Deleting versions nobody can read
any more: everything older than the newest version at or below the horizon.
*Example:* if `user:42` has versions at 100, 200 and 300 and the horizon is
250, the one at 100 is deleted; 200 stays because a read at 250 still needs
it.

**SetHorizon.** A WAL record (from M3) that moves `gc_horizon` forward, so
that the replica and recovery use exactly the same horizon as the primary.

**Checkpoint.** A file with a full copy of the tree at one LSN. Recovery loads
it and replays only the log written after it.
Klebase writes one every 5 minutes, or earlier when the log is large, and
deletes old ones when it has two newer good ones.
*Example:* with a checkpoint at LSN 900 000, startup replays a few thousand
frames instead of 900 000.

**Sequencer / single writer.** The one goroutine that orders, validates and
applies all writes. Having exactly one writer removes write–write races.

**Batch.** A list of conditions plus a list of writes, applied all-or-nothing.
*Example:* "if `account:1` is still version 1001, set it to 50 and set
`account:2` to 150"; either both writes happen or neither does.

**Compare-and-set (CAS).** A write that only applies if the key still has an
expected version.
*Example:* two users edit `user:42` from version 1001; the first Save wins,
the second gets `ABORTED`.

**OCC (optimistic concurrency control).** Do the work without locks and check
for conflicts at commit. Cheap when conflicts are rare.
*Example:* a Klebase SDK transaction reads at LSN 1000 and, at commit, checks
that no key it read or wrote changed after 1000.

**`unmodified_since(L)`.** A Batch condition: "this key has no version newer
than L".

**Lost update.** Two writers read the same value and both write back, so one
change silently disappears. CAS prevents it.
*Example:* both read balance 100, both add 10, the result is 110 instead of
120.

**Write skew.** Two transactions each read the same data, then write
*different* keys, together breaking a rule neither broke alone.
*Example:* two doctors each check "someone else is on call" and both go off
call. Klebase prevents this only for keys that carry a condition. The SDK (M4a)
adds one for every key read with Get.

**Phantom.** A row that appears in a range after you read the range.
Klebase does not re-check ranges at commit.
*Example:* you count the orders between A and C, someone inserts "B2", and
your count is now stale without any conflict being reported. See *Guard key*.

**Guard key.** One extra key that stands for a whole range. Every writer of the
range also writes it, with a condition on it, so two writers conflict.
*Example:* every booking of room 7 also writes `room:7`; of two bookings made at
the same time, one gets `ABORTED`.

**ACID.** Four promises of a transaction: **A**tomic (all or nothing),
**C**onsistent (rules hold), **I**solated (no interference), **D**urable
(survives crashes).
*Example:* Klebase is ACID per batch with snapshot isolation; see the
README guarantees.

**Serializable.** The strongest isolation level: the result is the same as if
the transactions had run one after another.
*Example:* two SDK transactions that use only `Get` behave as if one ran
first and then the other, because each commits only if nothing it read
changed.

**Linearizable.** Every read sees the latest committed write, as if there were
one copy of the data. This is the "C" in the CAP theorem, which is unrelated
to the "C" in ACID.
*Example:* reads on the Klebase primary are linearizable while it is the only
primary; a plain read on the replica may be a little behind.

**Upsert vs `Insert`.** An upsert (`Put`) writes whether or not the key
exists. `Insert` writes only if the key does not exist yet, otherwise it
fails with `ABORTED`.
*Example:* `Insert("user:42")` twice: the first succeeds, the second fails;
`Put` twice simply overwrites.

**`must_not_exist` / `expected_version`.** Batch conditions: "this key must not
exist" and "this key must still be at this version". If one fails, the whole
batch fails.

**Group overlay.** The writes already accepted in the open group that is not
yet on disk. Later batches in the same group are checked against committed
data *plus* this overlay.
*Example:* batch A sets `user:42`; batch B in the same group checks
"`user:42` unchanged", sees A's write in the overlay, and gets `ABORTED`.

**Backward validation.** OCC that checks, at commit, whether anything the
transaction read was changed by transactions that committed after it
started.

**Caller.** The code that calls a function; here, your application using the
Klebase SDK. The caller decides whether to retry after `ABORTED`.

---

## Background work and indexes

**Maintenance task.** Background work done by the sequencer in small steps
between groups, so client writes never wait long.
GC and index backfill (after M5) are maintenance tasks.

**GC pass / GC step.** A pass walks once over the whole tree and removes old
versions. It is cut into steps: 64 entries, or 4 for each write of the last
group if that is more. So a group waits for one step at most, and GC keeps up
with many writes.
*Example:* after a group with 1,000 writes, the next step looks at 4,000 entries.

**`RemoveStore`.** The log op that removes all data of a dropped store. It is in
the same batch as the catalog change, and the tree cuts out the whole key range
in one step by copying only its two edges.

**Secondary index.** An extra sorted list that finds records by a field
instead of by key (after M5).
*Example:* an index on `email` finds `user:42` from "ana@x.com" without
scanning every user.

**Unique index.** A secondary index that also rejects a second record with the
same field value (after M5).
*Example:* creating a second user with "ana@x.com" fails with `ABORTED`.

**IndexScan.** A read that walks a secondary index and returns the matching
records, each exactly once (after M5).

---

## Errors

**`ABORTED`.** A batch condition failed, so nothing was written. Retry after
re-reading.
*Example:* someone else changed `user:42` after you read it.

**`NOT_FOUND`.** The store does not exist or was dropped.

**`INVALID_ARGUMENT`.** The request breaks a rule, e.g. the same key twice in
one batch, or a key over 4 KiB.

**`OUT_OF_RANGE`.** You asked for history that may already be deleted: a read
below `gc_horizon`, a transaction older than the retention, or a replica
asking for log the primary no longer has (the replica then re-seeds).

**`FAILED_PRECONDITION`.** The node cannot do this in its current role or
state, e.g. a write sent to a replica (the answer includes the primary's
address), or a read in the future on the primary.

**`DEADLINE_EXCEEDED`.** The request ran out of time: a read over 30 s, or a
replica that could not catch up to an `AT_LEAST` token in time.

**`UNAVAILABLE`.** The log is poisoned after a failed write or sync. The outcome
of that write is unknown; the node accepts no writes until it restarts.

**`RESOURCE_EXHAUSTED`.** Too many connections, a message over the size
limit, or too many login attempts.

**`UNAUTHENTICATED`.** No valid session token: wrong user or password (one
message for both), an expired token, or a `token_epoch` bumped by LogoutAll or a
password change. Log in again.

**`PERMISSION_DENIED`.** You are logged in, but your grant does not allow this.
*Example:* a user with READ on "users" tries to Put into it.

**`UNIMPLEMENTED`.** The RPC does not exist on this server.
*Example:* calling `Demo.Kill` on a BFF started without `--demo`.

---

## Replication

**Replica.** A second node that keeps a copy of the data by replaying the
primary's WAL and serves reads.

**Asynchronous replication.** The primary answers "saved" without waiting for
the replica. Fast, but the last few writes can be lost if the primary dies.
*Example:* the primary acknowledges LSN 1001 and crashes before shipping it;
the promoted replica only has up to 1000.

**WatchWAL.** The RPC that streams WAL frames from the primary to the replica,
starting from a given LSN.

**AckWAL.** The RPC the replica uses to tell the primary the last LSN it has
fsynced, so the primary knows which log it may delete.

**Read-your-writes / `AT_LEAST(token)`.** A read option: "do not answer until
you have at least this LSN". The token comes from your own last write.
*Example:* you write and get token 1001, then read from the replica with
`AT_LEAST(1001)`; the replica waits until it has applied 1001.

**Replication lag.** How far the replica is behind the primary, in LSNs or
time.

**Re-seed.** When the replica is too far behind and the primary has already
deleted the log it needs, the replica downloads a checkpoint and starts over
from it. It does this by itself only when both nodes share one history;
otherwise an operator must ask for it with `--reseed`.

**Promote.** Making a replica the new primary. In Klebase it means restarting
the replica with `role = primary`, which also starts a new timeline.

**Failover.** Switching to another node when the primary dies. Klebase does
it by hand (promote); automatic failover needs consensus.

**Raft (consensus).** A protocol that lets several nodes agree on one log even
when some fail. A stretch goal for automatic failover (M7).

**Data plane.** The part of a system that handles the users' data: every read,
write or message goes through it, so it must be fast.
*Example:* in the planned broker, `Publish`, `Fetch` and the partition logs.

**Control plane.** The part that decides how the work is organized: which
topics exist, where each partition lives, who leads it. It changes rarely, but
its decisions must be correct, so this is where consensus is worth its cost.
*Example:* the planned broker's meta log; with several machines (future work),
one Raft group would hold this metadata, while messages are copied without
Raft. In Kafka it is KRaft; in Kubernetes, the API server and etcd.

**`FetchCheckpoint`.** The RPC a replica uses to download a checkpoint when it
re-seeds. It needs the replica token.

**Backoff.** Waiting longer after each failed retry (e.g. 100 ms, 200 ms,
400 ms) so a struggling node is not flooded.
*Example:* a replica that loses its link reconnects with backoff.

**`ReadIndex`.** A Raft technique for linearizable reads without writing to the
log (M7).

---

## Testing

**Deterministic simulation testing (DST).** Running the system against a fake
disk, clock and network controlled by one random seed, so every run, including
its crashes, can be replayed exactly. So far Klebase simulates only the disk
(MemFS). It finds only the failures its model includes.
*Example:* seed 4711 crashes during the 37th write; running seed 4711 again
crashes in exactly the same place.

**Seed.** The number that drives a simulation's random choices.

**Fault injection.** Making the fake disk or network fail on purpose: crashes,
torn writes, failed syncs, bit flips, dropped messages.

**MemFS.** Klebase's in-memory fake filesystem that follows the crash model
(page by page) and can be crashed at any operation.

**OSFS.** The real implementation of `internal/sim`'s `FS` interface: plain files in
one data directory through Go's `os` package. Its Sync is `F_FULLFSYNC` on
macOS and `fsync` on Linux, and it creates files with mode `0600`. It cannot
be crashed on purpose, so tests check its crash behaviour on MemFS and only
smoke-test OSFS.
*Example:* the server runs the WAL on `OSFS` rooted at `/data`; the crash
loop runs the same WAL code on `MemFS`.

**Crash generation / stale handle.** MemFS counts crashes; each open file
remembers the count it was opened at. After a crash the counts differ, so
every call on the old handle fails with `ErrCrashed`: it belongs to the dead
process.
*Example:* a test that keeps writing through a handle from before the crash
gets an error instead of silently passing.

**Fault hook (`FaultHook`).** A function MemFS asks before every Write and
Sync; returning an error fails the operation (a failed Sync, or a short write
of `keep` bytes). `ErrInjected` marks such a fault, and `FailNth` builds a
hook that fails only the nth call.
*Example:* `fs.SetFaults(sim.FailNth(sim.OpSync, 1))` makes the next Sync fail.

**Seeded source / draw order.** A simulation takes every random choice from one
seeded stream, in a fixed order, so a seed replays exactly. The order is part
of the format: drawing in a different order gives the same seed a different
run.
*Example:* MemFS draws the new size first, then one outcome per page; swapping
them would make every saved failing seed stop reproducing.

**Map iteration order.** Go randomizes the order of `range` over a map on every
run, so drawing randomness while ranging over a map breaks replay. Sort the
keys first.
*Example:* `for _, name := range slices.Sorted(maps.Keys(m.files))`.

**Mutation test.** Breaking the code on purpose to prove a test can fail, then
restoring it. Not the same as a tree mutation (see Mutation).
*Example:* removing the crash-generation check must make the stale-handle test
fail; if it still passes, the test checks nothing.

**Crash-loop test.** Run, crash at a random point, recover and check, then
repeat with the next seed, 10,000 times.

**Oracle.** The checker that decides after each run whether the system kept
its promises.
*Example:* "every acknowledged write is still there after recovery".

**Reference model.** A deliberately simple implementation (a plain map of
versions) that the real one is compared with.
*Example:* the tree's answer for "user:42 at LSN 1200" must equal the map's
answer.

**Fuzzing.** Feeding a function millions of random inputs to find crashes.
Go changes the starting examples (`f.Add`) and keeps inputs that reach new code.
*Example:* `go test -fuzz` throws random bytes at the frame decoder; it must
return an error, never panic.

**Round-trip check.** A test rule for a decoder: anything it accepts must
encode back to the same bytes. It finds wrong answers, not only crashes.
*Example:* a decoder that ignores extra bytes at the end never crashes, but
`FuzzDecodeFrame` fails, because the bytes encoded again are shorter.

**Import rules (`depguard`).** A linter check of which packages may import
which, so the layers stay separate.
*Example:* if `internal/btree` imports `internal/mvcc`, the lint step fails.

---

## Network and API

**Connect-RPC.** A Go RPC framework compatible with gRPC that also works from
browsers over plain HTTP.

**Protobuf.** A compact binary format for messages, defined by a schema file.

**HTTP/2 and h2c.** HTTP/2 is the faster, multiplexed version of HTTP. h2c is
HTTP/2 *without* TLS. Browsers never use h2c, so Klebase also serves HTTP/1.1
on the same port.

**TLS termination / proxy.** A separate program (Caddy, nginx, Envoy) that
handles encryption and forwards plain traffic to Klebase.
*Example:* clients connect to `https://db.example` on Caddy, and Caddy
forwards to Klebase on `localhost:7070`.

**Bearer token.** A secret sent with each request in the
`authorization: Bearer <token>` header. Whoever holds the token has access.

**Constant-time comparison.** Comparing secrets in a way that always takes the
same time, so an attacker cannot learn the token from response timings.
*Example:* Klebase compares SHA-256 digests with
`subtle.ConstantTimeCompare`.

**CORS.** Browser rules for calling a server on a different origin. The BFF
serves the UI and its API from one origin, so CORS never applies.

**Context and cancellation.** Go's `context.Context` carries a deadline and a
"stop" signal through a call. Klebase reads check it while walking the tree.
*Example:* a client disconnects mid-scan; the context is cancelled and the
scan stops with `ctx.Err()`.

**`Status` / `Health`.** Two RPCs that need no token. `Health` says "up";
`Status` returns counters, LSNs, (LSN, time) samples and the role, never
keys or store names.

**OpenMetrics.** The text format monitoring tools such as Prometheus read.

**p50 / p99 (percentiles).** Sort all latencies from fast to slow. p50 is the
one in the middle: a typical request. p99 is the one that 99% of requests
beat: it shows the slow ones, which an average hides. It needs many samples.
*Example:* commit p50 = 3.99 ms and p99 = 4.19 ms with one client while GC
runs (Apple M5): 1 commit in 100 takes longer than 4.19 ms.

**Reverse proxy.** A server that receives requests and forwards them to
another server.
*Example:* Caddy receives HTTPS on port 443 and forwards plain traffic to
Klebase on `localhost:7070`.

**BFF (backend for frontend).** A server made for one front end. Klebase's BFF
(`klebase-bff`, its own Go module) serves the web UI and a small UI-shaped API
(`bff.v1`), and reaches the database only through `pkg/client`.
*Example:* `Records.Save` in the browser becomes one SDK transaction in the
BFF, and a conflict comes back as "someone changed this; here are the current
values".

**`--demo` mode.** A BFF flag for the demo: the BFF runs the nodes itself (one in M5,
two from M5+), on loopback only, and adds the kill and restart buttons for superusers,
and from M5+ also promote.

**`klebase.conf` and secret files.** The config file (one `key = value` per
line; there are no flags for settings). The first admin password, the HMAC key and the
replica token live in separate files that it names, readable only by their
owner.

**grpcurl.** A command-line tool for calling RPCs by hand, e.g. to create a
store.

---

## Security and sessions

**PBKDF2.** A deliberately slow way to hash passwords (600,000 rounds in
Klebase), so that guessing passwords from a stolen hash takes years, not
minutes.

**HMAC.** A signature made with a secret key. Anyone with the key can check
that a token was issued by Klebase and not changed.
*Example:* any node with `hmac_key_file` verifies a session token without
asking the node that issued it.

**Session token / `token_epoch`.** What Login returns:
`user_id ‖ token_epoch ‖ expiry ‖ HMAC`. LogoutAll and ChangePassword add 1 to
the user's `token_epoch`, which ends every older token of that user. Closing
one session only forgets its token; the token stays valid until it expires.

**Grant / superuser.** A grant gives a user READ, WRITE or ADMIN on one store
(or all of them). A superuser manages stores and users.
*Example:* "ana" has WRITE on "users" and READ on "orders".

**BFF session and `HttpOnly` cookie.** The browser holds only a random session
id in a cookie that scripts cannot read (`HttpOnly`), that is sent only over
HTTPS (`Secure`) and only to the same site (`SameSite=Strict`). The real token
stays in the BFF.

**XSS (cross-site scripting).** An attacker gets their script to run inside your
page, with your page's powers.
*Example:* a record value `<script>…</script>` that a careless UI inserts as
HTML. React escapes text by default, and the CSP blocks the script anyway.

**CSP (Content-Security-Policy).** A response header that tells the browser
which scripts may run. Klebase's BFF allows only its own script files: no
inline script, no `eval`, no other sites.

**Trusted Types.** A browser feature (enabled through the CSP) that makes the
risky DOM calls, such as setting `innerHTML`, refuse plain strings, so an
injection that slips through fails.

**CSRF (cross-site request forgery).** Another site makes your browser send a
request to a site where you are logged in. `SameSite=Strict`, the Origin check
and Connect's protocol header stop it.

**Origin check.** The BFF accepts a request only if its `Origin` header is the
BFF's own address.

**Go `internal/` rule.** A package under `x/internal/` can only be imported by
packages whose path starts with `x/`.
*Example:* the BFF's module path is `klebase-bff`, so
`import "github.com/fredcamps/klebase/internal/mvcc"` fails to compile there.

**Go module / `go.work`.** A module is a versioned unit with its own `go.mod`.
`go.work` joins several modules in one repo for local development.
*Example:* `github.com/fredcamps/klebase` (the database) and `klebase-bff`
(the BFF) are two modules in one repository.

---

## Deployment

**Container.** A process packaged with its files and run isolated from the
rest of the machine (Docker, Kubernetes).
*Example:* the Klebase image holds just the static binary.

**`GOGC` / `GOMEMLIMIT`.** Two settings of Go's own garbage collector, which
frees memory the program no longer uses (not old versions: that is Klebase's
GC). `GOGC` says how much garbage may collect before it runs; `GOMEMLIMIT` is
a memory size it tries to stay below.
*Example:* with 1 million keys, `GOGC=25` lowered the highest heap from about
350 to 240 MiB.

**Volume / PVC.** Storage that lives outside the container, so it survives
the container being deleted. In Kubernetes, a PersistentVolumeClaim asks for
one.
*Example:* `klebase-0` keeps its WAL on PVC `data-klebase-0` across restarts.

**StatefulSet.** The Kubernetes object for servers that need a fixed name and
their own disk.
*Example:* the pods are always `klebase-0` and `klebase-1`, never random
names.

**Service.** A stable network name in Kubernetes that forwards to the pods
matching a label.
*Example:* `klebase-primary` forwards to the pod whose
`statefulset.kubernetes.io/pod-name` is the primary's; promote patches it.

**Probe.** A check Kubernetes runs on a container: startup (has it finished
starting?), readiness (send it traffic?), liveness (restart it?).
*Example:* the startup probe gives Klebase up to 10 minutes to replay its
WAL before liveness checks begin.

**Split brain.** Two nodes both acting as primary, each accepting writes with
its own history.
*Example:* you promote `klebase-1`, and Kubernetes restarts the old
`klebase-0`, which still thinks it is primary.

**Fencing.** Making sure an old primary cannot accept writes once a new one
exists.
*Example:* setting `klebase-0: fenced` in the roles ConfigMap before
promoting `klebase-1`.

---

## Stage 2: the on-disk tree (M6)

**Slotted page.** A 4 KiB page layout with a small directory of offsets at
the start and the records packed at the end, so variable-size records fit
without moving everything.

**Meta page.** A small page that says where the current root is. Two of them
alternate, so a crash while writing one leaves the other intact.

**Freelist.** The list of pages that are no longer used and can be reused.

**Overflow page.** Extra pages that hold a value too big for one page.

**Clock eviction.** A cheap way to choose which cached page to drop: pages
used recently get a second chance, the others are evicted.

**Reader registry / lease.** A record of which old snapshots are still being
read, so their pages are not reused under a reader's feet.

**LSM tree.** A different engine design that writes sorted files and merges
them in the background (as in RocksDB). Klebase's engine interface would
let one be plugged in later.
