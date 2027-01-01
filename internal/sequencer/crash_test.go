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

// Sequencer spec test 9 and conditions spec test 10: random groups, conditions, faults
// and crashes never lose an answered batch, and a group whose outcome is unknown is
// there completely or not at all. An aborted batch never comes back, and conditions are
// right about recovered data.
func TestCrashLoop(t *testing.T) {
	stats := map[string]int{
		"shared group saved": 0, "unknown shared group kept": 0, "unknown shared group lost": 0,
		"stopped": 0, "restart": 0, "power loss": 0,
		"aborted": 0, "aborted in an unknown group": 0,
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
			m := model{}
			for i, b := range history {
				m.apply(b, uint64(i+1))
			}
			published := uint64(len(history))
			lsn := published
			wave := make([]conditional, 1+rng.IntN(6))
			valid := make([]bool, len(wave)) // all its conditions are true
			for i := range wave {
				wave[i], valid[i] = m.randomConditional(rng, published)
				if i == 0 { // always saved, so the others wait during its Sync
					wave[i].conds, valid[i] = nil, true
				}
				if valid[i] {
					lsn++
					m.apply(wave[i].batch, lsn)
				}
			}
			saved, aborted := 0, 0
			answers := submitWave(t, mem, s, rng, wave)
			firstFailed := errors.Is(answers[0].err, sequencer.ErrUnknown)
			for i, a := range answers {
				switch {
				case i > 0 && firstFailed && errors.Is(a.err, sequencer.ErrStopped):
					stats["stopped"]++
				case i > 0 && firstFailed:
					t.Fatalf("seed %d round %d: batch %d = %v, want ErrStopped", seed, round, i, a.err)
				case !valid[i] && errors.Is(a.err, sequencer.ErrAborted):
					aborted++
				case valid[i] && a.err == nil && a.lsn == uint64(len(history)+1) && running:
					history = append(history, wave[i].batch)
					saved++
				case valid[i] && errors.Is(a.err, sequencer.ErrUnknown):
					unknown = append(unknown, wave[i].batch)
					running = false
				default:
					t.Fatalf("seed %d round %d: batch %d = %d, %v after LSN %d; conditions true: %v",
						seed, round, i, a.lsn, a.err, len(history), valid[i])
				}
			}
			stats["aborted"] += aborted
			if saved > 2 { // the first batch, then a group of at least two
				stats["shared group saved"]++
			}
			if aborted > 0 && len(unknown) > 0 {
				stats["aborted in an unknown group"]++
			}
		}

		if rng.IntN(2) == 0 {
			mem.Restart()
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
	wave []conditional,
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
	answers := make([]answer, len(wave))
	for i, c := range wave {
		go func() { answers[i].lsn, answers[i].err = s.Submit(t.Context(), c.batch, c.conds...) }()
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
