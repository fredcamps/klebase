package mvcc_test

import (
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

func setHorizon(lsn uint64) record.Op { return record.Op{Type: record.OpSetHorizon, Horizon: lsn} }

// GC spec test 2 (GC8): Apply publishes the horizon with its LSN. Reads below it are
// refused, the horizon itself and every later LSN can be read, and older snapshots do not
// change.
func TestApplyPublishesTheHorizon(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "1"), put("k", "2"), put("k", "3")) // LSNs 1 to 3
	before := d.Snapshot()
	applyNext(t, d, setHorizon(2)) // LSN 4

	s := d.Snapshot()
	if s.LSN() != 4 || s.GCHorizon() != 2 {
		t.Fatalf("LSN %d, horizon %d; want 4, 2", s.LSN(), s.GCHorizon())
	}
	if _, _, err := s.Get(t.Context(), userDB, users, []byte("k"), 1); !errors.Is(err, mvcc.ErrTooOld) {
		t.Errorf("get below the horizon = %v, want ErrTooOld", err)
	}
	wantGet(t, s, "k", 2, new("2"))
	wantGet(t, s, "k", 4, new("3"))
	wantGet(t, before, "k", 1, new("1"))

	applyNext(t, d, put("k", "5")) // an ordinary group keeps the horizon
	if got := d.Snapshot().GCHorizon(); got != 2 {
		t.Errorf("horizon %d after another group, want 2", got)
	}
}

// GC spec test 2 (GC8): a horizon that goes back, or is above the LSN of its batch, is
// ErrCorrupt and publishes nothing. The same horizon again, and its own LSN, are allowed.
func TestApplyRefusesABadHorizon(t *testing.T) {
	d := mvcc.New(btree.Empty())
	applyNext(t, d, put("k", "1"), put("k", "2"), put("k", "3"), setHorizon(2)) // LSNs 1 to 4
	before := d.Snapshot()
	for _, horizon := range []uint64{1, 6} {
		g := record.Group{FirstLSN: 5, Batches: []record.Batch{{Ops: []record.Op{setHorizon(horizon)}}}}
		if err := d.Apply(g); !errors.Is(err, mvcc.ErrCorrupt) {
			t.Errorf("horizon %d = %v, want ErrCorrupt", horizon, err)
		}
		if d.Snapshot() != before {
			t.Errorf("horizon %d: a refused group published a new snapshot", horizon)
		}
	}
	applyNext(t, d, setHorizon(2)) // LSN 5
	applyNext(t, d, setHorizon(6)) // LSN 6
	if got := d.Snapshot().GCHorizon(); got != 6 {
		t.Errorf("horizon %d, want 6", got)
	}
}
