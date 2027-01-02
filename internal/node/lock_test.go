package node_test

import (
	"errors"
	"testing"

	"github.com/fredcamps/klebase/internal/sim"
)

// Spec test 15: only one node can use a directory (N12).
func TestOpenRefusesADirectoryInUse(t *testing.T) {
	mem := newDir(t)
	first, _, err := open(mem)
	if err != nil {
		t.Fatal(err)
	}
	// As the first node has while it writes a checkpoint. Open would remove it (N11).
	f, err := mem.Create("checkpoint.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := open(mem); !errors.Is(err, sim.ErrLocked) {
		t.Fatalf("open again = %v, want ErrLocked", err)
	}
	if err := mem.Remove("checkpoint.tmp"); err != nil {
		t.Errorf("the second open changed the directory: %v", err)
	}
	commit(t, first, 1)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	n, _, err := open(mem)
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}
