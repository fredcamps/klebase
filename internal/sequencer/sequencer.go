package sequencer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

var (
	// ErrInvalid means the batch breaks a rule and was not written (spec S2).
	ErrInvalid = errors.New("sequencer: invalid batch")
	// ErrUnknown means the batch may or may not be in the log; a restart decides.
	ErrUnknown = errors.New("sequencer: outcome unknown")
	// ErrStopped means the batch was not written: the sequencer no longer runs.
	ErrStopped = errors.New("sequencer: stopped")
)

// Sequencer is the only writer of a database. One goroutine gives each batch its
// LSN, saves it in the log and then makes it visible. It is safe for concurrent use.
type Sequencer struct {
	log     *wal.Log
	db      *mvcc.DB
	now     func() time.Time
	in      chan request  // unbuffered: a batch is accepted when run receives it
	closing chan struct{} // closed by Close
	done    chan struct{} // closed when run has returned
	close   func() error
}

// request is one batch and where its answer goes.
type request struct {
	batch record.Batch
	reply chan result // has room for the answer, so run never waits for a client
}

type result struct {
	lsn uint64
	err error
}

// Open replays the log in fs into db, which must be empty, and starts the
// sequencer (spec S1). The caller must Close it.
func Open(fs sim.FS, rnd sim.Rand, now func() time.Time, db *mvcc.DB) (*Sequencer, error) {
	log, err := wal.Open(fs, rnd, db.Apply)
	if err != nil {
		return nil, fmt.Errorf("sequencer: recover: %w", err)
	}
	s := &Sequencer{
		log: log, db: db, now: now,
		in: make(chan request), closing: make(chan struct{}), done: make(chan struct{}),
	}
	s.close = sync.OnceValue(func() error {
		close(s.closing)
		<-s.done
		return s.log.Close()
	})
	go s.run()
	return s, nil
}

// Submit commits b and returns its LSN once it is durable and visible. After
// ErrUnknown b may or may not be saved; after any other error it is not. ctx can
// cancel only until b is accepted (spec S7).
func (s *Sequencer) Submit(ctx context.Context, b record.Batch) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validate(b); err != nil {
		return 0, err
	}
	r := request{batch: b, reply: make(chan result, 1)}
	select {
	case s.in <- r:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-s.done:
		return 0, ErrStopped
	}
	res := <-r.reply
	return res.lsn, res.err
}

// validate returns ErrInvalid if b could not be a group of its own, or sets a key
// twice: both ops would get the same LSN, so one would silently replace the other.
func validate(b record.Batch) error {
	// shortcut: encodes b once more just to check it, until a benchmark shows it matters.
	g := record.Group{FirstLSN: 1, Batches: []record.Batch{b}}
	if _, err := record.AppendGroup(nil, g); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	type key struct {
		db, store uint32
		user      string
	}
	seen := make(map[key]bool, len(b.Ops))
	for i, op := range b.Ops {
		k := key{op.DBID, op.StoreID, string(op.Key)}
		if seen[k] {
			return fmt.Errorf("%w: op %d sets key %q of store %d again",
				ErrInvalid, i, op.Key, op.StoreID)
		}
		seen[k] = true
	}
	return nil
}

// Close finishes the accepted batches, stops the sequencer and closes the log.
// Calling it again returns the same result.
func (s *Sequencer) Close() error { return s.close() }

// run is the writer goroutine. It stops at the first failure: what the log holds is
// then unknown until a restart (spec S6).
func (s *Sequencer) run() {
	defer close(s.done)
	for {
		select {
		case r := <-s.in:
			lsn, err := s.commit(r.batch)
			r.reply <- result{lsn, err}
			if err != nil {
				return
			}
		case <-s.closing:
			return
		}
	}
}

// commit saves b, then makes it visible (spec S4).
func (s *Sequencer) commit(b record.Batch) (uint64, error) {
	g := record.Group{
		FirstLSN:     s.log.NextLSN(),
		CommitUnixMs: s.now().UnixMilli(),
		Batches:      []record.Batch{b},
	}
	if err := s.log.Append(g); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	if err := s.db.Apply(g); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return g.FirstLSN, nil
}
