package mvcc_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

// TestReadersDuringApply checks criterion 7: readers scan without locks while
// groups are applied, and never see half of one. Each group writes its last LSN
// to every key, half of the keys in each of its two batches.
func TestReadersDuringApply(t *testing.T) {
	const keyCount, readers, groups = 20, 4, 200

	writeAll := func(d *mvcc.DB) {
		first := d.Snapshot().LSN() + 1
		g := record.Group{FirstLSN: first, Batches: make([]record.Batch, 2)}
		for i := range keyCount {
			b := &g.Batches[i*2/keyCount]
			b.Ops = append(b.Ops, put(fmt.Sprintf("%02d", i), fmt.Sprint(first+1)))
		}
		if err := d.Apply(g); err != nil {
			t.Fatal(err)
		}
	}
	d := mvcc.New(btree.Empty())
	writeAll(d)

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for {
				if err := checkOneVersion(t, d.Snapshot(), keyCount); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	for range groups {
		writeAll(d)
	}
	close(done)
	wg.Wait()
}

// checkOneVersion scans s and returns an error unless every key holds s.LSN().
func checkOneVersion(t *testing.T, s *mvcc.Snapshot, keyCount int) error {
	defer s.Release()
	it, err := s.Scan(t.Context(), userDB, users, nil, nil, s.LSN())
	if err != nil {
		return err
	}
	found := 0
	for ; it.Next(); found++ {
		if string(it.Value()) != fmt.Sprint(s.LSN()) {
			return fmt.Errorf("snapshot at LSN %d: key %s has the value of LSN %s", s.LSN(), it.Key(), it.Value())
		}
	}
	if it.Err() != nil || found != keyCount {
		return fmt.Errorf("snapshot at LSN %d: %d keys, scan error %v", s.LSN(), found, it.Err())
	}
	return nil
}
