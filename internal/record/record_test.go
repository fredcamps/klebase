package record_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

// put and del build one op of db 1, store 2.
func put(key, value string) record.Op {
	return record.Op{Type: record.OpPut, DBID: 1, StoreID: 2, Key: []byte(key), Value: []byte(value)}
}

func del(key string) record.Op {
	return record.Op{Type: record.OpDelete, DBID: 1, StoreID: 2, Key: []byte(key)}
}

// group builds a group at LSN 1 and commit time 2 with one batch per argument.
func group(batches ...[]record.Op) record.Group {
	g := record.Group{FirstLSN: 1, CommitUnixMs: 2}
	for _, ops := range batches {
		g.Batches = append(g.Batches, record.Batch{Ops: ops})
	}
	return g
}

// encode encodes g and fails the test on an error.
func encode(t *testing.T, g record.Group) []byte {
	t.Helper()
	body, err := record.AppendGroup(nil, g)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return body
}

// equalGroup fails the test unless got and want hold the same values. Keys and
// values compare with bytes.Equal, so an empty value may be nil (spec D4); a Delete
// must decode with a nil Value.
func equalGroup(t *testing.T, got, want record.Group) {
	t.Helper()
	if got.FirstLSN != want.FirstLSN || got.CommitUnixMs != want.CommitUnixMs {
		t.Fatalf("header: got lsn %d time %d, want lsn %d time %d",
			got.FirstLSN, got.CommitUnixMs, want.FirstLSN, want.CommitUnixMs)
	}
	if len(got.Batches) != len(want.Batches) {
		t.Fatalf("got %d batches, want %d", len(got.Batches), len(want.Batches))
	}
	for i, wb := range want.Batches {
		gb := got.Batches[i]
		if len(gb.Ops) != len(wb.Ops) {
			t.Fatalf("batch %d: got %d ops, want %d", i, len(gb.Ops), len(wb.Ops))
		}
		for j, w := range wb.Ops {
			g := gb.Ops[j]
			if g.Type != w.Type || g.DBID != w.DBID || g.StoreID != w.StoreID ||
				!bytes.Equal(g.Key, w.Key) || !bytes.Equal(g.Value, w.Value) {
				t.Fatalf("batch %d op %d: got %+v, want %+v", i, j, g, w)
			}
			if g.Type == record.OpDelete && g.Value != nil {
				t.Fatalf("batch %d op %d: a Delete decoded with a non-nil value", i, j)
			}
		}
	}
}

// Spec test 1 (E1): valid groups encode and decode to an equal group.
func TestRoundTrip(t *testing.T) {
	many := record.Group{FirstLSN: 1000, CommitUnixMs: 1_767_225_600_000}
	for i := range 300 {
		key := strings.Repeat("k", i%40+1)
		many.Batches = append(many.Batches, record.Batch{Ops: []record.Op{
			put(key, "v"), del(key), put(key+"x", strings.Repeat("v", i)),
		}})
	}
	maxIDs := group([]record.Op{{
		Type: record.OpPut, DBID: math.MaxUint32, StoreID: math.MaxUint32,
		Key: []byte("k"), Value: []byte("v"),
	}})
	lastLSN := group([]record.Op{put("k", "v")})
	lastLSN.FirstLSN = math.MaxUint64 // one batch: its LSN is exactly the largest
	past := group([]record.Op{put("k", "v")})
	past.CommitUnixMs = -1

	cases := map[string]record.Group{
		"one put":         group([]record.Op{put("k", "v")}),
		"one delete":      group([]record.Op{del("k")}),
		"empty value":     group([]record.Op{put("k", "")}),
		"many batches":    many,
		"largest key":     group([]record.Op{put(strings.Repeat("k", math.MaxUint16), "v")}),
		"largest ids":     maxIDs,
		"largest lsn":     lastLSN,
		"negative time":   past,
		"two ops, one op": group([]record.Op{put("a", "1"), del("b")}, []record.Op{put("c", "3")}),
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := record.DecodeGroup(encode(t, want))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			equalGroup(t, got, want)
		})
	}
}

// goldenGroup and goldenBody pin the byte layout: two batches, a Put then a Delete.
var goldenGroup = group([]record.Op{put("k", "v")}, []record.Op{del("k")})

const goldenBody = "01" + // fmt
	"0000000000000001" + // first_lsn 1
	"0000000000000002" + // commit_unix_ms 2
	"0002" + // batch_count 2
	"0001" + // batch 0: op_count 1
	"01" + "00000001" + "00000002" + "0001" + "6b" + // Put, db 1, store 2, key "k"
	"00000001" + "76" + // value_len 1, value "v"
	"0001" + // batch 1: op_count 1
	"02" + "00000001" + "00000002" + "0001" + "6b" // Delete, db 1, store 2, key "k"

