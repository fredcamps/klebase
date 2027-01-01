package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// Node is a running database. It is safe for concurrent use.
type Node struct {
	db  *mvcc.DB
	seq *sequencer.Sequencer
}

// Open recovers the database in fsys into empty and starts it. Damaged checkpoints are
// skipped and reported to log. If the log file ends before a checkpoint, saved data is
// missing, and Open returns wal.ErrCorrupt. The caller must Close the node.
func Open(fsys sim.FS, rnd sim.Rand, empty engine.Snapshot, log *slog.Logger) (*Node, error) {
	lsns, err := checkpoint.List(fsys)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	db, err := load(fsys, lsns, empty, log)
	if err != nil {
		return nil, fmt.Errorf("node: open: %w", err)
	}
	seq, err := sequencer.Open(fsys, rnd, time.Now, db)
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

// Submit commits b and returns its LSN, as sequencer.Submit does.
func (n *Node) Submit(ctx context.Context, b record.Batch, conds ...sequencer.Condition) (uint64, error) {
	return n.seq.Submit(ctx, b, conds...)
}

// Snapshot returns the newest committed state. The caller must Release it.
func (n *Node) Snapshot() *mvcc.Snapshot { return n.db.Snapshot() }

// Close finishes the accepted commits and closes the log.
func (n *Node) Close() error { return n.seq.Close() }
