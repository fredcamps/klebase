package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// buildLog appends n groups (LSN 1..n, one batch each, values of valueLen bytes)
// to a new log in fs, closes it, and returns the groups.
func buildLog(t *testing.T, fs sim.FS, n, valueLen int) []record.Group {
	t.Helper()
	l, _ := open(t, fs)
	var groups []record.Group
	for i := range n {
		g := groupAt(uint64(i+1), 1)
		g.Batches[0].Ops[0].Value = bytes.Repeat([]byte{'v'}, valueLen)
		appendOK(t, l, g)
		groups = append(groups, g)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return groups
}

// readSegment returns the bytes of the first segment as reads see them.
func readSegment(t *testing.T, fs sim.FS) []byte {
	t.Helper()
	f, err := fs.Open(firstSegment)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	b, err := readAll(f)
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return b
}

// rewrite replaces the first segment with edit(its bytes), durably, through the FS
// API: MemFS has no bit flips in M1 (sim-memfs.md R13).
func rewrite(t *testing.T, fs sim.FS, edit func(b []byte) []byte) {
	t.Helper()
	b := edit(readSegment(t, fs))
	if err := fs.Remove(firstSegment); err != nil {
		t.Fatalf("remove: %v", err)
	}
	f, err := fs.Create(firstSegment)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := writeFull(f, b); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := errors.Join(f.Sync(), fs.SyncDir(), f.Close()); err != nil {
		t.Fatalf("sync and close: %v", err)
	}
}

// frameOffsets returns the offset of each frame of a clean segment, then its end.
func frameOffsets(t *testing.T, b []byte) []int {
	t.Helper()
	h, err := parseHeader(b)
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	offs := []int{headerLen}
	for off := headerLen; off < len(b); {
		_, next, ok := readFrame(b, off, h.segID)
		if !ok {
			t.Fatalf("bad frame at %d in a clean segment", off)
		}
		offs = append(offs, next)
		off = next
	}
	return offs
}

// segID returns the segment_id in the header of b.
func segID(t *testing.T, b []byte) uint64 {
	t.Helper()
	h, err := parseHeader(b)
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	return h.segID
}

// openReplay opens the log and returns the replayed groups, or the error.
func openReplay(fs sim.FS) ([]record.Group, *Log, error) {
	var replayed []record.Group
	l, err := Open(fs, sim.NewSeededRand(1), MaxSegmentLen, 0, func(g record.Group) error {
		replayed = append(replayed, g)
		return nil
	})
	return replayed, l, err
}

// wantTruncated opens the log, expects the first keep groups and the segment cut
// to cut bytes, then checks that the log appends and reopens normally.
func wantTruncated(t *testing.T, fs sim.FS, groups []record.Group, keep, cut int) {
	t.Helper()
	replayed, l, err := openReplay(fs)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !reflect.DeepEqual(replayed, groups[:keep]) {
		t.Fatalf("replayed %d groups, want the first %d", len(replayed), keep)
	}
	if size := segmentSize(t, fs); size != int64(cut) {
		t.Fatalf("segment is %d bytes, want it truncated to %d", size, cut)
	}
	next := groupAt(uint64(keep+1), 1)
	appendOK(t, l, next)
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	again, l, err := openReplay(fs)
	if err != nil || len(again) != keep+1 {
		t.Fatalf("reopen: %d groups, err %v; want %d", len(again), err, keep+1)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// wantCorrupt opens the log, expects ErrCorrupt, and checks the segment is
// unchanged: corruption is never truncated.
func wantCorrupt(t *testing.T, fs sim.FS) {
	t.Helper()
	before := readSegment(t, fs)
	if _, l, err := openReplay(fs); !errors.Is(err, ErrCorrupt) || l != nil {
		t.Fatalf("err = %v, log %v; want ErrCorrupt and no log", err, l)
	}
	if after := readSegment(t, fs); !bytes.Equal(after, before) {
		t.Fatalf("segment changed from %d to %d bytes after ErrCorrupt", len(before), len(after))
	}
}

// Spec test 13 (R5): a last frame cut short is a torn tail, truncated.
func TestTornLastFrameIsTruncated(t *testing.T) {
	fs := sim.NewMemFS(1)
	groups := buildLog(t, fs, 3, 10)
	offs := frameOffsets(t, readSegment(t, fs))
	rewrite(t, fs, func(b []byte) []byte { return b[:offs[3]-5] })
	wantTruncated(t, fs, groups, 2, offs[2])
}

// Spec test 13 (F4, H2): a tail of 1 to 7 bytes, or of zeros, after the last frame
// is a torn tail, truncated.
func TestShortAndZeroTailsAreTruncated(t *testing.T) {
	tails := map[string][]byte{"4 KiB of zeros": make([]byte, 4096)}
	for n := 1; n < frameHeaderLen; n++ {
		tails[string(rune('0'+n))+" bytes"] = bytes.Repeat([]byte{0xA5}, n)
	}
	for name, tail := range tails {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			groups := buildLog(t, fs, 3, 10)
			end := len(readSegment(t, fs))
			rewrite(t, fs, func(b []byte) []byte { return append(b, tail...) })
			wantTruncated(t, fs, groups, 3, end)
		})
	}
}

// Spec test 13 (R5): a last frame persisted out of order (its first page lost as
// zeros, later pages present) is a torn tail, truncated.
func TestOutOfOrderTornTailIsTruncated(t *testing.T) {
	fs := sim.NewMemFS(1)
	groups := buildLog(t, fs, 2, 10_000) // the last frame spans three pages
	offs := frameOffsets(t, readSegment(t, fs))
	rewrite(t, fs, func(b []byte) []byte {
		clear(b[offs[1] : offs[1]+4096])
		return b
	})
	wantTruncated(t, fs, groups, 1, offs[1])
}

// Spec test 13 (R5): a valid frame after a bad one is ErrCorrupt, not a torn tail.
func TestValidFrameAfterBadOneIsCorrupt(t *testing.T) {
	fs := sim.NewMemFS(1)
	buildLog(t, fs, 3, 10)
	offs := frameOffsets(t, readSegment(t, fs))
	rewrite(t, fs, func(b []byte) []byte { b[offs[1]+frameHeaderLen+5] ^= 1; return b })
	wantCorrupt(t, fs)
}

// Spec R5: the scan skips the fmt check for len = 0, so a CRC-valid empty frame
// ending exactly at the end of the file is found, without reading past it.
func TestEmptyFrameAfterBadOneIsCorrupt(t *testing.T) {
	fs := sim.NewMemFS(1)
	buildLog(t, fs, 2, 10)
	offs := frameOffsets(t, readSegment(t, fs))
	rewrite(t, fs, func(b []byte) []byte {
		id := segID(t, b)
		b = b[:offs[1]+3] // frame 2 cut short: a bad frame
		return appendFrame(b, id, nil)
	})
	wantCorrupt(t, fs)
}

// Spec test 14 (R5, R10): every single-bit flip in a synced frame other than the
// last is ErrCorrupt; in the last frame it looks like a torn tail and is truncated.
func TestBitFlipsInSyncedFrames(t *testing.T) {
	fs := sim.NewMemFS(1)
	groups := buildLog(t, fs, 3, 4)
	clean := readSegment(t, fs)
	offs := frameOffsets(t, clean)
	for frame := range 3 {
		for bit := offs[frame] * 8; bit < offs[frame+1]*8; bit++ {
			fs := sim.NewMemFS(1)
			buildLog(t, fs, 3, 4)
			rewrite(t, fs, func(b []byte) []byte { b[bit/8] ^= 1 << (bit % 8); return b })
			replayed, l, err := openReplay(fs)
			switch {
			case frame < 2 && !errors.Is(err, ErrCorrupt):
				t.Fatalf("frame %d bit %d: err = %v, want ErrCorrupt", frame, bit, err)
			case frame == 2 && (err != nil || !reflect.DeepEqual(replayed, groups[:2])):
				t.Fatalf("frame %d bit %d: %d groups, err %v; want 2 and truncation",
					frame, bit, len(replayed), err)
			}
			if l != nil {
				if err := l.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			}
		}
	}
}

// Spec test 15 (F5): a CRC-valid frame that fails to decode is ErrCorrupt and never
// truncated, also as the last frame, where a torn tail would be.
func TestCRCValidUndecodableFrameIsCorrupt(t *testing.T) {
	for _, last := range []bool{false, true} {
		fs := sim.NewMemFS(1)
		buildLog(t, fs, 3, 10)
		offs := frameOffsets(t, readSegment(t, fs))
		target := 1
		if last {
			target = 2
		}
		rewrite(t, fs, func(b []byte) []byte {
			id := segID(t, b)
			body := bytes.Clone(b[offs[target]+frameHeaderLen : offs[target+1]])
			binary.BigEndian.PutUint16(body[17:], 0) // batch_count = 0
			out := appendFrame(bytes.Clone(b[:offs[target]]), id, body)
			return append(out, b[offs[target+1]:]...)
		})
		wantCorrupt(t, fs)
	}
}

// Spec test 16 (R4): an LSN gap, or a first frame not at the header's first_lsn, is
// ErrCorrupt.
func TestLSNGapIsCorrupt(t *testing.T) {
	cases := map[string][]uint64{
		"gap between frames":       {1, 2, 4},
		"first frame not at lsn 1": {2, 3},
		"lsn goes back":            {1, 2, 2},
	}
	for name, lsns := range cases {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			buildLog(t, fs, 1, 10)
			rewrite(t, fs, func(b []byte) []byte {
				id := segID(t, b)
				b = b[:headerLen]
				for _, lsn := range lsns {
					body, err := record.AppendGroup(nil, groupAt(lsn, 1))
					if err != nil {
						t.Fatalf("encode: %v", err)
					}
					b = appendFrame(b, id, body)
				}
				return b
			})
			wantCorrupt(t, fs)
		})
	}
}
