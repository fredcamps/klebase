package mvcc_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// applyAt applies one group with the commit time ms.
func applyAt(d *mvcc.DB, ms int64, ops ...record.Op) error {
	g := record.Group{FirstLSN: d.Snapshot().LSN() + 1, CommitUnixMs: ms}
	for _, op := range ops {
		g.Batches = append(g.Batches, record.Batch{Ops: []record.Op{op}})
	}
	return d.Apply(g)
}

func mustApplyAt(t *testing.T, d *mvcc.DB, ms int64, ops ...record.Op) {
	t.Helper()
	if err := applyAt(d, ms, ops...); err != nil {
		t.Fatal(err)
	}
}

func wantSamples(t *testing.T, s *mvcc.Snapshot, want ...mvcc.Sample) {
	t.Helper()
	if got := s.Samples(); !slices.Equal(got, want) {
		t.Errorf("samples %v, want %v", got, want)
	}
}

// Clock spec test 1 (I1-I3): a second has one sample, with its last LSN. Older snapshots
// keep theirs, and GC removes only the ones below the horizon.
func TestSamples(t *testing.T) {
	d := mvcc.New(btree.Empty())
	wantSamples(t, d.Snapshot())
	mustApplyAt(t, d, 1200, put("k", "1"), put("k", "2")) // LSNs 1 and 2
	first := d.Snapshot()
	mustApplyAt(t, d, 1900, put("k", "3"))
	second := d.Snapshot()
	mustApplyAt(t, d, 2000, put("k", "4"))
	mustApplyAt(t, d, 5000, put("k", "5"))
	wantSamples(t, first, mvcc.Sample{LSN: 2, Unix: 1})
	wantSamples(t, second, mvcc.Sample{LSN: 3, Unix: 1})
	wantSamples(t, d.Snapshot(), mvcc.Sample{LSN: 3, Unix: 1}, mvcc.Sample{LSN: 4, Unix: 2}, mvcc.Sample{LSN: 5, Unix: 5})

	before := d.Snapshot()
	if err := applyAt(d, 4999, put("k", "6")); !errors.Is(err, mvcc.ErrCorrupt) || d.Snapshot() != before {
		t.Errorf("a commit in an earlier second = %v, want ErrCorrupt and no new snapshot", err)
	}
	mustApplyAt(t, d, 6000, setHorizon(4)) // LSN 6
	if _, _, err := d.Collect(mvcc.Cursor{}, 100); err != nil {
		t.Fatal(err)
	}
	wantSamples(t, d.Snapshot(), mvcc.Sample{LSN: 4, Unix: 2}, mvcc.Sample{LSN: 5, Unix: 5}, mvcc.Sample{LSN: 6, Unix: 6})
	wantSamples(t, before, mvcc.Sample{LSN: 3, Unix: 1}, mvcc.Sample{LSN: 4, Unix: 2}, mvcc.Sample{LSN: 5, Unix: 5})
}

// Clock spec tests 2 and 3 (I1, I3-I5): for random groups, horizons and GC steps, LSNAt
// matches a plain list of all commits, in every second from before the first to after the
// last.
func TestLSNAtMatchesModel(t *testing.T) {
	for seed := range uint64(seedCount(t)) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(simrand.NewChaCha8(seed))
			d := mvcc.New(btree.Empty())
			type commit struct {
				lsn uint64
				ms  int64
			}
			var commits []commit
			start := r.Int64N(10_000) - 5000 // also before 1970: seconds round down
			ms := start
			for range 30 {
				if r.IntN(2) == 0 {
					ms += r.Int64N(3000)
				}
				s := d.Snapshot()
				op := put("k", "v")
				if s.LSN() > 0 && r.IntN(5) == 0 {
					op = setHorizon(max(1, s.GCHorizon()+r.Uint64N(s.LSN()-s.GCHorizon()+1)))
				}
				mustApplyAt(t, d, ms, op)
				if _, _, err := d.Collect(mvcc.Cursor{}, 1+r.IntN(20)); err != nil {
					t.Fatal(err)
				}
				s = d.Snapshot()
				commits = append(commits, commit{s.LSN(), ms})

				for unix := start/1000 - 3; unix <= ms/1000+3; unix++ {
					want := uint64(0)
					for _, c := range commits {
						if c.ms < (unix+1)*1000 { // before the end of this second
							want = c.lsn
						}
					}
					got, err := s.LSNAt(unix)
					if want < s.GCHorizon() {
						if !errors.Is(err, mvcc.ErrTooOld) {
							t.Fatalf("second %d = %d, %v; want ErrTooOld below %d", unix, got, err, s.GCHorizon())
						}
					} else if got != want || err != nil {
						t.Fatalf("second %d = %d, %v; want %d, commits %v", unix, got, err, want, commits)
					}
				}
			}
		})
	}
}
