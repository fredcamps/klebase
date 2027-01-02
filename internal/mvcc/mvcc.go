package mvcc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/record"
)

var (
	// ErrBadLSN means that a group does not start at the next LSN.
	ErrBadLSN = errors.New("mvcc: group is not at the next LSN")
	// ErrNotYet means that a read asked for an LSN above the snapshot's.
	ErrNotYet = errors.New("mvcc: LSN not reached yet")
	// ErrTooOld means that a read asked for an LSN whose versions may be gone.
	ErrTooOld = errors.New("mvcc: LSN below the GC horizon")
	// ErrCorrupt means that the tree holds bytes that Apply never writes.
	ErrCorrupt = errors.New("mvcc: corrupt entry")
)

// The first byte of a stored value says if the version is live or a delete.
const (
	tagTombstone byte = 0x00
	tagLive      byte = 0x01
)

// lsnLen is the size of the version at the end of a primary key.
const lsnLen = 8

// DB holds the newest snapshot. Any number of goroutines can read it while one
// goroutine calls Apply.
type DB struct {
	current atomic.Pointer[Snapshot]
}

// Snapshot is the whole database at one LSN, with its older versions. It never
// changes.
type Snapshot struct {
	tree      engine.Snapshot
	lsn       uint64
	gcHorizon uint64 // reads below it are refused; 0 if it never moved

	second  int64    // of the newest commit, in Unix time (clock spec, I1)
	samples []Sample // for the seconds before it
}

// New returns a database at LSN 0 that stores its entries in empty.
func New(empty engine.Snapshot) *DB {
	d := &DB{}
	d.current.Store(&Snapshot{tree: empty})
	return d
}

// Snapshot returns the newest state. The caller must Release it after reading.
func (d *DB) Snapshot() *Snapshot {
	return d.current.Load()
}

// Apply writes a group from the log and publishes the result in one step. The
// group must start at the next LSN. On an error nothing is published. Only one
// goroutine at a time may call Apply, and g must not change afterwards.
func (d *DB) Apply(g record.Group) error {
	cur := d.current.Load()
	if g.FirstLSN != cur.lsn+1 || len(g.Batches) == 0 {
		return fmt.Errorf("%w: %d batches at LSN %d, want LSN %d",
			ErrBadLSN, len(g.Batches), g.FirstLSN, cur.lsn+1)
	}
	var muts []engine.Mutation
	lsn, horizon := cur.lsn, cur.gcHorizon
	for _, batch := range g.Batches {
		lsn++
		for _, op := range batch.Ops {
			switch op.Type {
			case record.OpSetHorizon:
				if op.Horizon < horizon || op.Horizon > lsn {
					return fmt.Errorf("%w: horizon %d at LSN %d, after horizon %d", ErrCorrupt, op.Horizon, lsn, horizon)
				}
				horizon = op.Horizon
				continue
			case record.OpRemoveStore: // all versions, also above the horizon (catalog spec, CT10)
				start, end := keys.StoreRange(op.DBID, op.StoreID)
				muts = append(muts, engine.Mutation{Key: start, End: end, Delete: true})
				continue
			}
			value, err := encodeValue(op)
			if err != nil {
				return err
			}
			key := keys.AppendPrimary(nil, op.DBID, op.StoreID, op.Key, lsn)
			muts = append(muts, engine.Mutation{Key: key, Value: value})
		}
	}
	second := time.UnixMilli(g.CommitUnixMs).Unix() // rounds down, also before 1970
	samples, err := cur.nextSamples(second, horizon)
	if err != nil {
		return err
	}
	tree, err := cur.tree.Apply(muts)
	if err != nil {
		return fmt.Errorf("mvcc: apply LSN %d: %w", g.FirstLSN, err)
	}
	d.current.Store(&Snapshot{tree: tree, lsn: lsn, gcHorizon: horizon, second: second, samples: samples})
	return nil
}

// LSN returns the newest LSN in the snapshot.
func (s *Snapshot) LSN() uint64 { return s.lsn }

// GCHorizon returns the oldest LSN that can be read.
func (s *Snapshot) GCHorizon() uint64 { return s.gcHorizon }

// Release says that the caller has finished reading.
func (s *Snapshot) Release() { s.tree.Release() }

// Get returns the value that userKey had at LSN x, and its version: the LSN that wrote it.
// The version is 0 if the key did not exist or was deleted. The caller must not change the
// value.
func (s *Snapshot) Get(ctx context.Context, db, store uint32, userKey []byte, x uint64) (value []byte, version uint64, err error) {
	if err := s.checkLSN(x); err != nil {
		return nil, 0, err
	}
	version, value, live, err := s.version(ctx, db, store, userKey, x)
	if !live {
		version = 0 // also for a delete, because GC can remove it at any time
	}
	return value, version, err
}

// Newest returns the LSN of the newest version of userKey, and live = false if that
// version is a delete. The LSN is 0 if the key has no version.
func (s *Snapshot) Newest(ctx context.Context, db, store uint32, userKey []byte) (lsn uint64, live bool, err error) {
	lsn, _, live, err = s.version(ctx, db, store, userKey, s.lsn)
	return lsn, live, err
}

// version returns the newest version of userKey at or below x: its LSN, and its value
// if it is live. Without one, all results are zero.
func (s *Snapshot) version(ctx context.Context, db, store uint32, userKey []byte, x uint64) (lsn uint64, value []byte, live bool, err error) {
	seek := keys.VersionSeek(db, store, userKey, x)
	it := s.tree.Seek(ctx, seek)
	if !it.Next() {
		return 0, nil, false, it.Err()
	}
	prefix := len(seek) - lsnLen
	if !bytes.HasPrefix(it.Key(), seek[:prefix]) {
		return 0, nil, false, nil // no version is old enough: this is another key
	}
	if len(it.Key()) != len(seek) {
		return 0, nil, false, fmt.Errorf("%w: key % x", ErrCorrupt, it.Key())
	}
	lsn = ^binary.BigEndian.Uint64(it.Key()[prefix:])
	value, live, err = decodeValue(it.Value())
	return lsn, value, live, err
}

// checkLSN reports whether the snapshot can answer a read at x.
func (s *Snapshot) checkLSN(x uint64) error {
	if x > s.lsn {
		return fmt.Errorf("%w: read at %d, snapshot at %d", ErrNotYet, x, s.lsn)
	}
	if x < s.gcHorizon {
		return fmt.Errorf("%w: read at %d, horizon at %d", ErrTooOld, x, s.gcHorizon)
	}
	return nil
}

// encodeValue returns the bytes stored for op: a tag, then the value of a Put.
func encodeValue(op record.Op) ([]byte, error) {
	switch op.Type {
	case record.OpPut:
		stored := make([]byte, 0, 1+len(op.Value))
		stored = append(stored, tagLive)
		return append(stored, op.Value...), nil
	case record.OpDelete:
		return []byte{tagTombstone}, nil
	default:
		return nil, fmt.Errorf("%w: op type %d", ErrCorrupt, op.Type)
	}
}

// decodeValue reverses encodeValue; ok is false for a tombstone.
func decodeValue(stored []byte) (value []byte, ok bool, err error) {
	switch {
	case len(stored) > 0 && stored[0] == tagLive:
		return stored[1:], true, nil
	case len(stored) == 1 && stored[0] == tagTombstone:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%w: value of %d bytes with a bad tag", ErrCorrupt, len(stored))
	}
}
