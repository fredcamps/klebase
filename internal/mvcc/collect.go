package mvcc

import (
	"bytes"
	"context"
	"fmt"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
)

// Cursor is the position of a GC pass between two calls of Collect. The zero Cursor
// starts a pass.
type Cursor struct {
	next []byte // the first tree key not looked at yet
	// kept is a key without its LSN: its newest version at or below the horizon was seen,
	// so every later version of it goes.
	kept []byte
	// tombstone is that version if it is a delete. It goes after all the others, or an
	// older value would come back (spec GC2).
	tombstone []byte
}

// Collect looks at up to limit tree entries from cur on, removes the versions that no
// read at or above the horizon can see, and publishes the result (GC spec, GC1-GC3). It
// returns the cursor for the next call, and done after the last entry. On an error nothing
// is published. Like Apply, only the one writer goroutine may call it.
func (d *DB) Collect(cur Cursor, limit int) (next Cursor, done bool, err error) {
	s := d.current.Load()
	var muts []engine.Mutation
	endKey := func() {
		if cur.tombstone != nil {
			muts = append(muts, engine.Mutation{Key: cur.tombstone, Delete: true})
		}
		cur.kept, cur.tombstone = nil, nil
	}
	it := s.tree.Seek(context.Background(), cur.next)
	for range limit {
		if !it.Next() {
			if err := it.Err(); err != nil {
				return Cursor{}, false, fmt.Errorf("mvcc: collect: %w", err)
			}
			endKey()
			done = true
			break
		}
		key := it.Key()
		p, err := keys.ParsePrimary(key)
		if err != nil {
			return Cursor{}, false, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		_, live, err := decodeValue(it.Value())
		if err != nil {
			return Cursor{}, false, err
		}
		cur.next = append(bytes.Clone(key), 0) // the smallest key after this one

		userKey := key[:len(key)-lsnLen]
		if bytes.Equal(userKey, cur.kept) {
			muts = append(muts, engine.Mutation{Key: key, Delete: true})
			continue
		}
		endKey()
		if p.LSN <= s.gcHorizon {
			cur.kept = userKey
			if !live {
				cur.tombstone = key
			}
		}
	}
	if len(muts) > 0 {
		tree, err := s.tree.Apply(muts)
		if err != nil {
			return Cursor{}, false, fmt.Errorf("mvcc: collect: %w", err)
		}
		d.current.Store(&Snapshot{tree: tree, lsn: s.lsn, gcHorizon: s.gcHorizon})
	}
	return cur, done, nil
}
