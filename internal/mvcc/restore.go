package mvcc

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
)

// Entries walks every version of every key, deletes too, as raw tree entries in key
// order. Restore builds the same database from them.
func (s *Snapshot) Entries(ctx context.Context) engine.Iterator {
	return s.tree.Seek(ctx, nil)
}

// Restore returns a database at the LSN of the last sample that holds entries, stored in
// empty. It keeps samples and the bytes of the entries, so they must not change afterwards.
// Samples and entries that Apply could not have written are ErrCorrupt.
func Restore(empty engine.Snapshot, gcHorizon uint64, samples []Sample, entries engine.Iterator) (*DB, error) {
	if len(samples) == 0 || samples[0].LSN < max(gcHorizon, 1) {
		return nil, fmt.Errorf("%w: %d samples, the first one below GC horizon %d", ErrCorrupt, len(samples), gcHorizon)
	}
	for i, s := range samples[1:] {
		if before := samples[i]; s.LSN <= before.LSN || s.Unix <= before.Unix {
			return nil, fmt.Errorf("%w: sample %v after %v", ErrCorrupt, s, before)
		}
	}
	closed, newest := samples[:len(samples)-1], samples[len(samples)-1]
	lsn := newest.LSN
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
	d.current.Store(&Snapshot{
		tree: tree, lsn: lsn, gcHorizon: gcHorizon, second: newest.Unix, samples: slices.Clip(closed),
	})
	return d, nil
}
