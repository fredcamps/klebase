package node_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// Spec test 10 (N9): a failure that stops the sequencer is reported once, when it happens,
// also if no client was waiting. Reads continue.
func TestStoppedSequencerIsReported(t *testing.T) {
	for name, fail := range map[string]func(t *testing.T, n *node.Node){
		"commit": func(t *testing.T, n *node.Node) {
			if _, err := n.Submit(t.Context(), put("lost")); !errors.Is(err, sequencer.ErrUnknown) {
				t.Errorf("submit = %v, want ErrUnknown", err)
			}
		},
		"horizon": func(*testing.T, *node.Node) { time.Sleep(2 * time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mem := sim.NewMemFS(1)
				var reports bytes.Buffer
				log := slog.New(slog.NewTextHandler(&reports, nil))
				n, err := node.OpenLimit(mem, sim.NewSeededRand(1), btree.Empty(), log, wal.MaxSegmentLen, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				createStore(t, n, "test", 1) // LSN 1
				commit(t, n, 1)
				mem.SetFaults(sim.FailNth(sim.OpSync, 1))
				fail(t, n)
				synctest.Wait()
				got := reports.String()
				if strings.Count(got, "\n") != 1 || !strings.Contains(got, "sequencer stopped") ||
					!strings.Contains(got, sim.ErrInjected.Error()) {
					t.Errorf("reports %q, want one with the cause", got)
				}
				if _, err := n.Submit(t.Context(), put("late")); !errors.Is(err, sequencer.ErrStopped) {
					t.Errorf("submit after the failure = %v, want ErrStopped", err)
				}
				if _, version, err := n.Snapshot().Get(t.Context(), 1, 1, []byte("k"), 2); version != 2 || err != nil {
					t.Errorf("read after the failure = version %d, %v; want 2", version, err)
				}
				if err := n.Close(); name == "commit" && err != nil {
					t.Errorf("close: %v", err)
				}
				if reports.String() != got {
					t.Errorf("close added a report: %q", reports.String())
				}
			})
		})
	}
}
