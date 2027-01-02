package mvcc_test

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// versions is every version ever written: the key without its LSN, then the LSN, then
// whether that version is live.
type versions map[string]map[uint64]bool

func (v versions) add(op record.Op, lsn uint64) {
	full := keys.AppendPrimary(nil, op.DBID, op.StoreID, op.Key, 0)
	key := string(full[:len(full)-8])
	if v[key] == nil {
		v[key] = map[uint64]bool{}
	}
	v[key][lsn] = op.Type == record.OpPut
}

// at returns the version of a key of the store users that a read at x must find, or 0.
func (v versions) at(key string, x uint64) uint64 {
	full := keys.AppendPrimary(nil, userDB, users, []byte(key), 0)
	all := v[string(full[:len(full)-8])]
	for _, lsn := range slices.Backward(slices.Sorted(maps.Keys(all))) {
		if lsn <= x {
			if all[lsn] {
				return lsn
			}
			break
		}
	}
	return 0
}

// left returns how many versions each key has after a complete pass (GC1, GC2): the ones
// above the horizon, and the newest one at or below it if it is live.
func (v versions) left(horizon uint64) map[string][]uint64 {
	left := map[string][]uint64{}
	for key, all := range v {
		for _, lsn := range slices.Backward(slices.Sorted(maps.Keys(all))) {
			if lsn > horizon || all[lsn] {
				left[key] = append(left[key], lsn)
			}
			if lsn <= horizon {
				break
			}
		}
	}
	return left
}

// inTree returns the versions in s, in the same form.
func inTree(t *testing.T, s *mvcc.Snapshot) map[string][]uint64 {
	t.Helper()
	got := map[string][]uint64{}
	it := s.Entries(t.Context())
	for it.Next() {
		p, err := keys.ParsePrimary(it.Key())
		if err != nil {
			t.Fatal(err)
		}
		key := string(it.Key()[:len(it.Key())-8])
		got[key] = append(got[key], p.LSN)
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	return got
}

// GC spec test 3 (GC1-GC3): commits run between the steps of a pass. After every step,
// reads from the horizon on match the model, also in a snapshot from before the pass. After
// the pass, exactly the right versions are left.
func TestCollectMatchesModel(t *testing.T) {
	removed := 0
	for seed := range uint64(seedCount(t)) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(simrand.NewChaCha8(seed))
			d := mvcc.New(btree.Empty())
			model := history{{}}
			written := versions{}
			commit := func() {
				state := maps.Clone(model[len(model)-1])
				var ops []record.Op
				for range 1 + r.IntN(3) {
					op := randomOp(r, state)
					written.add(op, uint64(len(model)))
					ops = append(ops, op)
				}
				g := record.Group{FirstLSN: uint64(len(model)), Batches: []record.Batch{{Ops: ops}}}
				if err := d.Apply(g); err != nil {
					t.Fatal(err)
				}
				model = append(model, state)
			}
			check := func(s *mvcc.Snapshot) {
				for _, x := range []uint64{s.GCHorizon(), s.LSN(), s.GCHorizon() + r.Uint64N(s.LSN()-s.GCHorizon()+1)} {
					checkScan(t, s, x, "", "", model[x])
					key := randomKey(r)
					wantGet(t, s, key, x, model[x][key], written.at(key, x))
				}
			}

			for range 3 {
				for range 1 + r.IntN(40) {
					commit()
				}
				s := d.Snapshot()
				horizon := s.GCHorizon() + r.Uint64N(s.LSN()-s.GCHorizon()+1)
				if horizon > 0 {
					applyNext(t, d, setHorizon(horizon))
					model = append(model, model[len(model)-1])
				}
				before := d.Snapshot()
				entries := len(slices.Concat(slices.Collect(maps.Values(inTree(t, before)))...))

				var cur mvcc.Cursor
				for done := false; !done; {
					var err error
					if cur, done, err = d.Collect(cur, 1+r.IntN(20)); err != nil {
						t.Fatal(err)
					}
					check(d.Snapshot())
					if r.IntN(4) == 0 {
						commit()
					}
				}
				check(before)
				if got, want := inTree(t, d.Snapshot()), written.left(horizon); !maps.EqualFunc(got, want, slices.Equal) {
					t.Fatalf("horizon %d: versions left %#v, want %#v", horizon, got, want)
				}
				if got := inTree(t, before); len(slices.Concat(slices.Collect(maps.Values(got))...)) != entries {
					t.Fatal("the pass changed an older snapshot")
				}
				if r.IntN(2) == 0 { // the same versions are also right after a restart
					restored, err := mvcc.Restore(btree.Empty(), horizon, d.Snapshot().Samples(), d.Snapshot().Entries(t.Context()))
					if err != nil {
						t.Fatal(err)
					}
					d = restored
				}
			}
			for _, all := range written {
				removed += len(all)
			}
			for _, all := range inTree(t, d.Snapshot()) {
				removed -= len(all)
			}
		})
	}
	if removed == 0 {
		t.Error("nothing was ever removed")
	}
}

// GC spec test 4 (GC2): a deleted key with more versions than a step can look at never
// comes back, and is completely gone after the pass.
func TestCollectRemovesTheDeleteLast(t *testing.T) {
	for limit := 1; limit <= 12; limit++ {
		d := mvcc.New(btree.Empty())
		for range 10 {
			applyNext(t, d, put("k", "old"))
		}
		applyNext(t, d, del("k"), put("z", "v"), setHorizon(12)) // LSNs 11 to 13
		var cur mvcc.Cursor
		for steps, done := 0, false; !done; steps++ {
			var err error
			if cur, done, err = d.Collect(cur, limit); err != nil {
				t.Fatal(err)
			}
			for x := uint64(12); x <= 13; x++ {
				wantGet(t, d.Snapshot(), "k", x, "", 0)
			}
			if steps > 20 {
				t.Fatalf("limit %d: the pass does not end", limit)
			}
		}
		if got := inTree(t, d.Snapshot()); len(got) != 1 {
			t.Errorf("limit %d: %d keys left, want only z", limit, len(got))
		}
	}
}

// GC spec GC12: an entry that Apply never writes is ErrCorrupt, and nothing is published.
func TestCollectErrors(t *testing.T) {
	key := keys.AppendPrimary(nil, userDB, users, []byte("k"), 1)
	for name, m := range map[string]engine.Mutation{
		"unknown tag": {Key: key, Value: []byte{0x02}},
		"damaged key": {Key: append(bytes.Clone(key), 0), Value: []byte{0x01}},
	} {
		tree, err := btree.Empty().Apply([]engine.Mutation{m})
		if err != nil {
			t.Fatal(err)
		}
		d := mvcc.New(tree)
		before := d.Snapshot()
		if _, _, err := d.Collect(mvcc.Cursor{}, 10); !errors.Is(err, mvcc.ErrCorrupt) {
			t.Errorf("%s: err = %v, want ErrCorrupt", name, err)
		}
		if d.Snapshot() != before {
			t.Errorf("%s: a failed step published a snapshot", name)
		}
	}
}
