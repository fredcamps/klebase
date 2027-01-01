package wal

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// twoFrames is a segment limit that exactly two one-batch groups of groupAt fill.
func twoFrames(t *testing.T) int64 {
	t.Helper()
	return int64(len(appendGroups(t, nil, testSegID, 1, 2))) + headerLen
}

// appendGroups appends the frames of the one-batch groups from..to to b.
func appendGroups(t *testing.T, b []byte, segID, from, to uint64) []byte {
	t.Helper()
	for lsn := from; lsn <= to; lsn++ {
		body, err := record.AppendGroup(nil, groupAt(lsn, 1))
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		b = appendFrame(b, segID, body)
	}
	return b
}

// openTwo is openReplay with two frames per segment.
func openTwo(t *testing.T, fs sim.FS) ([]record.Group, *Log, error) {
	t.Helper()
	return openFrom(t, fs, 0)
}

// openFrom is openTwo with a checkpoint at from.
func openFrom(t *testing.T, fs sim.FS, from uint64) ([]record.Group, *Log, error) {
	t.Helper()
	var replayed []record.Group
	l, err := Open(fs, sim.NewSeededRand(1), twoFrames(t), from, func(g record.Group) error {
		replayed = append(replayed, g)
		return nil
	})
	return replayed, l, err
}

// manySegments returns a closed log of groups 1 to n, two in each segment.
func manySegments(t *testing.T, n uint64) *sim.MemFS {
	t.Helper()
	fs := sim.NewMemFS(1)
	_, l, err := openTwo(t, fs)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for lsn := uint64(1); lsn <= n; lsn++ {
		appendOK(t, l, groupAt(lsn, 1))
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return fs
}

// wantGroups opens fs and expects the groups 1 to n, then a working Append.
func wantGroups(t *testing.T, fs sim.FS, n uint64) {
	t.Helper()
	got, l, err := openTwo(t, fs)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	var want []record.Group
	for lsn := uint64(1); lsn <= n; lsn++ {
		want = append(want, groupAt(lsn, 1))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed %d groups, want %d", len(got), n)
	}
	appendOK(t, l, groupAt(n+1, 1))
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// contents returns the bytes of every file.
func contents(t *testing.T, fs sim.FS) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, name := range names(t, fs) {
		f, err := fs.Open(name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		b, err := readAll(f)
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		all[name] = string(b)
	}
	return all
}

// wantRefused expects ErrCorrupt after replaying n groups, and no changed file.
func wantRefused(t *testing.T, fs sim.FS, n int) {
	t.Helper()
	before := contents(t, fs)
	got, l, err := openTwo(t, fs)
	if !errors.Is(err, ErrCorrupt) || l != nil || len(got) != n {
		t.Errorf("open = %d groups, log %v, %v; want %d groups, no log, ErrCorrupt", len(got), l, err, n)
	}
	if !reflect.DeepEqual(contents(t, fs), before) {
		t.Error("a file changed after ErrCorrupt")
	}
}

// Spec test 23 (G1): a log of several segments comes back in order, and a frame that
// fits exactly does not rotate.
func TestRotation(t *testing.T) {
	fs := manySegments(t, 7)
	want := []string{segmentName(1, 1), segmentName(1, 3), segmentName(1, 5), segmentName(1, 7)}
	if got := names(t, fs); !slices.Equal(got, want) {
		t.Fatalf("segments %v, want %v", got, want)
	}
	for name, b := range contents(t, fs) {
		if int64(len(b)) > twoFrames(t) {
			t.Errorf("%s has %d bytes, over the limit", name, len(b))
		}
	}
	wantGroups(t, fs, 7) // appends group 8, which still fits in the last segment
	if got := names(t, fs); !slices.Equal(got, want) {
		t.Fatalf("after a reopen and an append: segments %v, want %v", got, want)
	}
	wantGroups(t, fs, 8) // appends group 9, which does not
	if got := names(t, fs); len(got) != 5 || got[4] != segmentName(1, 9) {
		t.Fatalf("after a full reopened segment: segments %v, want a fifth at LSN 9", got)
	}
}

// Spec test 24 (G3, R6): when a step of a rotation fails, the log is poisoned, and
// after a crash the log has every acknowledged group, not the failed one.
func TestFailedRotation(t *testing.T) {
	for _, step := range []string{"create", "write", "sync", "syncdir"} {
		for _, powerLoss := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, power loss %v", step, powerLoss), func(t *testing.T) {
				mem := manySegments(t, 4)
				rec := &recordFS{FS: mem}
				_, l, err := openTwo(t, rec)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				rec.failAt = step
				for range 2 {
					if err := l.Append(groupAt(5, 1)); !errors.Is(err, ErrPoisoned) || !errors.Is(err, sim.ErrInjected) {
						t.Fatalf("append = %v, want ErrPoisoned", err)
					}
					rec.failAt = ""
				}
				if powerLoss {
					mem.PowerLoss()
				} else {
					mem.Restart()
				}
				wantGroups(t, mem, 4)
				wantGroups(t, mem, 5)
			})
		}
	}
}

