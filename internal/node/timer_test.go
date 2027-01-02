package node_test

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// forever keeps the horizon still, so only commits use LSNs.
const forever = 1000 * time.Hour

// start opens the database in mem and returns where it reports.
func start(t *testing.T, mem sim.FS) (*node.Node, *bytes.Buffer) {
	t.Helper()
	var reports bytes.Buffer
	log := slog.New(slog.NewTextHandler(&reports, nil))
	n, err := node.OpenLimit(mem, sim.NewSeededRand(1), btree.Empty(), log, wal.MaxSegmentLen, forever)
	if err != nil {
		t.Fatal(err)
	}
	return n, &reports
}

// commit submits count batches with values of 1 KB.
func commit(t *testing.T, n *node.Node, count int) {
	t.Helper()
	for range count {
		if _, err := n.Submit(t.Context(), put(strings.Repeat("x", 1000))); err != nil {
			t.Fatal(err)
		}
	}
}

// sleep moves the fake clock by d and waits until the work of that moment is done.
func sleep(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// wantList expects checkpoints at exactly these LSNs, newest first.
func wantList(t *testing.T, mem *sim.MemFS, want ...uint64) {
	t.Helper()
	if got, err := checkpoint.List(mem); err != nil || !slices.Equal(got, want) {
		t.Errorf("checkpoints %v, %v; want %v", got, err, want)
	}
}

// Spec test 6 (N5): a checkpoint every 5 minutes, but only after new commits, also after
// a restart.
func TestCheckpointTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		syncs := 0
		mem.SetFaults(func(op sim.Op, _ int) (int, error) {
			if op == sim.OpSync {
				syncs++
			}
			return 0, nil
		})
		n, reports := start(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		commit(t, n, 1)
		sleep(5*time.Minute - 1)
		wantList(t, mem)
		sleep(1)
		wantList(t, mem, 2)

		before := syncs
		sleep(5 * time.Minute)
		if syncs != before {
			t.Error("a checkpoint was written again without new commits")
		}
		commit(t, n, 1)
		sleep(5 * time.Minute)
		wantList(t, mem, 3, 2)
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}

		n, _ = start(t, mem)
		before = syncs
		sleep(5 * time.Minute)
		if syncs != before {
			t.Error("the loaded checkpoint was written again")
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		if reports.Len() > 0 {
			t.Errorf("reports %q, want none", reports)
		}
	})
}

// Spec test 7 (N6): a failed Write is reported, commits continue, and the next tick
// writes a checkpoint.
func TestFailedCheckpointIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, reports := start(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		commit(t, n, 1)
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		sleep(5 * time.Minute)
		wantList(t, mem)
		if got := reports.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "lsn=2 ") {
			t.Errorf("reports %q, want one about LSN 2", got)
		}
		sleep(5 * time.Minute) // without a new commit
		wantList(t, mem, 2)
		commit(t, n, 1)
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// Spec test 8 (N7, N8): Close stops a running Write without a report, a second Close
// returns the same, and the next Open works. synctest fails if a goroutine stays.
func TestCloseDuringACheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, reports := start(t, mem)
		createStore(t, n, "test", 1) // LSN 1
		commit(t, n, 300)            // more than one buffer, so Write sees the cancel
		release := make(chan struct{})
		writing := false
		mem.SetFaults(func(sim.Op, int) (int, error) {
			writing = true
			<-release
			return 0, nil
		})
		sleep(5 * time.Minute)
		if !writing {
			t.Fatal("no Write is running")
		}
		closed := make(chan error)
		go func() { closed <- n.Close() }()
		synctest.Wait()
		close(release)
		if err := <-closed; err != nil {
			t.Errorf("close: %v", err)
		}
		if err := n.Close(); err != nil {
			t.Errorf("second close: %v", err)
		}
		wantList(t, mem)
		if reports.Len() > 0 {
			t.Errorf("reports %q, want none", reports)
		}

		n, _ = start(t, mem)
		if got := n.Snapshot().LSN(); got != 301 {
			t.Errorf("LSN %d after a restart, want 301", got)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	})
}
