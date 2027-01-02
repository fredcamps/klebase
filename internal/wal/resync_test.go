package wal

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 31 (R5): the scan gives the same answer as reading every offset as a frame.
func TestScanMatchesReadFrame(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 0x736361))
	h := header{fmt: record.Fmt, segID: rng.Uint64()}
	found := 0
	for range 5000 {
		buf := make([]byte, 20+rng.IntN(5000))
		for i := range buf {
			buf[i] = byte(rng.Uint32())
		}
		for p := 0; p+frameHeaderLen < len(buf); p += 9 + rng.IntN(60) { // fake headers
			binary.BigEndian.PutUint32(buf[p:], rng.Uint32N(uint32(len(buf)-p)))
			buf[p+frameHeaderLen] = h.fmt
		}
		if rng.IntN(2) == 0 { // a valid frame
			body := make([]byte, rng.IntN(3000))
			if len(body) > 0 {
				body[0] = h.fmt
			}
			at := rng.IntN(len(buf))
			buf = append(appendFrame(bytes.Clone(buf[:at]), h.segID, body), buf[at:]...)
		}

		start, want, wantOK := rng.IntN(20), 0, false
		for p := start; p < len(buf) && !wantOK; p++ {
			body, _, ok := readFrame(buf, p, h.segID)
			if ok && (len(body) == 0 || body[0] == h.fmt) {
				want, wantOK = p, true
			}
		}
		if got, ok := validFrameAfter(buf, start, h); got != want || ok != wantOK {
			t.Fatalf("scan from %d of %d bytes = %d, %v; want %d, %v", start, len(buf), got, ok, want, wantOK)
		}
		if wantOK {
			found++
		}
	}
	if found < 1000 || found > 4000 {
		t.Errorf("a valid frame in %d of 5000 tails, want about half", found)
	}
}

// Spec test 32 (R5, known issue 42): a value full of fake frame headers does not make
// recovery slow.
func TestFakeHeadersDoNotSlowRecovery(t *testing.T) {
	fs := sim.NewMemFS(1)
	groups := buildLog(t, fs, 1, 10)
	end := len(readSegment(t, fs))
	tail := make([]byte, 4<<20)
	for p := 0; p+frameHeaderLen < len(tail); p += frameHeaderLen + 1 {
		binary.BigEndian.PutUint32(tail[p:], uint32(len(tail)-p-frameHeaderLen))
		tail[p+frameHeaderLen] = record.Fmt
	}
	rewrite(t, fs, func(b []byte) []byte { return append(b, tail...) })
	start := time.Now()
	wantTruncated(t, fs, groups, 1, end)
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("recovery took %v, want less than 20 s", d)
	}
}

// Spec test 33 (R5): a torn tail is at most one frame long. A longer one is corruption.
func TestTailLongerThanOneFrameIsCorrupt(t *testing.T) {
	const longest = frameHeaderLen + record.MaxBodyLen
	for _, size := range []int{longest, longest + 1} {
		fs := sim.NewMemFS(1)
		groups := buildLog(t, fs, 1, 10)
		end := len(readSegment(t, fs))
		rewrite(t, fs, func(b []byte) []byte { return append(b, bytes.Repeat([]byte{0xFF}, size)...) })
		if size == longest {
			wantTruncated(t, fs, groups, 1, end)
		} else {
			wantCorrupt(t, fs)
		}
	}
}
