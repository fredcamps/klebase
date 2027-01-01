package sequencer_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// answer is what one Submit returned.
type answer struct {
	lsn uint64
	err error
}

// submitDuringSync submits first, and while its Sync runs submits every batch in
// waiting. failSync, if not 0, is the number of the Sync that fails. It returns the
// answers of waiting, in order, and how many Writes and Syncs there were.
func submitDuringSync(t *testing.T, mem *sim.MemFS, s *sequencer.Sequencer, waiting []record.Batch,
	failSync int,
) (answers []answer, writes, syncs int) {
	t.Helper()
	release := make(chan struct{})
	mem.SetFaults(func(op sim.Op, _ int) (int, error) {
		if op == sim.OpWrite {
			writes++
			return 0, nil
		}
		syncs++
		if syncs == 1 {
			<-release
		}
		if syncs == failSync {
			return 0, sim.ErrInjected
		}
		return 0, nil
	})
	go func() {
		if lsn, err := s.Submit(t.Context(), put("first", "1")); lsn != 1 || err != nil {
			t.Errorf("first submit = %d, %v; want LSN 1", lsn, err)
		}
	}()
	synctest.Wait() // the first batch is in its Sync

	answers = make([]answer, len(waiting))
	for i, b := range waiting {
		go func() { answers[i].lsn, answers[i].err = s.Submit(t.Context(), b) }()
	}
	synctest.Wait() // every other batch is waiting
	close(release)
	synctest.Wait() // every Submit has returned
	return answers, writes, syncs
}

// Spec test 2 (S3): batches that wait during a Sync share the next frame and Sync.
func TestWaitingBatchesShareOneSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		var waiting []record.Batch
		for i := range 50 {
			waiting = append(waiting, put(fmt.Sprintf("key%d", i), fmt.Sprintf("value%d", i)))
		}
		answers, writes, syncs := submitDuringSync(t, mem, s, waiting, 0)
		if writes != 2 || syncs != 2 {
			t.Errorf("%d writes and %d syncs, want 2 and 2", writes, syncs)
		}
		seen := map[uint64]bool{}
		for i, a := range answers {
			if a.err != nil || a.lsn < 2 || a.lsn > 51 || seen[a.lsn] {
				t.Fatalf("batch %d = %d, %v; want its own LSN from 2 to 51", i, a.lsn, a.err)
			}
			seen[a.lsn] = true
			key := fmt.Sprintf("key%d", i)
			wantGet(t, db, key, a.lsn, fmt.Sprintf("value%d", i))
			wantGet(t, db, key, a.lsn-1, "")
		}
	})
}

// threeBig are batches of 3 MiB: two fit in one 8 MiB frame, three do not.
func threeBig() []record.Batch {
	value := strings.Repeat("x", 3<<20)
	return []record.Batch{put("a", value), put("b", value), put("c", value)}
}

// Spec test 4 (S3): a batch that does not fit in the frame starts the next group.
func TestBatchesOverTheFrameLimitAreSplit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		answers, writes, _ := submitDuringSync(t, mem, s, threeBig(), 0)
		for i, a := range answers {
			if a.err != nil {
				t.Errorf("batch %d: %v", i, a.err)
			}
		}
		if got := db.Snapshot().LSN(); got != 4 || writes != 3 {
			t.Errorf("LSN %d after %d writes, want 4 after 3", got, writes)
		}
	})
}

// Spec test 5 (S6): when a group fails, its batches are ErrUnknown, and the batch
// held for the next group is ErrStopped.
func TestFailedGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		answers, _, _ := submitDuringSync(t, mem, s, threeBig(), 2)
		unknown, stopped := 0, 0
		for _, a := range answers {
			switch {
			case errors.Is(a.err, sequencer.ErrUnknown):
				unknown++
			case errors.Is(a.err, sequencer.ErrStopped):
				stopped++
			}
		}
		if unknown != 2 || stopped != 1 {
			t.Errorf("%d unknown and %d stopped, want 2 and 1", unknown, stopped)
		}
		if got := db.Snapshot().LSN(); got != 1 {
			t.Errorf("published LSN %d, want 1", got)
		}
	})
}
