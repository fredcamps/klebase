package keys

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// PrefixLen is the size of db, store and space in bytes.
const PrefixLen = 9

// The space tag separates the kinds of keys inside one store.
const (
	SpacePrimary   byte = 0x01
	SpaceSecondary byte = 0x02 // M5+
)

// spaceEnd is greater than every space tag, so it ends a store's range. It must
// never become a tag.
const spaceEnd byte = 0xFF

// AppendEnc appends the order-preserving encoding of userKey to dst and
// returns the extended slice.
func AppendEnc(dst, userKey []byte) []byte {
	for _, c := range userKey {
		if c == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, c)
		}
	}
	return append(dst, 0x00, 0x01)
}

// AppendPrefix appends db, store and space to dst: 9 bytes, big-endian. It does
// not check space; ParsePrimary rejects unknown tags.
func AppendPrefix(dst []byte, db, store uint32, space byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, db)
	dst = binary.BigEndian.AppendUint32(dst, store)
	return append(dst, space)
}

// AppendPrimary appends the primary key of one version of userKey to dst. The
// LSN is inverted, so newer versions of a key sort first.
func AppendPrimary(dst []byte, db, store uint32, userKey []byte, lsn uint64) []byte {
	size := PrefixLen + len(userKey) + bytes.Count(userKey, []byte{0x00}) + 2 + 8
	dst = slices.Grow(dst, size) // 2 = end mark, 8 = LSN
	dst = AppendPrefix(dst, db, store, SpacePrimary)
	dst = AppendEnc(dst, userKey)
	return binary.BigEndian.AppendUint64(dst, ^lsn)
}

// StoreRange returns the range [start, end) that holds every key of one store
// and no key of any other store.
func StoreRange(db, store uint32) (start, end []byte) {
	start = binary.BigEndian.AppendUint32(nil, db)
	start = binary.BigEndian.AppendUint32(start, store)
	return start, AppendPrefix(nil, db, store, spaceEnd)
}

// VersionSeek returns the key to seek to when reading userKey at LSN x: the
// first key at or after it is the newest version of userKey with LSN <= x, if
// there is one. If not, it belongs to another key or store; the caller checks.
func VersionSeek(db, store uint32, userKey []byte, x uint64) []byte {
	return AppendPrimary(nil, db, store, userKey, x)
}

// PrimaryRange returns the range [start, end) of the primary keys of one store.
func PrimaryRange(db, store uint32) (start, end []byte) {
	return AppendPrefix(nil, db, store, SpacePrimary),
		AppendPrefix(nil, db, store, SpacePrimary+1)
}

// UserKeyRange returns the range [start, end) that holds every version of the
// user keys u with from <= u < to. An empty or nil to means no upper limit;
// otherwise, if from >= to, no key is in the range.
func UserKeyRange(db, store uint32, from, to []byte) (start, end []byte) {
	start, end = PrimaryRange(db, store)
	start = AppendEnc(start, from)
	if len(to) > 0 {
		end = AppendEnc(AppendPrefix(nil, db, store, SpacePrimary), to)
	}
	return start, end
}
