package mvcc

import (
	"bytes"
	"context"
	"fmt"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
)

// Iterator walks the keys that exist at one LSN, in key order. Next must return
// true before Key and Value are used; when it returns false, Err says if the
// scan failed.
type Iterator struct {
	entries    engine.Iterator
	end        []byte // the first tree key after the range
	x          uint64
	answered   []byte // tree key, without the LSN, of the last user key decided
	key, value []byte
	done       bool
	err        error
}

// Scan returns the keys in [from, to) as they were at LSN x. An empty to means
// no upper limit. The caller must not change the bytes it gets.
func (s *Snapshot) Scan(ctx context.Context, db, store uint32, from, to []byte, x uint64) (*Iterator, error) {
	if err := s.checkLSN(x); err != nil {
		return nil, err
	}
	start, end := keys.UserKeyRange(db, store, from, to)
	return &Iterator{entries: s.tree.Seek(ctx, start), end: end, x: x}, nil
}

// Next moves to the next key that exists at the scan's LSN.
func (it *Iterator) Next() bool {
	it.key, it.value = nil, nil
	for !it.done && it.entries.Next() {
		entry := it.entries.Key()
		if bytes.Compare(entry, it.end) >= 0 {
			break
		}
		if len(entry) == len(it.answered)+lsnLen && bytes.HasPrefix(entry, it.answered) {
			continue // an older version of a key that is already decided
		}
		parsed, err := keys.ParsePrimary(entry)
		if err != nil {
			return it.stop(fmt.Errorf("%w: %w", ErrCorrupt, err))
		}
		if parsed.LSN > it.x {
			continue // too new for this scan
		}
		it.answered = entry[:len(entry)-lsnLen]
		value, ok, err := decodeValue(it.entries.Value())
		if err != nil {
			return it.stop(err)
		}
		if ok {
			it.key, it.value = parsed.UserKey, value
			return true
		}
	}
	return it.stop(it.entries.Err())
}

// stop ends the scan for good.
func (it *Iterator) stop(err error) bool {
	if !it.done {
		it.done, it.err = true, err
	}
	return false
}

// Key returns the user key.
func (it *Iterator) Key() []byte { return it.key }

// Value returns the value that the key had at the scan's LSN.
func (it *Iterator) Value() []byte { return it.value }

// Err returns why the scan stopped early, or nil if it reached the end.
func (it *Iterator) Err() error { return it.err }
