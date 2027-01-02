package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// openSmall opens the database in fsys with two commits of work in each segment.
func openSmall(fsys sim.FS) (*node.Node, *bytes.Buffer, error) {
	var reports bytes.Buffer
	log := slog.New(slog.NewTextHandler(&reports, nil))
	n, err := node.OpenLimit(fsys, sim.NewSeededRand(1), btree.Empty(), log, 2500, forever)
	return n, &reports, err
}

func startSmall(t *testing.T, fsys sim.FS) (*node.Node, *bytes.Buffer) {
	t.Helper()
	n, reports, err := openSmall(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return n, reports
}

// valueAt is the value that work commits at lsn: about 1 KB.
func valueAt(lsn uint64) string { return fmt.Sprintf("%01000d", lsn) }

// work makes count commits.
func work(t *testing.T, n *node.Node, count int) {
	t.Helper()
	for range count {
		if _, err := n.Submit(t.Context(), put(valueAt(n.Snapshot().LSN()+1))); err != nil {
			t.Fatal(err)
		}
	}
}

func stop(t *testing.T, n *node.Node) {
	t.Helper()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}

// wantFiles expects exactly the checkpoints at these LSNs and the segments that start at
// these LSNs.
func wantFiles(t *testing.T, fsys sim.FS, checkpoints, segments []uint64) {
	t.Helper()
	var want []string
	for _, lsn := range checkpoints {
		want = append(want, ckptName(lsn))
	}
	for _, lsn := range segments {
		want = append(want, fmt.Sprintf("00000001-%016x.wal", lsn))
	}
	slices.Sort(want)
	if got, err := fsys.List(); err != nil || !slices.Equal(got, want) {
		t.Errorf("files %v, %v; want %v", got, err, want)
	}
}

// Retention spec test 3 (T1-T4): old files go after the second good checkpoint of a
// process. A failed one does not count, and a restart starts from zero.
func TestCleanUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := startSmall(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		work(t, n, 4)
		sleep(5 * time.Minute)
		wantFiles(t, mem, []uint64{5}, []uint64{1, 4})

		work(t, n, 4)
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		sleep(5 * time.Minute) // the checkpoint at 9 fails
		mem.SetFaults(nil)
		if err := mem.Remove("checkpoint.tmp"); err != nil {
			t.Fatal(err)
		}
		wantFiles(t, mem, []uint64{5}, []uint64{1, 4, 6, 8})

		work(t, n, 4)
		sleep(5 * time.Minute) // the floor is 5, not 9
		wantFiles(t, mem, []uint64{5, 13}, []uint64{4, 6, 8, 10, 12})
		work(t, n, 4)
		sleep(5 * time.Minute) // the floor is 13
		wantFiles(t, mem, []uint64{13, 17}, []uint64{12, 14, 16})
		stop(t, n)

		n, _ = startSmall(t, mem)
		work(t, n, 4)
		sleep(5 * time.Minute) // the first one of this process
		wantFiles(t, mem, []uint64{13, 17, 21}, []uint64{12, 14, 16, 18, 20})
		work(t, n, 4)
		sleep(5 * time.Minute)
		wantFiles(t, mem, []uint64{21, 25}, []uint64{20, 22, 24})
		stop(t, n)
	})
}

// Retention spec test 4 (T7): after a clean-up, one damaged checkpoint loses nothing. With
// both damaged, Open refuses every time.
func TestDamageAfterACleanUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := startSmall(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		for range 3 {
			work(t, n, 4)
			sleep(5 * time.Minute)
		}
		work(t, n, 1)
		stop(t, n)
		wantFiles(t, mem, []uint64{9, 13}, []uint64{8, 10, 12, 14})

		damage(t, mem, ckptName(13))
		n, reports := startSmall(t, mem)
		if got := reports.String(); !strings.Contains(got, "lsn=13 ") {
			t.Errorf("reports %q, want one about LSN 13", got)
		}
		work(t, n, 1)
		s := n.Snapshot()
		for lsn := uint64(2); lsn <= 15; lsn++ {
			got, ok, err := s.Get(t.Context(), 1, 1, []byte("k"), lsn)
			if string(got) != valueAt(lsn) || !ok || err != nil {
				t.Errorf("wrong value at LSN %d: %v, %v", lsn, ok, err)
			}
		}
		s.Release()
		stop(t, n)

		damage(t, mem, ckptName(9))
		for range 2 {
			if n, _, err := openSmall(mem); n != nil || !errors.Is(err, wal.ErrCorrupt) {
				t.Errorf("open = %v, %v; want wal.ErrCorrupt", n, err)
			}
		}
	})
}

