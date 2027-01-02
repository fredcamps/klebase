package catalog_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

// op returns a write to the catalog: store 1 of db 0.
func op(typ record.OpType, key, value string) record.Op {
	o := record.Op{Type: typ, StoreID: 1, Key: []byte(key)}
	if value != "" {
		o.Value = []byte(value)
	}
	return o
}

func apply(t *testing.T, db *mvcc.DB, b record.Batch) {
	t.Helper()
	if err := db.Apply(record.Group{FirstLSN: db.Snapshot().LSN() + 1, Batches: []record.Batch{b}}); err != nil {
		t.Fatal(err)
	}
}

// create commits the store name and expects this id.
func create(t *testing.T, db *mvcc.DB, name string, want uint32) {
	t.Helper()
	b, id, err := catalog.Create(t.Context(), db.Snapshot(), name)
	if id != want || err != nil {
		t.Fatalf("create %q = %d, %v; want %d", name, id, err, want)
	}
	apply(t, db, b)
}

func drop(t *testing.T, db *mvcc.DB, name string) {
	t.Helper()
	b, err := catalog.Drop(t.Context(), db.Snapshot(), name)
	if err != nil {
		t.Fatal(err)
	}
	apply(t, db, b)
}

func wantList(t *testing.T, s *mvcc.Snapshot, want ...catalog.Store) {
	t.Helper()
	if got, err := catalog.List(t.Context(), s); err != nil || !slices.Equal(got, want) {
		t.Errorf("list = %v, %v; want %v", got, err, want)
	}
	for _, store := range want {
		if id, err := catalog.Lookup(t.Context(), s, store.Name); id != store.ID || err != nil {
			t.Errorf("lookup %q = %d, %v; want %d", store.Name, id, err, store.ID)
		}
	}
}

// Catalog spec test 1 (CT2-CT4): a dropped name is gone, and a store with the same name gets
// another id. Older snapshots keep their list.
func TestCreateListDrop(t *testing.T) {
	db := mvcc.New(btree.Empty())
	wantList(t, db.Snapshot())
	create(t, db, "users", 1)
	create(t, db, "orders", 2)
	both := db.Snapshot()
	if _, _, err := catalog.Create(t.Context(), both, "users"); !errors.Is(err, catalog.ErrExists) {
		t.Errorf("second create = %v, want ErrExists", err)
	}

	drop(t, db, "orders") // the store with the highest id
	wantList(t, db.Snapshot(), catalog.Store{Name: "users", ID: 1})
	if _, err := catalog.Lookup(t.Context(), db.Snapshot(), "orders"); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("lookup after the drop = %v, want ErrNotFound", err)
	}
	if _, err := catalog.Drop(t.Context(), db.Snapshot(), "orders"); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("second drop = %v, want ErrNotFound", err)
	}
	create(t, db, "orders", 3)
	wantList(t, db.Snapshot(), catalog.Store{Name: "orders", ID: 3}, catalog.Store{Name: "users", ID: 1})
	wantList(t, both, catalog.Store{Name: "orders", ID: 2}, catalog.Store{Name: "users", ID: 1})
}

// The exact keys and values: they are on disk, so they must not change.
func TestBatches(t *testing.T) {
	db := mvcc.New(btree.Empty())
	apply(t, db, record.Batch{Ops: []record.Op{op(record.OpPut, "c", "\x00\x00\x01\x02")}})
	got, _, err := catalog.Create(t.Context(), db.Snapshot(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (record.Batch{Ops: []record.Op{
		op(record.OpPut, "na", "\x00\x00\x01\x02"),
		op(record.OpPut, "s\x00\x00\x01\x02", ""),
		op(record.OpPut, "c", "\x00\x00\x01\x03"),
	}}); !reflect.DeepEqual(got, want) {
		t.Errorf("create = %v, want %v", got, want)
	}
	apply(t, db, got)
	got, err = catalog.Drop(t.Context(), db.Snapshot(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (record.Batch{Ops: []record.Op{
		op(record.OpDelete, "na", ""),
		op(record.OpDelete, "s\x00\x00\x01\x02", ""),
		{Type: record.OpRemoveStore, DBID: 1, StoreID: 0x102},
	}}); !reflect.DeepEqual(got, want) {
		t.Errorf("drop = %v, want %v", got, want)
	}
}

// Catalog spec test 2 (CT1): the rules for names.
func TestNames(t *testing.T) {
	s := mvcc.New(btree.Empty()).Snapshot()
	for _, name := range []string{"a", "0", "user_events-2", strings.Repeat("x", 64)} {
		if _, _, err := catalog.Create(t.Context(), s, name); err != nil {
			t.Errorf("create %q: %v", name, err)
		}
	}
	for _, name := range []string{"", "Users", "a b", "a/b", "a\x00b", "é", strings.Repeat("x", 65)} {
		if _, _, err := catalog.Create(t.Context(), s, name); !errors.Is(err, catalog.ErrName) {
			t.Errorf("create %q = %v, want ErrName", name, err)
		}
	}
}

// Catalog spec test 2: values that Create never writes are refused, and so is the last id
// (CT2). A cancelled context stops every function.
func TestErrors(t *testing.T) {
	create := func(ctx context.Context, s *mvcc.Snapshot) error {
		_, _, err := catalog.Create(ctx, s, "new")
		return err
	}
	lookup := func(ctx context.Context, s *mvcc.Snapshot) error {
		_, err := catalog.Lookup(ctx, s, "a")
		return err
	}
	list := func(ctx context.Context, s *mvcc.Snapshot) error {
		_, err := catalog.List(ctx, s)
		return err
	}
	for name, tc := range map[string]struct {
		key, value string
		call       func(context.Context, *mvcc.Snapshot) error
	}{
		"lookup, short id": {"na", "\x00\x00\x01", lookup},
		"lookup, id 0":     {"na", "\x00\x00\x00\x00", lookup},
		"list, long id":    {"na", "\x00\x00\x00\x01\x00", list},
		"create, next 0":   {"c", "\x00\x00\x00\x00", create},
	} {
		t.Run(name, func(t *testing.T) {
			db := mvcc.New(btree.Empty())
			apply(t, db, record.Batch{Ops: []record.Op{op(record.OpPut, tc.key, tc.value)}})
			if err := tc.call(t.Context(), db.Snapshot()); !errors.Is(err, mvcc.ErrCorrupt) {
				t.Errorf("err = %v, want ErrCorrupt", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := tc.call(ctx, db.Snapshot()); !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled: err = %v, want context.Canceled", err)
			}
		})
	}

	db := mvcc.New(btree.Empty())
	apply(t, db, record.Batch{Ops: []record.Op{op(record.OpPut, "c", "\xff\xff\xff\xff")}})
	if err := create(t.Context(), db.Snapshot()); err == nil {
		t.Error("create after the last id worked")
	}
}
