package wal

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// seedCount returns how many seeds a randomized test runs: KLEBASE_SEEDS, or 200.
// The crash loop (step 5) uses it too.
func seedCount(t *testing.T) int {
	t.Helper()
	v := os.Getenv("KLEBASE_SEEDS")
	if v == "" {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("KLEBASE_SEEDS=%q: want a positive integer", v)
	}
	return n
}

// writeFile creates name with b, durably: Create, write, Sync, SyncDir, Close.
func writeFile(t *testing.T, fs sim.FS, name string, b []byte) {
	t.Helper()
	f, err := fs.Create(name)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if err := writeFull(f, b); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := errors.Join(f.Sync(), fs.SyncDir(), f.Close()); err != nil {
		t.Fatalf("sync and close %s: %v", name, err)
	}
}

// names lists fs and fails the test on an error.
func names(t *testing.T, fs sim.FS) []string {
	t.Helper()
	got, err := fs.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	return got
}

// cleanLog returns the bytes of a clean segment holding n groups (timeline 1,
// first_lsn 1), built in a scratch MemFS.
func cleanLog(t *testing.T, n int) []byte {
	t.Helper()
	fs := sim.NewMemFS(99)
	buildLog(t, fs, n, 10)
	return readSegment(t, fs)
}

// wantFreshSegment opens fs and expects one new, empty segment in place of the old
// one (spec R6): only firstSegment listed, a valid header with an id other than
// oldID, nothing replayed, and a working Append at LSN 1.
func wantFreshSegment(t *testing.T, fs sim.FS, oldID uint64) {
	t.Helper()
	// Seed 2, not openReplay's seed 1: buildLog drew its id from seed 1, so a
	// replacement drawn from seed 1 would get the same id and hide whether R6 ran.
	var replayed []record.Group
	l, err := Open(fs, sim.NewSeededRand(2), func(g record.Group) error {
		replayed = append(replayed, g)
		return nil
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(replayed) != 0 {
		t.Fatalf("replayed %d groups from a header-only segment", len(replayed))
	}
	if got := names(t, fs); !slices.Equal(got, []string{firstSegment}) {
		t.Fatalf("list %v, want [%s]", got, firstSegment)
	}
	b := readSegment(t, fs)
	h, err := parseHeader(b)
	if err != nil || len(b) != headerLen || h.segID == oldID {
		t.Fatalf("segment: %d bytes, id %#x (old %#x), err %v; want a new header-only segment",
			len(b), h.segID, oldID, err)
	}
	appendOK(t, l, groupAt(1, 1))
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// wantCorruptNames opens fs and expects ErrCorrupt with the directory unchanged.
func wantCorruptNames(t *testing.T, fs sim.FS) {
	t.Helper()
	before := names(t, fs)
	if _, l, err := openReplay(fs); !errors.Is(err, ErrCorrupt) || l != nil {
		t.Fatalf("err = %v, log %v; want ErrCorrupt and no log", err, l)
	}
	if after := names(t, fs); !slices.Equal(after, before) {
		t.Fatalf("directory changed from %v to %v after ErrCorrupt", before, after)
	}
}

// Spec test 17 (R3, R6): a segment no longer than its header, valid header or not,
// is an unfinished creation: it is removed and a new segment is created.
func TestHeaderOnlySegmentIsReplaced(t *testing.T) {
	valid := appendHeader(nil, header{fmt: record.Fmt, timeline: 1, segID: testSegID, firstLSN: 1})
	cases := map[string][]byte{
		"valid header only": valid,
		"10 garbage bytes":  []byte("0123456789"),
		"empty file":        {},
		"cut header":        valid[:headerLen-1],
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			writeFile(t, fs, firstSegment, content)
			wantFreshSegment(t, fs, testSegID)
		})
	}
}

// Spec R5 then R6: a torn first frame is truncated, which leaves a header-only
// segment, which is then replaced.
func TestTornFirstFrameLeavesHeaderOnlyAndIsReplaced(t *testing.T) {
	fs := sim.NewMemFS(1)
	buildLog(t, fs, 1, 10)
	b := readSegment(t, fs)
	oldID := segID(t, b)
	rewrite(t, fs, func(b []byte) []byte { return b[:headerLen+5] })
	wantFreshSegment(t, fs, oldID)
}

// Spec R3: a file longer than its header with an invalid header is ErrCorrupt.
func TestBadHeaderOnALongerFileIsCorrupt(t *testing.T) {
	fs := sim.NewMemFS(1)
	b := cleanLog(t, 2)
	b[10] ^= 1
	writeFile(t, fs, firstSegment, b)
	wantCorruptNames(t, fs)
}

// Spec test 18 (R1, R7): malformed names, a second segment, and a name that
// disagrees with its header are ErrCorrupt.
func TestSegmentNamesAreChecked(t *testing.T) {
	cases := map[string][]string{
		"not hex":            {"foo.wal"},
		"uppercase hex":      {"0000000A-0000000000000001.wal"},
		"short field":        {"1-0000000000000001.wal"},
		"two segments":       {firstSegment, "00000001-0000000000000003.wal"},
		"timeline mismatch":  {"00000002-0000000000000001.wal"},
		"first_lsn mismatch": {"00000001-0000000000000002.wal"},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			for _, f := range files {
				writeFile(t, fs, f, cleanLog(t, 2))
			}
			wantCorruptNames(t, fs)
		})
	}
}

