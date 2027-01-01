package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

const (
	crashRounds     = 6  // rounds of open, work, crash per seed
	minSeedsToCount = 50 // below this, a path may legitimately never run
)

// seedCount returns how many seeds a randomized test runs: KLEBASE_SEEDS, or 200.
func seedCount(t *testing.T) int {
	t.Helper()
	v := os.Getenv("KLEBASE_SEEDS")
	if v == "" {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("KLEBASE_SEEDS=%q: want a positive integer", v)
	}
	return n
}

// faultFS fails one call: the failAt-th Write, Sync, Remove, Rename or SyncDir, from 1. The timer
// of the node calls it too, so it has a lock and its own random numbers.
type faultFS struct {
	*sim.MemFS
	mu     sync.Mutex
	rng    *rand.Rand
	failAt int
	failed bool
}

// arm makes the n-th call from now fail; 0 is never.
func (f *faultFS) arm(n int) {
	f.mu.Lock()
	f.failAt, f.failed = n, false
	f.mu.Unlock()
	f.SetFaults(func(_ sim.Op, size int) (int, error) { return f.call(size) })
}

// call returns an error if this call must fail, and how much of a Write is kept.
func (f *faultFS) call(size int) (keep int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAt--
	if f.failAt != 0 {
		return 0, nil
	}
	f.failed = true
	return f.rng.IntN(size + 1), sim.ErrInjected
}

func newFaultFS(seed uint64) *faultFS {
	return &faultFS{MemFS: sim.NewMemFS(seed), rng: rand.New(rand.NewPCG(seed, 1))}
}

func (f *faultFS) Remove(name string) error {
	if _, err := f.call(0); err != nil {
		return err
	}
	return f.MemFS.Remove(name)
}

func (f *faultFS) Rename(from, to string) error {
	if _, err := f.call(0); err != nil {
		return err
	}
	return f.MemFS.Rename(from, to)
}

func (f *faultFS) SyncDir() error {
	if _, err := f.call(0); err != nil {
		return err
	}
	return f.MemFS.SyncDir()
}

