# Spec: internal/sim filesystem and pkg/simrand randomness (M1)

Status: done (2026-12-27; R13 on 2026-12-31, M2; R9 and R18-R21 on 2027-01-01, M3;
R22 and R23 on 2027-01-02, M3)
· Milestone: M1 · Source: docs/MILESTONES.md "M1"
deliverables 1 and 3, docs/ARCHITECTURE.md Tier 5

## Goal

Every disk access in Klebase goes through `internal/sim`, and randomness through `pkg/simrand`
(moved 2026-12-27: only Rand stays public, for the BFF), so the WAL can be
tested against a simulated disk that loses power or kills the process at any
operation, and every run replays byte for byte from one seed.

## Scope

In M1:
- `FS`, `File` and `Rand` interfaces
- `OSFS` (real filesystem) and a `crypto/rand` source (real)
- `MemFS` (simulated, fault-injecting) and a seeded source (simulated)

Not here: a clock (tests use `testing/synctest`, decided in M3) and `Net`, the replica link
(M5+). Not in M1: the
clean-but-readable page model after a failed Sync (added in M3, R18-R20); full disk (added
in M3, R22);
the OSFS behaviour suite (deferred, K4).

## Terms

- Written size W: the file size as reads see it now.
- Synced size S: the file size at the last successful `File.Sync`.
- Durable image D: the file's bytes as of the last successful Sync; S = |D|.
- Low size L: the smallest size the file had since the last Sync (Truncate lowers
  it); without a Truncate, L = S.
- Exact prefix P = min(L, S): bytes unchanged since the last Sync, because writes
  only append.
- Page: an aligned 4 KiB range of a file. Page p covers `[p·4096, (p+1)·4096)`.
- Shared page: the page holding byte P−1 when P is not a multiple of 4096.
- Sector: an aligned 512-byte range inside a page.
- Stale page: a page that reads show as written, but that the OS marked clean after a
  failed Sync although the disk may not have it (fsyncgate).
- Power loss: the simulated machine loses power; unsynced state may be lost.
- Process restart: the simulated process is killed (kill -9); the "kernel" survives.

## Interfaces (contract; Go names are proposals)

FS
- Create, open, remove a file by name; list a directory.
- Create fails with `fs.ErrExist` if the name exists: unlike `os.Create`, it never
  truncates, so an existing WAL segment is never silently emptied.
- Open fails with `fs.ErrNotExist` if the name is missing.
- Remove fails with `fs.ErrNotExist` if the name is missing. As with POSIX unlink,
  it removes only the name: an open handle keeps working until a crash.
- A name that is empty, `.`, `..` or contains `/` fails with `fs.ErrInvalid` (flat
  names, D3), so a name never leaves the root directory.
- Errors wrap the `io/fs` sentinels in `*fs.PathError`, so callers use `errors.Is`
  the same way for OSFS and MemFS; a handle that predates a crash fails with
  `ErrCrashed`, a closed one with `fs.ErrClosed`.
- `Rename(from, to)` (M3): gives a file a new name at once and replaces the file that had
  it, as POSIX rename does. Open handles keep working. It is not durable until `SyncDir`,
  and it does not Sync the file's bytes. A missing `from` is `fs.ErrNotExist`.
- `SyncDir()`: makes earlier create, remove and rename durable (one flat directory, D3).
  OSFS opens its root directory and calls Sync on it. Syncing a file's data does
  not make its name durable.
- `List()`: the names of the directory's regular files, sorted, as the directory is
  now: creates and removes show at once, durable or not, and after a crash it shows
  what the crash left. OSFS skips subdirectories and other non-regular entries. The
  slice is the caller's to change.
- `Lock()` (M3): only one holder of the directory at a time, see R23.

File
- Write (append at the current end), ReadAt, Truncate (shrink only), Size, Sync,
  Rewrite, Close.
