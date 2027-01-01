package wal

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

const (
	crashRounds     = 5 // rounds of open, append, crash per seed
	maxAppends      = 8 // appends per round
	maxValueLen     = 6000
	maxLimit        = 30_000 // of a segment, so that logs rotate
	minSeedsToCount = 50     // below this, a path may legitimately never run
)

// How a round ends.
const (
	endKill       = iota // the process dies between Appends
	endTornWrite         // a write stores a random prefix of its frame, then a crash
	endFailedSync        // a Sync fails, poisoning the log, then a crash
	numRoundEnds
)

// crashStats counts how often each path ran, so the loop cannot pass vacuously.
type crashStats struct {
	adopted, dropped, openErrors, restarts, powerLosses, tornWrites, failedSyncs int
	rotations, failedRotations                                                   int
}

// randomGroup builds a group at lsn: 1-3 batches of 1-4 Puts and Deletes, with
// values up to maxValueLen bytes so frames cross 4 KiB pages.
func randomGroup(rng *rand.Rand, lsn uint64) record.Group {
	g := record.Group{FirstLSN: lsn, CommitUnixMs: rng.Int64()}
	for range 1 + rng.IntN(3) {
		var b record.Batch
		for range 1 + rng.IntN(4) {
			op := record.Op{
				Type:    record.OpPut,
				DBID:    uint32(1 + rng.IntN(3)),
				StoreID: uint32(1 + rng.IntN(3)),
				Key:     randomBytes(rng, 1+rng.IntN(16)),
			}
			switch {
			case rng.IntN(5) == 0:
				op.Type = record.OpDelete
			case rng.IntN(4) == 0:
				op.Value = randomBytes(rng, rng.IntN(maxValueLen+1))
			default:
				op.Value = randomBytes(rng, rng.IntN(100))
			}
			b.Ops = append(b.Ops, op)
		}
		g.Batches = append(g.Batches, b)
	}
	return g
}

func randomBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// encodeGroups encodes groups one after another: two lists hold the same groups
// byte for byte exactly when their encodings are equal.
func encodeGroups(t *testing.T, groups []record.Group) []byte {
	t.Helper()
	var out []byte
	for _, g := range groups {
		var err error
		if out, err = record.AppendGroup(out, g); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}
	return out
}

// crash ends the process: a restart (kill -9) or a power loss, chosen by rng.
func crash(mem *sim.MemFS, rng *rand.Rand, stats *crashStats) {
	if rng.IntN(2) == 0 {
		mem.Restart()
		stats.restarts++
		return
	}
	mem.PowerLoss()
	stats.powerLosses++
}

// Spec tests 20 and 28: random groups, random faults and random crashes never lose an
// acknowledged group. Recovery returns the acknowledged groups plus at most the
// one whose outcome was unknown, byte for byte, or an injected I/O error; it never
// returns ErrCorrupt (the loop has no bit flips). Segments are small, so crashes also
// hit rotations.
func TestCrashLoop(t *testing.T) {
	var stats crashStats
	seeds := seedCount(t)
	for seed := range seeds {
		crashLoopSeed(t, uint64(seed), &stats)
	}
	t.Logf("%d seeds: %+v", seeds, stats)
	if seeds >= minSeedsToCount {
		for name, n := range map[string]int{
			"pending group adopted": stats.adopted, "pending group dropped": stats.dropped,
			"open error": stats.openErrors, "restart": stats.restarts,
			"power loss": stats.powerLosses, "torn write": stats.tornWrites,
			"failed sync": stats.failedSyncs, "rotation": stats.rotations,
			"failed rotation": stats.failedRotations,
		} {
			if n == 0 {
				t.Errorf("path %q never ran", name)
			}
		}
	}
}

// crashLoopSeed runs one seed and returns the disk after its last crash and the
// acknowledged groups.
func crashLoopSeed(t *testing.T, seed uint64, stats *crashStats) (*sim.MemFS, []record.Group) {
	mem := sim.NewMemFS(seed)
	ids := sim.NewSeededRand(seed)
	rng := rand.New(rand.NewPCG(seed, 0x6B6C6273))
	limit := 1 + rng.Int64N(maxLimit)
	var acked []record.Group
	var pending *record.Group // the group whose Append returned "outcome unknown"

	for round := range crashRounds {
		// Recovery, sometimes with a fault: creation or the final Sync can fail.
		if rng.IntN(4) == 0 {
			op := []sim.Op{sim.OpWrite, sim.OpSync}[rng.IntN(2)]
			mem.SetFaults(sim.FailNth(op, 1+rng.IntN(2)))
		}
		var replayed []record.Group
		l, err := openLimit(mem, ids, limit, func(g record.Group) error {
			replayed = append(replayed, g)
			return nil
		})
		mem.SetFaults(nil)
		if err != nil {
			if !errors.Is(err, sim.ErrInjected) {
				t.Fatalf("seed %d round %d: open: %v (want success or an injected error)", seed, round, err)
			}
			stats.openErrors++
			crash(mem, rng, stats)
			continue
		}

		// The replay is the acknowledged groups, plus the pending one or not.
		got, want := encodeGroups(t, replayed), encodeGroups(t, acked)
		switch {
		case bytes.Equal(got, want):
			if pending != nil {
				stats.dropped++
			}
		case pending != nil && bytes.Equal(got, encodeGroups(t, append(acked[:len(acked):len(acked)], *pending))):
			acked = append(acked, *pending)
			stats.adopted++
		default:
			t.Fatalf("seed %d round %d: replayed %d groups, want the %d acknowledged (pending %v)",
				seed, round, len(replayed), len(acked), pending != nil)
		}
		pending = nil
		wantNext := uint64(1)
		if n := len(acked); n > 0 {
			wantNext = acked[n-1].FirstLSN + uint64(len(acked[n-1].Batches))
		}
		if l.NextLSN() != wantNext {
			t.Fatalf("seed %d round %d: NextLSN %d, want %d", seed, round, l.NextLSN(), wantNext)
		}

		// Appends, ending in a kill, a torn write or a failed Sync.
		appends := 1 + rng.IntN(maxAppends)
		end, failAt := rng.IntN(numRoundEnds), 1+rng.IntN(appends)
		switch end {
		case endTornWrite:
			writes := 0
			mem.SetFaults(func(op sim.Op, n int) (int, error) {
				if op == sim.OpWrite {
					if writes++; writes == failAt {
						if rng.IntN(2) == 0 { // the whole frame, unsynced: may be adopted
							return n, sim.ErrInjected
						}
						return rng.IntN(n + 1), sim.ErrInjected // a random prefix
					}
				}
				return 0, nil
			})
		case endFailedSync:
			mem.SetFaults(sim.FailNth(sim.OpSync, failAt))
		}
		for range appends {
			g := randomGroup(rng, l.NextLSN())
			segments := len(names(t, mem))
			err := l.Append(g)
			rotated := len(names(t, mem)) > segments
			if rotated && err == nil {
				stats.rotations++
			}
			if rotated && l.size == headerLen { // the group was not written
				stats.failedRotations++
			}
			if err == nil {
				acked = append(acked, g)
				continue
			}
			if !errors.Is(err, ErrPoisoned) || !errors.Is(err, sim.ErrInjected) || end == endKill {
				t.Fatalf("seed %d round %d: append: %v", seed, round, err)
			}
			pending = &g
			if end == endTornWrite {
				stats.tornWrites++
			} else {
				stats.failedSyncs++
			}
			break
		}
		mem.SetFaults(nil)
		crash(mem, rng, stats) // never Close: the process dies
	}
	return mem, acked
}
