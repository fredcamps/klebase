package sequencer

import (
	"fmt"
	"time"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

const (
	markEvery = 10 * time.Second // the time between two looks at the horizon (GC spec, GC4)
	minStep   = 64               // entries in one step of a pass (GC9); about 0.03 ms
	perWrite  = 4                // or this many for each write of the group before, if more
)

// mark says that lsn was the last client batch at the time at.
type mark struct {
	lsn uint64
	at  time.Time // from time.Now, never s.now: its age must not follow the wall clock (GC5)
}

// moveHorizon adds a mark for now. If the newest mark that is old enough is above the
// horizon, it saves and publishes that LSN as the new horizon (GC4, GC6, GC7), and starts a
// pass. During a pass the horizon stays (GC10).
func (s *Sequencer) moveHorizon() error {
	now := time.Now()
	s.marks = append(s.marks, mark{s.lastClient, now})
	if s.collecting {
		return nil
	}
	var horizon uint64
	for now.Sub(s.marks[0].at) >= s.keep { // the mark of now always stays
		horizon = s.marks[0].lsn
		s.marks = s.marks[1:]
	}
	snap := s.db.Snapshot()
	defer snap.Release()
	if horizon <= snap.GCHorizon() {
		return nil
	}
	op := record.Op{Type: record.OpSetHorizon, Horizon: horizon}
	if _, err := s.commit([]request{{batch: record.Batch{Ops: []record.Op{op}}}}); err != nil {
		return fmt.Errorf("sequencer: move the horizon to %d: %w", horizon, err)
	}
	s.collecting = true
	return nil
}

// collect runs one step of the pass. It is larger after a large group, so that the pass
// does not fall behind the writes (GC9).
func (s *Sequencer) collect() error {
	next, done, err := s.db.Collect(s.cursor, max(minStep, perWrite*s.writes))
	s.writes = 0
	if err != nil {
		return fmt.Errorf("sequencer: %w", err)
	}
	s.cursor, s.collecting = next, !done
	if done {
		s.cursor = mvcc.Cursor{}
	}
	return nil
}
