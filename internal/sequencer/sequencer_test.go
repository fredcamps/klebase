package sequencer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// keep is how long these tests keep history.
const keep = 10 * time.Minute

// withStores returns a tree without data where stores 1 and 2 of db 1 exist since LSN 0, so
// the first batch of a test still gets LSN 1.
func withStores(t *testing.T) engine.Snapshot {
	t.Helper()
	var muts []engine.Mutation
	for id := range byte(2) {
		key := keys.AppendPrimary(nil, 0, 1, []byte{'s', 0, 0, 0, id + 1}, 0)
		muts = append(muts, engine.Mutation{Key: key, Value: []byte{0x01}})
	}
	tree, err := btree.Empty().Apply(muts)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// open opens a sequencer on fs with a database without data, and closes it at the end.
func open(t *testing.T, fs sim.FS) (*sequencer.Sequencer, *mvcc.DB) {
	t.Helper()
	db := mvcc.New(withStores(t))
	s, err := sequencer.Open(fs, sim.NewSeededRand(1), time.Now, wal.MaxSegmentLen, keep, db)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil && !errors.Is(err, sim.ErrCrashed) {
			t.Errorf("close: %v", err)
		}
	})
	return s, db
}

// put returns a batch that sets key to value.
func put(key, value string) record.Batch {
	return record.Batch{Ops: []record.Op{
		{Type: record.OpPut, DBID: 1, StoreID: 1, Key: []byte(key), Value: []byte(value)},
	}}
}

// wantGet checks the value of key at lsn; "" means not found.
func wantGet(t *testing.T, db *mvcc.DB, key string, lsn uint64, want string) {
	t.Helper()
	snap := db.Snapshot()
	defer snap.Release()
	got, version, err := snap.Get(t.Context(), 1, 1, []byte(key), lsn)
	if err != nil || (version != 0) != (want != "") || string(got) != want {
		t.Errorf("get %s at %d = %q, version %d, %v; want %q", key, lsn, got, version, err, want)
	}
}

// Spec test 1 (S1, S4): a batch is readable at its LSN when Submit returns, and
// after a power loss.
func TestSubmitIsVisibleAndDurable(t *testing.T) {
	mem := sim.NewMemFS(1)
	s, db := open(t, mem)
	for i, value := range []string{"Anna", "Ana"} {
		lsn, err := s.Submit(t.Context(), put("user:42", value))
		if err != nil || lsn != uint64(i+1) {
			t.Fatalf("submit %s = %d, %v; want LSN %d", value, lsn, err, i+1)
		}
		wantGet(t, db, "user:42", lsn, value)
	}

	mem.PowerLoss()
	s, db = open(t, mem)
	wantGet(t, db, "user:42", 1, "Anna")
	wantGet(t, db, "user:42", 2, "Ana")
	if lsn, err := s.Submit(t.Context(), put("user:43", "Bob")); err != nil || lsn != 3 {
		t.Fatalf("submit after reopen = %d, %v; want LSN 3", lsn, err)
	}
}

// Spec test 5 (S6): a failed write or Sync is ErrUnknown and publishes nothing;
// later batches get ErrStopped.
func TestFailedSaveStopsTheSequencer(t *testing.T) {
	for _, op := range []sim.Op{sim.OpWrite, sim.OpSync} {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		mem.SetFaults(sim.FailNth(op, 1))
		if _, err := s.Submit(t.Context(), put("a", "1")); !errors.Is(err, sequencer.ErrUnknown) ||
			!errors.Is(err, sim.ErrInjected) {
			t.Errorf("op %v: submit = %v, want ErrUnknown and the cause", op, err)
		}
		if got := db.Snapshot().LSN(); got != 0 {
			t.Errorf("op %v: published LSN %d, want 0", op, got)
		}
		if _, err := s.Submit(t.Context(), put("b", "2")); !errors.Is(err, sequencer.ErrStopped) ||
			errors.Is(err, sequencer.ErrUnknown) {
			t.Errorf("op %v: next submit = %v, want ErrStopped", op, err)
		}
	}
}

// Spec test 6, first half (S7), and S8: a cancelled Submit and a Submit after Close
// write nothing.
func TestSubmitCancelledOrClosedWritesNothing(t *testing.T) {
	s, db := open(t, sim.NewMemFS(1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Submit(ctx, put("a", "1")); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled submit = %v, want context.Canceled", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := s.Submit(t.Context(), put("a", "1")); !errors.Is(err, sequencer.ErrStopped) {
		t.Errorf("submit after close = %v, want ErrStopped", err)
	}
	if got := db.Snapshot().LSN(); got != 0 {
		t.Errorf("published LSN %d, want 0", got)
	}
}

// Spec test 3 (S2): a bad batch is refused alone, and the sequencer keeps running.
func TestBadBatchIsRefusedAlone(t *testing.T) {
	s, db := open(t, sim.NewMemFS(1))
	op := put("a", "1").Ops[0]
	del, otherStore, otherDB, noKey, badType, big := op, op, op, op, op, op
	del.Type, del.Value = record.OpDelete, nil
	otherStore.StoreID = 2
	otherDB.DBID = 2
	noKey.Key = nil
	badType.Type = 99
	big.Value = make([]byte, record.MaxBodyLen)

	for name, ops := range map[string][]record.Op{
		"no ops":             nil,
		"empty key":          {op, noKey},
		"unknown type":       {badType},
		"set horizon":        {{Type: record.OpSetHorizon, Horizon: 1}},
		"too big":            {big},
		"same key twice":     {op, op},
		"put and delete key": {op, del},
	} {
		if _, err := s.Submit(t.Context(), record.Batch{Ops: ops}); !errors.Is(err, sequencer.ErrInvalid) {
			t.Errorf("%s: submit = %v, want ErrInvalid", name, err)
		}
	}

	// The same user key in another store or database is another key.
	lsn, err := s.Submit(t.Context(), record.Batch{Ops: []record.Op{op, otherStore, otherDB}})
	if err != nil || lsn != 1 {
		t.Fatalf("good batch after the bad ones = %d, %v; want LSN 1", lsn, err)
	}
	wantGet(t, db, "a", lsn, "1")
}