- `Rewrite()` (M3) writes the file's current bytes again in the same place, so the next
  Sync really saves them, also after an earlier Sync failed. Content and size do not
  change, and nothing is durable until Sync. OSFS does it through a second handle
  without `O_APPEND`, because Go refuses `WriteAt` on a file opened with it.
- Sync on OSFS: `F_FULLFSYNC` on macOS, `fsync` on Linux; never `fdatasync`.
  `(*os.File).Sync` already does this (Go falls back to `fsync` only where
  `F_FULLFSYNC` is unsupported, such as SMB mounts), so OSFS needs no syscalls of
  its own.

Rand
- Fills a byte slice. The real source wraps `crypto/rand`; the seeded source is
  deterministic per seed. A u64 drawn from Rand is read big-endian.

Every method returns an error; no implementation panics on I/O failure.

## OSFS

- `NewOSFS(dir)` roots an OSFS at an existing directory; a missing path fails with
  `fs.ErrNotExist`, a path that is not a directory with `fs.ErrInvalid`.
- Files are opened read-write in append mode, so Write appends at the current end,
  also after a Truncate. Create uses `O_EXCL` and mode `0600`: WAL data is readable
  by its owner only.
- Errors follow the same contract as MemFS (`fs.ErrExist`, `fs.ErrNotExist`,
  `fs.ErrInvalid`, `fs.ErrClosed`, `io.EOF`); OSFS checks names, negative offsets
  and Truncate sizes itself, because `os` does not report them as `fs.ErrInvalid`.
- OSFS cannot crash a disk, so only a smoke test runs against it in M1; the full
  shared behaviour suite for both implementations is deferred (K4).

## MemFS model

Normal operation
- Reads see every successful write at once (W), whether synced or not.

Power loss
- R1. Bytes `[0, P)` survive exactly.
- R2. Each page past P independently holds its new bytes, its old bytes (from D, or
  zeros past its end) or is garbled, in any order; a garbled page is torn per
  sector: each sector holds its new bytes, its old bytes (zeros past the end of D)
  or seeded random bytes.
- R3. On the shared page only bytes at or past P may change.
- R4. After the crash the size is anywhere in `[L, max(W, S)]`; a page inside it
  that holds old bytes past the end of D reads as zeros. Without a Truncate this is
  `[S, W]`.
- R5. An unsynced Truncate may revert: the old size and old bytes can reappear. A
  Sync after it makes it final. Truncate cannot grow a file in M1 (`fs.ErrInvalid`).
- R5a. What a power loss leaves is durable: D becomes the post-crash bytes, so a
  second power loss without writes changes nothing.
- R6. Create and remove survive only after `SyncDir`; before that, either outcome.
- R7. A remove then a create of the same name before `SyncDir` leaves the old file with
  its old bytes, the new file, or no entry; never a mix.
- R21 (M3). A Rename that was not followed by `SyncDir` is a removed old name and a new
  (or replaced) name, and each follows R6 or R7 by itself: after a power loss the file can
  have the old name, the new one, both or none. Real file systems are usually kinder.

Process restart
- R8. Every written byte stays readable (W unchanged), but is still not durable: a
  later power loss applies R1-R7 with the same S.
- R9. A restart is always allowed. After a failed Sync it keeps the stale pages (R18),
  so the next process reads bytes the disk may not have. (Until M3 it was refused.)

Stale pages (M3, known issue 22)
- R18. A failed Sync makes every page with unsynced bytes stale. Reads do not change.
- R19. A later successful Sync saves every page except the stale ones, which stay stale.
  At a power loss, the bytes of a stale page that were never saved follow R2 and R3.
- R20. A Write into a stale page, or a Rewrite of the file, makes the page normal again:
  unsynced until the next successful Sync. A Rewrite never puts durable bytes at risk:
  the same bytes go to the same place.

Crash API (D1)
- R15. `MemFS.PowerLoss()` and `MemFS.Restart()` are methods on MemFS, not on `FS`,
  so code holding an `FS` cannot crash the disk.
