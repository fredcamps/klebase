package wal

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 29 (T3): RemoveBefore removes a segment only if the next one starts at or
// below the LSN, never the last one, and the log still opens from that LSN.
func TestRemoveBefore(t *testing.T) {
	all := []string{segmentName(1, 1), segmentName(1, 3), segmentName(1, 5)}
	for lsn := range uint64(9) {
		fs := manySegments(t, 6)
		if err := RemoveBefore(fs, lsn); err != nil {
			t.Fatal(err)
		}
		removed := 0
		if lsn >= 3 {
			removed = 1
		}
		if lsn >= 5 {
			removed = 2
		}
		if got := names(t, fs); !slices.Equal(got, all[removed:]) {
			t.Errorf("before LSN %d: segments %v, want %v", lsn, got, all[removed:])
		}
		if n, err := Segments(fs); err != nil || n != 3-removed {
			t.Errorf("Segments = %d, %v; want %d", n, err, 3-removed)
		}
		wantGroupsFrom(t, fs, lsn, uint64(2*removed+1), 6)
	}
	if err := RemoveBefore(sim.NewMemFS(1), 5); err != nil {
		t.Errorf("without segments: %v", err)
	}
}

// failedRemove is a file system that cannot remove files.
type failedRemove struct{ sim.FS }

func (failedRemove) Remove(string) error { return sim.ErrInjected }

// Spec test 29 (T5): RemoveBefore returns the error of a failed Remove and stops.
func TestRemoveBeforeFails(t *testing.T) {
	fs := manySegments(t, 6)
	if err := RemoveBefore(failedRemove{fs}, 6); !errors.Is(err, sim.ErrInjected) {
		t.Errorf("err = %v, want ErrInjected", err)
	}
}

// wantGroupsFrom opens fs from an LSN and expects the groups first to last, then a
// working Append.
func wantGroupsFrom(t *testing.T, fs sim.FS, from, first, last uint64) {
	t.Helper()
	got, l, err := openFrom(t, fs, from)
	if err != nil {
		t.Errorf("open from %d: %v", from, err)
		return
	}
	if len(got) == 0 || got[0].FirstLSN != first || l.NextLSN() != last+1 {
		t.Errorf("open from %d: %d groups, next LSN %d; want groups %d to %d", from, len(got), l.NextLSN(), first, last)
	}
	appendOK(t, l, groupAt(last+1, 1))
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// Spec test 30 (T6): a hole is accepted only if it ends at from+1 or before. Files before
// it are still replayed and checked.
func TestHole(t *testing.T) {
	for _, tc := range []struct {
		missing []uint64 // the first LSNs of the missing segments, out of 1, 3, 5 and 7
		from    uint64   // the lowest one that opens
		replay  []uint64 // the groups replayed then
	}{
		{[]uint64{1}, 2, []uint64{3, 4, 5, 6, 7, 8}},
		{[]uint64{3}, 4, []uint64{1, 2, 5, 6, 7, 8}},
		{[]uint64{3, 5}, 6, []uint64{1, 2, 7, 8}},
		{[]uint64{1, 5}, 6, []uint64{3, 4, 7, 8}},
		{[]uint64{1, 3, 5}, 6, []uint64{7, 8}},
	} {
		t.Run(fmt.Sprintf("missing %v", tc.missing), func(t *testing.T) {
			fs := manySegments(t, 8)
			for _, lsn := range tc.missing {
				if err := fs.Remove(segmentName(1, lsn)); err != nil {
					t.Fatal(err)
				}
			}
			before := contents(t, fs)
			for from := range tc.from {
				if _, l, err := openFrom(t, fs, from); !errors.Is(err, ErrCorrupt) || l != nil {
					t.Errorf("open from %d = %v, %v; want ErrCorrupt", from, l, err)
				}
			}
			if !reflect.DeepEqual(contents(t, fs), before) {
				t.Error("a file changed after ErrCorrupt")
			}
			for from := tc.from; from <= 8; from++ {
				got, l, err := openFrom(t, fs, from)
				if err != nil {
					t.Fatalf("open from %d: %v", from, err)
				}
				var lsns []uint64
				for _, g := range got {
					lsns = append(lsns, g.FirstLSN)
				}
				if !slices.Equal(lsns, tc.replay) || l.NextLSN() != 9 {
					t.Errorf("open from %d: groups %v, next %d; want %v, 9", from, lsns, l.NextLSN(), tc.replay)
				}
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Spec test 30 (T6, G5, G6): a checkpoint does not excuse two segments with the same
// LSNs, damage in a file before a hole, or a hole before a header-only segment.
func TestHoleDoesNotHideDamage(t *testing.T) {
	const from = 100
	for name, damage := range map[string]func(fs *sim.MemFS) error{
		"overlap": func(fs *sim.MemFS) error {
			h := header{fmt: record.Fmt, timeline: 2, segID: testSegID, firstLSN: 6}
			writeFile(t, fs, segmentName(2, 6), appendGroups(t, appendHeader(nil, h), testSegID, 6, 7))
			return nil
		},
		"damaged file before the hole": func(fs *sim.MemFS) error {
			return errors.Join(fs.Remove(segmentName(1, 3)), fs.FlipBit(segmentName(1, 1), 8*headerLen))
		},
		"header-only after the hole": func(fs *sim.MemFS) error {
			h := header{fmt: record.Fmt, timeline: 1, segID: testSegID, firstLSN: 9}
			writeFile(t, fs, segmentName(1, 9), appendHeader(nil, h))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs := manySegments(t, 6)
			if err := damage(fs); err != nil {
				t.Fatal(err)
			}
			before := contents(t, fs)
			if _, l, err := openFrom(t, fs, from); !errors.Is(err, ErrCorrupt) || l != nil {
				t.Errorf("open = %v, %v; want ErrCorrupt", l, err)
			}
			if !reflect.DeepEqual(contents(t, fs), before) {
				t.Error("a file changed after ErrCorrupt")
			}
		})
	}
}