// Spec test 9: random commits, ticks, faults, crashes and damaged checkpoints never lose
// an answered batch, and every LSN reads as in the model.
func TestCrashLoop(t *testing.T) {
	stats := map[string]int{
		"no checkpoint": 0, "newest used": 0, "older used": 0, "all damaged": 0,
		"checkpoint written": 0, "checkpoint failed": 0, "unknown kept": 0, "unknown lost": 0,
		"closed": 0, "restart": 0, "power loss": 0,
	}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		synctest.Test(t, func(t *testing.T) { crashLoopSeed(t, seed, stats) })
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

func crashLoopSeed(t *testing.T, seed uint64, stats map[string]int) {
	rng := rand.New(rand.NewPCG(seed, 0x6e6f6465))
	fsys := newFaultFS(seed)
	var history []record.Batch   // history[i] must be at LSN i+1
	var unknown []record.Batch   // the batch whose Submit returned ErrUnknown, if any
	damaged := map[uint64]bool{} // checkpoints that had a bit flipped

	for range crashRounds {
		skipped := damageCheckpoints(t, fsys.MemFS, rng, damaged, stats)
		fsys.arm(0)
		n, reports := start(t, fsys)
		if got := bytes.Count(reports.Bytes(), []byte("\n")); got != skipped {
			t.Errorf("%d reports, want %d:\n%s", got, skipped, reports)
		}
		switch got := n.Snapshot().LSN(); {
		case got == uint64(len(history)):
			stats["unknown lost"] += len(unknown)
		case got == uint64(len(history)+len(unknown)):
			history = append(history, unknown...)
			stats["unknown kept"]++
		default:
			t.Errorf("LSN %d after recovery, want %d answered and %d unknown", got, len(history), len(unknown))
		}
		if t.Failed() {
			n.Close() //nolint:errcheck // the test has already failed
			return
		}
		unknown = nil
		last := uint64(len(history))
		wantState(t, n, history, last)
		wantState(t, n, history, rng.Uint64N(last+1))

		for range rng.IntN(8) {
			fail := 0
			if rng.IntN(4) == 0 {
				fail = 1 + rng.IntN(7) // a commit has 2 of these calls, a checkpoint 5 and a clean-up
			}
			reports.Reset() // before arm: its lock orders this before a report of the timer
			fsys.arm(fail)
			if rng.IntN(3) == 0 {
				tick(t, fsys, n, reports, stats)
				continue
			}
			b := randomBatch(rng)
			lsn, err := n.Submit(t.Context(), b)
			switch {
			case err == nil && lsn == uint64(len(history)+1) && unknown == nil:
				history = append(history, b)
			case errors.Is(err, sequencer.ErrUnknown) && fsys.failed:
				unknown = []record.Batch{b}
			case errors.Is(err, sequencer.ErrStopped) && unknown != nil:
			default:
				t.Errorf("submit = %d, %v after LSN %d", lsn, err, len(history))
			}
		}
		fsys.arm(0)

		crash := []string{"closed", "restart", "power loss", "power loss"}[rng.IntN(4)]
		stats[crash]++
		switch crash {
		case "restart":
			fsys.Restart()
		case "power loss":
			fsys.PowerLoss()
		}
		// After a crash this only ends the goroutines: every file handle is dead.
		if err := n.Close(); err != nil && !errors.Is(err, sim.ErrCrashed) {
			t.Errorf("close: %v", err)
		}
	}
}

// tick waits 5 minutes. Without a fault, the newest commit must be in a checkpoint; a
// fault must be reported once.
func tick(t *testing.T, fsys *faultFS, n *node.Node, reports *bytes.Buffer, stats map[string]int) {
	t.Helper()
	sleep(5 * time.Minute)
	if fsys.failed {
		stats["checkpoint failed"]++
		if bytes.Count(reports.Bytes(), []byte("\n")) != 1 {
			t.Errorf("reports %q after a failed checkpoint, want one", reports)
		}
		return
	}
	lsn := n.Snapshot().LSN()
	if lsn == 0 {
		return
	}
	if _, err := checkpoint.Read(fsys, lsn, btree.Empty()); err != nil || reports.Len() > 0 {
		t.Errorf("no checkpoint at LSN %d after a tick: %v, reports %q", lsn, err, reports)
	}
	stats["checkpoint written"]++
}

// damageCheckpoints flips a bit in some of the newest checkpoints. It returns how many
// Open must skip. A checkpoint that never had a flipped bit must be good.
func damageCheckpoints(t *testing.T, mem *sim.MemFS, rng *rand.Rand, damaged map[uint64]bool,
	stats map[string]int,
) (skipped int) {
	t.Helper()
	lsns, err := checkpoint.List(mem)
	if err != nil {
		t.Fatal(err)
	}
	if rng.IntN(3) == 0 {
		for _, lsn := range lsns[:rng.IntN(len(lsns)+1)] {
			f, err := mem.Open(ckptName(lsn))
			if err != nil {
				t.Fatal(err)
			}
			size, err := f.Size()
			if err := errors.Join(err, f.Close(), mem.FlipBit(ckptName(lsn), rng.Int64N(size*8))); err != nil {
				t.Fatal(err)
			}
			damaged[lsn] = true
		}
	}
	for _, lsn := range lsns {
		if _, err := checkpoint.Read(mem, lsn, btree.Empty()); err == nil {
			break
		} else if !errors.Is(err, checkpoint.ErrCorrupt) || !damaged[lsn] {
			t.Errorf("checkpoint at LSN %d, bit flipped %v: %v", lsn, damaged[lsn], err)
		}
		skipped++
	}
	switch {
	case len(lsns) == 0:
		stats["no checkpoint"]++
	case skipped == 0:
		stats["newest used"]++
	case skipped < len(lsns):
		stats["older used"]++
	default:
		stats["all damaged"]++
	}
	return skipped
}

// randomBatch returns 1-3 Puts and Deletes of different keys, out of 8 keys.
func randomBatch(rng *rand.Rand) record.Batch {
	var b record.Batch
	for _, k := range rng.Perm(8)[:1+rng.IntN(3)] {
		op := record.Op{Type: record.OpDelete, DBID: 1, StoreID: 1, Key: fmt.Appendf(nil, "key%d", k)}
		if rng.IntN(4) > 0 {
			op.Type, op.Value = record.OpPut, fmt.Appendf(nil, "%0*d", 1+rng.IntN(2000), rng.Uint32())
		}
		b.Ops = append(b.Ops, op)
	}
	return b
}

// wantState compares a scan at lsn with the first lsn batches applied to a map.
func wantState(t *testing.T, n *node.Node, history []record.Batch, lsn uint64) {
	t.Helper()
	want := map[string]string{}
	for _, b := range history[:lsn] {
		for _, op := range b.Ops {
			if op.Type == record.OpDelete {
				delete(want, string(op.Key))
			} else {
				want[string(op.Key)] = string(op.Value)
			}
		}
	}
	s := n.Snapshot()
	defer s.Release()
	it, err := s.Scan(t.Context(), 1, 1, nil, nil, lsn)
	if err != nil {
		t.Errorf("scan at %d: %v", lsn, err)
		return
	}
	got := map[string]string{}
	for it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	if err := it.Err(); err != nil || !maps.Equal(got, want) {
		t.Errorf("state at LSN %d: %d keys, %v; want %d keys", lsn, len(got), err, len(want))
	}
}
