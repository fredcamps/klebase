package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

const (
	testSegID = 0x0123456789ABCDEF
	otherID   = 0x0123456789ABCDEE // differs from testSegID in one bit
	// collidingID has crc32c(id ‖ 0x00000000) = 0, so 8 zero bytes pass its CRC.
	collidingID = 0x000000002AA4D097
)

// body encodes a small valid group starting at lsn.
func body(tb testing.TB, lsn uint64) []byte {
	tb.Helper()
	g := record.Group{FirstLSN: lsn, CommitUnixMs: 7, Batches: []record.Batch{{Ops: []record.Op{
		{Type: record.OpPut, DBID: 1, StoreID: 2, Key: []byte("key"), Value: []byte("value")},
	}}}}
	b, err := record.AppendGroup(nil, g)
	if err != nil {
		tb.Fatalf("encode: %v", err)
	}
	return b
}

// Spec test 1: frames parse back to their bodies, one after another.
func TestFrameRoundTrip(t *testing.T) {
	b1, b2 := body(t, 1), body(t, 2)
	buf := appendFrame([]byte("header"), testSegID, b1)
	buf = appendFrame(buf, testSegID, b2)

	got, next, ok := readFrame(buf, len("header"), testSegID)
	if !ok || !bytes.Equal(got, b1) || next != len("header")+frameHeaderLen+len(b1) {
		t.Fatalf("first frame: ok %v next %d body %x", ok, next, got)
	}
	got, end, ok := readFrame(buf, next, testSegID)
	if !ok || !bytes.Equal(got, b2) || end != len(buf) {
		t.Fatalf("second frame: ok %v next %d (len %d) body %x", ok, end, len(buf), got)
	}
}

// Spec test 2 (F1, F2): every single-bit flip in a frame makes it a bad frame.
func TestEverySingleBitFlipIsABadFrame(t *testing.T) {
	frame := appendFrame(nil, testSegID, body(t, 1))
	buf := make([]byte, len(frame))
	for bit := range len(frame) * 8 {
		copy(buf, frame)
		buf[bit/8] ^= 1 << (bit % 8)
		if _, _, ok := readFrame(buf, 0, testSegID); ok {
			t.Fatalf("flip of bit %d (byte %d) still reads as a valid frame", bit, bit/8)
		}
	}
}

// Spec test 3 (F2): a frame CRC'd with another segment's id is a bad frame.
func TestFrameFromAnotherSegmentIsBad(t *testing.T) {
	frame := appendFrame(nil, otherID, body(t, 1))
	if _, _, ok := readFrame(frame, 0, testSegID); ok {
		t.Fatal("a frame from another segment reads as valid")
	}
}

// Spec test 4 (F4, H2): a tail shorter than the prefix is bad, and so is a
// zero-filled tail, for any segment_id that creation can draw.
func TestShortAndZeroTailsAreBad(t *testing.T) {
	frame := appendFrame(nil, testSegID, body(t, 1))
	for n := 1; n < frameHeaderLen; n++ {
		if _, _, ok := readFrame(frame[:n], 0, testSegID); ok {
			t.Fatalf("a %d-byte tail reads as valid", n)
		}
	}
	if _, _, ok := readFrame(make([]byte, 4096), 0, testSegID); ok {
		t.Fatal("a zero-filled tail reads as valid")
	}
}

// Why creation redraws (H2): with the colliding id, 8 zero bytes are a CRC-valid
// empty frame, which F3 would report as corruption instead of a torn tail.
func TestZeroTailPassesTheCRCOfTheCollidingID(t *testing.T) {
	got, next, ok := readFrame(make([]byte, 4096), 0, collidingID)
	if !ok || len(got) != 0 || next != frameHeaderLen {
		t.Fatalf("colliding id: ok %v next %d body %d bytes, want a valid empty frame",
			ok, next, len(got))
	}
}

// Spec test 5 (F1): len over MaxBodyLen is bad even when the bytes and the CRC are
// there, and the check allocates nothing.
func TestOversizedLenIsBadWithoutAllocating(t *testing.T) {
	huge := make([]byte, record.MaxBodyLen+1)
	buf := appendFrame(nil, testSegID, huge) // a valid CRC over a too-long body
	if got := binary.BigEndian.Uint32(buf); got != record.MaxBodyLen+1 {
		t.Fatalf("test frame has len %d", got)
	}
	if _, _, ok := readFrame(buf, 0, testSegID); ok {
		t.Fatal("a frame over MaxBodyLen reads as valid")
	}
	allocs := testing.AllocsPerRun(10, func() {
		readFrame(buf, 0, testSegID)
	})
	if allocs != 0 {
		t.Fatalf("readFrame allocated %v times, want 0", allocs)
	}
}

// Spec test 6 (F3, F5): a frame whose CRC passes but whose body cannot decode is
// ErrCorrupt (matching record.ErrCorrupt too), never a bad frame.
func TestCRCValidUndecodableFramesAreCorrupt(t *testing.T) {
	zeroBatches := body(t, 1)
	binary.BigEndian.PutUint16(zeroBatches[17:], 0) // batch_count = 0
	cases := map[string][]byte{
		"empty body":      {},
		"len below min":   body(t, 1)[:record.MinBodyLen-1],
		"batch_count = 0": zeroBatches,
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			got, _, ok := readFrame(appendFrame(nil, testSegID, b), 0, testSegID)
			if !ok {
				t.Fatal("CRC-valid frame reads as a bad frame")
			}
			_, err := decodeFrame(got, record.Fmt)
			if !errors.Is(err, ErrCorrupt) || len(got) > 0 && !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt (and record.ErrCorrupt)", err)
			}
		})
	}
}

// Spec F5: a body whose fmt differs from its segment's fmt is ErrCorrupt.
func TestFrameFmtMustMatchSegment(t *testing.T) {
	if _, err := decodeFrame(body(t, 1), record.Fmt+1); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
	g, err := decodeFrame(body(t, 5), record.Fmt)
	if err != nil || g.FirstLSN != 5 {
		t.Fatalf("valid body: lsn %d err %v", g.FirstLSN, err)
	}
}
