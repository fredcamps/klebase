package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// scriptedRand returns its ids in order, 8 bytes each, big-endian; then io.EOF.
type scriptedRand struct{ ids []uint64 }

func (r *scriptedRand) Read(p []byte) (int, error) {
	if len(r.ids) == 0 {
		return 0, io.EOF
	}
	if len(p) != 8 {
		return 0, fmt.Errorf("scriptedRand: read of %d bytes, want 8", len(p))
	}
	binary.BigEndian.PutUint64(p, r.ids[0])
	r.ids = r.ids[1:]
	return 8, nil
}

// recordFS logs every Create, Write, Sync and SyncDir, and fails the one named in
// failAt with sim.ErrInjected. MemFS cannot fail SyncDir, so the test wraps it.
type recordFS struct {
	sim.FS
	ops    []string
	failAt string
}

func (r *recordFS) step(op string) error {
	r.ops = append(r.ops, op)
	if op == r.failAt {
		return sim.ErrInjected
	}
	return nil
}

func (r *recordFS) Create(name string) (sim.File, error) {
	if err := r.step("create"); err != nil {
		return nil, err
	}
	f, err := r.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &recordFile{File: f, fs: r}, nil
}

func (r *recordFS) SyncDir() error {
	if err := r.step("syncdir"); err != nil {
		return err
	}
	return r.FS.SyncDir()
}

type recordFile struct {
	sim.File
	fs *recordFS
}

func (f *recordFile) Write(p []byte) (int, error) {
	if err := f.fs.step("write"); err != nil {
		return 0, err
	}
	return f.File.Write(p)
}

func (f *recordFile) Sync() error {
	if err := f.fs.step("sync"); err != nil {
		return err
	}
	return f.File.Sync()
}

func validHeader() header {
	return header{fmt: record.Fmt, timeline: 3, segID: testSegID, firstLSN: 42}
}

// Spec test 7 (H1): a header round trips, and every single-bit flip is detected.
func TestHeaderRoundTripAndBitFlips(t *testing.T) {
	want := validHeader()
	b := appendHeader(nil, want)
	if len(b) != headerLen {
		t.Fatalf("header is %d bytes, want %d", len(b), headerLen)
	}
	got, err := parseHeader(b)
	if err != nil || got != want {
		t.Fatalf("parse: got %+v err %v, want %+v", got, err, want)
	}
	buf := make([]byte, headerLen)
	for bit := range headerLen * 8 {
		copy(buf, b)
		buf[bit/8] ^= 1 << (bit % 8)
		if _, err := parseHeader(buf); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("flip of bit %d: err = %v, want ErrCorrupt", bit, err)
		}
	}
}

// Spec H1: a header with a valid CRC is still rejected for a wrong magic, an
// unknown fmt, timeline 0 or first_lsn 0; a short header is rejected too.
func TestHeaderFieldRules(t *testing.T) {
	cases := map[string]func(h *header) []byte{
		"fmt 0":       func(h *header) []byte { h.fmt = 0; return appendHeader(nil, *h) },
		"fmt 2":       func(h *header) []byte { h.fmt = record.Fmt + 1; return appendHeader(nil, *h) },
		"timeline 0":  func(h *header) []byte { h.timeline = 0; return appendHeader(nil, *h) },
		"first_lsn 0": func(h *header) []byte { h.firstLSN = 0; return appendHeader(nil, *h) },
		"bad magic": func(h *header) []byte {
			b := appendHeader(nil, *h)
			b[0] ^= 0xFF
			binary.BigEndian.PutUint32(b[25:], crc32.Checksum(b[:25], castagnoli)) // CRC valid again
			return b
		},
		"short": func(h *header) []byte { return appendHeader(nil, *h)[:headerLen-1] },
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			h := validHeader()
			if _, err := parseHeader(build(&h)); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt", err)
			}
		})
	}
}

// Spec W3: names are fixed-width lowercase hex, so sorting names sorts segments.
func TestSegmentName(t *testing.T) {
	cases := []struct {
		timeline uint32
		firstLSN uint64
		want     string
	}{
		{1, 1, "00000001-0000000000000001.wal"},
		{0xAB, 0x1F, "000000ab-000000000000001f.wal"},
		{math.MaxUint32, math.MaxUint64, "ffffffff-ffffffffffffffff.wal"},
	}
	for _, c := range cases {
		if got := segmentName(c.timeline, c.firstLSN); got != c.want {
			t.Errorf("segmentName(%d, %d) = %q, want %q", c.timeline, c.firstLSN, got, c.want)
		}
	}
}

// Spec test 8 (H2): an id whose zero-length frame CRC is 0 is drawn again, and the
// header holds the second id.
func TestCreationRedrawsTheCollidingID(t *testing.T) {
	if crc := frameCRC(collidingID, nil); crc != 0 {
		t.Fatalf("test constant is wrong: crc32c(collidingID ‖ 0) = %#x, want 0", crc)
	}
	fs := sim.NewMemFS(1)
	f, h, err := createSegment(fs, &scriptedRand{ids: []uint64{collidingID, testSegID}}, 1, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if h.segID != testSegID {
		t.Fatalf("segment id %#x, want the second draw %#x", h.segID, testSegID)
	}
	buf := make([]byte, headerLen)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatalf("read header: %v", err)
	}
	if got, err := parseHeader(buf); err != nil || got != h {
		t.Fatalf("header on disk: %+v err %v, want %+v", got, err, h)
	}
}

// Spec H2: a failing random source is an error, not a zero id.
func TestCreationReturnsRandErrors(t *testing.T) {
	if _, _, err := createSegment(sim.NewMemFS(1), &scriptedRand{}, 1, 1); !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want the Rand's io.EOF", err)
	}
}

// Spec test 9 (H3): creation runs create, write, Sync, SyncDir in that order, and
// a failure at each step is returned and stops the later steps.
func TestCreationOrderAndFailures(t *testing.T) {
	steps := []string{"create", "write", "sync", "syncdir"}
	rfs := &recordFS{FS: sim.NewMemFS(1)}
	f, _, err := createSegment(rfs, &scriptedRand{ids: []uint64{testSegID}}, 1, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !slices.Equal(rfs.ops, steps) {
		t.Fatalf("ops %v, want %v", rfs.ops, steps)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	for i, failAt := range steps {
		t.Run("fail "+failAt, func(t *testing.T) {
			rfs := &recordFS{FS: sim.NewMemFS(1), failAt: failAt}
			f, _, err := createSegment(rfs, &scriptedRand{ids: []uint64{testSegID}}, 1, 1)
			if !errors.Is(err, sim.ErrInjected) {
				t.Fatalf("err = %v, want sim.ErrInjected", err)
			}
			if f != nil {
				t.Fatal("a file was returned with the error")
			}
			if !slices.Equal(rfs.ops, steps[:i+1]) {
				t.Fatalf("ops %v, want %v", rfs.ops, steps[:i+1])
			}
		})
	}
}
