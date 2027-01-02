# Spec: internal/record, the WAL frame body (M1)

Status: done (2026-12-27) · Milestone: M1 · Source: docs/MILESTONES.md "M1" (frame format, op
types), docs/ARCHITECTURE.md Tier 4 (WAL)

## Goal

One package owns the Group, Batch and Op types and the bytes of a WAL frame body, so
the WAL, the sequencer, MVCC and the replica all agree on them, and a body that was
written intact but cannot be decoded is always reported as corruption.

## Scope

In M1:
- the Group, Batch and Op types
- encoding a Group into a body, and decoding a body into a Group
- `ErrCorrupt` (decode) and `ErrInvalidGroup` (encode)
- the format constants: the current fmt, the smallest body, the largest body

Not here: the frame prefix `len | crc32c` and the segment header (`internal/wal`);
checking that a frame's fmt equals its segment's fmt (`internal/wal`); reading `len`
and rejecting it before allocating (`internal/wal`, M1 "Done when"); fuzzing the decoder
(M2).

## Byte layout

All integers are big-endian.

```
body  = [ fmt u8 | first_lsn u64 | commit_unix_ms i64 | batch_count u16 | batches… ]
batch = [ op_count u16 | ops… ]                 batch i has LSN first_lsn + i
op    = [ type u8 | db_id u32 | store_id u32 | key_len u16 | key | value_len u32 | value ]
        Delete (type 2) has no value_len and no value
        SetHorizon (type 3, M3) is [ type u8 | db_id = 0 | store_id = 0 | horizon u64 ]
        RemoveStore (type 4, M3) is [ type u8 | db_id u32 | store_id u32 ]
```

- `fmt` = 1 in M1 (`record.Fmt`); 0 is never valid, so a zero-filled page never
  decodes.
- Op types: Put = 1, Delete = 2, SetHorizon = 3 (added in M3, gc.md), RemoveStore = 4 (added
  in M3, catalog.md). A SetHorizon is the only op of its group, and its horizon is at least 1.
  A RemoveStore is never the only op of its batch, and its db_id is not 0.
- Limits: 1 ≤ batch_count ≤ 65,535; 1 ≤ op_count ≤ 65,535; 1 ≤ key_len ≤ 65,535;
  value_len ≤ the bytes left in the body; first_lsn ≥ 1, and the last batch's LSN
  (first_lsn + batch_count − 1) must not overflow u64.
- `MinBodyLen` = 33: the smallest valid body, one batch with one Delete of a 1-byte
  key (19 header bytes + 2 for op_count + 12 for the op). `internal/wal` uses it; the
  record and wal tests use it instead of a literal.
- `MaxBodyLen` = 8 MiB (`max_frame_bytes`), a format constant, never a setting. The
  frame's `len` counts the body only.

## Types (Go names are proposals)

```go
type OpType uint8          // OpPut = 1, OpDelete = 2, OpSetHorizon = 3, OpRemoveStore = 4

type Op struct {
	Type    OpType
	DBID    uint32
	StoreID uint32
	Key     []byte
	Value   []byte          // Put only; nil for a Delete
	Horizon uint64          // SetHorizon only
}

type Batch struct{ Ops []Op }

type Group struct {
	FirstLSN     uint64
	CommitUnixMs int64
	Batches      []Batch
}
```

## Functions

- `AppendGroup(dst []byte, g Group) ([]byte, error)` appends g's body to dst. Append
  style lets the WAL reuse one buffer per group. On an error it returns dst unchanged
  and an error matching `ErrInvalidGroup`.
- `DecodeGroup(body []byte) (Group, error)` decodes one whole body. On any error it
  returns an error matching `ErrCorrupt` and the zero Group.

## Rules

- E1. The encoder rejects with `ErrInvalidGroup` everything the decoder would reject:
  no batches or no ops, more than 65,535 of either, an empty key or one over 65,535
  bytes, an unknown op type, a Delete with a non-nil Value, a SetHorizon that is not
  alone or has more than a horizon, a horizon in another op, a
  RemoveStore that is alone in its batch, in db 0, or with a key or value, FirstLSN 0,
  an LSN overflow, and a body over `MaxBodyLen`. So anything `AppendGroup` accepts,
  `DecodeGroup` decodes, and a valid encoder never writes a frame that recovery calls
  corrupt.
- E2. On an error the encoder appends nothing: dst comes back with its old length.
- D1. The decoder returns `ErrCorrupt` for: fmt ≠ 1, an unknown op type, a SetHorizon
  that is not alone or has a db_id, a store_id or horizon 0, a RemoveStore
  that is alone in its batch or has db_id 0, batch_count
  or op_count 0, key_len 0, a length (key or value) that runs past the end of the
  body, a body shorter than its fields, first_lsn 0, an LSN overflow, and trailing
  bytes after the last batch. Errors carry detail (`fmt.Errorf("...: %w",
  ErrCorrupt)`), so `errors.Is` works.
- D2. The decoder never allocates from a length it has not checked against the bytes
  left, and never panics on any input.
- D3. A decoded Group does not alias the input: the decoder copies the body once and
  points keys and values into that copy (one allocation per group), so the WAL can
  reuse its read buffer.
- D4. A Put with an empty value decodes with a Value of length 0 (it may be nil);
  equality in tests uses `bytes.Equal`. A Delete decodes with a nil Value.

## Acceptance criteria (one test each, written first)

1. Round trip: a table of valid groups (one Put; one Delete; a Put with an empty
   value; many batches and ops; a 65,535-byte key; max db_id and store_id; negative
   commit_unix_ms) encodes and decodes to an equal Group (E1).
2. Golden bytes: one fixed small group encodes to an exact byte string written in the
   test, which pins the layout and the byte order.
3. Smallest body: the smallest valid group encodes to exactly `MinBodyLen` bytes, and
   every body shorter than `MinBodyLen` is `ErrCorrupt`.
4. Every prefix of a valid body (each length from 0 to len − 1) is `ErrCorrupt`, and
   so is the body plus one trailing byte (D1).
5. Each decode rejection of D1, built by editing one field of a valid body: fmt 0 and
   2; type 0 and 255, and type 3 with the fields of a Delete; batch_count 0; op_count 0;
   key_len 0; key_len and value_len
   past the end; first_lsn 0; first_lsn = 2^64 − 1 with 2 batches.
6. Each encode rejection of E1 returns `ErrInvalidGroup`, and dst keeps its length
   and bytes (E2).
7. Size: a group whose body would be `MaxBodyLen` + 1 bytes is rejected; one of
   exactly `MaxBodyLen` bytes is accepted.
8. No alias: changing the input after decoding does not change the Group (D3).
9. No panic: flipping each single byte of a valid body to every value gives either a
   Group or `ErrCorrupt`, never a panic (D2; full fuzzing in M2).

## Decisions

- R1 (decided 2026-12-27): copy once and alias into the copy (D3). Returning slices
  into the caller's buffer would save the allocation, but the WAL reuses its read
  buffer, so decoded groups would change under their readers.
- R2 (decided 2026-12-27): append style, `AppendGroup(dst, g)`, so the sequencer
  reuses one buffer per group (the `strconv.AppendInt` idiom).
- R3 (decided 2026-12-27): first_lsn 0 and an LSN overflow are corruption at decode
  and invalid at encode; a CRC-valid frame with them can only come from a bug.