// Spec test 2: one fixed group encodes to exact bytes, big-endian.
func TestGoldenBytes(t *testing.T) {
	if got := hex.EncodeToString(encode(t, goldenGroup)); got != goldenBody {
		t.Fatalf("encoded\n got %s\nwant %s", got, goldenBody)
	}
}

// Spec test 3: the smallest valid group is exactly MinBodyLen bytes, and nothing
// shorter decodes.
func TestSmallestBody(t *testing.T) {
	smallest := encode(t, group([]record.Op{del("k")}))
	if len(smallest) != record.MinBodyLen {
		t.Fatalf("smallest body is %d bytes, MinBodyLen is %d", len(smallest), record.MinBodyLen)
	}
	for _, short := range [][]byte{
		nil,
		make([]byte, record.MinBodyLen-1),
		bytes.Repeat([]byte{0xFF}, record.MinBodyLen-1),
	} {
		if _, err := record.DecodeGroup(short); !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("%d-byte body: err = %v, want ErrCorrupt", len(short), err)
		}
	}
}

// Spec test 4 (D1): every prefix of a valid body, and the body plus one trailing
// byte, is ErrCorrupt.
func TestPrefixesAndTrailingBytesAreCorrupt(t *testing.T) {
	body := encode(t, goldenGroup)
	for n := range len(body) {
		if _, err := record.DecodeGroup(body[:n]); !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("prefix of %d bytes: err = %v, want ErrCorrupt", n, err)
		}
	}
	if _, err := record.DecodeGroup(append(bytes.Clone(body), 0)); !errors.Is(err, record.ErrCorrupt) {
		t.Fatalf("one trailing byte: err = %v, want ErrCorrupt", err)
	}
}

// Pieces of hand-built bodies for test 5 (db 1, store 2; LSN 1 unless set).
const (
	hdrLSN1  = "01" + "0000000000000001" + "0000000000000002" // fmt 1, first_lsn 1, time 2
	delK     = "02" + "00000001" + "00000002" + "0001" + "6b" // Delete key "k"
	oneDelK  = "0001" + delK                                  // a batch with one Delete "k"
	smallest = hdrLSN1 + "0001" + oneDelK                     // MinBodyLen bytes

	// putK20 is a Put of key "k" with a 20-byte value. It makes a body larger than
	// its counts' minimum, so the decoder's pre-allocation bound (D2) does not catch
	// a zero count or empty key before the rule under test does.
	putK20 = "01" + "00000001" + "00000002" + "0001" + "6b" + "00000014" +
		"7676767676767676767676767676767676767676"
)

// Spec test 5 (D1): each rejection, on a body that is consistent except for the
// rule under test, so the test fails if that one rule is removed.
func TestDecodeRejections(t *testing.T) {
	cases := map[string]string{
		"fmt 0":               "00" + smallest[2:],
		"fmt 2":               "02" + smallest[2:],
		"type 0":              hdrLSN1 + "0001" + "0001" + "00" + delK[2:],
		"type 3 (SetHorizon)": hdrLSN1 + "0001" + "0001" + "03" + delK[2:],
		"type 255":            hdrLSN1 + "0001" + "0001" + "ff" + delK[2:],
		"op_count 0":          hdrLSN1 + "0002" + "0000" + "0001" + putK20,
		"key_len 0":           hdrLSN1 + "0001" + "0002" + "02" + "00000001" + "00000002" + "0000" + putK20,
		"key past the end":    hdrLSN1 + "0001" + "0001" + "02" + "00000001" + "00000002" + "0005" + "6b",
		"value past the end": hdrLSN1 + "0001" + "0001" +
			"01" + "00000001" + "00000002" + "0001" + "6b" + "00000009" + "76",
		"first_lsn 0":  "01" + "0000000000000000" + "0000000000000002" + "0001" + oneDelK,
		"lsn overflow": "01" + "ffffffffffffffff" + "0000000000000002" + "0002" + oneDelK + oneDelK,
		// batch_count 0 leaves the batch as trailing bytes, so two rules catch it.
		"batch_count 0":        hdrLSN1 + "0000" + oneDelK,
		"batch_count too high": hdrLSN1 + "0002" + oneDelK + "00",
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			body, err := hex.DecodeString(h)
			if err != nil {
				t.Fatalf("bad hex in test: %v", err)
			}
			if _, err := record.DecodeGroup(body); !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt", err)
			}
		})
	}
}

