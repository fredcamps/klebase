package sequencer

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

// Check is what a Condition expects of the newest version of its key. A delete is a
// version too.
type Check uint8

// The checks (spec C2).
const (
	UnmodifiedSince Check = iota + 1 // no version is newer than LSN
	MustNotExist                     // the key was never written, or is deleted
	ExpectedVersion                  // the key is live, and its version is LSN
)

// Condition is something a batch expects of the state before it. If it is false when
// the batch commits, Submit returns ErrAborted.
type Condition struct {
	Check         Check
	DBID, StoreID uint32
	Key           []byte
	LSN           uint64 // not used by MustNotExist
}

// holds reports whether c is true for a key whose newest version is v.
func (c Condition) holds(v version) bool {
	switch c.Check {
	case UnmodifiedSince:
		return v.lsn <= c.LSN
	case MustNotExist:
		return !v.live
	case ExpectedVersion:
		return v.live && v.lsn == c.LSN
	}
	return false
}

// version is the newest version of a key; its lsn is 0 if the key has none.
type version struct {
	lsn  uint64
	live bool
}

// storeKey names one key of one store, as a map key.
type storeKey struct {
	db, store uint32
	user      string
}

// validateConditions returns ErrInvalid for a condition that can never be right
// (spec C4). published is the newest LSN a client can have read.
func validateConditions(conds []Condition, published uint64) error {
	for i, c := range conds {
		switch {
		case c.Check < UnmodifiedSince || c.Check > ExpectedVersion:
			return fmt.Errorf("%w: condition %d: unknown check %d", ErrInvalid, i, c.Check)
		case len(c.Key) == 0 || len(c.Key) > math.MaxUint16:
			return fmt.Errorf("%w: condition %d: key of %d bytes", ErrInvalid, i, len(c.Key))
		case c.Check == UnmodifiedSince && c.LSN > published:
			return fmt.Errorf("%w: condition %d: LSN %d is in the future, newest is %d",
				ErrInvalid, i, c.LSN, published)
		}
	}
	return nil
}

// check answers ErrAborted to every batch of group with a false condition and returns
// the others (spec C1, C3). Each batch sees the ones accepted before it. UnmodifiedSince
// below the GC horizon gets mvcc.ErrTooOld: a newer delete may be gone (GC spec, GC13).
// After an error, rest holds every batch without an answer.
func (s *Sequencer) check(group []request) (rest []request, err error) {
	if !slices.ContainsFunc(group, func(r request) bool { return len(r.conds) > 0 }) {
		return group, nil
	}
	snap := s.db.Snapshot()
	defer snap.Release()
	overlay := make(map[storeKey]version) // the writes accepted so far in this group
	lsn := snap.LSN()
	for i, r := range group {
		old := slices.IndexFunc(r.conds, func(c Condition) bool {
			return c.Check == UnmodifiedSince && c.LSN < snap.GCHorizon()
		})
		if old >= 0 {
			r.reply <- result{err: fmt.Errorf("sequencer: condition %d: %w: LSN %d, horizon %d",
				old, mvcc.ErrTooOld, r.conds[old].LSN, snap.GCHorizon())}
			continue
		}
		failed, err := firstFalse(r.conds, snap, overlay)
		if err != nil {
			return append(rest, group[i:]...), err
		}
		if failed >= 0 {
			r.reply <- result{err: fmt.Errorf("%w: condition %d is false", ErrAborted, failed)}
			continue
		}
		rest = append(rest, r)
		lsn++
		for _, op := range r.batch.Ops {
			overlay[storeKey{op.DBID, op.StoreID, string(op.Key)}] = version{lsn, op.Type == record.OpPut}
		}
	}
	return rest, nil
}

// firstFalse returns the index of the first false condition, or -1.
func firstFalse(conds []Condition, snap *mvcc.Snapshot, overlay map[storeKey]version) (int, error) {
	for i, c := range conds {
		v, ok := overlay[storeKey{c.DBID, c.StoreID, string(c.Key)}]
		if !ok {
			var err error
			v.lsn, v.live, err = snap.Newest(context.Background(), c.DBID, c.StoreID, c.Key)
			if err != nil {
				return 0, fmt.Errorf("check condition %d: %w", i, err)
			}
		}
		if !c.holds(v) {
			return i, nil
		}
	}
	return -1, nil
}
