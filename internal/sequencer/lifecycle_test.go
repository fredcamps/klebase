package sequencer_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// Spec test 6, second half (S7): once a batch is accepted, cancelling its ctx does
// not hide the real answer.
func TestCancelAfterAcceptanceStillReturnsTheLSN(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, _ := open(t, mem)
		release := make(chan struct{})
		mem.SetFaults(func(op sim.Op, _ int) (int, error) {
			if op == sim.OpSync {
				<-release
			}
			return 0, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		returned := false
		go func() {
			if lsn, err := s.Submit(ctx, put("a", "1")); lsn != 1 || err != nil {
				t.Errorf("submit = %d, %v; want LSN 1", lsn, err)
			}
			returned = true
		}()
		synctest.Wait() // the batch is in its Sync
		cancel()
		synctest.Wait()
		if returned {
			t.Error("submit returned before its batch was saved")
		}
		close(release)
		synctest.Wait()
	})
}

// Spec test 7 (S8): while clients submit, Close lets every Submit return, and each
// answered batch is there after a power loss.
func TestCloseWhileClientsSubmit(t *testing.T) {
	const clients = 8
	mem := sim.NewMemFS(1)
	s, _ := open(t, mem)
	saved := make([][]uint64, clients) // saved[c][i] is the LSN of client c's batch i
	var started, finished sync.WaitGroup
	started.Add(clients)
	for c := range clients {
		finished.Go(func() {
			for i := 0; ; i++ {
				lsn, err := s.Submit(t.Context(), put(fmt.Sprintf("%d-%d", c, i), "v"))
				if i == 0 {
					started.Done()
				}
				if err != nil {
					if !errors.Is(err, sequencer.ErrStopped) {
						t.Errorf("client %d: %v, want ErrStopped", c, err)
					}
					return
				}
				saved[c] = append(saved[c], lsn)
			}
		})
	}
	started.Wait()
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	finished.Wait()

	mem.PowerLoss()
	_, db := open(t, mem)
	total := 0
	for c, lsns := range saved {
		for i, lsn := range lsns {
			wantGet(t, db, fmt.Sprintf("%d-%d", c, i), lsn, "v")
		}
		total += len(lsns)
	}
	if got := db.Snapshot().LSN(); got != uint64(total) {
		t.Errorf("LSN %d after reopen, want %d answered batches", got, total)
	}
}

// Spec test 8 (S5): commit times never go back, even if the clock does, also across
// a reopen.
func TestCommitTimeNeverGoesBack(t *testing.T) {
	mem := sim.NewMemFS(1)
	for _, clock := range [][]int64{{100, 50}, {10, 200}} {
		now := func() time.Time { return time.UnixMilli(clock[0]) }
		s, err := sequencer.Open(mem, sim.NewSeededRand(1), now, wal.MaxSegmentLen, keep, mvcc.New(btree.Empty()))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		for ; len(clock) > 0; clock = clock[1:] {
			if _, err := s.Submit(t.Context(), put("a", "1")); err != nil {
				t.Fatalf("submit: %v", err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}

	var got []int64
	log, err := wal.Open(mem, sim.NewSeededRand(1), wal.MaxSegmentLen, 0, func(g record.Group) error {
		got = append(got, g.CommitUnixMs)
		return nil
	})
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatalf("close the log: %v", err)
	}
	if want := []int64{100, 100, 100, 200}; !slices.Equal(got, want) {
		t.Errorf("commit times %v, want %v", got, want)
	}
}
