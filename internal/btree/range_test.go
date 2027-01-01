package btree

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// Catalog spec test 7 (CT11): removing random ranges matches a map, keeps the tree well
// formed, and does not change older trees. Later puts still work.
func TestRemoveRangeMatchesModel(t *testing.T) {
	for _, maxLen := range []int{4, maxNodeLen} {
		for seed := range uint64(100) {
			t.Run(fmt.Sprintf("max %d seed %d", maxLen, seed), func(t *testing.T) {
				r := rand.New(simrand.NewChaCha8(seed))
				key := func() []byte { return fmt.Append(nil, r.IntN(maxLen*30)) }
				model := map[string]string{}
				cur := newTree(maxLen)
				for range 5 {
					var muts []engine.Mutation
					for range r.IntN(maxLen * 20) {
						k := key()
						muts = append(muts, engine.Mutation{Key: k, Value: k})
						model[string(k)] = string(k)
					}
					cur = apply(t, cur, muts...)
					old, oldModel := cur, maps.Clone(model)

					from, to := key(), key() // in any order: an empty range removes nothing
					if r.IntN(10) == 0 {
						from, to = []byte{0}, []byte{0xFF} // everything
					}
					cur = apply(t, cur, engine.Mutation{Key: from, End: to, Delete: true})
					maps.DeleteFunc(model, func(k, _ string) bool {
						return bytes.Compare([]byte(k), from) >= 0 && bytes.Compare([]byte(k), to) < 0
					})
					checkShape(t, cur)
					checkModel(t, cur, model)
					checkModel(t, old, oldModel)
				}
			})
		}
	}
}

// Catalog spec test 7 (CT11): a range copies at most the nodes on the paths to its two ends.
func TestRemoveRangeCopiesTwoPaths(t *testing.T) {
	before := newTree(4)
	for i := range 1000 {
		before = apply(t, before, engine.Mutation{Key: fmt.Appendf(nil, "%03d", i)})
	}
	levels := checkShape(t, before)
	shared := map[*node]bool{}
	walk(before.root, func(n *node) { shared[n] = true })

	after := apply(t, before, engine.Mutation{Key: []byte("101"), End: []byte("899"), Delete: true})
	entries, copied := 0, 0
	walk(after.root, func(n *node) {
		entries += len(n.values)
		if !shared[n] {
			copied++
		}
	})
	if entries != 202 || copied > 2*levels {
		t.Errorf("%d entries left and %d nodes copied; want 202, and at most %d", entries, copied, 2*levels)
	}
}

// BenchmarkRemoveRange removes half of a tree of 200,000 keys.
func BenchmarkRemoveRange(b *testing.B) {
	tr := newTree(maxNodeLen)
	for i := range 200_000 {
		tr = apply(b, tr, engine.Mutation{Key: fmt.Appendf(nil, "%06d", i)})
	}
	b.ReportAllocs()
	for b.Loop() {
		apply(b, tr, engine.Mutation{Key: []byte("050000"), End: []byte("150000"), Delete: true})
	}
}