// Spec R1: files not ending in .wal are ignored.
func TestOtherFilesAreIgnored(t *testing.T) {
	fs := sim.NewMemFS(1)
	groups := buildLog(t, fs, 2, 10)
	writeFile(t, fs, "notes.txt", []byte("not a segment"))
	replayed, l, err := openReplay(fs)
	if err != nil || len(replayed) != len(groups) {
		t.Fatalf("open: %d groups, err %v; want %d", len(replayed), err, len(groups))
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// Spec R6 before R7: a header-only segment whose name disagrees with its header is
// an unfinished creation, removed like any other, not ErrCorrupt.
func TestHeaderOnlySegmentWithWrongNameIsReplaced(t *testing.T) {
	fs := sim.NewMemFS(1)
	writeFile(t, fs, "00000002-0000000000000001.wal",
		appendHeader(nil, header{fmt: record.Fmt, timeline: 1, segID: testSegID, firstLSN: 1}))
	wantFreshSegment(t, fs, testSegID)
}

// Spec test 19 (R8): after a process restart, bytes that were never synced are
// still readable; recovery Syncs them before it returns, so a power loss right
// after Open never loses a group that Open replayed.
func TestRecoverySyncsBeforeReturning(t *testing.T) {
	for seed := range seedCount(t) {
		fs := sim.NewMemFS(uint64(seed))
		buildLog(t, fs, 2, 10)
		id := segID(t, readSegment(t, fs))
		body, err := record.AppendGroup(nil, groupAt(3, 1))
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		f, err := fs.Open(firstSegment)
		if err != nil {
			t.Fatalf("open segment: %v", err)
		}
		if err := errors.Join(writeFull(f, appendFrame(nil, id, body)), f.Close()); err != nil {
			t.Fatalf("write unsynced frame: %v", err)
		}
		if err := fs.Restart(); err != nil {
			t.Fatalf("restart: %v", err)
		}

		replayed, l, err := openReplay(fs)
		if err != nil || len(replayed) != 3 {
			t.Fatalf("seed %d: open after restart: %d groups, err %v; want 3", seed, len(replayed), err)
		}
		if err := l.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		fs.PowerLoss()
		if replayed, l, err = openReplay(fs); err != nil || len(replayed) != 3 {
			t.Fatalf("seed %d: after power loss: %d groups, err %v; want the 3 replayed",
				seed, len(replayed), err)
		}
		if err := l.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
}

// Spec R8, R9: a failed Sync in recovery returns the error and replays nothing.
func TestFailedRecoverySyncReplaysNothing(t *testing.T) {
	fs := sim.NewMemFS(1)
	buildLog(t, fs, 2, 10)
	fs.SetFaults(sim.FailNth(sim.OpSync, 1))
	replayed, l, err := openReplay(fs)
	if !errors.Is(err, sim.ErrInjected) || l != nil || len(replayed) != 0 {
		t.Fatalf("err %v, log %v, %d groups; want ErrInjected, no log, none", err, l, len(replayed))
	}
}

// Spec R1 before R6: a header-only file with a malformed name is ErrCorrupt, not
// removed: recovery never deletes a file whose name it does not recognize. The
// header matches what the name would parse to, so only R1 can reject it.
func TestHeaderOnlyFileWithMalformedNameIsCorrupt(t *testing.T) {
	cases := map[string]header{
		"foo.wal":                       {fmt: record.Fmt, timeline: 1, segID: testSegID, firstLSN: 1},
		"0000000A-0000000000000001.wal": {fmt: record.Fmt, timeline: 0xA, segID: testSegID, firstLSN: 1},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			writeFile(t, fs, name, appendHeader(nil, h))
			wantCorruptNames(t, fs)
		})
	}
}
