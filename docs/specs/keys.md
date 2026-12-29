# Spec: internal/keys, order-preserving keys (M2)

Status: implemented · Milestone: M2 · Source: docs/MILESTONES.md "M2" (key encoding, space
tag, big-endian, "Done when"), docs/ARCHITECTURE.md "Key encoding"

## Goal

Turn (db, store, user key, version) into bytes whose plain byte order
(`bytes.Compare`) is the order the database needs: database, store, space, then user
key ascending, then newest version first. The tree compares bytes only, so this
package is the one place where key order is defined.

## Scope

In M2:
- `enc()`: escape a user key so byte order equals key order, with no length prefix
- the 9-byte prefix `db_id u32 ‖ store_id u32 ‖ space u8`, and the space tags
- primary keys: `prefix(0x01) ‖ enc(user_key) ‖ ^begin_lsn`, built and parsed
- the byte ranges that reads need: a whole store, its primary space, one key's
  versions at or below X, a user-key range
- `ErrCorrupt` for bytes that are not a valid key

Not here: value tags (live, tombstone: `internal/mvcc`); secondary-index keys (M5+:
tag 0x02 is recognized, but nothing builds or parses those keys yet); the catalog
and store ids (M3+).

## Byte layout

All integers are big-endian.

```
enc(s)  = s with each 0x00 → 0x00 0xFF, then the terminator 0x00 0x01
prefix  = db_id u32 ‖ store_id u32 ‖ space u8          9 bytes
          space: 0x01 primary · 0x02 secondary · any other value → ErrCorrupt
primary = prefix(0x01) ‖ enc(user_key) ‖ ^begin_lsn     ^ = all 64 bits inverted
e.g. enc("a") = 61 00 01  <  enc("ab") = 61 62 00 01  <  enc("b") = 62 00 01
```

Why the escape works: after a 0x00 in an encoded key the next byte is 0x01 (end of
key) or 0xFF (an escaped zero), so a key that ends sorts before any longer key with
the same start: `enc("a") = 61 00 01 < enc("a\x00") = 61 00 FF 00 01`. Why the
inversion: `^lsn` makes larger LSNs sort first, so the versions of one key run from
newest to oldest.

The escaping is the same as CockroachDB's `EncodeBytesAscending`. A single `00` end
mark, as in FoundationDB, would be ambiguous here, because `^begin_lsn` can start with
`FF`.

## API (Go names are proposals)

```go
const PrefixLen = 9
const (
	SpacePrimary   byte = 0x01
	SpaceSecondary byte = 0x02 // M5+
)

func AppendEnc(dst, userKey []byte) []byte
func AppendPrefix(dst []byte, db, store uint32, space byte) []byte
func AppendPrimary(dst []byte, db, store uint32, userKey []byte, lsn uint64) []byte

type Primary struct {
	DB, Store uint32
	UserKey   []byte // a new slice, never aliasing the input
	LSN       uint64 // begin_lsn
}
func ParsePrimary(b []byte) (Primary, error)

// Ranges are half-open [start, end) in byte order.
func StoreRange(db, store uint32) (start, end []byte)
func PrimaryRange(db, store uint32) (start, end []byte)
func VersionSeek(db, store uint32, userKey []byte, x uint64) []byte
func UserKeyRange(db, store uint32, from, to []byte) (start, end []byte)
```

- `ErrCorrupt` matches every error from `ParsePrimary`.

## Rules

- K1. Order: for any user keys a, b, `bytes.Compare(enc(a), enc(b)) ==
  bytes.Compare(a, b)`.
- K2. Prefix-free: for a ≠ b, `enc(a)` is never a prefix of `enc(b)`; so what follows
  enc (the version) never changes the order of two different user keys.
- K3. Primary order: keys of one store compare by user key ascending, then by LSN
  descending.
- K4. Store isolation: every key of (db, store) is inside `StoreRange(db, store)` and
  no key of any other store is, for every user key and LSN, the extreme ids (0 and
  2^32 − 1) included. Ranges of different stores never overlap.
- K5. `VersionSeek(db, store, k, x)` is `AppendPrimary(db, store, k, x)`: it is ≤
  every version of k with LSN ≤ x and > every version with LSN > x, so seeking to it
  lands on the newest version of k at or below x, if any (if none, the entry found
  belongs to another key or store; the caller checks).
- K6. `UserKeyRange(db, store, from, to)` holds exactly the versions of user keys u
  with `from ≤ u < to`; an empty or nil `to` means "to the end of the primary space".
  If `to` is not empty and `from ≥ to`, the range holds no key.
- K7. `ParsePrimary` accepts exactly what `AppendPrimary` builds: it returns
  `ErrCorrupt` for a key shorter than the prefix, a space other than 0x01 (0x02 is a
  valid tag but not a primary key; others are unknown), a 0x00 in the user key not
  followed by 0x01 or 0xFF, a missing terminator, or other than exactly 8 bytes
  after the terminator.
- K8. The encoders never fail; they accept any user key, empty included (the WAL
  already rejects empty keys).

## Acceptance criteria (one test each, written first)

1. Examples: `enc("a") < enc("ab") < enc("b")`; `enc("")`, `enc("\x00")`,
   `enc("a\x00b")` are exact byte strings; `"a" < "a\x00" < "a\x01"` holds after enc.
2. Order (K1, K2): over thousands of random pairs, biased to short keys and to the
   bytes 0x00, 0x01 and 0xFF, enc keeps `bytes.Compare` and is never a prefix of
   another key's enc.
3. Primary order (K3): random (key, lsn) pairs sort by key, then newest first; the
   same key at LSN 1 and 2^64 − 1 sorts 2^64 − 1 first.
4. Store isolation (K4): random keys of stores (0,0), (0,1), (1,0), (0, 2^32 − 1) and
   (2^32 − 1, 2^32 − 1) each fall in their own StoreRange and in no other.
5. VersionSeek (K5): for versions of k at LSNs {5, 10, 20}, seeking x = 4, 5, 9, 10,
   25 lands on none, 5, 5, 10, 20, checked against a sorted list.
6. UserKeyRange (K6): over random keys, the range holds exactly the keys in
   [from, to); empty `to` runs to the end of the store's primary space.
7. Round trip (K7): `ParsePrimary(AppendPrimary(...))` returns the same fields, and
   the user key does not alias the input.
8. Rejections (K7): each case of K7 is `ErrCorrupt`, built by editing one field of a
   valid key.
9. Every prefix of a valid primary key, and the key plus one byte, is `ErrCorrupt`.

## Decisions

- K-D1 (proposed): append-style encoders, as in `internal/record`, so callers reuse
  one buffer per key on the hot path.
- K-D2 (proposed): keys knows nothing of value tags; mvcc owns the stored value
  layout.
- K-D3 (accepted): `StoreRange` ends at `db ‖ store ‖ 0xFF`, not at the next store, so
  the last store needs no carry and `end` is never nil. `0xFF` is never a space tag.
- K-D4 (accepted): an empty `to` means no limit, like nil, because Go code confuses the
  two easily and "keys before the empty key" is never useful. A range delete must
  check for an empty `to` itself.
- K-D5 (accepted): LSN 0 is accepted here. The WAL record decoder already rejects it,
  and K7 stays simple: the parser accepts exactly what the encoder builds.