// Retention spec test 6 (T5): when a step of a clean-up fails, it is reported once,
// commits continue, and the next clean-up removes the files.
func TestFailedCleanUp(t *testing.T) {
	const writeCalls = 5 // remove the old temporary file, write, sync, rename, syncdir
	failed := 0
	for step := 1; ; step++ {
		done := false
		synctest.Test(t, func(t *testing.T) {
			fsys := newFaultFS(1)
			n, reports := startSmall(t, fsys)
			createStore(t, n, "test", 1) // LSN 1
			for range 2 {
				work(t, n, 4)
				sleep(5 * time.Minute)
			}
			work(t, n, 4)
			fsys.arm(writeCalls + step)
			sleep(5 * time.Minute)
			done = !fsys.failed
			fsys.arm(0)
			want := 1
			if done {
				want = 0
			}
			if got := strings.Count(reports.String(), "clean-up failed"); got != want {
				t.Errorf("step %d: reports %q, want %d", step, reports, want)
			}
			work(t, n, 4)
			sleep(5 * time.Minute)
			wantFiles(t, fsys, []uint64{13, 17}, []uint64{12, 14, 16})
			stop(t, n)
		})
		if done {
			break
		}
		failed++
	}
	if failed != 4 { // remove a checkpoint, remove two segments, syncdir
		t.Errorf("a clean-up has %d steps, want 4", failed)
	}
}

// Retention spec test 5 (T8): 16 segments start a checkpoint within 10 seconds, 15 do not,
// and there is no second one without new commits.
func TestEarlyCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, reports := startSmall(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		work(t, n, 30)               // 15 segments
		sleep(time.Minute)
		wantList(t, mem)
		work(t, n, 1)
		sleep(10 * time.Second)
		wantList(t, mem, 32)
		syncs := 0
		mem.SetFaults(func(sim.Op, int) (int, error) { syncs++; return 0, nil })
		sleep(time.Minute)
		mem.SetFaults(nil)
		if syncs != 0 {
			t.Error("a checkpoint was written again without new commits")
		}
		work(t, n, 1)
		sleep(10 * time.Second) // the second one frees the log
		wantFiles(t, mem, []uint64{32, 33}, []uint64{32})
		if reports.Len() > 0 {
			t.Errorf("reports %q, want none", reports)
		}
		stop(t, n)
	})
}

// failedList is a file system that cannot list its files while fail is true.
type failedList struct {
	sim.FS
	fail atomic.Bool
}

func (f *failedList) List() ([]string, error) {
	if f.fail.Load() {
		return nil, sim.ErrInjected
	}
	return f.FS.List()
}

// A failed count is reported, and the next one works.
func TestFailedCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fsys := &failedList{FS: sim.NewMemFS(1)}
		n, reports := startSmall(t, fsys)
		createStore(t, n, "test", 1) // LSN 1
		work(t, n, 32)
		fsys.fail.Store(true)
		sleep(10 * time.Second)
		if got := strings.Count(reports.String(), "counting log segments failed"); got != 1 {
			t.Errorf("reports %q, want one", reports)
		}
		fsys.fail.Store(false)
		sleep(10 * time.Second)
		if s, err := fsys.List(); err != nil || !slices.Contains(s, ckptName(33)) {
			t.Errorf("files %v, %v; want a checkpoint at 33", s, err)
		}
		stop(t, n)
	})
}
