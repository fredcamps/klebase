package sequencer

import (
	"context"
	"fmt"
	"math"

	"github.com/fredcamps/klebase/internal/catalog"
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
	MustExist                        // the key is live
)

// Condition is something a batch expects of the state before it. If it is false when
// the batch commits, Submit returns ErrAborted.
type Condition struct {
	Check         Check
	DBID, StoreID uint32
	Key           []byte
	LSN           uint64 // not used by MustNotExist and MustExist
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
	case MustExist:
		return v.live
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
		case c.Check < UnmodifiedSince || c.Check > MustExist:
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

// state is what the next batch of a group sees: a snapshot, and over it the writes accepted
// so far in the group.
type state struct {
	snap  *mvcc.Snapshot
	known map[storeKey]version // those writes, and every key that was looked up
}

// newest returns the newest version of a key.
func (s state) newest(db, store uint32, key []byte) (version, error) {
	k := storeKey{db, store, string(key)}
	v, ok := s.known[k]
	if !ok {
		var err error
		v.lsn, v.live, err = s.snap.Newest(context.Background(), db, store, key)
		if err != nil {
			return version{}, err
		}
		s.known[k] = v
	}
	return v, nil
}

// check answers every batch of group that must not commit, and returns the others (spec C1,
// C3). Each batch sees the ones accepted before it. After an error, rest holds every batch
// without an answer.
func (s *Sequencer) check(group []request) (rest []request, err error) {
	snap := s.db.Snapshot()
	defer snap.Release()
	st := state{snap, make(map[storeKey]version)}
	lsn := snap.LSN()
	for i, r := range group {
		refusal, err := st.refuse(r)
		if err != nil {
			return append(rest, group[i:]...), err
		}
		if refusal != nil {
			r.reply <- result{err: refusal}
			continue
		}
		rest = append(rest, r)
		lsn++
		for _, op := range r.batch.Ops {
			st.known[storeKey{op.DBID, op.StoreID, string(op.Key)}] = version{lsn, op.Type == record.OpPut}
		}
	}
	return rest, nil
}

// refuse returns why r must not commit, or nil. err means that the state cannot be read.
func (s state) refuse(r request) (refusal, err error) {
	for _, op := range r.batch.Ops {
		if op.Type == record.OpRemoveStore {
			continue // the conditions of the drop guard it, so that the node can retry
		}
		if _, refusal, err := s.created(op.DBID, op.StoreID); refusal != nil || err != nil {
			return refusal, err
		}
	}
	for i, c := range r.conds {
		created, refusal, err := s.created(c.DBID, c.StoreID)
		if refusal != nil || err != nil {
			return refusal, err
		}
		if c.Check == UnmodifiedSince && c.LSN < created {
			return fmt.Errorf("%w: condition %d: LSN %d is older than the store, created at %d",
				ErrAborted, i, c.LSN, created), nil
		}
		// A newer delete may be gone (GC spec, GC13).
		if horizon := s.snap.GCHorizon(); c.Check == UnmodifiedSince && c.LSN < horizon {
			return fmt.Errorf("sequencer: condition %d: %w: LSN %d, horizon %d",
				i, mvcc.ErrTooOld, c.LSN, horizon), nil
		}
		v, err := s.newest(c.DBID, c.StoreID, c.Key)
		if err != nil {
			return nil, fmt.Errorf("check condition %d: %w", i, err)
		}
		if !c.holds(v) {
			return fmt.Errorf("%w: condition %d is false", ErrAborted, i), nil
		}
	}
	return nil, nil
}

// created returns the LSN that created a store. If the store does not exist, refusal is
// catalog.ErrNotFound (catalog spec, CT7). Only the stores of clients have an entry; for
// the others the LSN is 0.
func (s state) created(db, store uint32) (lsn uint64, refusal, err error) {
	if db != catalog.UserDB {
		return 0, nil, nil
	}
	v, err := s.newest(catalog.StoreEntry(store))
	if err != nil {
		return 0, nil, fmt.Errorf("look up store %d: %w", store, err)
	}
	if !v.live {
		return 0, fmt.Errorf("%w: id %d", catalog.ErrNotFound, store), nil
	}
	return v.lsn, nil, nil
}
