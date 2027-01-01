package wal

import (
	"bytes"
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 22 (R8, known issue 22): a group whose Sync failed is read back after a
// restart. Recovery must save it again before later groups are acknowledged, or a
// power loss leaves a hole before them.
func TestRestartAfterAFailedSyncLosesNothing(t *testing.T) {
	for seed := range uint64(seedCount(t)) {
		mem := sim.NewMemFS(seed)
		l, _ := open(t, mem)
		appendOK(t, l, groupAt(1, 1))
		big := groupAt(2, 1)
		big.Batches[0].Ops[0].Value = bytes.Repeat([]byte{'v'}, 3*4096)
		mem.SetFaults(sim.FailNth(sim.OpSync, 1))
		if err := l.Append(big); !errors.Is(err, ErrPoisoned) {
			t.Fatalf("append = %v, want ErrPoisoned", err)
		}
		mem.SetFaults(nil)
		mem.Restart()

		replayed, l, err := openReplay(mem)
		if err != nil || len(replayed) != 2 {
			t.Fatalf("seed %d: after the restart: %d groups, %v; want 2", seed, len(replayed), err)
		}
		appendOK(t, l, groupAt(3, 1))
		mem.PowerLoss()

		if replayed, _, err = openReplay(mem); err != nil || len(replayed) != 3 {
			t.Fatalf("seed %d: after the power loss: %d groups, %v; want 3", seed, len(replayed), err)
		}
	}
}
