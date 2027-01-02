package sequencer_test

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// entry returns the catalog key that says that the store id exists.
func entry(id byte) []byte { return []byte{'s', 0, 0, 0, id} }

// in returns b with every op moved to the store id.
func in(id uint32, b record.Batch) record.Batch {
	for i := range b.Ops {
		b.Ops[i].StoreID = id
	}
	return b
}

// Catalog spec test 4 (CT7) and CT8: each batch sees the stores that the batches before it in
// the group created and dropped. A refused batch writes nothing, and the others commit.
func TestStoresInsideOneGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem) // with the stores 1 and 2
		create := record.Batch{Ops: []record.Op{{Type: record.OpPut, StoreID: 1, Key: entry(3)}}}
		drop := record.Batch{Ops: []record.Op{
			{Type: record.OpDelete, StoreID: 1, Key: entry(1)},
			{Type: record.OpRemoveStore, DBID: 1, StoreID: 1},
		}}
		dropIf := sequencer.Condition{Check: sequencer.UnmodifiedSince, StoreID: 1, Key: entry(1)}
		dropped := when(sequencer.MustNotExist, "x", 0) // in store 1
		tooEarly := when(sequencer.UnmodifiedSince, "x", 0)
		tooEarly.StoreID = 3

		both := put("b", "x")
		both.Ops = append(both.Ops, in(2, put("b", "x")).Ops...)
		steps := []struct {
			name string
			conditional
			want error
		}{
			{"before the drop", conditional{put("a", "x"), nil}, nil},
			{"unknown store", conditional{in(3, put("a", "x")), nil}, catalog.ErrNotFound},
			{"drop", conditional{drop, []sequencer.Condition{dropIf}}, nil},
			{"second drop", conditional{drop, []sequencer.Condition{dropIf}}, sequencer.ErrAborted},
			{"after the drop", conditional{put("a", "y"), nil}, catalog.ErrNotFound},
			{"one of two stores", conditional{both, nil}, catalog.ErrNotFound},
			{"condition", conditional{in(2, put("c", "x")), []sequencer.Condition{dropped}}, catalog.ErrNotFound},
			{"create", conditional{create, nil}, nil},
			{"new store", conditional{in(3, put("a", "z")), nil}, nil},
			{"read before the create", conditional{in(3, put("d", "x")), []sequencer.Condition{tooEarly}}, sequencer.ErrAborted},
			{"other store", conditional{in(2, put("a", "x")), nil}, nil},
		}
		var group []conditional
		for _, step := range steps {
			group = append(group, step.conditional)
		}
		answers, writes := submitAsGroup(t, mem, s, group...)
		next := uint64(2) // the batch before the group has LSN 1
		for i, a := range answers {
			if !errors.Is(a.err, steps[i].want) || a.err == nil && a.lsn != next {
				t.Errorf("%s = %d, %v; want %v", steps[i].name, a.lsn, a.err, steps[i].want)
			}
			if steps[i].want == nil {
				next++
			}
		}
		if writes != 1 {
			t.Errorf("%d writes, want one frame", writes)
		}
		wantEntries(t, db, 2) // key a in the stores 2 and 3
	})
}
