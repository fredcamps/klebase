package mvcc_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

// entryList is an engine.Iterator over entries; after the last one it ends with err.
type entryList struct {
	entries []engine.Mutation
	err     error
	next    int
}

func (l *entryList) Next() bool    { l.next++; return l.next <= len(l.entries) }
func (l *entryList) Key() []byte   { return l.entries[l.next-1].Key }
func (l *entryList) Value() []byte { return l.entries[l.next-1].Value }
func (l *entryList) Err() error    { return l.err }

// Checkpoint spec test 1, without the file: a restored database keeps its LSN and its
// old versions, and accepts only the next group. The model test reads restored ones too.
func TestRestore(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "v"), put("k", ""), del("k"), put("other", "x")) // LSNs 1 to 4
	d, err := mvcc.Restore(btree.Empty(), 4, 0, d.Snapshot().Entries(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	old := record.Group{FirstLSN: 4, Batches: []record.Batch{{Ops: []record.Op{put("k", "again")}}}}
	if err := d.Apply(old); !errors.Is(err, mvcc.ErrBadLSN) {
		t.Errorf("apply at LSN 4 = %v, want ErrBadLSN", err)
	}
	applyNext(t, d, put("k", "new")) // LSN 5
	s := d.Snapshot()
	wantGet(t, s, "k", 1, new("v"))
	wantGet(t, s, "k", 2, new(""))
	wantGet(t, s, "k", 4, nil)
	wantGet(t, s, "k", 5, new("new"))

	d, err = mvcc.Restore(btree.Empty(), 5, 3, s.Entries(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Snapshot().Get(t.Context(), userDB, users, []byte("k"), 2); !errors.Is(err, mvcc.ErrTooOld) {
		t.Errorf("get below the restored horizon = %v, want ErrTooOld", err)
	}
}

// Checkpoint spec test 5 (K6): entries that Apply never writes are refused, and an error
// of the iterator is returned.
func TestRestoreRefuses(t *testing.T) {
	entry := func(key string, lsn uint64, value ...byte) engine.Mutation {
		return engine.Mutation{Key: keys.AppendPrimary(nil, userDB, users, []byte(key), lsn), Value: value}
	}
	good := entry("b", 2, 0x01)
	damaged := engine.Mutation{Key: append(bytes.Clone(good.Key), 0), Value: good.Value}
	errRead := errors.New("read failed")
	for name, tc := range map[string]struct {
		entries engine.Iterator
		horizon uint64
		want    error
	}{
		"repeated key":      {&entryList{entries: []engine.Mutation{good, good}}, 0, mvcc.ErrCorrupt},
		"keys out of order": {&entryList{entries: []engine.Mutation{good, entry("a", 1, 0x01)}}, 0, mvcc.ErrCorrupt},
		"old version first": {&entryList{entries: []engine.Mutation{entry("b", 1, 0x01), good}}, 0, mvcc.ErrCorrupt},
		"damaged key":       {&entryList{entries: []engine.Mutation{damaged}}, 0, mvcc.ErrCorrupt},
		"LSN 0":             {&entryList{entries: []engine.Mutation{entry("b", 0, 0x01)}}, 0, mvcc.ErrCorrupt},
		"LSN too high":      {&entryList{entries: []engine.Mutation{entry("b", 3, 0x01)}}, 0, mvcc.ErrCorrupt},
		"unknown tag":       {&entryList{entries: []engine.Mutation{entry("b", 2, 0x02)}}, 0, mvcc.ErrCorrupt},
		"no tag":            {&entryList{entries: []engine.Mutation{entry("b", 2)}}, 0, mvcc.ErrCorrupt},
		"horizon too high":  {&entryList{}, 3, mvcc.ErrCorrupt},
		"failed iterator":   {&entryList{entries: []engine.Mutation{good}, err: errRead}, 0, errRead},
	} {
		t.Run(name, func(t *testing.T) {
			if d, err := mvcc.Restore(btree.Empty(), 2, tc.horizon, tc.entries); !errors.Is(err, tc.want) || d != nil {
				t.Errorf("restore = %v, %v; want no database, %v", d, err, tc.want)
			}
		})
	}
	if _, err := mvcc.Restore(btree.Empty(), 2, 2, &entryList{entries: []engine.Mutation{good}}); err != nil {
		t.Errorf("restore of a good entry: %v", err)
	}
}

// Entries stops when its context is cancelled.
func TestEntriesStopsWhenCancelled(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "v"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := mvcc.Restore(btree.Empty(), 1, 0, d.Snapshot().Entries(ctx)); !errors.Is(err, context.Canceled) {
		t.Errorf("restore = %v, want context.Canceled", err)
	}
}