// The hand-built smallest body is the encoder's smallest body.
func TestHandBuiltSmallestMatchesEncoder(t *testing.T) {
	if got := hex.EncodeToString(encode(t, group([]record.Op{del("k")}))); got != smallest {
		t.Fatalf("encoder\n got %s\nwant %s", got, smallest)
	}
}

// Spec test 6 (E1, E2): each invalid group is rejected with ErrInvalidGroup, and dst
// keeps its length and bytes.
func TestEncodeRejections(t *testing.T) {
	tooManyBatches := group()
	for range math.MaxUint16 + 1 {
		tooManyBatches.Batches = append(tooManyBatches.Batches, record.Batch{Ops: []record.Op{del("k")}})
	}
	tooManyOps := make([]record.Op, math.MaxUint16+1)
	for i := range tooManyOps {
		tooManyOps[i] = del("k")
	}
	zeroLSN := group([]record.Op{put("k", "v")})
	zeroLSN.FirstLSN = 0
	overflow := goldenGroup
	overflow.FirstLSN = math.MaxUint64

	cases := map[string]record.Group{
		"no batches":            group(),
		"empty batch":           group([]record.Op{}),
		"too many batches":      tooManyBatches,
		"too many ops":          group(tooManyOps),
		"empty key":             group([]record.Op{put("", "v")}),
		"key too long":          group([]record.Op{put(strings.Repeat("k", math.MaxUint16+1), "v")}),
		"type 0":                group([]record.Op{{Type: 0, Key: []byte("k")}}),
		"type 3 (SetHorizon)":   group([]record.Op{{Type: 3, Key: []byte("k")}}),
		"delete with a value":   group([]record.Op{{Type: record.OpDelete, Key: []byte("k"), Value: []byte{}}}),
		"first lsn 0":           zeroLSN,
		"lsn overflow":          overflow,
		"body over MaxBodyLen":  group([]record.Op{put("k", strings.Repeat("v", record.MaxBodyLen))}),
		"second batch is empty": group([]record.Op{put("k", "v")}, []record.Op{}),
	}
	for name, g := range cases {
		t.Run(name, func(t *testing.T) {
			dst := []byte("prefix")
			out, err := record.AppendGroup(dst, g)
			if !errors.Is(err, record.ErrInvalidGroup) {
				t.Fatalf("err = %v, want ErrInvalidGroup", err)
			}
			if string(out) != "prefix" {
				t.Fatalf("dst changed to %q on an error", out)
			}
		})
	}
}

// Spec test 7: a body of exactly MaxBodyLen bytes is accepted, one byte more is not.
func TestMaxBodyLen(t *testing.T) {
	const overhead = 37 // header 19, op_count 2, Put with a 1-byte key 16
	fits := group([]record.Op{put("k", strings.Repeat("v", record.MaxBodyLen-overhead))})
	body := encode(t, fits)
	if len(body) != record.MaxBodyLen {
		t.Fatalf("body is %d bytes, want exactly MaxBodyLen %d", len(body), record.MaxBodyLen)
	}
	if _, err := record.DecodeGroup(body); err != nil {
		t.Fatalf("decode a MaxBodyLen body: %v", err)
	}
	over := group([]record.Op{put("k", strings.Repeat("v", record.MaxBodyLen-overhead+1))})
	if _, err := record.AppendGroup(nil, over); !errors.Is(err, record.ErrInvalidGroup) {
		t.Fatalf("one byte over: err = %v, want ErrInvalidGroup", err)
	}
}

// Spec test 8 (D3): a decoded group does not alias its input.
func TestDecodedGroupDoesNotAliasInput(t *testing.T) {
	body := encode(t, group([]record.Op{put("k", "v")}))
	g, err := record.DecodeGroup(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	clear(body)
	op := g.Batches[0].Ops[0]
	if string(op.Key) != "k" || string(op.Value) != "v" {
		t.Fatalf("after clearing the input: key %q value %q, want %q %q", op.Key, op.Value, "k", "v")
	}
}

// Spec test 9 (D2): setting any single byte of a valid body to any value gives a
// group or ErrCorrupt, never a panic or another error.
func TestSingleByteEditsNeverPanic(t *testing.T) {
	valid := encode(t, goldenGroup)
	body := make([]byte, len(valid))
	for i := range valid {
		for v := range 256 {
			copy(body, valid)
			body[i] = byte(v)
			if _, err := record.DecodeGroup(body); err != nil && !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("byte %d = %#x: err = %v, want nil or ErrCorrupt", i, v, err)
			}
		}
	}
}
