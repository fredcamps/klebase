package node_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

func wantStores(t *testing.T, n *node.Node, want ...catalog.Store) {
	t.Helper()
	if got, err := catalog.List(t.Context(), n.Snapshot()); err != nil || !slices.Equal(got, want) {
		t.Errorf("stores %v, %v; want %v", got, err, want)
	}
}

// createStore creates a store and expects this id.
func createStore(t *testing.T, n *node.Node, name string, want uint32) {
	t.Helper()
	if id, err := n.CreateStore(t.Context(), name); id != want || err != nil {
		t.Fatalf("create %q = %d, %v; want %d", name, id, err, want)
	}
}

// Catalog spec test 1 (CT2-CT4): stores and ids are the same after a restart, from the log
// and from a checkpoint.
func TestStoresSurviveARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := start(t, mem)
		createStore(t, n, "users", 1)
		createStore(t, n, "orders", 2)
		if _, err := n.CreateStore(t.Context(), "users"); !errors.Is(err, catalog.ErrExists) {
			t.Errorf("second create = %v, want ErrExists", err)
		}
		if err := n.DropStore(t.Context(), "orders"); err != nil {
			t.Fatal(err)
		}
		if err := n.DropStore(t.Context(), "orders"); !errors.Is(err, catalog.ErrNotFound) {
			t.Errorf("second drop = %v, want ErrNotFound", err)
		}
		for _, checkpoints := range [][]uint64{nil, {3}} { // the first round writes one
			wantList(t, mem, checkpoints...)
			stop(t, n)
			n, _ = start(t, mem)
			wantStores(t, n, catalog.Store{Name: "users", ID: 1})
			sleep(5 * time.Minute)
		}
		createStore(t, n, "orders", 3)
		stop(t, n)
	})
}

// Catalog spec test 6 (CT10, CT12): a drop removes the data, and a restart does not bring it
// back, from the log alone and from a checkpoint before the drop.
func TestDroppedDataStaysGone(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			mem := sim.NewMemFS(1)
			n, _ := start(t, mem)
			createStore(t, n, "users", 1)
			createStore(t, n, "orders", 2)
			other := put("keep")
			other.Ops[0].StoreID = 2
			if _, err := n.Submit(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			commit(t, n, 300)
			if checkpoint {
				sleep(5 * time.Minute)
				wantList(t, mem, 303)
			}
			if err := n.DropStore(t.Context(), "users"); err != nil {
				t.Fatal(err)
			}
			wantEntries(t, n, 0, 1)
			stop(t, n)
			n, _ = start(t, mem)
			wantEntries(t, n, 0, 1)
			stop(t, n)
		})
	}
}

// wantEntries expects this many versions in each store of db 1, from store 1 on.
func wantEntries(t *testing.T, n *node.Node, want ...int) {
	t.Helper()
	got := make([]int, len(want))
	it := n.Snapshot().Entries(t.Context())
	for it.Next() {
		p, err := keys.ParsePrimary(it.Key())
		if err != nil {
			t.Fatal(err)
		}
		if p.DB == 1 {
			got[p.Store-1]++
		}
	}
	if it.Err() != nil || !slices.Equal(got, want) {
		t.Errorf("entries %v, %v; want %v", got, it.Err(), want)
	}
}

// Catalog spec test 3 (CT3-CT5): of many clients at once, each new name gets its own id, and
// one client creates or drops the shared name.
func TestConcurrentStores(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const clients = 20
		mem := sim.NewMemFS(1)
		mem.SetFaults(func(op sim.Op, _ int) (int, error) {
			if op == sim.OpSync {
				time.Sleep(time.Millisecond) // the others read the old snapshot meanwhile
			}
			return 0, nil
		})
		n, _ := start(t, mem)
		// each runs call in every client, and returns how many calls gave no error. All the
		// others must give want.
		each := func(call func(i int) error, want error) int {
			var wg sync.WaitGroup
			errs := make([]error, clients)
			for i := range clients {
				wg.Go(func() { errs[i] = call(i) })
			}
			wg.Wait()
			worked := 0
			for _, err := range errs {
				if err == nil {
					worked++
				} else if !errors.Is(err, want) {
					t.Errorf("err = %v, want %v", err, want)
				}
			}
			return worked
		}

		ids := make([]uint32, clients)
		if got := each(func(i int) (err error) {
			ids[i], err = n.CreateStore(t.Context(), fmt.Sprint("store-", i))
			return err
		}, nil); got != clients {
			t.Errorf("%d new names worked, want %d", got, clients)
		}
		slices.Sort(ids)
		for i, id := range ids {
			if id != uint32(i+1) {
				t.Fatalf("ids %v, want 1 to %d", ids, clients)
			}
		}
		if got := each(func(int) error {
			_, err := n.CreateStore(t.Context(), "shared")
			return err
		}, catalog.ErrExists); got != 1 {
			t.Errorf("the same name was created %d times, want 1", got)
		}
		if got := each(func(int) error { return n.DropStore(t.Context(), "shared") }, catalog.ErrNotFound); got != 1 {
			t.Errorf("one store was dropped %d times, want 1", got)
		}
		stop(t, n)
	})
}

