package sequencer_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

const (
	crashRounds     = 4  // rounds of open, submit, crash per seed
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

// Spec test 9: random groups, faults and crashes never lose an answered batch, and a
// group whose outcome is unknown is there completely or not at all.
func TestCrashLoop(t *testing.T) {
	stats := map[string]int{
		"shared group saved": 0, "unknown shared group kept": 0, "unknown shared group lost": 0,
		"stopped": 0, "restart": 0, "power loss": 0,
	}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		synctest.Test(t, func(t *testing.T) { crashLoopSeed(t, seed, stats) })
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
	mem := sim.NewMemFS(seed)
	rng := rand.New(rand.NewPCG(seed, 0x736571))
	var history []record.Batch // history[i] must be at LSN i+1
	var unknown []record.Batch // the group whose Submits returned ErrUnknown

	for round := range crashRounds + 1 {
		s, db := open(t, mem) // closed at the end of the seed
		switch got := db.Snapshot().LSN(); {
		case got == uint64(len(history)):
			if len(unknown) > 1 {
				stats["unknown shared group lost"]++
			}
		case got == uint64(len(history)+len(unknown)):
			history = append(history, unknown...)
			if len(unknown) > 1 {
				stats["unknown shared group kept"]++
			}
		default:
			t.Fatalf("seed %d round %d: LSN %d after recovery, want %d answered, and all or none of %d",
				seed, round, got, len(history), len(unknown))
		}
		unknown = nil
		last := uint64(len(history))
		wantState(t, db, history, last)
		wantState(t, db, history, rng.Uint64N(last+1))

		for running := true; running && rng.IntN(4) > 0; {
			batches := make([]record.Batch, 1+rng.IntN(6))
			for i := range batches {
				batches[i] = randomBatch(rng)
			}
			for i, a := range submitWave(t, mem, s, rng, batches) {
				switch {
				case a.err == nil && a.lsn == uint64(len(history)+1) && running:
					history = append(history, batches[i])
					if i == 2 { // the second group has at least two batches
						stats["shared group saved"]++
					}
				case errors.Is(a.err, sequencer.ErrUnknown):
					unknown = append(unknown, batches[i])
					running = false
				case errors.Is(a.err, sequencer.ErrStopped) && !running:
					stats["stopped"]++
				default:
					t.Fatalf("seed %d round %d: batch %d = %d, %v after LSN %d",
						seed, round, i, a.lsn, a.err, len(history))
				}
			}
		}

		if rng.IntN(2) == 0 && mem.Restart() == nil {
			stats["restart"]++
		} else {
			mem.PowerLoss()
			stats["power loss"]++
		}
	}
}

// submitWave submits the first batch, and the others while it is being synced, one
// after another, so the groups depend only on the seed: the first batch alone, then
// the rest. Half of the time a Write or a Sync of one of the two groups fails.
func submitWave(t *testing.T, mem *sim.MemFS, s *sequencer.Sequencer, rng *rand.Rand,
	batches []record.Batch,
) []answer {
	t.Helper()
	failOp, failAt := sim.Op(0), 0
	if rng.IntN(2) == 0 {
		failOp, failAt = []sim.Op{sim.OpWrite, sim.OpSync}[rng.IntN(2)], 1+rng.IntN(2)
	}
	release := make(chan struct{})
	calls := map[sim.Op]int{}
	mem.SetFaults(func(op sim.Op, n int) (int, error) {
		calls[op]++
		if op == sim.OpSync && calls[op] == 1 {
			<-release
		}
		if op == failOp && calls[op] == failAt {
			return []int{n, rng.IntN(n + 1)}[rng.IntN(2)], sim.ErrInjected
		}
		return 0, nil
	})
	answers := make([]answer, len(batches))
	for i, b := range batches {
		go func() { answers[i].lsn, answers[i].err = s.Submit(t.Context(), b) }()
		synctest.Wait()
	}
	close(release)
	synctest.Wait()
	mem.SetFaults(nil)
	return answers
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
func wantState(t *testing.T, db *mvcc.DB, history []record.Batch, lsn uint64) {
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
	snap := db.Snapshot()
	defer snap.Release()
	it, err := snap.Scan(t.Context(), 1, 1, nil, nil, lsn)
	if err != nil {
		t.Fatalf("scan at %d: %v", lsn, err)
	}
	got := map[string]string{}
	for it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	if err := it.Err(); err != nil {
		t.Fatalf("scan at %d: %v", lsn, err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("state at LSN %d differs: %d keys, want %d", lsn, len(got), len(want))
	}
}
