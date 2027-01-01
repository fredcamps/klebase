package sequencer_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// openCount counts the files that are open.
type openCount struct {
	sim.FS
	n int
}

type countedFile struct {
	sim.File
	fs *openCount
}

func (c *openCount) count(f sim.File, err error) (sim.File, error) {
	if err != nil {
		return nil, err
	}
	c.n++
	return countedFile{f, c}, nil
}

func (c *openCount) Create(name string) (sim.File, error) { return c.count(c.FS.Create(name)) }
func (c *openCount) Open(name string) (sim.File, error)   { return c.count(c.FS.Open(name)) }

func (f countedFile) Close() error { f.fs.n--; return f.File.Close() }

// writeLog saves one group for each size, all at commit time 5000. The batch at LSN n
// sets the key "k" to "log n".
func writeLog(t *testing.T, fsys sim.FS, sizes ...int) {
	t.Helper()
	l, err := wal.Open(fsys, sim.NewSeededRand(1), wal.MaxSegmentLen, 0, func(record.Group) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range sizes {
		g := record.Group{FirstLSN: l.NextLSN(), CommitUnixMs: 5000}
		for i := range size {
			g.Batches = append(g.Batches, put("k", "log "+string(rune('0'+int(g.FirstLSN)+i))))
		}
		if err := l.Append(g); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// checkpointAt returns a database at lsn, as a checkpoint gives it. Its values differ
// from the ones in the log, to show where a value comes from.
func checkpointAt(t *testing.T, lsn int) *mvcc.DB {
	t.Helper()
	db := mvcc.New(btree.Empty())
	for i := range lsn {
		if err := db.Apply(record.Group{FirstLSN: uint64(i + 1), Batches: []record.Batch{put("k", "checkpoint")}}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// Node spec test 2 (N3): only the groups after the checkpoint are applied, and the
// commit time does not go back, also when every group is skipped.
func TestOpenAfterACheckpoint(t *testing.T) {
	for _, start := range []int{0, 2, 3, 5} { // between the groups 1-2, 3 and 4-5
		mem := sim.NewMemFS(1)
		writeLog(t, mem, 2, 1, 2)
		db := checkpointAt(t, start)
		clock := func() time.Time { return time.UnixMilli(1000) } // behind the log
		s, err := sequencer.Open(mem, sim.NewSeededRand(1), clock, wal.MaxSegmentLen, keep, db)
		if err != nil {
			t.Fatalf("checkpoint at %d: %v", start, err)
		}
		if lsn := mustSubmit(t, s, put("k", "new")); lsn != 6 {
			t.Errorf("checkpoint at %d: next LSN %d, want 6", start, lsn)
		}
		for lsn, want := range []string{"", "log 1", "log 2", "log 3", "log 4", "log 5", "new"} {
			if lsn > 0 && lsn <= start {
				want = "checkpoint"
			}
			wantGet(t, db, "k", uint64(lsn), want)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		var last int64
		l, err := wal.Open(mem, sim.NewSeededRand(1), wal.MaxSegmentLen, 0, func(g record.Group) error { last = g.CommitUnixMs; return nil })
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		if last != 5000 {
			t.Errorf("checkpoint at %d: commit time %d after 5000", start, last)
		}
	}
}

// Node spec tests 2 and 5 (N3, N4, N8): a checkpoint inside a group, or after the end of
// the log, is refused every time, and no file stays open.
func TestOpenRefusesACheckpointThatDoesNotFit(t *testing.T) {
	for name, tc := range map[string]struct {
		groups []int
		start  int
	}{
		"inside a group":      {[]int{2, 2}, 3},
		"after the log":       {[]int{2, 2}, 5},
		"without any log yet": {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := &openCount{FS: sim.NewMemFS(1)}
			writeLog(t, fsys, tc.groups...)
			for range 2 {
				s, err := sequencer.Open(fsys, sim.NewSeededRand(1), time.Now, wal.MaxSegmentLen, keep, checkpointAt(t, tc.start))
				if !errors.Is(err, wal.ErrCorrupt) || s != nil {
					t.Errorf("open = %v, %v; want wal.ErrCorrupt", s, err)
				}
				if fsys.n != 0 {
					t.Errorf("%d files still open", fsys.n)
				}
			}
		})
	}
}
