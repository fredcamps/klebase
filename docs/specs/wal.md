# Spec: internal/wal, the write-ahead log (M1, rotation in M3)

Status: M1 done (2026-12-27); rotation (G1-G8, tests 23-28) done (2027-01-01) ·
the fast resync scan (R5, tests 31-33): draft (2027-01-02) ·
Milestone: M1, M3 · Source: docs/MILESTONES.md "M1" (frame format, recovery, Append, segment
file, "Done when") and "M3" (rotation), docs/ARCHITECTURE.md Tier 4 (WAL)

## Goal

A log that never loses an acknowledged group: every group `Append` returned nil for
is recovered byte for byte after any crash the `internal/sim` model allows, and recovery
tells a torn tail (truncate it) from corruption (refuse to start).

## Scope

In M1:
- frames, the 29-byte segment header, and crash-safe segment creation
- `Append`: one frame, one write and one Sync per group; a failure poisons the log
- recovery: torn tail, resync scan, the header-only rule, the name check, the final
  Sync, then replay
- one segment only (until M3); the crash loop over `KLEBASE_SEEDS` seeds

Added in M3: rotation, a log of many segments (G1-G8); deleting old segments and a log
that starts after a checkpoint (retention.md, T3 and T6).

Not here: SetHorizon (M3); when old segments are deleted (`internal/node`, M3);
group commit and LSN assignment (`internal/sequencer`, M3); preallocation (never).

Needs from `internal/sim` (each a small spec change to `docs/specs/sim-memfs.md`, test
first, in the step that uses it):
- `FS.List() ([]string, error)`: the names in the directory, sorted (step 3: `Open`
  needs it to find the segment)
- `MemFS.FlipBit` (R13 in that spec, M2): test 21 uses it; step 4 tests rewrite a
  segment through the FS API instead

## Terms

- **Frame**: `[ len u32 | crc u32 | body ]`, one per group; `len` counts the body.
- **Bad frame**: a frame that fails the length check, the CRC, or is cut short (see
  F4). A bad frame may be a torn write; a corrupt frame cannot be.
- **Torn tail**: a bad frame in the last segment with no valid frame after it.
- **Last LSN**: the LSN of the last batch of the last valid frame, or the segment's
  `first_lsn − 1` if it has no frames.

## Byte layout

All integers are big-endian. CRCs are CRC-32C (Castagnoli, `crc32.MakeTable(
crc32.Castagnoli)`).

```
header = [ magic u32 | fmt u8 | timeline u32 | segment_id u64 | first_lsn u64 | crc u32 ]
         29 bytes; crc = crc32c(the first 25 bytes); magic = 0x4B4C4253 ("KLBS")
frame  = [ len u32 | crc u32 | body ]
         crc = crc32c(segment_id u64 ‖ len u32 ‖ body); body as in docs/specs/record.md
name   = fmt.Sprintf("%08x-%016x.wal", timeline, first_lsn)   e.g. 00000001-0000000000000001.wal
```

## API (Go names are proposals)

```go
// Open recovers the log in fs, Syncs it, then calls replay once per recovered group
// in LSN order. It creates the first segment if there is none. Segments hold at most
// limit bytes. Groups up to from may be missing: a checkpoint has them.
func Open(fs sim.FS, rnd sim.Rand, limit int64, from uint64, replay func(record.Group) error) (*Log, error)

func (l *Log) Append(g record.Group) error // one frame, one write, one Sync
func (l *Log) NextLSN() uint64             // last LSN + 1
func (l *Log) Close() error

func Segments(fs sim.FS) (int, error)          // how many segments there are
func RemoveBefore(fs sim.FS, lsn uint64) error // old segments; the caller must SyncDir
```

- `ErrCorrupt`: recovery found corruption; matches every corruption error, including
  a wrapped `record.ErrCorrupt` (both match, `fmt.Errorf("...: %w: %w", ErrCorrupt,
  err)`).
- `ErrPoisoned`: a write or Sync failed; wraps the first such error.
- `ErrBadLSN`: `Append` got a group whose `FirstLSN` is not `NextLSN()`.
- A `Log` is not safe for concurrent use; the sequencer is its only writer.

