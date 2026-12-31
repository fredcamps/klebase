package btree

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fredcamps/klebase/internal/engine"
)

// TestReadersDuringWrites checks criterion 8: readers scan without locks while a
// writer publishes new trees, and each scan sees exactly one version. Every
// version gives the same value to all keys, so a mixed scan is easy to see.
func TestReadersDuringWrites(t *testing.T) {
	const keyCount, readers, scans = 100, 4, 200

	writeAll := func(tr tree, version int) tree {
		muts := make([]engine.Mutation, keyCount)
		for i := range muts {
			muts[i] = engine.Mutation{Key: fmt.Appendf(nil, "%03d", i), Value: fmt.Append(nil, version)}
		}
		return apply(t, tr, muts...)
	}
	var current atomic.Pointer[tree] // what internal/mvcc will do
	tr := writeAll(newTree(4), 0)
	current.Store(&tr)

	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for range scans {
				entries, version := 0, ""
				for it := current.Load().Seek(t.Context(), nil); it.Next(); entries++ {
					if entries == 0 {
						version = string(it.Value())
					}
					if string(it.Value()) != version {
						t.Errorf("key %s has version %s, the scan started with %s", it.Key(), it.Value(), version)
						return
					}
				}
				if entries != keyCount {
					t.Errorf("scan saw %d entries, want %d", entries, keyCount)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	for version := 1; ; version++ { // write until every reader has finished
		select {
		case <-done:
			t.Logf("%d versions written during %d scans", version-1, readers*scans)
			return
		default:
			next := writeAll(*current.Load(), version)
			current.Store(&next)
		}
	}
}
