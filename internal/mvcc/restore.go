package mvcc

import (
	"bytes"
	"context"
	"fmt"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
)

// Entries walks every version of every key, deletes too, as raw tree entries in key
// order. Restore builds the same database from them.
func (s *Snapshot) Entries(ctx context.Context) engine.Iterator {
	return s.tree.Seek(ctx, nil)
}

// Restore returns a database at lsn that holds entries, stored in empty. It keeps the
// bytes of the entries, so they must not change afterwards. Entries that Apply could not
// have written up to lsn are ErrCorrupt.
func Restore(empty engine.Snapshot, lsn, gcHorizon uint64, entries engine.Iterator) (*DB, error) {
	if gcHorizon > lsn {
		return nil, fmt.Errorf("%w: GC horizon %d above LSN %d", ErrCorrupt, gcHorizon, lsn)
	}
	tree := empty
	var last []byte
	for entries.Next() {
		key, value := entries.Key(), entries.Value()
		if bytes.Compare(key, last) <= 0 {
			return nil, fmt.Errorf("%w: key % x after % x", ErrCorrupt, key, last)
		}
		p, err := keys.ParsePrimary(key)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if p.LSN == 0 || p.LSN > lsn {
			return nil, fmt.Errorf("%w: version %d in a database at LSN %d", ErrCorrupt, p.LSN, lsn)
		}
		if _, _, err := decodeValue(value); err != nil {
			return nil, err
		}
		// shortcut: each put copies a path of the tree, until loading is measured as slow.
		if tree, err = tree.Apply([]engine.Mutation{{Key: key, Value: value}}); err != nil {
			return nil, fmt.Errorf("mvcc: restore: %w", err)
		}
		last = key
	}
	if err := entries.Err(); err != nil {
		return nil, fmt.Errorf("mvcc: restore: %w", err)
	}
	d := &DB{}
	d.current.Store(&Snapshot{tree: tree, lsn: lsn, gcHorizon: gcHorizon})
	return d, nil
}
