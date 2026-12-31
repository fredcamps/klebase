package btree

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// TestSeekMatchesModel checks criteria 2 and 3 for scans: from any key, the
// iterator returns the rest of the entries in order, even if the tree gets new
// versions during the scan.
func TestSeekMatchesModel(t *testing.T) {
	for _, maxLen := range []int{4, maxNodeLen} {
		for seed := range uint64(10) {
			t.Run(fmt.Sprintf("max %d seed %d", maxLen, seed), func(t *testing.T) {
				r := rand.New(simrand.NewChaCha8(seed))
				randomPut := func() engine.Mutation {
					key := fmt.Append(nil, r.IntN(maxLen*100))
					return engine.Mutation{Key: key, Value: fmt.Append(nil, r.Uint32())}
				}
				model := map[string]string{}
				tr := newTree(maxLen)
				for range maxLen * 80 {
					m := randomPut()
					tr = apply(t, tr, m)
					model[string(m.Key)] = string(m.Value)
				}
				sorted := slices.Sorted(maps.Keys(model))

				for _, from := range []string{"", "0", "5", fmt.Sprint(r.IntN(maxLen * 100)), "99999", "x"} {
					start, _ := slices.BinarySearch(sorted, from)
					it := tr.Seek(t.Context(), []byte(from))
					later := tr
					for _, want := range sorted[start:] {
						if !it.Next() {
							t.Fatalf("Seek(%q) ended before %q: %v", from, want, it.Err())
						}
						if string(it.Key()) != want || string(it.Value()) != model[want] {
							t.Fatalf("Seek(%q) = %q: %q, want %q: %q", from, it.Key(), it.Value(), want, model[want])
						}
						later = apply(t, later, randomPut()) // must not disturb the scan
					}
					if it.Next() || it.Err() != nil {
						t.Fatalf("Seek(%q): extra key %q, error %v", from, it.Key(), it.Err())
					}
				}
			})
		}
	}
}

// TestSeekStopsWhenCancelled checks criterion 7: after a cancel, a scan returns
// at most 64 more entries, and Err says why it stopped.
func TestSeekStopsWhenCancelled(t *testing.T) {
	tr := newTree(4)
	for i := range 300 {
		tr = apply(t, tr, engine.Mutation{Key: fmt.Appendf(nil, "%03d", i)})
	}
	for _, before := range []int{0, 1, 63, 64, 65} {
		ctx, cancel := context.WithCancel(t.Context())
		it := tr.Seek(ctx, nil)
		for range before {
			it.Next()
		}
		cancel()
		after := 0
		for it.Next() {
			after++
		}
		if after > 64 || !errors.Is(it.Err(), context.Canceled) {
			t.Errorf("cancel after %d entries: %d more, error %v", before, after, it.Err())
		}
	}
}

// BenchmarkScan walks 100 entries of a tree of 100,000 keys.
func BenchmarkScan(b *testing.B) {
	r := rand.New(simrand.NewChaCha8(1))
	tr := newTree(maxNodeLen)
	for range 200_000 {
		tr = apply(b, tr, engine.Mutation{Key: fmt.Appendf(nil, "user:%06d", r.IntN(100_000))})
	}
	b.ReportAllocs()
	for b.Loop() {
		it := tr.Seek(b.Context(), []byte("user:050000"))
		for range 100 {
			it.Next()
		}
	}
}
