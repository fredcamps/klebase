package node_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// GC spec test 2: the horizon is the same after a restart, from the log and from a
// checkpoint.
func TestHorizonSurvivesARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		l, err := wal.Open(mem, sim.NewSeededRand(1), wal.MaxSegmentLen, 0, func(record.Group) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		horizon := record.Batch{Ops: []record.Op{{Type: record.OpSetHorizon, Horizon: 2}}}
		for i, b := range []record.Batch{put("1"), put("2"), put("3"), horizon} {
			if err := l.Append(record.Group{FirstLSN: uint64(i + 1), Batches: []record.Batch{b}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}

		for _, checkpoints := range [][]uint64{nil, {4}} { // the first round writes one
			wantList(t, mem, checkpoints...)
			n, _ := start(t, mem)
			s := n.Snapshot()
			if s.LSN() != 4 || s.GCHorizon() != 2 {
				t.Errorf("LSN %d, horizon %d; want 4, 2", s.LSN(), s.GCHorizon())
			}
			if _, _, err := s.Get(t.Context(), 1, 1, []byte("k"), 1); !errors.Is(err, mvcc.ErrTooOld) {
				t.Errorf("get below the horizon = %v, want ErrTooOld", err)
			}
			s.Release()
			sleep(5 * time.Minute)
			stop(t, n)
		}
	})
}

// GC spec GC4: Open keeps 10 minutes of history.
func TestOpenKeepsTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, _, err := open(sim.NewMemFS(1))
		if err != nil {
			t.Fatal(err)
		}
		createStore(t, n, "test", 1) // LSN 1
		commit(t, n, 1)
		for _, step := range []struct {
			wait    time.Duration
			horizon uint64
		}{{10*time.Minute + time.Second, 0}, {10 * time.Second, 2}} {
			sleep(step.wait)
			if got := n.Snapshot().GCHorizon(); got != step.horizon {
				t.Errorf("horizon %d, want %d", got, step.horizon)
			}
		}
		stop(t, n)
	})
}

// Clock spec test 5 (I8): the samples are the same after a restart, from the log alone and
// from a checkpoint with a newer log.
func TestSamplesSurviveARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := start(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		for range 5 {
			commit(t, n, 2)
			sleep(1500 * time.Millisecond)
		}
		for _, checkpoints := range [][]uint64{nil, {11}} {
			wantList(t, mem, checkpoints...)
			want := n.Snapshot().Samples()
			if len(want) < 5 {
				t.Fatalf("samples %v, want 5 or more", want)
			}
			stop(t, n)
			n, _ = start(t, mem)
			if got := n.Snapshot().Samples(); !slices.Equal(got, want) {
				t.Errorf("samples %v, want %v", got, want)
			}
			sleep(5 * time.Minute) // the first round writes a checkpoint
			commit(t, n, 1)
		}
		stop(t, n)
	})
}
