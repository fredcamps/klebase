# Spec: internal/checkpoint, the checkpoint file (M3)

Status: done (2027-01-01; K2 changed on 2027-01-02) · Milestone: M3 · Source: docs/MILESTONES.md "M3", docs/ARCHITECTURE.md
Tier 4, known issues 7 and 45

## Goal

A file with a full copy of the database at one LSN. A file with its final name is always
complete, and a damaged one is always noticed.

## Scope

In: write one checkpoint, list them, read one; `Rename` in `internal/sim`.

Not here:
- choosing which one to load, replaying the log after it, and the timer (`internal/node`,
  next step)
- deleting old checkpoints and log segments (the step after)
- what the clock samples mean (clock.md)
- the timeline: it comes with promote (M5+)

## File

All integers are big-endian.

```
name   = %016x.ckpt with the LSN          e.g. 00000000000003e8.ckpt
file   = [ magic u32 | fmt u8 | gc_horizon u64 | count u32 | sample… | entry… | 0 u32 | crc u32 ]
sample = [ lsn u64 | unix i64 ]           count times; the last one has the LSN of the name
entry  = [ key_len u32 | value_len u32 | key | value ]
magic  = 0x4B4C4350 ("KLCP"); fmt = 2 (1 had no samples, and is refused)
crc    = crc32c of every byte before it
```

Keys and values are the raw tree entries: every version of every key, deletes too, in
tree order. No key is empty, so a key_len of 0 marks the end.

## API (Go names are proposals)

```go
// Write saves snap. After nil, the checkpoint survives a power loss.
func Write(ctx context.Context, fs sim.FS, snap *mvcc.Snapshot) error

// List returns the LSNs of the checkpoints in fs, newest first. It does not read them.
func List(fs sim.FS) ([]uint64, error)

// Read loads the checkpoint at lsn into empty and returns it as a database.
func Read(fs sim.FS, lsn uint64, empty engine.Snapshot) (*mvcc.DB, error)

// RemoveBefore removes the checkpoints below lsn (retention.md, T2).
func RemoveBefore(fs sim.FS, lsn uint64) error

// RemoveUnfinished removes the file of a Write that did not finish, if there is one.
func RemoveUnfinished(fs sim.FS) error

// in internal/mvcc
func (s *Snapshot) Entries(ctx context.Context) engine.Iterator // every raw entry
func Restore(empty engine.Snapshot, gcHorizon uint64, samples []Sample,
	entries engine.Iterator) (*DB, error) // the LSN is the one of the last sample
```

## Rules

Write
- K1. Steps, in order: remove an old `checkpoint.tmp` if there is one, create it, write
  everything, Sync the file, Rename it to its final name, SyncDir.
- K2. An error in any step is returned, and the checkpoint does not count. A Sync is
  never retried. Write then removes `checkpoint.tmp`, because the log may need its space.
  What a crash leaves behind is harmless: a temporary file, which the next Open (node.md,
  N11) or Write removes, or a complete file.
- K3. Commits continue while it writes: a snapshot never changes. It writes through a
  small buffer, so memory does not grow with the database. Cancelling ctx stops it.
- K4. Only one Write runs at a time. The caller does not write an LSN that already has a
  good checkpoint; a damaged one is replaced.

Read
- K5. `ErrCorrupt`: a wrong magic, fmt or crc, a length past the end of the file, bytes
  after the crc, or an LSN that is not the one in the name. Lengths are checked before
  memory is reserved for them.
- K6. Restore refuses keys that are not in strict order, keys that do not parse, an LSN
  of 0 or above the checkpoint's, and an unknown value tag. With a good crc, these mean
  a bug. The rules for the samples are in clock.md, I7.
- K7. The crc is known only at the end, so nothing is returned before it is checked.
- K8. List ignores every name that is not exactly 16 lowercase hex digits and `.ckpt`.

For the next steps
- K9. Log segments may be deleted only because of checkpoints whose Write returned nil in
  this process. After a failed SyncDir, a restarted process can see a name that a power
  loss still removes, and a second SyncDir may not save it (known issue 45).

## Acceptance criteria (one test each, written first)

1. A database with many versions, deletes, empty values and several stores gives the same
   answer at every LSN after Write and Read, and accepts the next group (K1, K6).
2. Groups applied during a Write are not in the file (K3).
3. Every flipped bit, every shorter length, and extra bytes at the end are `ErrCorrupt`;
   so is a good file under another LSN's name (K5, K7).
4. A key_len or value_len near 4 GiB is `ErrCorrupt` without reserving that memory (K5).
5. Each rule of K6 is refused, in a file with a good crc.
6. Each step of Write fails once: the error is returned, older checkpoints still read, no
   temporary file is left, and the next Write works (K1, K2). A cancelled ctx stops a Write (K3).
7. List returns the LSNs, newest first, and ignores other names (K8).
8. Crash loop over `KLEBASE_SEEDS` seeds: random databases, faults and crashes during
   Write. Every listed checkpoint reads back exactly, and every one whose Write returned
   nil is listed.

Verification (broken versions, run by hand, not committed)
- No Sync before the Rename: test 8 fails.
- No SyncDir after the Rename: test 8 fails.
- Writing directly to the final name: test 8 fails.

## Decisions

- K-D1 (2027-01-01): a temporary file and a rename, so a final name means "complete".
- K-D2 (2027-01-01): one crc for the whole file. Knowing which block is bad does not help:
  the answer is always the older checkpoint.
- K-D3 (2027-01-01): this package does not choose between checkpoints. `internal/node` does,
  so it can also report that it skipped a damaged one.

## Limits (documented, not bugs)

- Each checkpoint writes the whole database, also what did not change.
- A 32-bit crc misses about 1 of 4 billion random damages.
