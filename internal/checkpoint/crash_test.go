package checkpoint

import (
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/sim"
)

const (
	crashRounds     = 5  // rounds of commit, Write, crash per seed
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

// Spec test 8: whatever fails during a Write, and after any crash, every listed
// checkpoint reads back exactly, and every one whose Write returned nil is listed.
func TestCrashLoop(t *testing.T) {
	stats := map[string]int{
		"saved": 0, "failed, listed": 0, "failed, not listed": 0, "retried": 0, "unfinished file left": 0,
		"no crash": 0, "restart": 0, "power loss": 0,
	}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		crashLoopSeed(t, seed, stats)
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
	t.Helper()
	defer func() {
		if t.Failed() {
			t.Logf("seed %d", seed) // wantRead stops the test without naming it
		}
	}()
	mem := sim.NewMemFS(seed)
	rng := rand.New(rand.NewPCG(seed, 0x636b7074))
	db := mvcc.New(btree.Empty())
	tried := map[uint64]*mvcc.Snapshot{} // every snapshot given to Write
	saved := map[uint64]bool{}           // those whose Write returned nil

	for round := range crashRounds {
		if lsn := db.Snapshot().LSN(); lsn == 0 || saved[lsn] || rng.IntN(2) == 0 {
			apply(t, db, 1+rng.IntN(200))
		} else {
			stats["retried"]++
		}
		s := db.Snapshot()
		tried[s.LSN()] = s

		// A dead step followed by a crash is a crash just before that step.
		fsys := &stepFS{FS: mem, failAt: rng.IntN(10), dead: rng.IntN(2) == 0} // a Write has 7 steps
		if rng.IntN(4) == 0 {
			op := []sim.Op{sim.OpWrite, sim.OpSync}[rng.IntN(2)]
			mem.SetFaults(func(got sim.Op, n int) (int, error) {
				if got == op {
					return rng.IntN(n + 1), sim.ErrInjected
				}
				return 0, nil
			})
		}
		err := Write(t.Context(), fsys, s)
		mem.SetFaults(nil)

		crash := []string{"no crash", "restart", "power loss", "power loss"}[rng.IntN(4)]
		stats[crash]++
		switch crash {
		case "restart":
			mem.Restart()
		case "power loss":
			mem.PowerLoss()
		}

		if names, err := mem.List(); err != nil {
			t.Fatal(err)
		} else if slices.Contains(names, tmpName) {
			stats["unfinished file left"]++
		}
		lsns, listErr := List(mem)
		if listErr != nil {
			t.Fatal(listErr)
		}
		for _, lsn := range lsns {
			if tried[lsn] == nil {
				t.Fatalf("round %d: LSN %d is listed but was never written", round, lsn)
			}
			wantRead(t, mem, tried[lsn])
		}
		listed := slices.Contains(lsns, s.LSN())
		switch {
		case err == nil:
			saved[s.LSN()] = true
			stats["saved"]++
		case listed:
			stats["failed, listed"]++
		default:
			stats["failed, not listed"]++
		}
		for lsn := range saved {
			if !slices.Contains(lsns, lsn) {
				t.Fatalf("round %d: saved checkpoint %d is gone after %s; listed %v", round, lsn, crash, lsns)
			}
		}
	}
}
