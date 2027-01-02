package record_test

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

// removeHex is the op RemoveStore of db 1, store 258.
const removeHex = "04" + "00000001" + "00000102"

// Catalog spec test 9: RemoveStore has exactly these bytes, and comes back from them. It is
// the shortest op, and many of them still fit the size check of a batch (D2).
func TestRemoveStore(t *testing.T) {
	remove := record.Op{Type: record.OpRemoveStore, DBID: 1, StoreID: 258}
	g := group([]record.Op{del("k"), remove, remove})
	if got, want := hex.EncodeToString(encode(t, g)), hdrLSN1+"0001"+"0003"+delK+removeHex+removeHex; got != want {
		t.Fatalf("encoded\n got %s\nwant %s", got, want)
	}
	got, err := record.DecodeGroup(encode(t, g))
	if err != nil {
		t.Fatal(err)
	}
	equalGroup(t, got, g)
}

// Catalog spec test 9: a RemoveStore with other fields, in db 0, or alone in its batch is
// refused when it is written and when it is read.
func TestBadRemoveStore(t *testing.T) {
	ok := record.Op{Type: record.OpRemoveStore, DBID: 1, StoreID: 258}
	for name, change := range map[string]func(*record.Op){
		"db 0":    func(op *record.Op) { op.DBID = 0 },
		"key":     func(op *record.Op) { op.Key = []byte("k") },
		"value":   func(op *record.Op) { op.Value = []byte{} },
		"horizon": func(op *record.Op) { op.Horizon = 1 },
	} {
		op := ok
		change(&op)
		wantInvalid(t, name, group([]record.Op{del("k"), op}))
	}
	size := len(encode(t, group([]record.Op{put("k", "")})))
	largest := put("k", strings.Repeat("v", record.MaxBodyLen-size))
	wantInvalid(t, "over MaxBodyLen", group([]record.Op{largest, ok}))
	wantInvalid(t, "alone", group([]record.Op{ok}))
	wantInvalid(t, "alone in the second batch", group([]record.Op{del("k")}, []record.Op{ok}))

	for name, body := range map[string]string{
		"db 0":                      hdrLSN1 + "0001" + "0002" + delK + "04" + "00000000" + "00000102",
		"alone in the second batch": hdrLSN1 + "0002" + "0001" + putK20 + "0001" + removeHex,
		"cut":                       hdrLSN1 + "0001" + "0002" + delK + removeHex[:16],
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
