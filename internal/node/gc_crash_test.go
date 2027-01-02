package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// GC spec test 8: while the horizon moves and old versions go, random commits, checkpoints,
// faults, crashes and damaged checkpoints never lose an answered batch. After every action
// and every restart, each LSN from the horizon on reads as in the model, and each one below
// it is refused. TestCrashLoop checks the files; this loop checks only the data, because
// the horizon uses LSNs of its own.
func TestGCCrashLoop(t *testing.T) {
	stats := map[string]int{
		"horizon moved": 0, "horizon failed": 0, "horizon recovered": 0, "versions removed": 0,
		"checkpoint": 0, "older checkpoint used": 0, "unknown kept": 0, "unknown lost": 0,
	}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		synctest.Test(t, func(t *testing.T) { gcCrashLoopSeed(t, seed, stats) })
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	}
	t.Logf("%d seeds: %v", seeds, stats)
	if seeds >= minSeedsToCount {
		for path, n := range stats {
			if n == 0 {
				t.Errorf("path %q never ran", path)
			}
		}
	}
}

// gcModel is what the test knows about the data.
type gcModel struct {
	history  []record.Batch // history[i] is at LSN i+1; a SetHorizon and the new store are empty batches
	versions int            // how many versions history has
	lsn      uint64         // the newest LSN that was ever visible
	horizon  uint64         // the newest horizon that was ever visible
	samples  []mvcc.Sample  // of the newest snapshot that was ever visible
}

// add puts b at lsn. The LSNs that no client got before it belong to SetHorizons.
func (m *gcModel) add(b record.Batch, lsn uint64) {
	m.fill(lsn - 1)
	m.history = append(m.history, b)
	m.versions += len(b.Ops)
}

func (m *gcModel) fill(lsn uint64) {
	for uint64(len(m.history)) < lsn {
		m.history = append(m.history, record.Batch{})
	}
}

// check compares n with the model at the horizon, at the newest LSN and at one between.
func (m *gcModel) check(t *testing.T, n *node.Node, rng *rand.Rand, stats map[string]int) {
	t.Helper()
	synctest.Wait()
	s := n.Snapshot()
	defer s.Release()
	lsn, horizon := s.LSN(), s.GCHorizon()
	if lsn < m.lsn || horizon < m.horizon || horizon > lsn {
		t.Errorf("LSN %d, horizon %d after LSN %d, horizon %d", lsn, horizon, m.lsn, m.horizon)
		return
	}
	if horizon > m.horizon {
		stats["horizon moved"]++
	}
	wantSamplesKept(t, s, m.samples, m.horizon)
	m.lsn, m.horizon, m.samples = lsn, horizon, s.Samples()
	m.fill(lsn)
	for _, x := range []uint64{horizon, lsn, horizon + rng.Uint64N(lsn-horizon+1)} {
		wantState(t, n, m.history, x)
	}
	if horizon > 0 {
		if _, err := s.Scan(t.Context(), 1, 1, nil, nil, rng.Uint64N(horizon)); !errors.Is(err, mvcc.ErrTooOld) {
			t.Errorf("scan below horizon %d = %v, want ErrTooOld", horizon, err)
		}
	}
	left := 0
	it := s.Entries(t.Context())
	for it.Next() {
		left++
	}
	if it.Err() != nil {
		t.Error(it.Err())
	}
	if left < m.versions {
		stats["versions removed"]++
	}
}

// wantSamplesKept checks the clock samples of s against those of an earlier snapshot of the
// same database (clock spec, I8). Without new commits they are the same.
func wantSamplesKept(t *testing.T, s *mvcc.Snapshot, before []mvcc.Sample, horizon uint64) {
	t.Helper()
	got := s.Samples()
	if len(before) == 0 {
		return
	}
	newest := before[len(before)-1]
	if s.LSN() == newest.LSN && s.GCHorizon() == horizon && !slices.Equal(got, before) {
		t.Errorf("samples %v, want %v", got, before)
	}
	for _, old := range before {
		lsn, err := s.LSNAt(old.Unix)
		switch {
		case old.LSN < s.GCHorizon() && old != newest: // it may be gone
		case err != nil || lsn < old.LSN || lsn > old.LSN && old != newest:
			t.Errorf("newest LSN at second %d is %d, %v; want %d", old.Unix, lsn, err, old.LSN)
		}
	}
}

