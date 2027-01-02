package wal

import (
	"bytes"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

// FuzzReadFrame gives any bytes to the code before the checksum: it must never
// panic, and a frame it accepts is exactly what appendFrame writes.
func FuzzReadFrame(f *testing.F) {
	frame := appendFrame(nil, testSegID, body(f, 1))
	f.Add(frame, 0)
	f.Add(append([]byte("header"), frame...), len("header"))
	f.Add(frame[:len(frame)-1], 0)
	f.Add([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0}, 0) // the largest len
	f.Add([]byte{}, -1)

	f.Fuzz(func(t *testing.T, buf []byte, off int) {
		got, next, ok := readFrame(buf, off, testSegID)
		if !ok {
			return
		}
		if again := appendFrame(nil, testSegID, got); !bytes.Equal(again, buf[off:next]) {
			t.Fatalf("accepted % x, but its body is framed as % x", buf[off:next], again)
		}
	})
}

// FuzzDecodeFrame gives any bytes to the code after the checksum, which random
// bytes almost never reach through readFrame. It must never panic, every error is
// ErrCorrupt, and a body it accepts is exactly what the encoder writes.
func FuzzDecodeFrame(f *testing.F) {
	f.Add(body(f, 1))
	drop := record.Group{FirstLSN: 1, Batches: []record.Batch{{Ops: []record.Op{
		{Type: record.OpDelete, StoreID: 1, Key: []byte("k")}, {Type: record.OpRemoveStore, DBID: 1, StoreID: 7},
	}}}}
	b, err := record.AppendGroup(nil, drop)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, b []byte) {
		g, err := decodeFrame(b, record.Fmt)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("error %v does not match ErrCorrupt", err)
			}
			return
		}
		again, err := record.AppendGroup(nil, g)
		if err != nil || !bytes.Equal(again, b) {
			t.Fatalf("accepted % x, but it encodes as % x, %v", b, again, err)
		}
	})
}
