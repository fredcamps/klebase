# Klebase Q&A

Common questions about Klebase's design, grouped by the
[DBMS layers](ARCHITECTURE.md#dbms-layers). Each question names the
milestone it belongs to and where the full answer lives.

**How to use it:** answer out loud first, then open the answer. If you cannot
answer, read the linked section and try again the next day.

Contents:
[Storage engine: log and recovery](#storage-engine-log-and-recovery) ·
[Storage engine: access methods](#storage-engine-access-methods) ·
[Transactions and execution](#transactions-and-execution) ·
[Query processing and transport](#query-processing-and-transport) ·
[Replication and operations](#replication-and-operations) ·
[Security](#security) ·
[Design trade-offs](#design-trade-offs)

---

## Storage engine: log and recovery

### 1. Why does the CRC cover the length field? (M1, ARCHITECTURE.md › WAL)
<details><summary>Answer</summary>

If the length were outside the checksum, a bit flip in it would make the
reader take the wrong number of bytes as the body. The CRC would then be
checked over the wrong range and might even pass by chance. Covering
`segment_id ‖ len ‖ body` means a damaged length is caught: either the length
check rejects it first, or the CRC fails with near certainty (a 32-bit CRC
misses about 1 in 4 billion such errors).
</details>

### 2. Why is it safe to truncate everything after the first bad frame? (M1)
<details><summary>Answer</summary>

Only in one case: a bad frame in the **last** segment with no valid frame
after it. A group is written only after the previous Sync returned, so at
most the last frame can be unsynced, and an unsynced frame was never
acknowledged. Nobody was told it was saved, so cutting it off loses nothing
promised. A valid frame *after* a bad one means real corruption →
`ErrCorrupt`, never truncation.
</details>

### 3. What should happen after `fsync` returns an error, and why not retry? (M1)
<details><summary>Answer</summary>

The log is poisoned: no more writes until a restart, and the caller gets
"outcome unknown" (the data may or may not be on disk), never "aborted". On
Linux a failed fsync can mark the dirty pages clean (fsyncgate, 2018), so a
retry "succeeds" without writing anything. So recovery also rewrites the log
before the first append: those bytes become dirty again, and the next fsync
saves them.
</details>

### 4. How do you tell a torn tail from corruption in the middle of the log? (M1)
<details><summary>Answer</summary>

After a bad frame (len or CRC failure, or a tail shorter than the len|crc
prefix), scan every later offset for a
candidate frame (fmt matches unless `len = 0`, `len ≤ max_frame_bytes` and ≤ remaining bytes)
and CRC-check only candidates. No valid frame after it → torn tail,
truncate. A valid frame after it → corruption. The CRC includes the random
`segment_id`, so old bytes or copied frames cannot pass by accident.
</details>

### 5. Why can't the log detect a bit flip in its last synced frame? (M1)
<details><summary>Answer</summary>

A flipped last frame looks exactly like a torn tail: a bad frame with
nothing valid after it. The log cannot tell "was never fully written" from
"was written and later damaged", so it truncates. That holds for any log that
syncs once per commit; a second synced commit pointer could tell them apart,
at the cost of a second fsync per group. The design documents this
limit instead of claiming to detect it; the replica can still hold the
frame (known issue 9). The same happens if every frame from some point to the
end is damaged: no valid frame follows, so all of them are truncated.
</details>

### 6. Why does the frame CRC include the segment id, and what does it cost the replica? (M1)
<details><summary>Answer</summary>

Old frames left in reused space or frames from another file then fail their
CRC, so the resync scan cannot mistake them for real data. The cost: the
stored CRC is different on every node, so the replica re-frames each shipped
frame with its own `segment_id`, and the replication handshake compares the
wire CRC, `crc32c(len ‖ body)`, instead (known issue 9).
</details>

### 7. Is Klebase's recovery like ARIES? (M1–M3, ARCHITECTURE.md › DBMS layers)
<details><summary>Answer</summary>

No: it is redo-only, with no undo and no compensation records. Only
committed data ever reaches the log (one frame = one whole group, written
and synced before anything is acknowledged or applied), and the tree on disk
is never written with uncommitted data ("no steal"). Recovery loads the
newest valid checkpoint and replays complete frames after it. The cost is
that a whole group must fit in memory and in one 8 MiB frame.
</details>

### 8. What is the difference between a failed fsync and a lost fsync? (M1, GLOSSARY.md › Lost fsync)
<details><summary>Answer</summary>

A failed fsync returns an error: Klebase sees it and poisons the log. A lost
(lying) fsync returns success but the data is not durable, for example a
drive cache that is not flushed. A running program cannot see that; only a test
that cuts the power can. Klebase does not survive it and says so. A replica does
not replace an honest disk: it is asynchronous, so the last writes can still be
lost. On macOS, plain `fsync` does not flush the drive
cache; `F_FULLFSYNC` does, and Go's `File.Sync` uses it there.
</details>

### 9. Why does creating a segment need a directory sync? (M1, GLOSSARY.md)
<details><summary>Answer</summary>

A file's name lives in its directory. Syncing the file persists its content,
not the directory entry, so after a crash the file can vanish. Creation is
therefore: create → Sync file → Sync directory, and only then write frames. A
header-only last segment found at startup is deleted and re-created.
</details>

### 10. How do you test crash safety without pulling the plug? (M1, ARCHITECTURE.md › Tier 5)
<details><summary>Answer</summary>

Everything that touches the disk goes through `internal/sim`. MemFS keeps synced
bytes and, on a simulated crash, keeps any subset of unsynced 4 KiB pages,
in any order, possibly garbled. A simulated process restart (kill -9) is
different: unsynced bytes stay readable but are still not durable, so
recovery must Sync before it returns. A seeded random source makes each run
replay byte for byte. 10,000 seeds run against an oracle; deliberately
removing the fsync must make the test fail, which proves the test works.
</details>

### 11. Why does MemFS kill open handles with a generation counter? (M1, specs/sim-memfs.md › R17)
<details><summary>Answer</summary>

A power loss must change the files (they survive) and kill the handles (they
belong to the dead process). MemFS increments a crash generation; each handle
stores the generation it was opened in and fails with `ErrCrashed` once they
differ. No list of handles is kept, so nothing leaks, new handles are valid at
once, and "crashed" stays distinct from "closed" (`fs.ErrClosed`). Without it,
a test could keep writing through a pre-crash handle and pass for the wrong
reason.
</details>

### 12. Keeping exactly the synced bytes is a legal power loss. Why is it not enough? (M1)
<details><summary>Answer</summary>

The WAL would only ever see clean files: no torn tail, no garbled page, no
half-written frame. Torn-tail truncation, CRC failure and the resync scan would
never run, and the crash loop would pass 10,000 seeds without exercising them.
A legal but kind fault model proves nothing; MemFS must also keep, drop and
garble unsynced pages and tear them per sector.
</details>

### 13. Why must a deterministic simulation never draw randomness while ranging over a map? (M1, specs/sim-memfs.md › R14)
<details><summary>Answer</summary>

Go randomizes map iteration order on every run. The draws from the seeded
source come out in the same sequence, but go to different files, so the same
seed gives a different disk and a failing seed cannot be replayed. Sort the
keys first (`slices.Sorted(maps.Keys(m))`). Other hidden sources of
nondeterminism: goroutine scheduling, `time.Now`, `select` with several ready
cases, `crypto/rand`; a simulator routes them all through one seeded runtime.
</details>

### 14. Why does a power loss build a new zeroed buffer instead of editing the file in place? (M1, specs/sim-memfs.md › R2)
<details><summary>Answer</summary>

A vanished page must read as zeros, but the old buffer still holds the bytes
written before the crash. Editing in place means zeroing every vanished page by
hand, and a forgotten case leaves the data there: the page looks survived and
MemFS is kinder than a real disk without anyone noticing. A buffer from `make`
is zero by default, so "vanished" needs no code and only survived pages copy
bytes in. Safe by default: the forgotten case gives the harsh outcome.
</details>

### 15. Which torn write can a whole-page fault model not produce, and why does the WAL care? (M1, specs/sim-memfs.md › D4)
<details><summary>Answer</summary>

A page torn in the middle. Disks write 512-byte sectors, so a 4 KiB page can
come back with its first sectors new and the rest old (zeros for appended
space). Most M1 frames are smaller than a page, so the common torn tail is a
frame whose `len` and first body bytes survive and whose rest is zero: a valid
`len` with a failing CRC. With whole-page outcomes a small frame survives or
vanishes whole, and that path rarely runs; the per-sector mix produces it.
</details>

### 16. Why is the order of random draws part of a simulator's format? (M1, specs/sim-memfs.md › R14)
<details><summary>Answer</summary>

Every choice comes from one seeded stream, in sequence, so the order decides
which choice gets which number. Drawing page outcomes before the size gives the
same seed a different disk: every saved failing seed stops reproducing.
Correctness does not break, because the tests assert rules and ranges, not
exact bytes. Change the order only deliberately, knowing it invalidates saved
seeds.
</details>

### 17. Why are torn sectors aligned to file offsets, not to the synced size? (M1, specs/sim-memfs.md › D4)
<details><summary>Answer</summary>

A disk tears only at physical sector boundaries (offsets that are multiples of
512) and writes each sector as one unit, old or new. With S = 5000, starting at
S would tear at 5000, 5512…, shapes no disk produces. Aligned, the sector
[4608, 5120) is one unit: its bytes before S are synced and stay (R3), and only
[5000, 5120) gets the sector's outcome. Its old version is the synced bytes plus
zeros past the old end, exactly the "zero" outcome. The assumption to state:
sector writes are atomic; a drive that garbles a whole sector would damage
synced bytes too, which R3 rules out.
</details>

### 18. How do you keep a statistical test from being flaky? (M1, specs/sim-memfs.md › tests 2 and 12)
<details><summary>Answer</summary>

Design it from expected counts: probability per sample times samples, and make
a false failure negligible. Requiring a page to be all new sectors then all zero
sectors happens in about 7/3^8 ≈ 0.1% of garbled pages, about 0.3 times over
200 seeds, so the test would fail most runs with no bug. An adjacent new-then-zero
pair happens in 1 − (8/9)^7 ≈ 56%, about 150 times, and it is the shape the WAL
cares about: one sector with the frame's start reached the disk, the next did
not. Seeded runs are deterministic, so rerunning does not resample luck.
</details>

### 19. Why does the record encoder validate and size the whole group before writing a byte? (M1, specs/record.md › E1, E2)
<details><summary>Answer</summary>

So a failure never leaves half a body behind. `bodyLen` checks every rule and
returns the exact size first; only then does `AppendGroup` grow `dst` once and
append. On an error `dst` comes back untouched, with no rollback code, and the
sequencer can reuse its buffer. Knowing the size up front also means one
allocation instead of repeated growth, and checking the size per op keeps a huge
group from overflowing `int`.
</details>

### 20. What does the third index in `b[off:off+n:off+n]` protect against? (M1, internal/record)
<details><summary>Answer</summary>

It caps the slice's capacity at its length. A decoded key is a window into one
shared buffer; without the cap, `append(op.Key, ...)` would have spare capacity
and write straight over the bytes that follow, such as the next field or the
next op's key. With the cap, `append` must copy to a new array, so callers can
never corrupt a neighbour by accident.
</details>

### 21. How can a rejection test pass for the wrong reason, and how do you catch it? (M1, specs/record.md › test 5)
<details><summary>Answer</summary>

When two checks overlap, an input meant to break one rule also breaks another,
so deleting the rule under test changes nothing. In `internal/record`, a body
with `key_len = 0` was also rejected by the pre-allocation bound (an empty-key op
is shorter than the minimum the bound assumes). A mutation test exposes it:
delete the rule and the test must fail. The fix is an input consistent in every
way except the field under test. Some cases cannot be isolated: with
`batch_count = 0` the batch bytes are always trailing bytes, so two rules catch
it; that is defence in depth, and the test should say so.
</details>

### 22. Why does the WAL check a frame's len before its CRC? (M1, specs/wal.md › F1)
<details><summary>Answer</summary>

Because the CRC can only be computed over bytes you have, and len says how many
bytes to take. A corrupt len of 4 GiB would make a reader allocate or read 4 GiB
before the CRC could reject it: a crash or an out-of-memory kill on a damaged
file. Checking `len ≤ MaxBodyLen` and `len ≤ bytes left` first is cheap and makes
the CRC check bounded. It also means a frame over the limit is bad even if its CRC
is correct, so the limit cannot be bypassed.
</details>

### 23. Why are "bad frame" and "corrupt frame" two different results? (M1, specs/wal.md › F3, F5, R5)
<details><summary>Answer</summary>

They lead to opposite actions. A bad frame (length or CRC failure) may be a torn
write: the process died mid-append, the group was never acknowledged, so after a
resync scan finds nothing valid later, recovery truncates it. A corrupt frame
passed its CRC, so it was written intact and may have been acknowledged; it fails
to decode only because of a bug or real damage, and truncating it could drop a
committed group. So recovery refuses to start. Merging both into one error would
force one policy: either losing acknowledged data or refusing to start after
every ordinary crash.
</details>

### 24. If a flipped len already changes what the CRC covers, why put len inside the CRC? (M1, specs/wal.md › F2)
<details><summary>Answer</summary>

A changed len makes the CRC cover a different span, so it fails with probability
1 − 2⁻³²: almost always, by luck. CRC-32C's guarantees (every single-bit error,
every burst up to 32 bits) hold only for bytes inside its input. With len inside,
a flipped length is caught always, not almost always. A test cannot show the
difference without hunting a 1-in-4-billion collision, which is why the
exhaustive bit-flip test passes either way and the reason is documented instead.
</details>

### 25. Why does the segment header check its CRC before its magic? (M1, specs/wal.md › H1)
<details><summary>Answer</summary>

Not for speed: it is 29 bytes read once per open. The order decides what the
error says. CRC first means any damaged byte is reported as a CRC mismatch
(damage). The field checks then run only on intact bytes, so a wrong magic, fmt,
timeline or first_lsn means "written whole but invalid": a bug or a file from
another version or program. Both are ErrCorrupt; the message tells the operator
which one to look for.
</details>

### 26. Why does segment creation Sync the file before the directory? (M1, specs/wal.md › H3)
<details><summary>Answer</summary>

So a durable name never points at content that is not durable. File first: a
crash between the two Syncs can lose the name, which leaves an empty directory,
and recovery creates a segment. Directory first: a crash can leave a durable name
whose header was never synced, a file of up to 29 bytes of anything. In Klebase
both are recoverable, because the header-only rule (R6) deletes a last segment no
longer than its header; the conventional order keeps the invariant so recovery
does not have to rely on that rule. What matters most is that both Syncs finish
before the first frame is appended.
</details>

### 27. Why may createSegment leave a half-made file behind on an error? (M1, specs/wal.md › H3, R6)
<details><summary>Answer</summary>

Because recovery has to handle it anyway: a crash in the middle of creation leaves
the same file, and no code runs to clean it up. The header-only rule (R6) removes
any last segment no longer than its header, valid header or not. Cleanup in
createSegment would add a second path (Remove, then SyncDir, each of which can
fail) that is still not enough on its own. One cleanup path, in recovery, is
exercised by every crash test.
</details>

### 28. Why does MemFS List read the current names, not the durable ones? (M1, specs/sim-memfs.md › List)
<details><summary>Answer</summary>

Because a real directory lists what is there now, synced or not, and MemFS models
the real one. After a process restart (kill -9) nothing is lost: a name created or
removed without SyncDir is still created or removed. A List of the durable names
would disagree with Open: it would show a removed name that Open cannot find, and
hide a created one that Open can, so WAL recovery would chase a missing segment or
miss a real one and create a second. Durability only matters at a power loss, and
then PowerLoss already sets the current names to what the crash left.
</details>

### 29. Why must List fail on a missing root instead of returning an empty list? (M1, specs/sim-memfs.md › List)
<details><summary>Answer</summary>

For a WAL, an empty directory means "new database": recovery creates the first
segment at LSN 1 and starts. If a lost or unmounted directory listed as empty, the
server would start cleanly with no data, and every committed group would be gone
without an error. An error stops the start-up so an operator can look. The rule is
general: never turn "I could not look" into "there is nothing there".
</details>

### 30. os.ReadDir already sorts, so why does the FS contract promise sorted names? (M1, specs/sim-memfs.md › List)
<details><summary>Answer</summary>

Callers depend on the interface, not on one implementation. MemFS keeps names in
a map, whose order Go randomizes, so without the promise recovery could see
segments in a different order on each run and a seed would no longer replay the
same way. Segment order is part of the log's meaning (fixed-width hex names, W3,
so M3 rotation reads segments by sorting names), and any later FS must keep it.
Putting it in the contract makes every implementation, and its tests, enforce it.
</details>

### 31. Why does Append advance the next LSN only after the Sync succeeds? (M1, specs/wal.md › A2, A5)
<details><summary>Answer</summary>

NextLSN must count only groups that are on disk. If it moved before the checks,
a group rejected as invalid or at the wrong LSN would still use up LSNs: the next
valid group would be written past a hole, and recovery would report the gap as
ErrCorrupt. If it moved before the Sync, NextLSN would report a failed group's
LSNs as taken, though that group's outcome is unknown. Poisoning stops every later
Append, so the visible bug is in the reject paths; moving next last keeps all
paths correct with one rule.
</details>

### 32. After a failed Sync, why does the log refuse every later Append instead of retrying? (M1, specs/wal.md › A3, A4)
<details><summary>Answer</summary>

Because a retry can succeed and persist nothing (PostgreSQL's "fsyncgate", 2018):
after a failed fsync, Linux may mark the dirty pages clean and drop the error, so
the next fsync reports success for bytes that never reached the disk. Appending
after that would acknowledge frames sitting after a hole, and a power loss would
turn them into "a valid frame after a bad one", which recovery calls corruption.
The only safe path is to stop, crash, and recover from what the disk really holds.
The failed group is "outcome unknown", never "aborted", since its bytes may have
reached the disk.
</details>

### 33. Why does recovery Sync before calling replay, when the bytes are already in the file? (M1, specs/wal.md › R8, R9)
<details><summary>Answer</summary>

"In the file" is not "on the disk". After a process restart (kill -9), bytes that
were written but never synced are still readable in the page cache. If recovery
replayed them first, MVCC would serve them and a replica could copy them; a power
loss a moment later could erase them, so the database would go back in time and
the replica would hold data the primary lost. Syncing first makes everything
recovery read durable before anything depends on it. If that Sync fails, Open
returns the error and replays nothing.
</details>

### 34. Why can a bad frame with nothing valid after it be truncated safely? (M1, specs/wal.md › R5)
<details><summary>Answer</summary>

Because only the last frame can be unacknowledged. Append writes a group only
after the previous Sync returned, and acknowledges it only after its own Sync, so
at any moment at most one frame is in flight, and it is the last one. Frames
before it were synced, and the crash model says a later write never damages
synced bytes. So a bad frame with no valid frame after it is the in-flight write,
torn by the crash, and was never acknowledged. The one exception is a bit flip in
the last synced frame, which looks the same (R10) and no log can detect.
</details>

### 35. Why does the resync scan try every byte offset instead of jumping by the bad frame's len? (M1, specs/wal.md › R5)
<details><summary>Answer</summary>

Because the bad frame's len is exactly what may be damaged. Jumping by it could
land in the middle of a body, or skip over a valid frame, and then recovery would
call real corruption a torn tail and truncate acknowledged groups. Trying every
offset depends on no damaged byte. It is affordable: a torn tail is at most one
frame (8 MiB), cheap filters (len fits, fmt byte matches) leave few candidates,
and only candidates get a CRC. A client can store values full of fake headers, so
"few" is not guaranteed. That is why each CRC is calculated from saved partial
CRCs, and not by reading the whole body again.
</details>

### 36. Why can't an old frame left in a reused disk area fool the scan? (M1, specs/wal.md › F2, H2)
<details><summary>Answer</summary>

Every frame's CRC covers its segment's random 64-bit segment_id, and each new
segment draws a new one. A frame from an older segment, a deleted file whose
blocks some filesystems can expose after a crash, or bytes copied in from
elsewhere carry a CRC computed under another id, so under this segment's id they
pass only by chance (2⁻³² per candidate). Without the id in the CRC, a stale but
intact old frame after a torn tail would look like "a valid frame after a bad
one", and recovery would refuse to start after an ordinary crash.
</details>

### 37. Why is a header-only segment deleted even when its header is valid? (M1, specs/wal.md › R6)
<details><summary>Answer</summary>

Because a valid header proves nothing about durability, and the file holds no
data. After a process restart, a header written but never synced, or a name
whose directory entry was never synced, still reads back perfectly; a later
power loss could erase it. Keeping it would mean appending to a segment that may
not exist on disk. It has no frames, so deleting it loses nothing, and creating a
fresh segment through the full creation steps (create, Sync file, Sync directory)
is always safe. One rule for every header-only file, valid or not, is also
simpler to test than deciding when one is trustworthy.
</details>

### 38. Why does recovery refuse, not delete, a header-only file with a name it cannot parse? (M1, specs/wal.md › R1)
<details><summary>Answer</summary>

Because an unrecognized name means something recovery did not create: another
program's file, an operator's copy, or a segment from a future version with a
different naming scheme. The header-only rule is safe only for files the WAL
itself was creating. Deleting a file it does not understand could destroy data,
so recovery stops with ErrCorrupt and lets an operator decide. The rule: never
delete what you do not understand.
</details>

### 39. Why does the name check run after the header-only rule, not before? (M1, specs/wal.md › R6, R7)
<details><summary>Answer</summary>

Because an unfinished creation can leave a header that is torn, zeroed or
missing, and R7 compares the name with that header. Run first, it would call an
ordinary crash during segment creation "corruption" and refuse to start; with no
readable header it could not even be evaluated. R6 first cleans up every
unfinished creation; R7 then runs only on segments with frames, whose headers
were synced before any frame was appended, so a mismatch there really is
corruption.
</details>

### 40. Why is an "outcome unknown" group present or absent after recovery, never partly there? (M1, specs/wal.md › A3, test 20)
<details><summary>Answer</summary>

Because one group is one frame, and recovery accepts a frame whole or not at
all. The CRC covers the whole frame, so a write torn anywhere, even after all
but one byte, fails it and the frame is truncated with every batch in it. A
frame that passes carries its own first_lsn, and recovery checks it follows the
previous frame, so the group can only come back at the LSNs it was given. Some
batches of a group but not others would need two frames per group, which is why
the design never splits one.
</details>

### 41. Why is a restart after a failed Sync dangerous? (M1–M3, specs/sim-memfs.md › R9, R18)
<details><summary>Answer</summary>

Because of what a failed fsync leaves on Linux: the pages can be marked clean
while their bytes never reached the disk. A restarted process then reads those
bytes from the page cache, and a plain Sync persists nothing, since the kernel
thinks they are clean. A later power loss then removes bytes that the new process
already trusted. Recovery prevents this by rewriting the last segment in place, so
the next Sync really saves it. In M1, MemFS could not model such pages and allowed
only a power loss here; since M3 it models them, and the crash loop restarts too.
</details>

### 42. Why does the crash loop fail when a path never ran, even if every assertion passed? (M1, internal/wal crash_test.go)
<details><summary>Answer</summary>

Because a randomized test proves nothing about a path it never takes, and it
passes silently when it does not take it. The first version of the loop adopted
an unsynced frame only 3 times in 200 seeds, too rarely to catch a missing
recovery Sync reliably. Counting each path (restart, power loss, torn write,
failed Sync, adopted, dropped, open error) and failing on a zero makes the
coverage itself an assertion, so a later change to the workload cannot quietly
remove it.
</details>

### 43. Is Klebase block storage? (GLOSSARY.md › Storage and durability)
<details><summary>Answer</summary>

No. It stores data in files (WAL segments and checkpoints) through a
filesystem, and its 4 KiB pages are file offsets. In production those files
should sit on block storage that honours `fsync` (local SSD, EBS), not NFS,
FUSE or object storage, which has no `fsync` at all.
</details>

---

## Storage engine: access methods

### 44. Why do length-prefixed keys break range scans? (M2, ARCHITECTURE.md › Key encoding)
<details><summary>Answer</summary>

Byte order then sorts by length first: "b" (length 1) sorts before "aa"
(length 2). Klebase uses `enc(s)`: each `0x00` becomes `0x00 0xFF`, followed
by the terminator `0x00 0x01`. Order is preserved and no key is a prefix of
another key's encoding.
</details>

### 45. Why can a reader walk an old root without any lock? (M2)
<details><summary>Answer</summary>

Nodes are immutable. A write copies the path from leaf to root and publishes
a new snapshot with one atomic pointer store. A reader loads the pointer
once and walks a tree that can never change under it; Go's GC frees old
nodes when no reader can reach them.
</details>

### 46. Why is `end_lsn` not stored? (M2)
<details><summary>Answer</summary>

Versions are stored newest first under `key ‖ ^begin_lsn`, so a version ends
where the next newer one begins. Storing `end_lsn` would mean rewriting the
old version on every update, which a copy-on-write tree makes expensive. A
read at X is one seek: the first version with `begin_lsn ≤ X`.
</details>

### 47. Why does the space tag come after the store prefix? (M2)
<details><summary>Answer</summary>

`db_id ‖ store_id ‖ space` keeps all of one store's data, primary records
and secondary index entries, in one contiguous key range. Dropping
a store is then one cut, and a scan of one store never crosses
into another.
</details>

### 48. Why is there no buffer manager? (M6, ARCHITECTURE.md › DBMS layers)
<details><summary>Answer</summary>

In Stage 1 the tree lives in memory; the disk holds only the log and
checkpoints, so there are no pages to cache. Stage 2 (M6) adds 4 KB
copy-on-write pages with a page cache (pointer-free slab, clock eviction)
and a reader registry so freed pages wait for older readers. Copy-on-write
reduces flush ordering to one rule: sync the new pages, then the meta page
that points to them; there is no per-page "log before page" rule and no
pinning of pages a writer is changing in place.
</details>

---

## Transactions and execution

### 49. Is Klebase ACID? (README.md › ACID, in short)
<details><summary>Answer</summary>

ACID per batch, with snapshot isolation. Atomic: a batch lives whole inside
one checksummed frame. Consistent: the client states rules as conditions
(`must_not_exist`, expected version). Isolated: reads see one snapshot.
Durable: acknowledged only after fsync. SDK transactions are serializable
for point reads (`Get`). One batch, and so one transaction, covers one store.
</details>

### 50. Two batches in the same group check the same key. What stops both committing? (M3)
<details><summary>Answer</summary>

The sequencer validates each batch against committed state ∪ the writes of
earlier batches in the same group (the group overlay). The second batch sees
the first one's write, its condition fails, and it gets `ABORTED`.
</details>

### 51. How could a snapshot read see half of a batch, and how is that prevented? (M3)
<details><summary>Answer</summary>

If the tree were published after each op, a reader could load a root that
has some ops of a batch and not others. mvcc applies the whole group and
publishes `{snapshot, lsn, gc_horizon}` with one atomic store, and
`applied_lsn` moves only after the whole group.
</details>

### 52. Why must GC run inside the sequencer? (M3)
<details><summary>Answer</summary>

The sequencer is the only thing that changes the tree, so GC as a budgeted
maintenance step cannot race a commit. GC is not logged, so it may never
change a read at any X ≥ the published `gc_horizon`; every replica runs it
up to the horizon it received through `SetHorizon`.
</details>

### 53. Why are store ids never reused? (M3)
<details><summary>Answer</summary>

A client may have looked up the id just before the drop. With a reused id, its
next write would land in a different, new store. With a new id, the old one
does not exist anymore, so the commit is refused. Ids come from a counter in
the catalog.
</details>

### 54. Why do SDK transactions need no Begin RPC, and what anomaly remains? (M4a)
<details><summary>Answer</summary>

Begin only fixes a `read_lsn`; reads use snapshots and writes are buffered
in the SDK. Commit sends one Batch with `unmodified_since(read_lsn)` on every
key read or written. The server keeps no transaction state, so replicas and
promotes are unaffected. Remaining anomaly: phantoms, because ranges read
with Scan are not re-validated.
</details>

### 55. Why is there no lock manager? (ARCHITECTURE.md › DBMS layers)
<details><summary>Answer</summary>

One goroutine applies every write, readers use immutable snapshots, and
conflicts are found at commit (optimistic validation). Nothing ever waits
for a lock, so there are no deadlocks; the price is that conflicting
transactions abort and retry instead of queueing.
</details>

### 56. Optimistic vs pessimistic concurrency control: why optimistic? (M3, ARCHITECTURE.md › Not built)
<details><summary>Answer</summary>

Pessimistic (two-phase locking): take a lock before reading or writing,
hold it until commit, and others wait; deadlocks are possible, so a lock
manager detects them. Optimistic: read without locks, buffer writes, and
check at commit that nothing read has changed; if it has, abort and retry.
Klebase is optimistic because one sequencer applies every write: locks held
by a slow client would stall it for everyone, and snapshots already give
readers a consistent view for free.
</details>

### 57. When does optimistic concurrency control perform badly? (M3)
<details><summary>Answer</summary>

Under high contention on the same keys. Every conflicting transaction does
its work and is then aborted, so a hot key can make long transactions retry
again and again, or even starve; pessimistic locking would queue them
instead. Mitigations: keep transactions short, retry with backoff, and turn
a read-modify-write into one conditional Batch (compare-and-set).
</details>

### 58. What is backward validation, and which kind does Klebase use? (M4a)
<details><summary>Answer</summary>

Backward validation checks a committing transaction against transactions
that already committed since it started; forward validation checks it
against transactions still running. Klebase uses backward validation:
`unmodified_since(read_lsn)` asks "did anyone commit a newer version of this
key after I read it?", and the sequencer answers from committed state plus
the group overlay. Nothing about running transactions is needed, so the
server keeps no transaction state.
</details>

### 59. What is write skew, and does Klebase prevent it? (ARCHITECTURE.md › Tier 2)
<details><summary>Answer</summary>

Two transactions read overlapping data, write different keys, and together
break a rule neither broke alone (two doctors both going off call). Plain
snapshot isolation allows it. Klebase prevents it for every key that carries a
condition; the SDK (M4a) adds one for each key read with `Get`. Ranges are not
checked (phantoms): there, every writer must also write one guard key with a
condition on it (specs/conditions.md, limits).
</details>

### 60. How does `Insert` give key uniqueness? (M4a)
<details><summary>Answer</summary>

`Insert(k, v)` is `Put` plus the condition `must_not_exist(k)`. If the key
exists the batch fails with `ABORTED`. `Put` stays an upsert. Unique field
values (one account per email) need unique indexes, after M5.
</details>

### 61. The client got "outcome unknown". What should it do now? (M3, ARCHITECTURE.md › Tier 2, Batch rules)
<details><summary>Answer</summary>

It cannot know whether the write was saved, so sending it again blindly could
apply it twice (add 10 to a balance, twice). Once the database has recovered,
it retries with `expected_version`: if the first write survived, the version
has changed and the retry is rejected. A rejection does not say who changed
the key, so a client that must know stores a unique request id in the same
batch.
</details>

---

## Query processing and transport

### 62. Why is there no query optimizer? (ARCHITECTURE.md › DBMS layers)
<details><summary>Answer</summary>

A key-value request is already a plan: a point or a range on one store's
key prefix, and the caller names any index. Query processing is decoding,
validation, and name and permission resolution; routing belongs to the
execution layer. SQL on top would be a separate layer.
</details>

### 63. Why Connect-RPC on one port, and why no built-in TLS? (M4a)
<details><summary>Answer</summary>

One port serves HTTP/1.1 and h2c (`http.Server.Protocols`, standard
library), so browsers, grpcurl and the Go SDK all work. TLS ends at a proxy
(Caddy, nginx, Envoy), which handles certificates and reload better. The
server warns whenever it listens on a non-loopback address, because it
cannot tell whether a proxy is in front of it.
</details>

### 64. What does a TLS-terminating proxy protect, and what does it leave open? (M4a)
<details><summary>Answer</summary>

It protects traffic between client and proxy. The hop from proxy to node is
plain, so it must stay on loopback or a trusted network, and the proxy can
read every token and value.
</details>

### 65. Why does `pkg/client` redirect only to addresses it was configured with? (M5+, issue 28)
<details><summary>Answer</summary>

A replica answers a write with the primary's address. If the SDK followed
any address with its bearer token, a spoofed node could harvest tokens and
the BFF would become an SSRF relay.
</details>

---

## Replication and operations

### 66. What data can be lost on failover, and why? (M5+)
<details><summary>Answer</summary>

Writes the old primary acknowledged but had not yet shipped. Replication is
asynchronous: the primary acknowledges after its own fsync, not the
replica's. Synchronous replication would remove that window at the cost of
latency and of availability when the replica is down.
</details>

### 67. Why can a dead replica take down a primary, and how is that prevented? (M5+)
<details><summary>Answer</summary>

If the primary kept WAL until every replica acknowledged it, a dead replica
would make the disk fill up. Retention is capped (`max_wal_bytes`); a
replica that falls behind gets `OUT_OF_RANGE` and re-seeds from a
checkpoint.
</details>

### 68. The primary comes back with an empty disk. Why must the replica not re-seed from it? (M5+)
<details><summary>Answer</summary>

The empty primary bootstraps a new database. If the healthy replica
re-seeded automatically it would delete the only good copy. A random
`cluster_id` in the handshake shows the histories differ; the replica stops
and waits for an operator's `--reseed` (known issue 23).
</details>

### 69. How does read-your-writes work across nodes? (M5+)
<details><summary>Answer</summary>

A write returns a token (its LSN). The SDK sends `AT_LEAST(token)` with
later reads; a replica waits, bounded, until its applied LSN reaches it,
else `DEADLINE_EXCEEDED`. After a promote, a token from another timeline is
rejected, because an LSN alone does not prove a shared history (issue 9).
</details>

### 70. What is split brain, and how does Klebase avoid it? (DEPLOYMENT.md)
<details><summary>Answer</summary>

Two nodes both accept writes with diverging histories, e.g. Kubernetes
restarts a crashed old primary after a manual promote. Defence: fencing.
Roles come from one controlled source, never the pod number; a `fenced` role
serves nothing; a node that finds a different history on its peer refuses
writes (known issue 18). Automatic failover needs consensus (Raft, M7).
</details>

### 71. Why is promote a restart, not an RPC? (ARCHITECTURE.md › Routing)
<details><summary>Answer</summary>

No token or bug can trigger it over the network, and the promoted node runs
normal startup recovery before it accepts writes, then starts a new timeline.
</details>

---

## Security

### 72. How does the replica verify a session token it never issued? (M5+)
<details><summary>Answer</summary>

The token is `user_id ‖ token_epoch ‖ expiry ‖ HMAC`, signed with a key every
node has. Any node checks the HMAC without a session table, then reads the
user's grants and `token_epoch` at its applied LSN. Revoking costs a
replicated write (`LogoutAll` bumps `token_epoch`), and a lagging replica
sees it late (known issues 10 and 26).
</details>

### 73. Why does closing a session not revoke its token? (M4b)
<details><summary>Answer</summary>

Stateless tokens cannot be revoked one at a time without a session table.
`sess.Close()` only forgets the token; it stays valid until it expires
(12 h). `LogoutAll` ends every token of the user by bumping `token_epoch`.
</details>

### 74. Why does Login time not reveal whether a user exists? (M4b)
<details><summary>Answer</summary>

Unknown users are checked against a dummy hash, so both cases spend the same
PBKDF2 time, and both get the same `UNAUTHENTICATED` message.
</details>

### 75. Why PBKDF2 at 600,000 iterations, and why not Argon2id? (M4b)
<details><summary>Answer</summary>

A slow hash makes guessing from a stolen hash expensive; 600k is OWASP's
figure for PBKDF2-SHA256. `crypto/pbkdf2` is in the Go standard library;
Argon2id would add `golang.org/x/crypto`. A cap on concurrent hashes keeps
Login from starving the node's CPU (known issue 29).
</details>

### 76. What does the BFF protect against XSS, and what can it not? (M5)
<details><summary>Answer</summary>

The Klebase token stays in the BFF; the browser holds only an `HttpOnly`,
`Secure`, `SameSite=Strict` cookie, plus a strict CSP with Trusted Types.
Injected script cannot steal the token, but it can still act inside the open
session. No design removes XSS completely.
</details>

### 77. Why are secrets in files, never in flags? (M4a)
<details><summary>Answer</summary>

Flags appear in `ps` output and shell history. Klebase reads secrets from
files named in `klebase.conf` and refuses to start if a secret file is
readable by group or others.
</details>

---

## Design trade-offs

### 78. Why a single writer? (ARCHITECTURE.md › Design decisions)
<details><summary>Answer</summary>

One goroutine orders every write: no locks in the write path, one LSN
sequence, and the same apply code for recovery and the replica. Group
commit amortises fsync, so throughput is about group size ÷ fsync latency
(batches per second), not limited by the number of writers.
</details>

### 79. Why copy-on-write instead of in-place updates? (M2)
<details><summary>Answer</summary>

Readers get immutable snapshots for free: no read locks. Time travel needs no
extra structure: versions live in the key (`key ‖ ^begin_lsn`), so the
current snapshot answers a read at any X ≥ gc_horizon; old roots are not kept. The price is copying the path on every write and
relying on GC (Stage 1) or a reader registry (Stage 2) to free old nodes.
</details>

### 80. Why users and grants inside the database? (ARCHITECTURE.md › Design decision 9)
<details><summary>Answer</summary>

They get MVCC, replication and recovery for free, and one set of rules
covers Go programs and the browser. The cost: auth state on a lagging
replica is stale, so it refuses user authentication past a lag limit.
</details>

### 81. Why can't the live WAL go to object storage? (M9, ARCHITECTURE.md › Tier 4)
<details><summary>Answer</summary>

The WAL needs small appends and `fsync` before every acknowledgement. Object
storage replaces whole objects and has no `fsync`; one Put per commit would
cost tens of milliseconds and many requests. So the live WAL stays on block
storage, and only finished segments and checkpoints are archived (M9).
</details>

### 82. What is the recovery point objective with the archive, and what sets it? (M9)
<details><summary>Answer</summary>

The recovery point objective (RPO) is how much committed data a restore can
lose. With the archive alone, it is everything since the last segment was
archived. A segment is archived only once it is finished, so the RPO is set
by how long a segment stays open: its size cap and the write rate. A
time-based rotation (close a segment after N seconds) would bound the RPO
by time. The replica, if alive, still holds the newer frames.
</details>

### 83. What does `O_DIRECT` remove, and what must the database then do itself? (M8)
<details><summary>Answer</summary>

It removes the OS page cache from the path: no double caching and no
kernel deciding when to write back. In exchange, the database must use
aligned buffers and sizes (4 KiB), keep its own cache (the Stage 2 page
cache), and order its own flushes. `O_DIRECT` alone does not make a write
durable; a flush is still needed for the drive's cache. Linux and FreeBSD
have it; macOS does not (it has `F_NOCACHE` instead).
</details>

### 84. Why does the WAL stay a file in M8? (M8)
<details><summary>Answer</summary>

The WAL is small sequential appends with an fsync per group, which the
filesystem already handles well, and its segment files, directory syncs and
crash model are tested since M1. Pages gain from skipping the page cache
because the page store caches them itself; the WAL is written once and read
back only sequentially (at recovery and by WatchWAL for replica catch-up), so
it gains little, and moving it would mean rebuilding
the most tested part of the system.
</details>

### 85. What would you build next, and why? (MILESTONES.md › Stretch)
<details><summary>Answer</summary>

The on-disk copy-on-write tree (M6), to remove the memory limit, then Raft
failover (M7) to remove manual promote and split-brain risk. M6 keeps the
engine interface, so the M2–M4b tests run unchanged; M7 changes the
sequencer and replica tests (validation moves to apply time) and needs a
third node, because a majority of two is both. Then a raw block device page
store (M8), and an object-store archive with point-in-time recovery (M9).
</details>

### 86. Why a key-value store, and not a row-based data layout? (ARCHITECTURE.md › Not built)
<details><summary>Answer</summary>

To focus on the log, MVCC and recovery, which a SQL database needs too,
instead of schemas, column types, NULLs and schema changes. The two are
layers, not opposites: a row can be stored as one pair, with the primary key
as the key and the encoded columns as the value, as CockroachDB and TiDB do.
The cost is that a value is opaque bytes: the server cannot read or update
one column, so changing one field rewrites the whole value.
</details>

### 87. Why remove empty nodes but not merge small ones? (M2, specs/btree.md › T4)
<details><summary>Answer</summary>

Removing an empty node is almost free: the parent is copied on every delete
anyway, so the copy leaves the child out. Merging must also read and copy a
neighbour and handle many more cases. The cost is that nodes with one or two
keys can stay after many deletes, which wastes some memory. If that became a
problem, I would measure it first and then add merging.
</details>

### 88. Why do the leaves have no link to the next leaf? (M2, specs/btree.md)
<details><summary>Answer</summary>

Many B+trees link the leaves for scans. With copy-on-write, copying one leaf
would force a change to the link in the leaf before it, so that leaf must be
copied too, then the one before it, and so on. Instead, the iterator keeps
its path from the root: when a leaf ends, it goes up to the parent and down
into the next child.
</details>

### 89. Why 64 entries per node? (M2, specs/btree.md › T-D1)
<details><summary>Answer</summary>

Every write copies one node per level. Bigger nodes give fewer levels but more
bytes to copy. In a small model with a million keys, 64 needed 4 levels, one
less than 32, and copied half as much as 128. On disk (M6) the page size will
decide this, not a fixed count.
</details>

### 90. How do you test a copy-on-write tree? (M2, internal/btree)
<details><summary>Answer</summary>

Random puts and deletes run on the tree and on a plain Go map, and the two must
match. After every Apply a checker verifies the order, the node sizes and that
all leaves have the same depth. Old snapshots are kept and compared again at the
end, which catches any change to a shared node. Tests also use nodes of 4
entries, so splits happen all the time.
</details>

### 91. Why does an encoded key end with `00 01`, not a single zero byte? (M2, specs/keys.md)
<details><summary>Answer</summary>

After the key comes the inverted LSN, and for small LSNs its first byte is
`FF`. A single `00` followed by `FF` would look like an escaped zero, so the
reader would think the key continues. With `00 01` the second byte belongs to
the end mark, so what follows cannot confuse it. CockroachDB uses the same
bytes.
</details>

### 92. Why does a store's range end at `FF`, not at the next store id? (M2, specs/keys.md › K-D3)
<details><summary>Answer</summary>

The next id needs a carry, and the last store has no next id. After db and
store comes the space tag, so one byte greater than every tag ends the range,
for every store in the same way. The cost is that `FF` can never become a tag:
such keys would be outside the range, and a drop would silently leave them
behind.
</details>

### 93. How is a deleted key still readable in the past? (M2, specs/mvcc.md › V4, V5)
<details><summary>Answer</summary>

A delete adds a new version, a tombstone, and leaves the older ones. A read
takes the first version at or below its LSN: a tombstone means not found, and
an older LSN still finds the old value. A scan must remember that a tombstone
decides its key; otherwise it would continue to an older version, and the
deleted key would come back.
</details>

### 94. How do you test that a group becomes visible all at once? (M2, internal/mvcc)
<details><summary>Answer</summary>

A writer applies groups that set every key to the group's last LSN, half of the
keys in each batch, while readers scan under the race detector. In every
snapshot, each value must equal the snapshot's LSN. A different value means a
reader saw half a group, or an LSN that does not match its tree. Two broken
versions of Apply prove that the test can fail.
</details>

### 95. Why does the WAL decoder need two fuzz tests? (M2, internal/wal)
<details><summary>Answer</summary>

Random bytes almost never pass a checksum, so fuzzing the frame reader rarely
reaches the decoder behind it. One test fuzzes the reader with raw bytes, and
the other gives bytes directly to the decoder, as if the checksum were right.
Both check more than panics: anything accepted must encode back to the same
bytes.
</details>

### 96. Why run 10,000 crash seeds on every push, not every night? (M2, .github/workflows/ci.yml)
<details><summary>Answer</summary>

The simulation is deterministic and the seeds are always 0 to 9,999, so a
nightly run of unchanged code repeats the same tests. All of them take a few
seconds without the race detector, so a push finds the bug that it caused.
Finding new bugs at night would need new seeds each night.
</details>

### 97. How do you simulate a disk that damages data by itself? (M2, specs/sim-memfs.md › R13)
<details><summary>Answer</summary>

`MemFS.FlipBit` changes one bit, with no crash and no error. The test chooses
the bit, so it knows what was damaged and can check the exact result. A random
flip inside `PowerLoss` would hide the place, and its extra random choices
would change what every existing seed does.
</details>

### 98. How did breaking your own code improve a test? (M2, internal/sim)
<details><summary>Answer</summary>

MemFS keeps two copies of a file: what reads see, and what is safely on disk. A
broken `FlipBit` that changed only the first copy still passed the test,
because a power loss normally rebuilds synced bytes from that copy. The copies
differ when a power loss undoes an unsynced Truncate, so a second test covers
that case: the old bytes must come back damaged.
</details>

### 99. How does Klebase handle an append, an update and a delete? (M3, ARCHITECTURE.md › Example 1)
<details><summary>Answer</summary>

All three are appends. A group of batches becomes one frame at the end of the
log, with one write and one fsync. Then the tree in memory gets a new version,
and each client gets its LSN. An update adds a version and a delete adds a
tombstone, so old data is never changed. The cost is a log that grows until
checkpoints let us delete its old segments.
</details>

### 100. How does group commit work without a timer? (M3, specs/sequencer.md › S-D1)
<details><summary>Answer</summary>

While one fsync runs, new batches wait on a channel. When it ends, the
sequencer takes everyone who is waiting into the next group. A lone write never
waits for others, and groups grow when the disk is busy. In a test, 51
concurrent writes needed only 2 fsyncs.
</details>

### 101. Why are there two errors, `ErrUnknown` and `ErrStopped`? (M3, specs/sequencer.md › S6)
<details><summary>Answer</summary>

They tell the client if it's safe to send the batch again. `ErrUnknown` means
the save failed, so the batch may be on disk: read first. `ErrStopped` means it
never reached the log: send it again after the restart.
</details>

### 102. What did simulating a failed fsync find? (M3, specs/sim-memfs.md › R18-R20)
<details><summary>Answer</summary>

After a failed fsync, Linux can call unsaved pages clean, so the next fsync
succeeds without saving them. When the simulated disk learned this, the crash
loop failed: after a restart and a power loss, the log had a hole before
acknowledged groups. Recovery now rewrites the last log file and syncs it
before new writes.
</details>

### 103. How does Klebase start after a crash when it has checkpoints? (M3, specs/node.md › N1-N4)
<details><summary>Answer</summary>

It loads the newest good checkpoint and applies only the log after it. If that
checkpoint is damaged, it uses the older one. It still reads and checks every log
file that is left, and it refuses to start if the log ends before a checkpoint,
because then saved data is missing.
</details>

### 104. How is a checkpoint written so that a crash never leaves a bad one? (M3, specs/checkpoint.md › K1)
<details><summary>Answer</summary>

Write a temporary file, Sync it, rename it to its final name, then Sync the
directory. So the final name never points to a file that is not saved. The data
comes from a frozen snapshot, so commits continue meanwhile.
</details>

### 105. When may an old log file be deleted? (M3, specs/retention.md › T1, T3)
<details><summary>Answer</summary>

When two newer checkpoints are good and the older of the two already has
everything in that file. Two, because the newest one can be damaged later. The
last log file always stays.
</details>

### 106. Which old versions does GC remove, and when? (M3, specs/gc.md)
<details><summary>Answer</summary>

For each key it keeps every version above the horizon and the newest one at or
below it; if that one is a delete, it goes too. The horizon is the newest LSN that
is at least 10 minutes old. It is saved in the log before anything is removed.
</details>

### 107. Why does GC measure age with a monotonic clock? (M3, specs/gc.md › GC5)
<details><summary>Answer</summary>

The clock on the wall can jump ahead, and GC would then remove history too early,
which nobody can repair. The monotonic clock never jumps, but it starts again with
the process, so after a restart history stays 10 more minutes. Too much history is
the safe side.
</details>

### 108. Does GC slow down commits, and how do you know? (M3, specs/gc.md › GC9, GC-D4)
<details><summary>Answer</summary>

I measured it with a real fsync and one client: p99 was 4.19 ms with GC and 4.16 ms
without (Apple M5). GC works in small steps between groups. A fixed small step fell
behind when groups were large, so the step follows the writes: 64 entries, or 4 for
each write of the last group if that is more.
</details>

### 109. How can a store with a million keys be dropped in one step? (M3, specs/catalog.md › CT-D2)
<details><summary>Answer</summary>

All keys of a store are one range of the tree. With copy-on-write, cutting out a
range copies only the nodes at its two edges, and Go frees the rest. In a prototype
it took 0.003 ms, and small steps took 434 ms. The price: the data of a dropped
store cannot be read in the past.
</details>

### 110. What stops two processes from using the same data directory? (M3, specs/node.md › N12)
<details><summary>Answer</summary>

A lock on the directory (`flock`), taken before anything is read. Without it, two
processes gave the same LSN to two writes, and the log was corrupt at the next
start. I prefer it to a file with the process id, because the system releases the
lock even after `kill -9`.
</details>

### 111. What happens when the disk is full? (M3, specs/node.md › N10, N11)
<details><summary>Answer</summary>

The write that does not fit gets "outcome unknown" and writes stop; reads continue,
and no acknowledged write is lost. Somebody must add space and restart. A checkpoint
that does not fit is removed, so the log can use its space. Klebase never deletes
more files to make space.
</details>

### 112. Why not use mmap to keep the data outside Go's heap? (ARCHITECTURE.md › Not built)
<details><summary>Answer</summary>

It moves the memory but does not make it smaller, and I would have to free it by
hand while an old snapshot may still read it. Go's GC does that safely today. A
setting, `GOGC=25`, lowered the highest heap by about 30% in my test. Data larger
than memory needs pages on disk (M6).
</details>