## Rules

Frames
- F1. A frame's `len` is from `record.MinBodyLen` to `record.MaxBodyLen` when written.
  When read, `len` over `MaxBodyLen` or past the end of the file is a bad frame,
  checked before any allocation.
- F2. The CRC covers `segment_id ‖ len ‖ body`. Covering `len` makes a flipped length
  fail the CRC; covering `segment_id` makes a frame left from another segment (an
  old file's bytes, a frame copied in) fail it wherever it is found.
- F3. A `len` below `MinBodyLen` is decided by the CRC alone: a bad frame if the CRC
  fails, `ErrCorrupt` if it passes (it was written intact but cannot decode).
- F4. A tail shorter than the 8-byte `len | crc` prefix is a bad frame.
- F5. A frame whose CRC passes but whose body fails `record.DecodeGroup`, or whose
  body fmt differs from its segment's fmt, is `ErrCorrupt`, never truncated.

Segment header and creation
- H1. A header is valid if its CRC passes, magic is `0x4B4C4253`, fmt is
  `record.Fmt`, timeline ≥ 1 and first_lsn ≥ 1.
- H2. Creation draws a `segment_id` from `rnd` (8 bytes, big-endian) and draws again
  while `crc32c(segment_id ‖ 0x00000000) = 0`, so a zero-filled tail (len 0, crc 0)
  always fails its CRC.
- H3. Creation steps, in order: `Create(name)`, write the header, `Sync` the file,
  `SyncDir`. Any error is returned; no frame is appended to the segment.
- H4. The first segment is timeline 1, first_lsn 1.

Append
- A1. `Append` encodes with `record.AppendGroup` (an invalid or oversized group is
  rejected before any allocation of the body and before any write; the log is not
  poisoned), then writes the whole frame in one `Write` and calls `Sync` once.
- A2. `Append` returns nil only after the Sync returns nil: an acknowledged group is
  durable.
- A3. A failed or short write, or a failed Sync, poisons the log: that `Append` and
  every later one return `ErrPoisoned`, wrapping the first error. The outcome of the
  failed group is unknown, never "aborted": after recovery it is present as one whole
  frame at its LSNs, or absent.
- A4. M1 never retries a failed Sync (fsyncgate: after a failed fsync, Linux may mark
  the pages clean, so a retry can succeed and persist nothing).
- A5. A group with `FirstLSN ≠ NextLSN()` returns `ErrBadLSN` and is not written.

Rotation (M3)
- G1. A segment holds at most 64 MiB. If the next frame does not fit, `Append` first
  creates the next segment (H3) with the same timeline and first_lsn = `NextLSN()`, then
  writes the frame there. A group is never split over two segments.
- G2. The old segment needs no Sync of its own: every frame in it was Synced by
  `Append` or by recovery, and a failed Sync poisons the log.
- G3. If any step of a rotation fails, the log is poisoned (A3) and the group is not
  written.

Recovery of many segments (M3)
- G4. Segments are read in name order, one at a time. The first must have first_lsn 1.
  Each later one must start at the previous one's last LSN + 1, with a timeline that is
  not lower. Anything else is `ErrCorrupt`: a segment is missing. The exception is a hole
  that ends at `from` + 1 or before, because a checkpoint has those groups (T6).
- G5. Only the last segment may have a torn tail. In an earlier one, a bad frame, a bad
  header or no frame at all is `ErrCorrupt`, and nothing is truncated.
- G6. A header-only last segment is replaced (R6) only if the first_lsn in its name is
  the last recovered LSN + 1. Otherwise, also after a hole that `from` covers, it is
  `ErrCorrupt`: a segment before it is missing.
- G7. Groups are replayed segment by segment, so at most one segment is in memory.
  Earlier segments are already durable; the last one is rewritten and Synced before its
  groups are replayed (R8). If `Open` returns an error, the groups of earlier segments
  may have been replayed, so the caller must throw its state away.
- G8. Limit, documented, not a bug: if the whole last file disappears, the log looks
  complete but shorter. A crash cannot do this (H3 Syncs the directory first); a person
  deleting files can.

Recovery of one segment, in this order
- R1. List the directory. Names not ending in `.wal` are ignored. A `.wal` name that
  does not parse as `%08x-%016x.wal` is `ErrCorrupt`. No `.wal` file: create the
  first segment (H3, H4).
- R2. Read the whole segment (one `ReadAt` of its size; G1 bounds it).
- R3. Header: a file no longer than 29 bytes is an unfinished creation (handled in
  R6). A longer file with an invalid header is `ErrCorrupt`.
- R4. Frames: walk from offset 29. Each valid frame must decode (F5) and its
  `first_lsn` must be the previous last LSN + 1 (the first frame: the header's
  first_lsn); a gap is `ErrCorrupt`.
- R5. In the last segment, at the first bad frame, at offset o, run the resync
  scan: every later offset p is a candidate if `p + 8 ≤ size`, its `len ≤ MaxBodyLen`
  and `len ≤ size − p − 8`, and the byte at `p + 8` equals the segment's fmt (this check is skipped when
  `len = 0`, so the scan never reads past the frame or the end). Only candidates get
  a CRC check. A candidate whose CRC passes means a valid frame after a bad one:
  `ErrCorrupt`. No such candidate: the bad frame is a torn tail; truncate the file
  to o.
  - Before the scan: if `size − o > 8 + MaxBodyLen`, it is `ErrCorrupt`. Only the last
    `Append` can be torn, so a torn tail is never longer than one frame.
  - The CRC of a candidate is calculated from CRCs of parts of the tail, saved once at
    the start of the scan, and reads at most 2 KiB more. So a client that stores fake
    frame headers in its values cannot make the scan quadratic (known issue 42).
