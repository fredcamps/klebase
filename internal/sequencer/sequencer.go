package sequencer

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	// ErrAborted means a condition of the batch was false, so it was not written. Read
	// again and retry.
	ErrAborted = errors.New("sequencer: aborted")
	// ErrUnknown means the batch may or may not be in the log; a restart decides.
	ErrUnknown = errors.New("sequencer: outcome unknown")
	// ErrStopped means the batch was not written: the sequencer no longer runs.
	ErrStopped = errors.New("sequencer: stopped")
)

// Sequencer is the only writer of a database. One goroutine gives each batch its
// LSN, saves it in the log and then makes it visible. Batches that wait during one
// Sync share the next one. It is safe for concurrent use.
type Sequencer struct {
	log     *wal.Log
	db      *mvcc.DB
	now     func() time.Time
	keep    time.Duration // how long history stays readable (GC spec, GC4)
	lastMs  int64         // the newest commit time in the log (spec S5)
	failure error         // why run stopped with no client to tell; read it after done
	cause   error         // why run stopped, nil after a Close; read it after done
	in      chan request  // unbuffered: a batch is accepted when run receives it
	closing chan struct{} // closed by Close
	done    chan struct{} // closed when run has returned
	close   func() error

	lastClient uint64 // the LSN of the newest client batch, or the recovered LSN
	marks      []mark // oldest first, never empty

	collecting bool        // a GC pass is running
	cursor     mvcc.Cursor // where its next step starts
	writes     int         // in the last group, 0 after a step
}

// request is one batch and where its answer goes.
type request struct {
	batch record.Batch
	conds []Condition
	size  int         // its encoded size, a little over its share of a frame
	reply chan result // has room for the answer, so run never waits for a client
}

type result struct {
	lsn uint64
	err error
}

// Open applies the groups in the log that db does not have yet, and starts the sequencer
// (spec S1). db is empty or comes from a checkpoint. If the log ends before db, or db ends
// inside a group, it returns wal.ErrCorrupt. New log segments hold at most segmentLen
// bytes. Every LSN stays readable for at least keep. The caller must Close the sequencer.
func Open(fs sim.FS, rnd sim.Rand, now func() time.Time, segmentLen int64, keep time.Duration,
	db *mvcc.DB,
) (*Sequencer, error) {
	s := &Sequencer{
		db: db, now: now, keep: keep,
		in: make(chan request), closing: make(chan struct{}), done: make(chan struct{}),
	}
	start := publishedLSN(db)
	var err error
	s.log, err = wal.Open(fs, rnd, segmentLen, start, func(g record.Group) error {
		s.lastMs = g.CommitUnixMs // also of a skipped group (spec S5)
		last := g.FirstLSN + uint64(len(g.Batches)) - 1
		if last <= start {
			return nil
		}
		if g.FirstLSN <= start {
			return fmt.Errorf("checkpoint at lsn %d is inside the group %d-%d: %w",
				start, g.FirstLSN, last, wal.ErrCorrupt)
		}
		return db.Apply(g)
	})
	if err != nil {
		return nil, fmt.Errorf("sequencer: recover: %w", err)
	}
	if end := s.log.NextLSN() - 1; end < start {
		err := fmt.Errorf("sequencer: recover: log ends at lsn %d, checkpoint is at %d: %w",
			end, start, wal.ErrCorrupt)
		return nil, errors.Join(err, s.log.Close())
	}
	s.close = sync.OnceValue(func() error {
		close(s.closing)
		<-s.done
		return errors.Join(s.failure, s.log.Close())
	})
	s.lastClient = s.log.NextLSN() - 1
	s.marks = []mark{{s.lastClient, time.Now()}}
	// The log can bring removed versions back (GC spec, GC11).
	s.collecting = db.Snapshot().GCHorizon() > 0
	go func() {
		defer close(s.done)
		s.cause = s.run()
	}()
	return s, nil
}

// Submit commits b and returns its LSN once it is durable and visible. If one of conds
// is false just before b would be written, it returns ErrAborted, and if b or conds use a
// store that does not exist then, catalog.ErrNotFound. After ErrUnknown b
// may or may not be saved; after any other error it is not. ctx can cancel only until b
// is accepted (spec S7).
func (s *Sequencer) Submit(ctx context.Context, b record.Batch, conds ...Condition) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	size, err := validate(b)
	if err != nil {
		return 0, err
	}
	if err := validateConditions(conds, publishedLSN(s.db)); err != nil {
		return 0, err
	}
	r := request{batch: b, conds: conds, size: size, reply: make(chan result, 1)}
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

