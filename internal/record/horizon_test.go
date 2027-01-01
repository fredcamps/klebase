package record_test

import (
	"encoding/hex"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

// horizonHex is the op SetHorizon(258), and horizonBody a group with only that op.
const (
	horizonHex  = "03" + "00000000" + "00000000" + "0000000000000102"
	horizonBody = hdrLSN1 + "0001" + "0001" + horizonHex
)

// GC spec test 1: SetHorizon has exactly these bytes, and comes back from them.
func TestSetHorizon(t *testing.T) {
	g := group([]record.Op{{Type: record.OpSetHorizon, Horizon: 258}})
	if got := hex.EncodeToString(encode(t, g)); got != horizonBody {
		t.Fatalf("encoded\n got %s\nwant %s", got, horizonBody)
	}
	got, err := record.DecodeGroup(encode(t, g))
	if err != nil {
		t.Fatal(err)
	}
	equalGroup(t, got, g)
	if h := got.Batches[0].Ops[0].Horizon; h != 258 {
		t.Errorf("horizon %d, want 258", h)
	}
}

// GC spec test 1: a SetHorizon with other fields, or beside another op or batch, is refused
// when it is written and when it is read.
func TestBadSetHorizon(t *testing.T) {
	ok := record.Op{Type: record.OpSetHorizon, Horizon: 258}
	for name, change := range map[string]func(*record.Op){
		"database":        func(op *record.Op) { op.DBID = 1 },
		"store":           func(op *record.Op) { op.StoreID = 1 },
		"key":             func(op *record.Op) { op.Key = []byte("k") },
		"value":           func(op *record.Op) { op.Value = []byte{} },
		"horizon 0":       func(op *record.Op) { op.Horizon = 0 },
		"put, horizon":    func(op *record.Op) { *op = put("k", "v"); op.Horizon = 1 },
		"delete, horizon": func(op *record.Op) { *op = del("k"); op.Horizon = 1 },
	} {
		op := ok
		change(&op)
		wantInvalid(t, name, group([]record.Op{op}))
	}
	wantInvalid(t, "op before", group([]record.Op{del("k"), ok}))
	wantInvalid(t, "op after", group([]record.Op{ok, del("k")}))
	wantInvalid(t, "batch before", group([]record.Op{del("k")}, []record.Op{ok}))
	wantInvalid(t, "batch after", group([]record.Op{ok}, []record.Op{del("k")}))

	for name, body := range map[string]string{
		"database":     hdrLSN1 + "0001" + "0001" + "03" + "00000001" + "00000000" + "0000000000000102",
		"store":        hdrLSN1 + "0001" + "0001" + "03" + "00000000" + "00000001" + "0000000000000102",
		"horizon 0":    hdrLSN1 + "0001" + "0001" + "03" + "00000000" + "00000000" + "0000000000000000",
		"cut":          horizonBody[:len(horizonBody)-2],
		"byte after":   horizonBody + "00",
		"op before":    hdrLSN1 + "0001" + "0002" + delK + horizonHex,
		"op after":     hdrLSN1 + "0001" + "0002" + horizonHex + delK,
		"batch before": hdrLSN1 + "0002" + oneDelK + "0001" + horizonHex,
		"batch after":  hdrLSN1 + "0002" + "0001" + horizonHex + oneDelK,
	} {
		b, err := hex.DecodeString(body)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := record.DecodeGroup(b); !errors.Is(err, record.ErrCorrupt) {
			t.Errorf("decode, %s: err = %v, want ErrCorrupt", name, err)
		}
	}
}

func wantInvalid(t *testing.T, name string, g record.Group) {
	t.Helper()
	if _, err := record.AppendGroup(nil, g); !errors.Is(err, record.ErrInvalidGroup) {
		t.Errorf("encode, %s: err = %v, want ErrInvalidGroup", name, err)
	}
}
