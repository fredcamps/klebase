package keys

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// ErrCorrupt matches every error from ParsePrimary: the bytes are not a valid
// primary key.
var ErrCorrupt = errors.New("keys: corrupt key")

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

// Primary holds the parts of a primary key.
type Primary struct {
	DB, Store uint32
	UserKey   []byte // a copy: it does not share memory with the parsed bytes
	LSN       uint64
}

// ParsePrimary splits a key built by AppendPrimary into its parts. Any other
// input returns an error that matches ErrCorrupt.
func ParsePrimary(b []byte) (Primary, error) {
	if len(b) < PrefixLen {
		return Primary{}, fmt.Errorf("%w: %d bytes, shorter than the prefix", ErrCorrupt, len(b))
	}
	if space := b[PrefixLen-1]; space != SpacePrimary {
		return Primary{}, fmt.Errorf("%w: space %#02x is not primary", ErrCorrupt, space)
	}
	userKey, rest, err := parseEnc(b[PrefixLen:])
	if err != nil {
		return Primary{}, err
	}
	if len(rest) != 8 {
		return Primary{}, fmt.Errorf("%w: %d bytes after the user key, want 8", ErrCorrupt, len(rest))
	}
	return Primary{
		DB:      binary.BigEndian.Uint32(b),
		Store:   binary.BigEndian.Uint32(b[4:]),
		UserKey: userKey,
		LSN:     ^binary.BigEndian.Uint64(rest),
	}, nil
}

// parseEnc reverses AppendEnc: it returns the user key and the bytes after the
// end mark.
func parseEnc(b []byte) (userKey, rest []byte, err error) {
	userKey = make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != 0x00 {
			userKey = append(userKey, b[i])
			continue
		}
		i++ // the byte after 0x00 says what it means
		if i == len(b) {
			break
		}
		switch b[i] {
		case 0x01: // the end mark
			return userKey, b[i+1:], nil
		case 0xFF: // a real zero
			userKey = append(userKey, 0x00)
		default:
			return nil, nil, fmt.Errorf("%w: 0x00 followed by %#02x", ErrCorrupt, b[i])
		}
	}
	return nil, nil, fmt.Errorf("%w: no end mark", ErrCorrupt)
}