- R6. Header-only rule, after R5: a segment no longer than its header (valid header
  or not, because its header or directory entry may never have been synced) is
  removed, the directory is Synced, and a new segment is created (H3) with
  first_lsn = last recovered LSN + 1, in the timeline of the segment before it (1 if
  there is none).
- R7. Name check, after R6: a segment whose name (timeline, first_lsn) disagrees with
  its header is `ErrCorrupt`.
- R8. Rewrite the segment, then Sync it, before returning, truncated or not. A killed
  process leaves unsynced bytes readable, and after a failed fsync the OS may call them
  clean, so a Sync alone would save nothing (known issue 22). Recovery cannot know if a
  Sync failed before, so it does this at every start. A failure returns the I/O error
  and replays nothing from this segment. Only the last segment needs this (G2).
- R9. Only after R8: call `replay` for each recovered group in LSN order; a replay
  error is returned as is. On any error `Open` closes the file and replays nothing
  after the error.
- R10. Limit, documented, not a bug: a bit flip in the last synced frame looks
  exactly like a torn tail and is truncated. No log that syncs once per commit can
  tell them apart; the guarantee covers every other frame.
  This holds for one damaged frame. If every frame from some point to the end is
  damaged, no valid frame follows, so all of them are truncated as a torn tail, unless
  they are longer than one frame can be (R5).
- R11. Limit, documented, not a bug: a CRC has no key, so it finds accidents, not attacks.
  A client does not know the random segment_id, so a fake frame in a value passes only by
  chance, 2⁻³² for each one. 8 MiB of fake headers hold about 930,000, so about 0.02% for
  each crash that tears such a frame. Recovery then returns `ErrCorrupt`; it never
  replays the fake frame.

## Acceptance criteria (one test each, written first)

Step 1, frames (pure bytes)
1. Frame round trip: a body framed with a segment_id parses back to the same body
   and the next offset.
2. Every single-bit flip in a frame (prefix and body) is a bad frame, by the length
   check or the CRC (F1, F2).
3. A frame CRC'd with another segment_id is a bad frame (F2).
4. Tails of 1 to 7 bytes are bad frames (F4); a zero-filled tail fails its CRC (H2).
5. A frame with `len` over `MaxBodyLen` is bad and its body is never allocated
   (checked with `testing.AllocsPerRun`, F1).
6. A CRC-valid frame with `len < MinBodyLen`, and one with batch_count = 0, are
   `ErrCorrupt` when decoded (F3, F5).

