package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// checkpointEvery is the time between two checkpoints (spec N-D3).
const checkpointEvery = 5 * time.Minute

// keepHistory is how long every LSN stays readable (GC spec, GC4).
const keepHistory = 10 * time.Minute

// A log of maxSegments segments, 1 GiB, starts a checkpoint early. They are counted every
// countEvery (retention spec, T8).
const (
	countEvery  = 10 * time.Second
	maxSegments = 16
)

// Node is a running database. It is safe for concurrent use.
type Node struct {
	db    *mvcc.DB
	seq   *sequencer.Sequencer
	close func() error
}

// Open recovers the database in fsys into empty and starts it. Damaged checkpoints are
// skipped and reported to log. So are, later, checkpoints that cannot be written, and a
// failure that stops all writes. If the log file ends before a checkpoint, saved data is
// missing, and Open returns wal.ErrCorrupt. If another node uses fsys, it returns
// sim.ErrLocked. The caller must Close the node.
func Open(fsys sim.FS, rnd sim.Rand, empty engine.Snapshot, log *slog.Logger) (*Node, error) {
	return open(fsys, rnd, empty, log, wal.MaxSegmentLen, keepHistory)
}

// open is Open with a segment size and the time to keep history.
func open(fsys sim.FS, rnd sim.Rand, empty engine.Snapshot, log *slog.Logger, segmentLen int64,
	keep time.Duration,
) (_ *Node, err error) {
	lock, err := fsys.Lock() // before anything else (spec N12)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, lock.Close())
		}
	}()
	lsns, err := checkpoint.List(fsys)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	db, err := load(fsys, lsns, empty, log)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	// Before the log opens, because it may need the space (spec N11).
	if err := checkpoint.RemoveUnfinished(fsys); err != nil {
		log.Error("unfinished checkpoint not removed", "err", err)
	}
	loaded := db.Snapshot().LSN()
	seq, err := sequencer.Open(fsys, rnd, time.Now, segmentLen, keep, db)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	n := &Node{db: db, seq: seq}
	// The name of a damaged checkpoint still says which LSN was saved (spec N4).
	if end := n.Snapshot().LSN(); len(lsns) > 0 && end < lsns[0] {
		err := fmt.Errorf("node: open: log ends at lsn %d, damaged checkpoint is at %d: %w",
			end, lsns[0], wal.ErrCorrupt)
		return nil, errors.Join(err, seq.Close())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.writeCheckpoints(ctx, fsys, loaded, log)
	}()
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		if err := seq.Wait(); err != nil {
			log.Error("sequencer stopped, writes are refused until a restart", "err", err)
		}
	}()
	n.close = sync.OnceValue(func() error {
		cancel()
		<-done
		err := seq.Close()
		<-reported
		return errors.Join(err, lock.Close())
	})
	return n, nil
}

// load returns the first good checkpoint of lsns, or an empty database if there is none.
func load(fsys sim.FS, lsns []uint64, empty engine.Snapshot, log *slog.Logger) (*mvcc.DB, error) {
	for _, lsn := range lsns {
		db, err := checkpoint.Read(fsys, lsn, empty)
		if err == nil {
			return db, nil
		}
		if !errors.Is(err, checkpoint.ErrCorrupt) {
			return nil, err // the file may be good (spec N2)
		}
		log.Error("damaged checkpoint skipped", "lsn", lsn, "err", err)
	}
	return mvcc.New(empty), nil
}

// writeCheckpoints writes a checkpoint on every tick, or earlier if the log is large, until
// ctx is cancelled. It skips it if nothing was committed since the checkpoint at last. A failed one is tried again
// on the next tick: the log still has everything (spec N6). After a good one, it removes
// the files that the one before does not need (retention spec, T1-T5).
func (n *Node) writeCheckpoints(ctx context.Context, fsys sim.FS, last uint64, log *slog.Logger) {
	saved := uint64(0) // the last checkpoint this process wrote; 0 is none
	tick := time.NewTicker(checkpointEvery)
	defer tick.Stop()
	count := time.NewTicker(countEvery)
	defer count.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-count.C:
			segments, err := wal.Segments(fsys)
			if err != nil {
				log.Error("counting log segments failed", "err", err)
			}
			if segments < maxSegments {
				continue
			}
		}
		s := n.Snapshot()
		if lsn := s.LSN(); lsn != last {
			err := checkpoint.Write(ctx, fsys, s)
			if err == nil {
				if err := cleanUp(fsys, saved); err != nil {
					log.Error("clean-up failed", "floor", saved, "err", err)
				}
				last, saved = lsn, lsn
			} else if ctx.Err() == nil {
				log.Error("checkpoint failed", "lsn", lsn, "err", err)
			}
		}
		s.Release()
	}
}

// cleanUp removes the checkpoints below floor, and the log segments that a checkpoint at
// floor does not need. Nothing is below floor 0.
func cleanUp(fsys sim.FS, floor uint64) error {
	if floor == 0 {
		return nil
	}
	if err := checkpoint.RemoveBefore(fsys, floor); err != nil {
		return err
	}
	if err := wal.RemoveBefore(fsys, floor); err != nil {
		return err
	}
	return fsys.SyncDir()
}

// Submit commits b and returns its LSN, as sequencer.Submit does. A client can use only
// catalog.UserDB and cannot remove a store; otherwise it gets sequencer.ErrInvalid (catalog
// spec, CT6).
func (n *Node) Submit(ctx context.Context, b record.Batch, conds ...sequencer.Condition) (uint64, error) {
	if slices.ContainsFunc(b.Ops, func(op record.Op) bool { return op.DBID != catalog.UserDB || op.Type == record.OpRemoveStore }) ||
		slices.ContainsFunc(conds, func(c sequencer.Condition) bool { return c.DBID != catalog.UserDB }) {
		return 0, fmt.Errorf("%w: a client can use only db 1, and cannot remove a store", sequencer.ErrInvalid)
	}
	return n.seq.Submit(ctx, b, conds...)
}

// Snapshot returns the newest committed state. The caller must Release it.
func (n *Node) Snapshot() *mvcc.Snapshot { return n.db.Snapshot() }

// Close stops a running checkpoint, finishes the accepted commits and closes the log.
// Every call returns the same result.
func (n *Node) Close() error { return n.close() }
