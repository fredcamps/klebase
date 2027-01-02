package mvcc_test

import (
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

const userDB, users = 1, 2 // the ids most tests write to

func put(key, value string) record.Op {
	return record.Op{Type: record.OpPut, DBID: userDB, StoreID: users, Key: []byte(key), Value: []byte(value)}
}

func del(key string) record.Op {
	return record.Op{Type: record.OpDelete, DBID: userDB, StoreID: users, Key: []byte(key)}
}

// applyNext applies one group at the next LSN, with one batch for each op.
func applyNext(t *testing.T, d *mvcc.DB, ops ...record.Op) {
	t.Helper()
	g := record.Group{FirstLSN: d.Snapshot().LSN() + 1}
	for _, op := range ops {
		g.Batches = append(g.Batches, record.Batch{Ops: []record.Op{op}})
	}
	if err := d.Apply(g); err != nil {
		t.Fatal(err)
	}
}

// wantGet checks a read of key at LSN x: its value and its version, which is 0 if the key must
// not be found.
func wantGet(t *testing.T, s *mvcc.Snapshot, key string, x uint64, want string, version uint64) {
	t.Helper()
	got, gotVersion, err := s.Get(t.Context(), userDB, users, []byte(key), x)
	if err != nil || string(got) != want || gotVersion != version {
		t.Errorf("Get(%q) at %d = %q, version %d, %v; want %q, version %d", key, x, got, gotVersion, err, want, version)
	}
}

// TestDemo checks criterion 1: a key is read as it was at each LSN.
func TestDemo(t *testing.T) {
	d := mvcc.New(btree.Empty())
	for d.Snapshot().LSN() < 899 {
		applyNext(t, d, put("other", "x"))
	}
	applyNext(t, d, put("user:42", "Anna")) // LSN 900
	for d.Snapshot().LSN() < 1000 {
		applyNext(t, d, put("other", "x"))
	}
	applyNext(t, d, put("user:42", "Ana")) // LSN 1001

	s := d.Snapshot()
	defer s.Release()
	wantGet(t, s, "user:42", 899, "", 0)
	wantGet(t, s, "user:42", 950, "Anna", 900)
	wantGet(t, s, "user:42", 1001, "Ana", 1001)
}

// TestDeleteAndEmptyValue checks criterion 2: an empty value is not a delete, and
// a delete hides the key only from its own LSN on.
func TestDeleteAndEmptyValue(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "v"), put("k", ""), del("k"), put("k", "again")) // LSNs 1 to 4

	s := d.Snapshot()
	wantGet(t, s, "k", 0, "", 0)
	wantGet(t, s, "k", 1, "v", 1)
	wantGet(t, s, "k", 2, "", 2)
	wantGet(t, s, "k", 3, "", 0)
	wantGet(t, s, "k", 4, "again", 4)
}

// TestStoresAreSeparate checks criterion 4: the same user key in another store or
// database is a different key.
func TestStoresAreSeparate(t *testing.T) {
	d := mvcc.New(btree.Empty())
	other := put("k", "other store")
	other.StoreID = users + 1
	applyNext(t, d, other)

	wantGet(t, d.Snapshot(), "k", 1, "", 0)
	got, version, err := d.Snapshot().Get(t.Context(), userDB, users+1, []byte("k"), 1)
	if string(got) != "other store" || version != 1 || err != nil {
		t.Errorf("Get in the other store = %q, version %d, %v", got, version, err)
	}
}

// TestApplyRejects checks criterion 5: a refused group changes nothing.
func TestApplyRejects(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "v"))
	before := d.Snapshot()

	batch := []record.Batch{{Ops: []record.Op{put("k", "new")}}}
	badOp := []record.Batch{{Ops: []record.Op{put("k", "new"), {Type: 9, Key: []byte("k")}}}}
	cases := map[string]struct {
		group record.Group
		want  error
	}{
		"gap":             {record.Group{FirstLSN: 3, Batches: batch}, mvcc.ErrBadLSN},
		"repeated":        {record.Group{FirstLSN: 1, Batches: batch}, mvcc.ErrBadLSN},
		"empty":           {record.Group{FirstLSN: 2}, mvcc.ErrBadLSN},
		"unknown op type": {record.Group{FirstLSN: 2, Batches: badOp}, mvcc.ErrCorrupt},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := d.Apply(tc.group); !errors.Is(err, tc.want) {
				t.Errorf("Apply = %v, want %v", err, tc.want)
			}
			if d.Snapshot() != before {
				t.Error("a rejected group published a new snapshot")
			}
		})
	}
}

// TestGetErrors checks criterion 6: a read never guesses.
func TestGetErrors(t *testing.T) {
	key := keys.AppendPrimary(nil, userDB, users, []byte("k"), 0)
	cases := map[string]struct {
		key, value []byte
		x          uint64
		want       error
	}{
		"above the LSN": {key, []byte{0x01}, 1, mvcc.ErrNotYet},
		"unknown tag":   {key, []byte{0x02}, 0, mvcc.ErrCorrupt},
		"no tag":        {key, nil, 0, mvcc.ErrCorrupt},
		"long key":      {append(key[:len(key):len(key)], 0), []byte{0x01}, 0, mvcc.ErrCorrupt},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree, err := btree.Empty().Apply([]engine.Mutation{{Key: tc.key, Value: tc.value}})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = mvcc.New(tree).Snapshot().Get(t.Context(), userDB, users, []byte("k"), tc.x)
			if !errors.Is(err, tc.want) {
				t.Errorf("Get = %v, want %v", err, tc.want)
			}
		})
	}
}