Step 2, header and creation (MemFS)
7. Header round trip, and every single-bit flip in a header is detected (H1).
8. A scripted Rand stub returning `0x000000002AA4D097` first (crc32c of it ‖ len 0 is
   0) makes creation draw again; the header holds the second id (H2).
9. Creation writes, Syncs the file, then the directory (checked through the fault
   hook's op order); a failure at each step returns the error (H3).

Step 3, Append (MemFS)
10. Appended groups are readable after a clean reopen, in order (A1, A2).
11. A failed write, a short write and a failed Sync each poison the log; later
    Appends return `ErrPoisoned` wrapping the first error (A3).
12. A wrong FirstLSN is `ErrBadLSN` and writes nothing; an invalid or oversized
    group writes nothing and does not poison (A1, A5).

Step 4, recovery (MemFS)
13. A torn tail, including one persisted out of order, is truncated; a valid frame
    after a bad one is `ErrCorrupt` (R5).
14. A bit flip in any synced frame but the last is `ErrCorrupt`; in the last it is
    truncated (R5, R10).
15. A CRC-valid frame that fails to decode is `ErrCorrupt`, never truncated (F5).
16. An LSN gap is `ErrCorrupt` (R4).
17. A header-only segment (left by a crash or a failed Sync during creation) is
    removed and a new one is created before the first Append; a short file with a
    bad header too (R3, R6).
18. A name that disagrees with its header, a malformed `.wal` name and a second
    `.wal` file are each `ErrCorrupt` (R1, R7). From M3, a
    second `.wal` file is allowed if it follows the first (test 25).
19. After a process restart (no power loss), recovery Syncs before it returns; a
    failed Sync there returns the error and replays nothing (R8, R9).

Step 5, the crash loop (MemFS, `KLEBASE_SEEDS` seeds, 200 when unset)
20. Per seed: random groups, random faults (failed or short write, failed Sync) and
    a crash (power loss or restart) at a random operation; recover and compare with a
    reference model.
    Recovery never returns `ErrCorrupt` (no bit flips in the loop); it returns the
    acknowledged groups plus at most one unacknowledged group, byte for byte, or an
    injected I/O error, after which the loop crashes and recovers again. After each
    successful recovery the model adopts a recovered unacknowledged group.

Step 6, bit flips after crashes (M2, MemFS, `KLEBASE_SEEDS` seeds)
21. Per seed: build a log with random groups, faults and crashes, as in test 20, end
    with a crash, choose one of the places below that the segment has, flip one
    random bit in it, then `Open`. (A bit chosen from the whole file would almost
    never hit the 29-byte header.) The place decides the only accepted result:
    - the header: `ErrCorrupt` (R3)
    - a valid frame that is not the last one: `ErrCorrupt` (R5)
    - the last valid frame: every group before it, and no error (R10)
    - the torn tail: every group (R5)

    When `Open` returns `ErrCorrupt`, it replays nothing from the damaged segment (G7).
    With 50 seeds or more, every place is hit at least once. A seed that leaves no
    segment, or one no longer than its header, is skipped: test 17 covers it.

Step 7, a restart after a failed Sync (M3, known issue 22)
22. The Sync of a group that fills more than one page fails; the process restarts, and
    recovery returns the group; the next group is acknowledged; then power loss. Over
    many seeds, recovery returns every group. The crash loop (test 20) also restarts
    after a failed Sync.

Step 8, rotation (M3, MemFS, with a small segment limit)
23. Groups that fill several segments come back in order after a reopen. No segment is
    over the limit, a frame that fits exactly does not rotate, and each name has the
    first_lsn of its first frame (G1).
24. Every step of a rotation fails once: create, write the header, Sync, SyncDir. The log
    is poisoned; after a restart, or a power loss, every acknowledged group is there, the
    failed group is not, and the log accepts new groups (G3, R6).
25. A missing first, middle or next-to-last segment is `ErrCorrupt`, also when the last
    one is header-only; so is a lower timeline (G4, G6).
26. In an earlier segment, a flipped bit in any frame, also the last one, a cut tail, and
    a file with only a header are each `ErrCorrupt`, and the file is not changed (G5).
27. An error in the last segment: only groups of earlier segments were replayed (G7).
28. The crash loops (tests 20 and 21) use a small random segment limit, so that crashes
    also hit rotations. Test 21 gets a new place, an earlier segment: `ErrCorrupt`. Both
    check that they rotated.

Step 9, retention (M3, rules in retention.md)
29. `RemoveBefore` at every LSN removes exactly the files of T3, never the last one, and
    the log opens from that LSN. A failed Remove returns its error.
30. A hole opens from the LSN before its end, and is `ErrCorrupt` from a lower one. An
    overlap, damage before a hole and a header-only segment after one are `ErrCorrupt`.

Step 10, the fast resync scan (M3, known issue 42)
31. On random tails with fake headers, and with a valid frame in half of them, the scan gives
    the same answer as a CRC over the whole body at every offset (R5).
32. A torn tail with 4 MiB of fake headers is truncated in less than 20 seconds. Before this
    change it takes about 80 seconds (an estimate from 2 MiB) (R5).
33. A bad frame with a tail of exactly `8 + MaxBodyLen` bytes is truncated. With one byte
    more it is `ErrCorrupt`, and the file is not changed (R5).

Verification (mutation checks, run by hand, not committed)
- Removing the Sync in `Append` makes test 20 fail.
- Removing the Sync in recovery (R8) makes test 20 fail.
- Removing the resync scan (R5) makes test 21 fail.
- Removing the Rewrite in recovery (R8) makes tests 20 and 22 fail.
- Removing the SyncDir when a segment is created makes test 28 fail.
- Accepting a torn tail in an earlier segment makes test 26 fail: the file changes.
- Removing the first_lsn check between segments makes test 25 fail.
- A CRC over the whole body of each candidate makes test 32 fail.
- A wrong length when two CRCs are combined makes test 31 fail.
- Removing the limit of one frame, or moving it by one byte, makes test 33 fail.

## Decisions

- W1 (decided 2026-12-27): `Open` takes a replay callback, called after the final
  Sync, instead of returning a slice; callers apply groups directly.
- W2 (decided 2026-12-27): the caller sets `FirstLSN` and `Append` checks it, so the
  sequencer can answer "outcome unknown" with LSNs it already assigned.
- W3 (decided 2026-12-27): fixed-width lowercase hex names, so sorting names sorts
  segments (needed by M3 rotation).
- W4 (decided 2026-12-27): M1 recovery reads the whole segment at once.
- W5 (decided 2026-12-27): `ErrPoisoned` wraps the first I/O error.
- W6 (decided 2026-12-27): the WAL needs `FS.List` from `internal/sim`, added there
  spec and test first in step 3. MemFS bit flips are not needed in M1: step 4
  tests rewrite a segment through the FS API, and the crash loop has none.
- W7 (decided 2026-12-31): bit flips get their own test (21), so test 20 keeps its
  promise that recovery never returns `ErrCorrupt` without a flip.
- W8 (decided 2027-01-01): recovery rewrites the segment at every start, with no marker
  file: the disk that just failed would have to save the marker.
- W9 (decided 2027-01-01): `Append` rotates by itself, so the sequencer does not change. The one
  group that triggers it waits for two more Syncs, the file and the directory.
- W10 (decided 2027-01-01): recovery replays segment by segment (G7) instead of reading the whole
  log first. A caller must already throw its state away when `Open` fails.
- W11 (decided 2027-01-02): the scan keeps checking every candidate, with a cheap CRC. A limit
  on the bytes it reads would force a wrong answer: refuse a healthy log, or truncate a
  damaged one. Checking first_lsn before the CRC does not help: a client gets LSNs in its
  answers, so it can fake a good one. Measured with a prototype: 2 MiB of fake headers
  took 20.6 s, and 0.24 s with the cheap CRC.
- W12 (decided 2027-01-02): a tail longer than one frame is `ErrCorrupt` without a scan.
- W13 (decided 2027-01-02): no signature with a key (HMAC) for frames. It changes the format and
  needs a stored key, and the risk in R11 is small.
