package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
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

const (
	crashRounds     = 6   // rounds of open, work, crash per seed
	minSeedsToCount = 200 // below this, a path may legitimately never run: holes are rare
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

// Spec test 9 and retention spec test 7: random commits, ticks, faults, crashes, clean-ups
// and damaged checkpoints never lose an answered batch, and every LSN reads as in the
// model. Segments are small, so the log rotates and old ones are deleted.
func TestCrashLoop(t *testing.T) {
	stats := map[string]int{
		"no checkpoint": 0, "newest used": 0, "older used": 0, "all damaged": 0,
		"checkpoint written": 0, "checkpoint failed": 0, "early checkpoint": 0,
		"clean-up": 0, "clean-up failed": 0, "log after LSN 1": 0, "hole": 0,
		"unknown kept": 0, "unknown lost": 0, "closed": 0, "restart": 0, "power loss": 0,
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

// files is what the test knows about the files of one database.
type files struct {
	damaged  map[uint64]bool // checkpoints that had a bit flipped
	good     map[uint64]bool // saved ones without damage: no crash may lose them
	floor    uint64          // the log is complete only after this LSN
	last     uint64          // the checkpoint this process loaded or wrote last
	saved    uint64          // the one this process wrote last; 0 is none
	segments []string        // every segment there ever was, sorted
}

func crashLoopSeed(t *testing.T, seed uint64, stats map[string]int) {
	rng := rand.New(rand.NewPCG(seed, 0x6e6f6465))
	fsys := newFaultFS(seed)
	segmentLen := 1 + rng.Int64N(6000)
	var history []record.Batch // history[i] must be at LSN i+1
	var samples []mvcc.Sample  // before the last stop
	var unknown []record.Batch // the batch whose Submit returned ErrUnknown, if any
	known := files{damaged: map[uint64]bool{}, good: map[uint64]bool{}}

	for range crashRounds {
		known.damage(t, fsys.MemFS, rng)
		skipped := known.check(t, fsys.MemFS, stats)
		fsys.arm(0)
		var reports bytes.Buffer
		n, err := node.OpenLimit(fsys, sim.NewSeededRand(rng.Uint64()), btree.Empty(),
			slog.New(slog.NewTextHandler(&reports, nil)), segmentLen, forever)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		if got := bytes.Count(reports.Bytes(), []byte("\n")); got != skipped {
			t.Errorf("%d reports, want %d:\n%s", got, skipped, &reports)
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
		if len(history) == 0 {
			createStore(t, n, "test", 1)
			history = append(history, record.Batch{}) // no data at LSN 1
		}
		wantSamplesKept(t, n.Snapshot(), samples, 0)
		last := uint64(len(history))
		wantState(t, n, 1, history, last)
		wantState(t, n, 1, history, rng.Uint64N(last+1))

		for range rng.IntN(16) {
			fail := 0
			if rng.IntN(4) == 0 {
				fail = 1 + rng.IntN(12) // a commit has 2 to 5 of these calls, a tick more
			}
			reports.Reset() // before arm: its lock orders this before a report of the timer
			fsys.arm(fail)
			if rng.IntN(4) == 0 {
				known.tick(t, fsys, n, rng, &reports, stats)
				if fsys.failed && rng.IntN(2) == 0 {
					break // crash in the middle of a checkpoint or a clean-up
				}
				continue
			}
			b := randomBatch(rng)
			lsn, err := n.Submit(t.Context(), b)
			switch {
			case err == nil && lsn == uint64(len(history)+1) && unknown == nil:
				history = append(history, b)
			case errors.Is(err, sequencer.ErrUnknown) && fsys.failed:
				unknown = []record.Batch{b}
				synctest.Wait()
				if got := reports.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "sequencer stopped") {
					t.Errorf("reports %q, want that the sequencer stopped", got)
				}
			case errors.Is(err, sequencer.ErrStopped) && unknown != nil:
			default:
				t.Errorf("submit = %d, %v after LSN %d", lsn, err, len(history))
			}
			known.segments = append(known.segments, segmentNames(t, fsys)...)
			slices.Sort(known.segments)
			known.segments = slices.Compact(known.segments)
		}
		fsys.arm(0)
		samples = n.Snapshot().Samples()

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

// segmentNames returns the log files in fsys.
func segmentNames(t *testing.T, fsys sim.FS) []string {
	t.Helper()
	names, err := fsys.List()
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(names, func(name string) bool { return !strings.HasSuffix(name, ".wal") })
}

// tick waits for one try to write a checkpoint: 10 seconds if the log is large, else 5
// minutes, or 10 seconds without a try. If one is due and does not fail, the newest commit
// must be in it. A fault must be reported once.
func (k *files) tick(t *testing.T, fsys *faultFS, n *node.Node, rng *rand.Rand, reports *bytes.Buffer,
	stats map[string]int,
) {
	t.Helper()
	large := len(segmentNames(t, fsys)) >= 16
	wait := 5 * time.Minute
	if large || rng.IntN(4) == 0 {
		wait = 10 * time.Second // at most 15 in a round, so they never reach a 5-minute tick
	}
	lsn := n.Snapshot().LSN()
	due := lsn != k.last && (large || wait == 5*time.Minute)
	sleep(wait)
	failedWrite := strings.Contains(reports.String(), "checkpoint failed")
	failedCleanUp := strings.Contains(reports.String(), "clean-up failed")
	want := 0
	if fsys.failed {
		want = 1
	}
	if bytes.Count(reports.Bytes(), []byte("\n")) != want || fsys.failed && !failedWrite && !failedCleanUp {
		t.Errorf("reports %q, want %d", reports, want)
	}
	if failedWrite {
		stats["checkpoint failed"]++
	}
	if !due || failedWrite {
		return
	}
	if _, err := checkpoint.Read(fsys, lsn, btree.Empty()); err != nil {
		t.Errorf("no checkpoint at LSN %d after a tick: %v", lsn, err)
	}
	stats["checkpoint written"]++
	if large {
		stats["early checkpoint"]++
	}
	if failedCleanUp {
		stats["clean-up failed"]++
	}
	if k.saved > 0 {
		k.floor = k.saved
		stats["clean-up"]++
	}
	k.last, k.saved, k.good[lsn] = lsn, lsn, true
	delete(k.damaged, lsn)
}

// damage flips a bit in some of the newest checkpoints. After a clean-up it leaves a good
// one that the log can continue from.
func (k *files) damage(t *testing.T, mem *sim.MemFS, rng *rand.Rand) {
	t.Helper()
	lsns, err := checkpoint.List(mem)
	if err != nil {
		t.Fatal(err)
	}
	if rng.IntN(3) > 0 {
		return
	}
	for _, lsn := range lsns[:rng.IntN(len(lsns)+1)] {
		others := 0
		for good := range k.good {
			if good != lsn && good >= k.floor {
				others++
			}
		}
		if k.floor > 0 && others == 0 {
			continue
		}
		f, err := mem.Open(ckptName(lsn))
		if err != nil {
			t.Fatal(err)
		}
		size, err := f.Size()
		if err := errors.Join(err, f.Close(), mem.FlipBit(ckptName(lsn), rng.Int64N(size*8))); err != nil {
			t.Fatal(err)
		}
		k.damaged[lsn] = true
		delete(k.good, lsn)
	}
}

// check looks at the files before a start. Every saved checkpoint that the clean-up keeps
// is there, and one without a flipped bit is good. It returns how many Open must skip.
func (k *files) check(t *testing.T, mem *sim.MemFS, stats map[string]int) (skipped int) {
	t.Helper()
	lsns, err := checkpoint.List(mem)
	if err != nil {
		t.Fatal(err)
	}
	for lsn := range k.good {
		if lsn >= k.floor && !slices.Contains(lsns, lsn) {
			t.Errorf("saved checkpoint %d is gone: %v, floor %d", lsn, lsns, k.floor)
		}
	}
	k.last, k.saved = 0, 0
	for _, lsn := range lsns {
		if _, err := checkpoint.Read(mem, lsn, btree.Empty()); err == nil {
			k.last = lsn
			break
		} else if !errors.Is(err, checkpoint.ErrCorrupt) || !k.damaged[lsn] {
			t.Errorf("checkpoint at LSN %d, bit flipped %v: %v", lsn, k.damaged[lsn], err)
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

	present := segmentNames(t, mem)
	k.segments = slices.DeleteFunc(k.segments, func(name string) bool { // never saved
		return name > fmt.Sprintf("00000001-%016x.wal", k.floor) && !slices.Contains(present, name)
	})
	if len(present) > 0 && present[0] != walName {
		stats["log after LSN 1"]++
	}
	for _, name := range k.segments {
		if len(present) > 0 && name > present[0] && !slices.Contains(present, name) {
			stats["hole"]++
			break
		}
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

// wantState compares a scan of a store at lsn with the first lsn batches applied to a map.
func wantState(t *testing.T, n *node.Node, store uint32, history []record.Batch, lsn uint64) {
	t.Helper()
	want := map[string]string{}
	for _, b := range history[:lsn] {
		for _, op := range b.Ops {
			if op.StoreID != store {
				continue
			}
			if op.Type == record.OpDelete {
				delete(want, string(op.Key))
			} else {
				want[string(op.Key)] = string(op.Value)
			}
		}
	}
	s := n.Snapshot()
	defer s.Release()
	it, err := s.Scan(t.Context(), 1, store, nil, nil, lsn)
	if err != nil {
		t.Errorf("scan of store %d at %d: %v", store, lsn, err)
		return
	}
	got := map[string]string{}
	for it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	if err := it.Err(); err != nil || !maps.Equal(got, want) {
		t.Errorf("store %d at LSN %d: %d keys, %v; want %d keys", store, lsn, len(got), err, len(want))
	}
}