// publishedLSN returns the newest LSN that readers of db can see.
func publishedLSN(db *mvcc.DB) uint64 {
	snap := db.Snapshot()
	defer snap.Release()
	return snap.LSN()
}

// validate returns the size of b as a group of its own. It returns ErrInvalid if b
// cannot be one, or sets a key twice: both ops would get the same LSN, so one would
// silently replace the other.
func validate(b record.Batch) (size int, err error) {
	// shortcut: encodes b once more just to check it, until a benchmark shows it matters.
	g := record.Group{FirstLSN: 1, Batches: []record.Batch{b}}
	body, err := record.AppendGroup(nil, g)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	seen := make(map[storeKey]bool, len(b.Ops))
	for i, op := range b.Ops {
		if op.Type == record.OpSetHorizon {
			return 0, fmt.Errorf("%w: op %d: only the sequencer moves the horizon", ErrInvalid, i)
		}
		k := storeKey{op.DBID, op.StoreID, string(op.Key)}
		if seen[k] {
			return 0, fmt.Errorf("%w: op %d sets key %q of store %d again",
				ErrInvalid, i, op.Key, op.StoreID)
		}
		seen[k] = true
	}
	return len(body), nil
}

// Close finishes the accepted batches, stops the sequencer and closes the log.
// It also returns the error if the sequencer stopped because of GC.
// Calling it again returns the same result.
func (s *Sequencer) Close() error { return s.close() }

// Wait blocks until the sequencer has stopped, and returns the failure that stopped it. It
// returns nil if Close did.
func (s *Sequencer) Wait() error {
	<-s.done
	return s.cause
}

// run is the writer goroutine. It returns what stopped it, nil for Close.
// It stops at the first failure: what the log holds is then unknown until a restart
// (spec S6).
func (s *Sequencer) run() error {
	tick := time.NewTicker(markEvery)
	defer tick.Stop()
	var held []request // accepted, but did not fit in the last group
	for {
		// GC first, so that busy clients cannot delay it: at most one step for each group.
		select {
		case <-tick.C:
			s.failure = s.moveHorizon()
		default:
		}
		if s.failure == nil && s.collecting {
			s.failure = s.collect()
		}
		if s.failure != nil {
			answer(held, 0, ErrStopped)
			return s.failure
		}
		group := held
		if len(group) == 0 && s.collecting {
			select {
			case r := <-s.in:
				group = []request{r}
			case <-s.closing:
				return nil
			default:
				continue // nobody waits: the next step
			}
		}
		if len(group) == 0 {
			select {
			case r := <-s.in:
				group = []request{r}
			case <-tick.C:
				if s.failure = s.moveHorizon(); s.failure != nil {
					return s.failure
				}
				continue
			case <-s.closing:
				return nil
			}
		}
		group, held = s.gather(group)
		group, err := s.check(group)
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrStopped, err)
			answer(group, 0, err)
			answer(held, 0, err)
			return err
		}
		if len(group) == 0 {
			continue
		}
		first, err := s.commit(group)
		if err != nil {
			answer(group, 0, err)
			answer(held, 0, ErrStopped)
			return err
		}
		s.lastClient = first + uint64(len(group)) - 1
		s.writes = 0
		for _, r := range group {
			s.writes += len(r.batch.Ops)
		}
		answer(group, first, nil)
	}
}

// gather adds every waiting batch to group, without waiting for more (spec S3). A
// batch that would pass the frame size is held for the next group.
func (s *Sequencer) gather(group []request) (full, held []request) {
	size := group[0].size
	for len(group) < math.MaxUint16 {
		select {
		case r := <-s.in:
			if size += r.size; size > record.MaxBodyLen {
				return group, []request{r}
			}
			group = append(group, r)
		default:
			return group, nil
		}
	}
	return group, nil
}

// commit saves the group with one Sync, then makes it visible (spec S4). It returns
// the LSN of the first batch; the others follow in order.
func (s *Sequencer) commit(group []request) (first uint64, err error) {
	s.lastMs = max(s.lastMs, s.now().UnixMilli())
	g := record.Group{FirstLSN: s.log.NextLSN(), CommitUnixMs: s.lastMs}
	for _, r := range group {
		g.Batches = append(g.Batches, r.batch)
	}
	if err := s.log.Append(g); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	if err := s.db.Apply(g); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrUnknown, err)
	}
	return g.FirstLSN, nil
}

// answer replies to every batch of group: err, or LSNs from first on.
func answer(group []request, first uint64, err error) {
	for i, r := range group {
		if err != nil {
			r.reply <- result{err: err}
			continue
		}
		r.reply <- result{lsn: first + uint64(i)}
	}
}
