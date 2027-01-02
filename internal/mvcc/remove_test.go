package mvcc_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

// inStore returns op for another store of the same database.
func inStore(store uint32, op record.Op) record.Op {
	op.StoreID = store
	return op
}

// dropBatch removes a store. The delete stands for the change of the catalog.
func dropBatch(store uint32) record.Batch {
	return record.Batch{Ops: []record.Op{
		{Type: record.OpDelete, StoreID: 1, Key: []byte("s")},
		{Type: record.OpRemoveStore, DBID: userDB, StoreID: store},
	}}
}

// without returns the versions in all that are not in a store of userDB.
func without(all map[string][]uint64, store uint32) map[string][]uint64 {
	prefix := string(keys.AppendPrefix(nil, userDB, store, keys.SpacePrimary))
	rest := maps.Clone(all)
	maps.DeleteFunc(rest, func(key string, _ []uint64) bool { return key[:len(prefix)] == prefix })
	return rest
}

// Catalog spec test 6 (CT10): RemoveStore removes every version of one store, also of the
// batch before it in the group. Nothing else changes, also not in an older snapshot.
func TestRemoveStore(t *testing.T) {
	d := mvcc.New(btree.Empty())
	for store := uint32(1); store <= 3; store++ {
		applyNext(t, d, inStore(store, put("a", "1")), inStore(store, put("a", "2")),
			inStore(store, del("b")), inStore(store, put("\xff\xff", "3")))
	}
	applyNext(t, d, setHorizon(6)) // LSN 13; store 2 has versions on both sides of 6
	before := d.Snapshot()
	all := inTree(t, before)

	late := record.Batch{Ops: []record.Op{put("late", "4")}} // in store 2, LSN 14
	if err := d.Apply(record.Group{FirstLSN: 14, Batches: []record.Batch{late, dropBatch(users)}}); err != nil {
		t.Fatal(err)
	}
	want := without(all, users)
	want[string(keys.AppendEnc(keys.AppendPrefix(nil, 0, 1, keys.SpacePrimary), []byte("s")))] = []uint64{15}
	if got := inTree(t, d.Snapshot()); !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("versions left %#v, want %#v", got, want)
	}
	if got := inTree(t, before); !maps.EqualFunc(got, all, slices.Equal) {
		t.Errorf("the older snapshot has %#v, want %#v", got, all)
	}
	wantGet(t, before, "a", 6, new("2"))
}

// Catalog spec test 8 (CT13): a GC pass that is anywhere when a store is removed ends with
// the same versions as a pass that starts after it.
func TestRemoveStoreDuringCollect(t *testing.T) {
	for _, limit := range []int{1, 3} {
		for steps := range 20 {
			t.Run(fmt.Sprintf("limit %d, after %d steps", limit, steps), func(t *testing.T) {
				d := mvcc.New(btree.Empty())
				for store := uint32(1); store <= 3; store++ {
					applyNext(t, d, inStore(store, put("a", "1")), inStore(store, put("a", "2")),
						inStore(store, del("a")), inStore(store, put("b", "3")))
				}
				applyNext(t, d, setHorizon(12))
				var cur mvcc.Cursor
				done := false
				collect := func() {
					var err error
					if cur, done, err = d.Collect(cur, limit); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < steps && !done; i++ {
					collect()
				}
				if err := d.Apply(record.Group{FirstLSN: 14, Batches: []record.Batch{dropBatch(users)}}); err != nil {
					t.Fatal(err)
				}
				for !done {
					collect()
				}
				got := without(inTree(t, d.Snapshot()), users)
				if len(got) != len(inTree(t, d.Snapshot())) {
					t.Error("the removed store still has versions")
				}
				catalog := string(keys.AppendEnc(keys.AppendPrefix(nil, 0, 1, keys.SpacePrimary), []byte("s")))
				want := map[string][]uint64{catalog: {14}}
				for store, lsn := range map[uint32]uint64{1: 4, 3: 12} {
					want[string(keys.AppendEnc(keys.AppendPrefix(nil, userDB, store, keys.SpacePrimary), []byte("b")))] = []uint64{lsn}
				}
				if !maps.EqualFunc(got, want, slices.Equal) {
					t.Errorf("versions left %#v, want %#v", got, want)
				}
			})
		}
	}
}
