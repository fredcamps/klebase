package sequencer_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// after moves the fake clock by d and checks the newest LSN and the horizon.
func after(t *testing.T, db *mvcc.DB, d time.Duration, lsn, horizon uint64) {
	t.Helper()
	time.Sleep(d)
	synctest.Wait()
	snap := db.Snapshot()
	defer snap.Release()
	if snap.LSN() != lsn || snap.GCHorizon() != horizon {
		t.Errorf("LSN %d, horizon %d; want %d, %d", snap.LSN(), snap.GCHorizon(), lsn, horizon)
	}
}

// GC spec test 5 (GC4, GC6): an LSN becomes the horizon 10 minutes after the tick that saw
// it, and an idle database stops writing.
func TestHorizonFollowsTheClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, db := open(t, sim.NewMemFS(1))
		time.Sleep(time.Second) // the ticks are at 10 s, 20 s, ...
		mustSubmit(t, s, put("k", "1"))
		mustSubmit(t, s, put("k", "2"))
		time.Sleep(10 * time.Second) // 11 s: the tick at 10 s saw LSN 2
		mustSubmit(t, s, put("k", "3"))

		after(t, db, 10*time.Minute-2*time.Second, 3, 0) // 10 min 9 s
		after(t, db, 2*time.Second, 4, 2)                // 10 min 11 s: SetHorizon is LSN 4
		after(t, db, 10*time.Second, 5, 3)
		after(t, db, 24*time.Hour, 5, 3)

		if lsn := mustSubmit(t, s, put("k", "6")); lsn != 6 {
			t.Errorf("LSN %d after the idle day, want 6", lsn)
		}
		after(t, db, 11*time.Minute, 7, 6)
	})
}

// GC spec test 5 (GC5): after a restart, history stays for 10 more minutes.
func TestHorizonAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		mustSubmit(t, s, put("k", "1"))
		after(t, db, 9*time.Minute, 1, 0)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, db = open(t, mem)
		after(t, db, 10*time.Minute-time.Second, 1, 0)
		after(t, db, 2*time.Second, 2, 1)
	})
}

// GC spec test 5 (GC5): a wall clock that jumps by a day, ahead or back, changes nothing.
func TestHorizonIgnoresTheWallClock(t *testing.T) {
	for _, jump := range []time.Duration{24 * time.Hour, -24 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			wall := func() time.Time {
				now := time.Now().Round(0) // without the monotonic part
				if now.Sub(start) > time.Minute {
					now = now.Add(jump)
				}
				return now
			}
			db := mvcc.New(btree.Empty())
			s, err := sequencer.Open(sim.NewMemFS(1), sim.NewSeededRand(1), wall, wal.MaxSegmentLen, keep, db)
			if err != nil {
				t.Fatal(err)
			}
			mustSubmit(t, s, put("k", "1"))
			after(t, db, 10*time.Minute+time.Second, 1, 0)
			after(t, db, 10*time.Second, 2, 1)
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

// GC spec GC7: if the horizon cannot be saved, it is not published, the sequencer stops,
// and Close returns the cause, because no client was waiting for it.
func TestFailedHorizonStopsTheSequencer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		db := mvcc.New(btree.Empty())
		s, err := sequencer.Open(mem, sim.NewSeededRand(1), time.Now, wal.MaxSegmentLen, keep, db)
		if err != nil {
			t.Fatal(err)
		}
		mustSubmit(t, s, put("k", "1"))
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		after(t, db, 11*time.Minute, 1, 0)
		if _, err := s.Submit(t.Context(), put("k", "2")); !errors.Is(err, sequencer.ErrStopped) {
			t.Errorf("submit = %v, want ErrStopped", err)
		}
		if err := s.Close(); !errors.Is(err, sim.ErrInjected) {
			t.Errorf("close = %v, want the cause", err)
		}
	})
}

// GC spec GC4: waiting clients do not delay the horizon.
func TestBusyClientsDoNotDelayTheHorizon(t *testing.T) {
	for range 20 { // select picks at random, so one round could pass by luck
		synctest.Test(t, func(t *testing.T) {
			mem := sim.NewMemFS(1)
			s, db := open(t, mem)
			mustSubmit(t, s, put("k", "1"))
			time.Sleep(11 * time.Second)
			slow := true
			mem.SetFaults(func(op sim.Op, _ int) (int, error) {
				if op == sim.OpSync && slow {
					slow = false
					time.Sleep(11 * time.Minute)
				}
				return 0, nil
			})
			go s.Submit(t.Context(), put("k", "2")) //nolint:errcheck // the LSN below shows it
			synctest.Wait()                         // it is in its Sync
			if lsn := mustSubmit(t, s, put("k", "4")); lsn != 4 {
				t.Errorf("waiting batch at LSN %d, want 4, after the horizon", lsn)
			}
			after(t, db, 0, 4, 1)
		})
	}
}