- R16. A crash applies to every file and directory entry of the MemFS at once.
- R17. A crash invalidates every open `File`: any later call on it returns an error;
  the test reopens through the FS.

Faults (D2: a callback)
- `MemFS.SetFaults(h FaultHook)` installs a hook (nil removes it). The hook is asked
  before every Write and Sync as `h(op, n)`, with `op` = `OpWrite` or `OpSync` and
  `n` = len(p) for a write, 0 for a Sync; it returns `(keep, err)`. A nil error lets
  the operation run. The hook runs with MemFS locked and must not call MemFS.
- `ErrInjected` marks an injected fault; `FailNth(op, n)` returns a hook that fails
  the nth call of op (1-based, counted from install) with `ErrInjected`.
- The hook sees a Rewrite as one `OpWrite` of W bytes. If it fails, no page changes.
- R10. A write can fail or be short: with a non-nil error it stores only the first
  keep bytes of p (clamped to [0, len(p)]) and returns (keep, err).
- R11. A Sync can fail: it returns the error, and D and L stay unchanged; the bytes
  stay readable but are not durable.
- R12. A crash (power loss or restart) can be injected before or after any operation.
- R13 (M2). `MemFS.FlipBit(name, bit)` flips one bit of a file, where `bit` is
  `8 * byte offset + bit number` and bit 0 is the lowest. It changes what reads see
  and, where D has that byte, D too, so damage to a synced byte survives a power
  loss. Open handles stay valid and no random number is drawn. A missing name is
  `fs.ErrNotExist`; a bit outside the written size W is `fs.ErrInvalid`.
- R22 (M3). `MemFS.SetFreeSpace(n)` lets the files grow by n more bytes in total; a negative
  n removes the limit. A Write over it stores the bytes that fit and returns
  `syscall.ENOSPC`. Remove, Truncate and a Rename over a file give space back at once. A
  Rewrite and a Sync need no space, and names cost nothing. A crash keeps the limit.
- R23 (M3). `Lock()` fails with `ErrLocked` while another lock on the directory is open. It
  ends with its Close, or with its process: a crash in MemFS. Closing it after that is
  `fs.ErrClosed` and does not release a newer lock. OSFS calls `flock` on the root directory
  itself, so there is no extra file. It stops only programs that also call Lock.
- R14. All choices come from the seeded Rand: the same seed and the same operations
  give the same bytes after every crash.

## Acceptance criteria (one test each, written first)

1. Shared page: write 5,000 bytes, Sync, write 3,000 more, power loss. Over many seeds,
   bytes `[0, 5000)` equal what was written and the size is in `[5000, 8000]` (R1, R3,
   R4).
