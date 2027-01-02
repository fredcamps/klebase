package node_test

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 11 (N10): a full disk stops the writes, and only a restart continues them. No
// answered commit is lost.
func TestFullDiskDuringACommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, _ := start(t, mem)
		createStore(t, n, "test", 1)
		commit(t, n, 3)
		mem.SetFreeSpace(500)
		_, err := n.Submit(t.Context(), put(valueAt(5)))
		if !errors.Is(err, sequencer.ErrUnknown) || !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("submit on a full disk = %v, want ErrUnknown and ENOSPC", err)
		}
		mem.SetFreeSpace(-1)
		if _, err := n.Submit(t.Context(), put("v")); !errors.Is(err, sequencer.ErrStopped) {
			t.Errorf("submit without a restart = %v, want ErrStopped", err)
		}
		mem.SetFreeSpace(0)
		stop(t, n)
		n, _ = start(t, mem) // the disk is still full
		if got := n.Snapshot().LSN(); got != 4 {
			t.Errorf("LSN %d after a restart, want 4", got)
		}
		mem.SetFreeSpace(-1)
		commit(t, n, 1)
		stop(t, n)
	})
}

// Spec test 12 (N6, N11): a checkpoint that does not fit gives its space back, so commits
// continue.
func TestFullDiskDuringACheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		n, reports := startSmall(t, mem)
		createStore(t, n, "test", 1)
		work(t, n, 18)
		mem.SetFreeSpace(5000) // the checkpoint needs about 18,000
		sleep(5 * time.Minute)
		if got := reports.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "checkpoint failed") {
			t.Errorf("reports %q, want one failed checkpoint", got)
		}
		work(t, n, 2)
		stop(t, n)
	})
}

// Spec test 13 (N11): an unfinished checkpoint from before a crash goes before the log needs
// space. Here recovery must create a segment.
func TestOpenRemovesAnUnfinishedCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		f, err := mem.Create("checkpoint.tmp")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		mem.SetFreeSpace(0)
		n, _ := start(t, mem)
		createStore(t, n, "test", 1)
		stop(t, n)
		wantFiles(t, mem, nil, []uint64{1})
	})
}