func gcCrashLoopSeed(t *testing.T, seed uint64, stats map[string]int) {
	rng := rand.New(rand.NewPCG(seed, 0x6763))
	fsys := newFaultFS(seed)
	segmentLen := 1 + rng.Int64N(6000)
	keep := time.Duration(10+rng.IntN(50)) * time.Second
	var model gcModel
	var unknown []record.Batch // the batch whose Submit returned ErrUnknown, if any
	count := 0                 // every batch sets the key count to its own number

	for range crashRounds {
		if damageNewest(t, fsys.MemFS, rng) {
			stats["older checkpoint used"]++
		}
		fsys.arm(0)
		var reports bytes.Buffer
		n, err := node.OpenLimit(fsys, sim.NewSeededRand(rng.Uint64()), btree.Empty(),
			slog.New(slog.NewTextHandler(&reports, nil)), segmentLen, keep)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		if len(unknown) > 0 { // is it there?
			s := n.Snapshot()
			value, _, err := s.Get(t.Context(), 1, 1, []byte("count"), s.LSN())
			lsn, _, err2 := s.Newest(t.Context(), 1, 1, []byte("count"))
			s.Release()
			if err := errors.Join(err, err2); err != nil {
				t.Error(err)
			}
			if string(value) == fmt.Sprint(count) {
				model.add(unknown[0], lsn)
				stats["unknown kept"]++
			} else {
				stats["unknown lost"]++
			}
			unknown = nil
		}
		if n.Snapshot().GCHorizon() > 0 {
			stats["horizon recovered"]++
		}
		if n.Snapshot().LSN() == 0 {
			createStore(t, n, "test", 1)
			model.add(record.Batch{}, 1)
			model.versions = 3 // in the catalog
		}
		model.check(t, n, rng, stats)

		horizonFailed := false
		for range rng.IntN(16) {
			if t.Failed() {
				break
			}
			fail := 0
			if rng.IntN(6) == 0 {
				fail = 1 + rng.IntN(6)
			}
			fsys.arm(fail)
			if rng.IntN(3) == 0 {
				time.Sleep([]time.Duration{10 * time.Second, 30 * time.Second, 5 * time.Minute}[rng.IntN(3)])
				model.check(t, n, rng, stats)
				continue
			}
			count++
			b := randomBatch(rng)
			b.Ops = append(b.Ops, put(fmt.Sprint(count)).Ops...)
			b.Ops[len(b.Ops)-1].Key = []byte("count")
			lsn, err := n.Submit(t.Context(), b)
			if err == nil {
				model.add(b, lsn)
				model.check(t, n, rng, stats)
				continue
			}
			if errors.Is(err, sequencer.ErrUnknown) && fsys.failed {
				unknown = []record.Batch{b}
			} else if errors.Is(err, sequencer.ErrStopped) {
				horizonFailed = true // no client got ErrUnknown, so it was not a commit
				stats["horizon failed"]++
			} else {
				t.Errorf("submit: %v", err)
			}
			model.check(t, n, rng, stats)
			break
		}
		fsys.arm(0)
		if lsns, err := checkpoint.List(fsys); err != nil || len(lsns) > 0 {
			stats["checkpoint"]++
		}
		switch rng.IntN(4) {
		case 0:
			fsys.Restart()
		case 1, 2:
			fsys.PowerLoss()
		}
		err = n.Close()
		if err != nil && !errors.Is(err, sim.ErrCrashed) && !errors.Is(err, sim.ErrInjected) ||
			horizonFailed && !errors.Is(err, sim.ErrInjected) {
			t.Errorf("close, horizon failed %v: %v", horizonFailed, err)
		}
		if t.Failed() {
			return
		}
	}
}

// damageNewest sometimes flips a bit in the newest checkpoint, if the one before it is good.
// The log still has everything after that one.
func damageNewest(t *testing.T, mem *sim.MemFS, rng *rand.Rand) bool {
	t.Helper()
	lsns, err := checkpoint.List(mem)
	if err != nil {
		t.Fatal(err)
	}
	if len(lsns) < 2 || rng.IntN(3) > 0 {
		return false
	}
	if _, err := checkpoint.Read(mem, lsns[1], btree.Empty()); err != nil {
		return false
	}
	damage(t, mem, ckptName(lsns[0]))
	return true
}
