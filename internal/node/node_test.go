package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

const walName = "00000001-0000000000000001.wal"

func ckptName(lsn uint64) string { return fmt.Sprintf("%016x.ckpt", lsn) }

// open opens the database in fsys and returns what it reported.
func open(fsys sim.FS) (*node.Node, string, error) {
	var reports bytes.Buffer
	n, err := node.Open(fsys, sim.NewSeededRand(1), btree.Empty(), slog.New(slog.NewTextHandler(&reports, nil)))
	return n, reports.String(), err
}

// put returns a batch that sets the key "k".
func put(value string) record.Batch {
	return record.Batch{Ops: []record.Op{
		{Type: record.OpPut, DBID: 1, StoreID: 1, Key: []byte("k"), Value: []byte(value)},
	}}
}

// newDir returns a directory with a new store at LSN 1, five commits in the log after it, and
// checkpoints at LSN 3 and 5.
// Each source has its own values, to show where a read value comes from.
func newDir(t *testing.T) *sim.MemFS {
	t.Helper()
	mem := sim.NewMemFS(1)
	n, _, err := open(mem)
	if err != nil {
		t.Fatal(err)
	}
	createStore(t, n, "test", 1)
	for range 5 {
		if _, err := n.Submit(t.Context(), put("log")); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	for lsn, value := range map[uint64]string{3: "older", 5: "newer"} {
		db := mvcc.New(btree.Empty())
		b, _, err := catalog.Create(t.Context(), db.Snapshot(), "test")
		if err != nil {
			t.Fatal(err)
		}
		for i := range lsn {
			if i > 0 {
				b = put(value)
			}
			if err := db.Apply(record.Group{FirstLSN: i + 1, Batches: []record.Batch{b}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := checkpoint.Write(t.Context(), mem, db.Snapshot()); err != nil {
			t.Fatal(err)
		}
	}
	return mem
}

// damage flips a bit in the last byte of the file name.
func damage(t *testing.T, mem *sim.MemFS, name string) {
	t.Helper()
	f, err := mem.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	size, err := f.Size()
	if err := errors.Join(err, f.Close(), mem.FlipBit(name, size*8-1)); err != nil {
		t.Fatal(err)
	}
}

// Spec tests 1 and 3 (N1-N3): Open loads the newest good checkpoint, applies only the
// log after it, and reports each damaged one once.
func TestOpenUsesTheNewestGoodCheckpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		damaged []uint64
		want    []string // the value at LSN 2, 3, …
	}{
		"both good":      {nil, []string{"newer", "newer", "newer", "newer", "log"}},
		"newest damaged": {[]uint64{5}, []string{"older", "older", "log", "log", "log"}},
		"all damaged":    {[]uint64{5, 3}, []string{"log", "log", "log", "log", "log"}},
	} {
		t.Run(name, func(t *testing.T) {
			mem := newDir(t)
			for _, lsn := range tc.damaged {
				damage(t, mem, ckptName(lsn))
			}
			n, reports, err := open(mem)
			if err != nil {
				t.Fatal(err)
			}
			if lsn, err := n.Submit(t.Context(), put("new")); err != nil || lsn != 7 {
				t.Errorf("submit = %d, %v; want LSN 7", lsn, err)
			}
			s := n.Snapshot()
			defer s.Release()
			for i, want := range append(tc.want, "new") {
				lsn := uint64(i + 2)
				got, version, err := s.Get(t.Context(), 1, 1, []byte("k"), lsn)
				if string(got) != want || version != lsn || err != nil {
					t.Errorf("value at LSN %d = %q, version %d, %v; want %q", lsn, got, version, err, want)
				}
			}
			if strings.Count(reports, "\n") != len(tc.damaged) {
				t.Errorf("reports %q, want %d", reports, len(tc.damaged))
			}
			for _, lsn := range tc.damaged {
				if !strings.Contains(reports, fmt.Sprintf("lsn=%d ", lsn)) {
					t.Errorf("LSN %d is not in the reports %q", lsn, reports)
				}
			}
			if err := n.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
	}
}

// failedRead is a file system whose checkpoints cannot be read.
type failedRead struct{ sim.FS }

type failedFile struct{ sim.File }

func (f failedRead) Open(name string) (sim.File, error) {
	file, err := f.FS.Open(name)
	if err == nil && strings.HasSuffix(name, ".ckpt") {
		return failedFile{file}, nil
	}
	return file, err
}

func (failedFile) ReadAt([]byte, int64) (int, error) { return 0, io.ErrNoProgress }

// Spec test 4 (N2): a checkpoint that cannot be read stops Open: it may be good.
func TestOpenStopsAtAReadError(t *testing.T) {
	n, _, err := open(failedRead{newDir(t)})
	if n != nil || !errors.Is(err, io.ErrNoProgress) || errors.Is(err, checkpoint.ErrCorrupt) {
		t.Errorf("open = %v, %v; want the read error", n, err)
	}
}

// Spec test 5 (N4, N8): a log that ends before the newest checkpoint is refused every
// time, also if that checkpoint is damaged. synctest fails if a goroutine stays.
func TestOpenRefusesAShortLog(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged checkpoint %v", damaged), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mem := newDir(t)
				damage(t, mem, walName) // cuts LSN 6, which no checkpoint has
				n, _, err := open(mem)
				if err != nil {
					t.Fatalf("a log that ends at the checkpoint: %v", err)
				}
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
				damage(t, mem, walName) // cuts LSN 5
				if damaged {
					damage(t, mem, ckptName(5))
				}
				for range 2 {
					if n, _, err := open(mem); n != nil || !errors.Is(err, wal.ErrCorrupt) {
						t.Errorf("open = %v, %v; want wal.ErrCorrupt", n, err)
					}
				}
			})
		})
	}
}