// Catalog spec CT5: after ErrUnknown the create is not tried again.
func TestCreateStoreUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := start(t, mem)
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		if id, err := n.CreateStore(t.Context(), "users"); id != 0 || !errors.Is(err, sequencer.ErrUnknown) {
			t.Errorf("create = %d, %v; want 0, ErrUnknown", id, err)
		}
		stop(t, n)
	})
}

// Catalog spec test 4 (CT6): a client can use only db 1, in writes and in conditions, and
// cannot remove a store.
func TestSubmitRefusesOtherDBs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, _ := start(t, sim.NewMemFS(1))
		createStore(t, n, "test", 1) // so that only the db is wrong
		for _, db := range []uint32{0, 2} {
			b := put("v")
			b.Ops = append(b.Ops, record.Op{Type: record.OpPut, DBID: db, StoreID: 1, Key: []byte("c")})
			if _, err := n.Submit(t.Context(), b); !errors.Is(err, sequencer.ErrInvalid) {
				t.Errorf("write to db %d = %v, want ErrInvalid", db, err)
			}
			cond := sequencer.Condition{Check: sequencer.MustNotExist, DBID: db, StoreID: 1, Key: []byte("c")}
			if _, err := n.Submit(t.Context(), put("v"), cond); !errors.Is(err, sequencer.ErrInvalid) {
				t.Errorf("condition on db %d = %v, want ErrInvalid", db, err)
			}
		}
		b := put("v")
		b.Ops = append(b.Ops, record.Op{Type: record.OpRemoveStore, DBID: 1, StoreID: 2})
		if _, err := n.Submit(t.Context(), b); !errors.Is(err, sequencer.ErrInvalid) {
			t.Errorf("RemoveStore = %v, want ErrInvalid", err)
		}
		if got := n.Snapshot().LSN(); got != 1 {
			t.Errorf("LSN %d, want 1", got)
		}
		stop(t, n)
	})
}

// Catalog spec test 5 (CT7, CT8): after a store is dropped and created again with the same
// name, a client that read the old one cannot commit, neither with the old id nor the new one.
func TestStoreCreatedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := start(t, mem)
		createStore(t, n, "users", 1) // LSN 1
		commit(t, n, 1)               // LSN 2
		if err := n.DropStore(t.Context(), "users"); err != nil {
			t.Fatal(err)
		}
		createStore(t, n, "users", 2) // LSN 4
		for range 2 {                 // and after a restart
			b := put("v")
			if _, err := n.Submit(t.Context(), b); !errors.Is(err, catalog.ErrNotFound) {
				t.Errorf("write to the old id = %v, want ErrNotFound", err)
			}
			b.Ops[0].StoreID = 2
			for lsn, want := range map[uint64]error{2: sequencer.ErrAborted, 3: sequencer.ErrAborted, 4: nil} {
				cond := sequencer.Condition{
					Check: sequencer.UnmodifiedSince, DBID: 1, StoreID: 2, Key: []byte("other"), LSN: lsn,
				}
				if _, err := n.Submit(t.Context(), b, cond); !errors.Is(err, want) {
					t.Errorf("commit after a read at %d = %v, want %v", lsn, err, want)
				}
			}
			stop(t, n)
			n, _ = start(t, mem)
		}
		stop(t, n)
	})
}