// Spec test 25 (G4, G6): a missing segment is ErrCorrupt, also when the last one is
// only a header. A new timeline may follow an old one, but not the other way round.
func TestMissingSegment(t *testing.T) {
	headerOnly := func(t *testing.T, fs sim.FS) {
		h := header{fmt: record.Fmt, timeline: 1, segID: testSegID, firstLSN: 7}
		writeFile(t, fs, segmentName(1, 7), appendHeader(nil, h))
	}
	for _, tc := range []struct {
		name   string
		remove uint64 // the first LSN of the missing segment
		replay int
	}{
		{"first", 1, 0}, {"middle", 3, 2}, {"next to last", 5, 4},
	} {
		for _, empty := range []bool{false, true} {
			if tc.remove == 5 && !empty {
				continue // segment 5 is then the last one: a documented limit (G8)
			}
			t.Run(fmt.Sprintf("%s, header-only last %v", tc.name, empty), func(t *testing.T) {
				fs := manySegments(t, 6)
				if empty {
					headerOnly(t, fs)
				}
				if err := fs.Remove(segmentName(1, tc.remove)); err != nil {
					t.Fatal(err)
				}
				wantRefused(t, fs, tc.replay)
			})
		}
	}
	t.Run("all but a header-only one", func(t *testing.T) {
		fs := sim.NewMemFS(1)
		headerOnly(t, fs)
		wantRefused(t, fs, 0)
	})
	for second, ok := range map[uint32]bool{1: false, 2: true, 3: true} {
		t.Run(fmt.Sprintf("timeline 2, then %d", second), func(t *testing.T) {
			fs := sim.NewMemFS(1)
			for _, h := range []header{{timeline: 2, firstLSN: 1}, {timeline: second, firstLSN: 3}} {
				h.fmt, h.segID = record.Fmt, testSegID
				b := appendGroups(t, appendHeader(nil, h), testSegID, h.firstLSN, h.firstLSN+1)
				writeFile(t, fs, segmentName(h.timeline, h.firstLSN), b)
			}
			if ok {
				wantGroups(t, fs, 4)
				if got := names(t, fs); got[len(got)-1] != segmentName(second, 5) {
					t.Errorf("segments %v, want the last one in timeline %d", got, second)
				}
			} else {
				wantRefused(t, fs, 0)
			}
		})
	}
}

// Spec test 26 (G5): any damage in an earlier segment is ErrCorrupt, and no file
// changes: only the last segment can have a torn tail.
func TestDamagedEarlierSegment(t *testing.T) {
	name := segmentName(1, 3)
	size := len(contents(t, manySegments(t, 6))[name])
	for bit := range size * 8 {
		fs := manySegments(t, 6)
		if err := fs.FlipBit(name, int64(bit)); err != nil {
			t.Fatal(err)
		}
		if wantRefused(t, fs, 2); t.Failed() {
			t.Fatalf("bit %d of %d", bit, size*8)
		}
	}
	for _, keep := range []int{0, headerLen - 1, headerLen, headerLen + 5, size - 1} {
		fs := manySegments(t, 6)
		b := []byte(contents(t, fs)[name])
		if err := fs.Remove(name); err != nil {
			t.Fatal(err)
		}
		writeFile(t, fs, name, bytes.Clone(b[:keep]))
		if wantRefused(t, fs, 2); t.Failed() {
			t.Fatalf("cut to %d bytes", keep)
		}
	}
}

// Spec test 27 (G7): with an error in the last segment, only the groups of earlier
// segments were replayed.
func TestErrorInTheLastSegment(t *testing.T) {
	fs := manySegments(t, 6)
	if err := fs.FlipBit(segmentName(1, 5), 8*headerLen); err != nil { // the first of two frames
		t.Fatal(err)
	}
	wantRefused(t, fs, 4)

	fs = manySegments(t, 6)
	fs.SetFaults(sim.FailNth(sim.OpSync, 1))
	got, l, err := openTwo(t, fs)
	if !errors.Is(err, sim.ErrInjected) || l != nil || len(got) != 4 {
		t.Errorf("failed Sync: open = %d groups, log %v, %v; want 4 groups and ErrInjected", len(got), l, err)
	}
}
