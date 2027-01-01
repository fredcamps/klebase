package sequencer

import (
	"fmt"
	"time"

	"github.com/fredcamps/klebase/internal/record"
)

// markEvery is the time between two looks at the horizon (GC spec, GC4).
const markEvery = 10 * time.Second

// mark says that lsn was the last client batch at the time at.
type mark struct {
	lsn uint64
	at  time.Time // from time.Now, never s.now: its age must not follow the wall clock (GC5)
}

// moveHorizon adds a mark for now. If the newest mark that is old enough is above the
// horizon, it saves and publishes that LSN as the new horizon (GC4, GC6, GC7).
func (s *Sequencer) moveHorizon() error {
	now := time.Now()
	s.marks = append(s.marks, mark{s.lastClient, now})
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
	return nil
}