2. Unsynced pages: write 8 pages past S, power loss. Per seed, every page past S is
   exactly one of: survived (its new bytes), vanished (zeros or past the size) or
   garbled (R2's sector mix). Across all seeds and pages together, each of the three
   outcomes is seen at least once (1,600 samples at 200 seeds) (R2).
3. Zeros: a size larger than the persisted bytes reads as zeros in the gap (R4).
   Covered by test 2, which counts a page inside the file that reads as zeros
   ("zeroed") separately from a page past the end ("vanished").
4. Truncate revert: write 2 pages, Sync, truncate to 1 page, write 1 new page, power
   loss. Page 0 is exact; over many seeds page 1 is seen holding its old bytes (the
   truncate reverted) and its new bytes. Truncate then Sync then power loss always
   leaves exactly the truncated file. Truncate to a larger size fails (R5).
5. Directory: create without SyncDir, power loss; both "present" and "absent" are seen;
   with SyncDir, always present (R6).
6. Remove then create: over many seeds exactly the three outcomes of R7 are seen, and
   no mixed one.
7. Restart: after a restart all W bytes read back; a power loss after it still obeys
   R1-R4 with the old S (R8).
8. Failed Sync: an injected failure returns an error and S stays (R11). After a
   restart the bytes are still readable (R9).
9. Short write: an injected short write returns an error and writes at most the
   reported bytes (R10).
10. Replay: two runs with the same seed and operations give identical bytes after
    every crash. Among 100 other seeds, at least one gives different bytes, which
    proves the seed is used at all (R14).
11. Errors: no method panics. Every File method after Close, a second Close included,
    returns `fs.ErrClosed`; an empty name, `.`, `..` or one with `/` returns
    `fs.ErrInvalid`; Create of an existing name `fs.ErrExist`; Open or Remove of a
    missing name `fs.ErrNotExist`; a negative ReadAt offset or Truncate size
    `fs.ErrInvalid`; ReadAt at or past the end returns 0 bytes and `io.EOF`.
12. Torn sector: over many seeds, a garbled page is seen with new sectors followed by
    zero sectors (R2).
13. Stale handle: a write or read on a File opened before a crash returns an error
    (R17).
14. OSFS smoke test, in a temporary directory: create, write, Sync, SyncDir, truncate,
    append after the truncate, reopen and read back, remove; a created file has mode
    0600; the error contract of test 11 for names, missing and existing files, a
    closed file, a negative offset, Truncate to a negative or larger size; NewOSFS of
    a missing path or a file fails; List returns the created names sorted, skips a
    subdirectory, and drops a removed name.
15. List: MemFS lists its names sorted; a create or remove shows before SyncDir;
    after a power loss a name is listed exactly when Open finds it; changing the
    returned slice does not change the next List.
16. Bit flip: after a Sync, `FlipBit` changes exactly that bit for an open handle, and
    the change survives a power loss; a second flip restores the byte; a missing name
    and a bit below 0 or past the end return the errors of R13 and change nothing.
17. Stale pages: a Sync fails, the next one succeeds, then a power loss. Over many seeds
    a stale page is seen lost; the bytes saved before the failure are always there
    (R18, R19).
18. Rewrite: as test 17, with a Rewrite before the second Sync: every byte survives every
    power loss (R20). On MemFS and OSFS, Rewrite keeps the content and size, and a later
    Write still appends at the end.
19. Rename: over many seeds, all four outcomes of R21 are seen, and with `SyncDir` only the
    new name, with the same bytes. Replacing a file, renaming it to its own name, an open
    handle and the errors behave the same on MemFS and OSFS.

20. Free space: a Write stores only what fits and returns `ENOSPC`; Remove and Truncate give
    space back; Rewrite and Sync work on a full disk; a restart keeps the limit (R22).
21. Lock: a second Lock is `ErrLocked`, and works after the first Close, on MemFS and OSFS.
    After a crash of MemFS it is free, and the old lock cannot release the new one (R23).

"Many seeds" uses `KLEBASE_SEEDS` (200 when unset).

## Open decisions

- D1 (decided 2026-12-26): MemFS methods, see R15-R17.
- D2 (decided 2026-12-26): a callback (`FaultHook`), see Faults. A fault plan can
  later be built on it as a helper that returns a hook.
- D3 (decided 2026-12-26): flat names in one directory in M1.
- D4 (decided 2026-12-26): per-sector mix, see R2.
- D5 (decided 2026-12-31): the test chooses the bit (R13), not a random choice inside
  `PowerLoss`: the test then knows what was damaged and can check the exact result,
  and the crashes of existing seeds stay the same.
- D6 (decided 2027-01-01): `Rewrite`, not a general `WriteAt`: no caller can change old
  log bytes, and files stay in append mode.
- D7 (decided 2027-01-01): names are decided one by one after a power loss (R21), which is
  stricter than a real disk and needs no link between the two names.
- D8 (decided 2027-01-02): a size limit in MemFS, not a wrapper in one test, so the crash
  loops can also fill the disk.
