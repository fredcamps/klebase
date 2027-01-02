package sequencer_test

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// wantEntries checks how many versions the stores of db 1 hold.
func wantEntries(t *testing.T, db *mvcc.DB, want int) {
	t.Helper()
	snap := db.Snapshot()
	defer snap.Release()
	got := 0
	it := snap.Entries(t.Context())
	for it.Next() {
		p, err := keys.ParsePrimary(it.Key())
		if err != nil {
			t.Fatal(err)
		}
		if p.DB == 1 {
			got++
		}
	}
	if it.Err() != nil || got != want {
		t.Errorf("%d versions, %v; want %d", got, it.Err(), want)
	}
}

// GC spec GC9 and GC11: a pass of several steps starts when the horizon moves. After a
// restart the log brings the old versions back, and a pass removes them again.
func TestOldVersionsAreRemoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		for i := range 600 {
			mustSubmit(t, s, put("k", strconv.Itoa(i+1)))
		}
		for i := range 300 { // more live keys than one step sees
			mustSubmit(t, s, put("live"+strconv.Itoa(i), "v"))
		}
		mustSubmit(t, s, put("gone", "x"))
		mustSubmit(t, s, del("gone"))
		after(t, db, 10*time.Minute, 902, 0)
		wantEntries(t, db, 902)
		after(t, db, 11*time.Second, 903, 902)
		wantEntries(t, db, 301)
		wantGet(t, db, "k", 902, "600")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		_, db = open(t, mem)
		after(t, db, 0, 903, 902)
		wantEntries(t, db, 301)
		wantGet(t, db, "k", 903, "600")
	})
}

// slowTree is a tree where every Seek takes a second of the fake clock, and fails if fail
// is set. A step of GC is one Seek. A commit without conditions looks only in the catalog,
// which stays fast.
type slowTree struct {
	engine.Snapshot
	fail *atomic.Bool
}

func (s slowTree) Apply(muts []engine.Mutation) (engine.Snapshot, error) {
	tree, err := s.Snapshot.Apply(muts)
	return slowTree{tree, s.fail}, err
}

func (s slowTree) Seek(ctx context.Context, key []byte) engine.Iterator {
	if bytes.HasPrefix(key, keys.AppendPrefix(nil, 0, 1, keys.SpacePrimary)) {
		return s.Snapshot.Seek(ctx, key)
	}
	time.Sleep(time.Second)
	if s.fail.Load() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		ctx = cancelled
	}
	return s.Snapshot.Seek(ctx, key)
}

// openSlow opens a sequencer on a slowTree, with 4000 versions of one key:
// 63 steps without clients.
func openSlow(t *testing.T, mem *sim.MemFS, fail *atomic.Bool) (*sequencer.Sequencer, *mvcc.DB) {
	t.Helper()
	db := mvcc.New(slowTree{withStores(t), fail})
	s, err := sequencer.Open(mem, sim.NewSeededRand(1), time.Now, wal.MaxSegmentLen, keep, db)
	if err != nil {
		t.Fatal(err)
	}
	for range 4000 {
		mustSubmit(t, s, put("k", "v"))
	}
	return s, db
}

// GC spec test 6 (GC9, GC10): with new clients all the time, each group waits for one step
// at most, the pass still ends, and the horizon does not move before that.
func TestClientsAndStepsTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := openSlow(t, mem, new(atomic.Bool))
		time.Sleep(11 * time.Second)
		mustSubmit(t, s, put("k", "new")) // LSN 4001: the next horizon after 4000
		const syncTime = 40 * time.Millisecond
		mem.SetFaults(func(op sim.Op, _ int) (int, error) {
			if op == sim.OpSync {
				time.Sleep(syncTime)
			}
			return 0, nil
		})
		time.Sleep(10*time.Minute - 2*time.Second) // 10 min 9 s: the pass starts in a second
		var clients sync.WaitGroup
		const count = 1500 // about 60 writes in each group: 16 steps of about 250
		for i := range count {
			time.Sleep(16 * time.Millisecond) // so some always arrive during a Sync
			clients.Go(func() {
				start := time.Now()
				// Key a is before k, so these versions do not make the pass longer.
				if _, err := s.Submit(t.Context(), put("a", "v")); err != nil {
					t.Errorf("submit: %v", err)
				}
				// Two Syncs for its group and the one before, and one more for the horizon.
				if d := time.Since(start); d > time.Second+3*syncTime {
					t.Errorf("a client waited %v, want one step at most", d)
				}
			})
			// In the pass, 12 s after the first client, and after it, at 24 s.
			if want, ok := map[int]uint64{count / 2: 4000, count - 1: 4001}[i]; ok {
				if got := db.Snapshot().GCHorizon(); got != want {
					t.Errorf("client %d: horizon %d, want %d", i, got, want)
				}
			}
		}
		clients.Wait()
		time.Sleep(time.Minute) // the second pass ends
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		wantEntries(t, db, 1+count)
	})
}

// GC spec test 6 (GC9): the step after a large group is larger, so the pass does not fall
// behind.
func TestStepFollowsTheWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, db := openSlow(t, sim.NewMemFS(1), new(atomic.Bool))
		after(t, db, 10*time.Minute+10500*time.Millisecond, 4001, 4000) // in the first step
		var large record.Batch
		for i := range 1000 { // before k, so they do not make the pass longer
			large.Ops = append(large.Ops, put("a"+strconv.Itoa(i), "v").Ops...)
		}
		mustSubmit(t, s, large)
		time.Sleep(1500 * time.Millisecond) // one more step
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		wantEntries(t, db, 1+1000)
	})
}

// GC spec GC12: a failed step stops the sequencer, and Close returns the cause.
func TestFailedStepStopsTheSequencer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		s, db := openSlow(t, sim.NewMemFS(1), &fail)
		fail.Store(true)
		after(t, db, 11*time.Minute, 4001, 4000)
		if _, err := s.Submit(t.Context(), put("k", "2")); !errors.Is(err, sequencer.ErrStopped) {
			t.Errorf("submit = %v, want ErrStopped", err)
		}
		if err := s.Close(); !errors.Is(err, context.Canceled) {
			t.Errorf("close = %v, want the cause", err)
		}
	})
}
