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

// TestApplyMatchesModel checks criteria 2, 3 and 4: after every Apply the tree is
// well formed, it ends equal to a map, and old snapshots never change.
func TestApplyMatchesModel(t *testing.T) {
	for _, maxLen := range []int{4, maxNodeLen} {
		for seed := range uint64(10) {
			t.Run(fmt.Sprintf("max %d seed %d", maxLen, seed), func(t *testing.T) {
				r := rand.New(simrand.NewChaCha8(seed))
				model := map[string]string{}
				cur := newTree(maxLen)
				type version struct {
					tree  tree
					model map[string]string
				}
				var old []version

				for step := range maxLen * 20 {
					if step%(maxLen*2) == 0 {
						old = append(old, version{cur, maps.Clone(model)})
					}
					var muts []engine.Mutation
					for range 1 + r.IntN(8) {
						key := fmt.Sprint(r.IntN(maxLen * 100))
						if r.IntN(3) == 0 {
							muts = append(muts, engine.Mutation{Key: []byte(key), Delete: true})
							delete(model, key)
							continue
						}
						value := fmt.Sprint(r.Uint32())
						muts = append(muts, engine.Mutation{Key: []byte(key), Value: []byte(value)})
						model[key] = value
					}
					cur = apply(t, cur, muts...)
					checkShape(t, cur)
				}

				checkModel(t, cur, model)
				for _, v := range old {
					checkModel(t, v.tree, v.model)
				}
			})
		}
	}
}

// TestDeleteEverything checks criterion 5: deleting all keys in random order keeps
// the tree well formed and ends with an empty tree.
func TestDeleteEverything(t *testing.T) {
	for _, maxLen := range []int{4, maxNodeLen} {
		t.Run(fmt.Sprintf("max %d", maxLen), func(t *testing.T) {
			r := rand.New(simrand.NewChaCha8(1))
			tr := newTree(maxLen)
			order := r.Perm(maxLen * 50)
			for _, i := range order {
				tr = apply(t, tr, engine.Mutation{Key: fmt.Append(nil, i)})
			}
			full := tr
			r.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			for left, i := range order {
				tr = apply(t, tr, engine.Mutation{Key: fmt.Append(nil, i), Delete: true})
				checkShape(t, tr)
				if _, ok := tr.root.find(fmt.Append(nil, i)); ok {
					t.Fatalf("key %d is still there after %d deletes", i, left+1)
				}
			}
			if len(tr.root.keys) != 0 || tr.root.children != nil {
				t.Errorf("root still has %d keys and %d children", len(tr.root.keys), len(tr.root.children))
			}
			if again := apply(t, full, engine.Mutation{Key: []byte("missing"), Delete: true}); again.root != full.root {
				t.Error("deleting a missing key copied nodes")
			}
		})
	}
}

// TestPutCopiesOnlyThePath checks criterion 6: replacing one value makes one new
// node per level and shares all the others.
func TestPutCopiesOnlyThePath(t *testing.T) {
	before := newTree(4)
	for i := range 200 {
		before = apply(t, before, engine.Mutation{Key: fmt.Appendf(nil, "%03d", i)})
	}
	after := apply(t, before, engine.Mutation{Key: []byte("100"), Value: []byte("new")})

	shared := map[*node]bool{}
	walk(before.root, func(n *node) { shared[n] = true })
	copied := 0
	walk(after.root, func(n *node) {
		if !shared[n] {
			copied++
		}
	})
	if levels := checkShape(t, after); copied != levels {
		t.Errorf("copied %d nodes, want %d: one per level", copied, levels)
	}
}

func apply(tb testing.TB, tr tree, muts ...engine.Mutation) tree {
	tb.Helper()
	next, err := tr.Apply(muts)
	if err != nil {
		tb.Fatal(err)
	}
	return next.(tree)
}

// checkModel fails unless tr holds exactly the entries of model.
func checkModel(t *testing.T, tr tree, model map[string]string) {
	t.Helper()
	entries := 0
	walk(tr.root, func(n *node) { entries += len(n.values) })
	if entries != len(model) {
		t.Fatalf("tree has %d entries, model has %d", entries, len(model))
	}
	for key, want := range model {
		got, ok, err := tr.Get(t.Context(), []byte(key))
		if string(got) != want || !ok || err != nil {
			t.Fatalf("Get(%q) = %q, %v, %v; want %q", key, got, ok, err, want)
		}
	}
}

// checkShape fails unless tr follows T3 and T4, and returns its number of levels.
func checkShape(t *testing.T, tr tree) int {
	t.Helper()
	leafLevel := 0
	var check func(n *node, low, high []byte, level int)
	check = func(n *node, low, high []byte, level int) {
		for i, key := range n.keys {
			if i > 0 && bytes.Compare(n.keys[i-1], key) >= 0 {
				t.Fatalf("level %d: keys %q and %q are not in order", level, n.keys[i-1], key)
			}
			if low != nil && bytes.Compare(key, low) < 0 || high != nil && bytes.Compare(key, high) >= 0 {
				t.Fatalf("level %d: key %q is outside [%q, %q)", level, key, low, high)
			}
		}
		if n.children == nil {
			if len(n.values) != len(n.keys) || len(n.keys) > tr.maxLen || len(n.keys) == 0 && n != tr.root {
				t.Fatalf("leaf with %d keys and %d values, max %d", len(n.keys), len(n.values), tr.maxLen)
			}
			if leafLevel == 0 {
				leafLevel = level
			}
			if level != leafLevel {
				t.Fatalf("leaves at levels %d and %d", leafLevel, level)
			}
			return
		}
		if len(n.children) != len(n.keys)+1 || len(n.children) > tr.maxLen || n == tr.root && len(n.children) < 2 {
			t.Fatalf("inner node with %d keys and %d children, max %d", len(n.keys), len(n.children), tr.maxLen)
		}
		for i, child := range n.children {
			childLow, childHigh := low, high
			if i > 0 {
				childLow = n.keys[i-1]
			}
			if i < len(n.keys) {
				childHigh = n.keys[i]
			}
			check(child, childLow, childHigh, level+1)
		}
	}
	check(tr.root, nil, nil, 1)
	return leafLevel
}

// walk calls visit for n and every node under it.
func walk(n *node, visit func(*node)) {
	visit(n)
	for _, child := range n.children {
		walk(child, visit)
	}
}

// BenchmarkPut replaces one value in a tree of 100,000 keys.
func BenchmarkPut(b *testing.B) {
	r := rand.New(simrand.NewChaCha8(1))
	tr := newTree(maxNodeLen)
	key := func() []byte { return fmt.Appendf(nil, "user:%06d", r.IntN(100_000)) }
	for range 200_000 {
		tr = apply(b, tr, engine.Mutation{Key: key()})
	}
	b.ReportAllocs()
	for b.Loop() {
		tr = apply(b, tr, engine.Mutation{Key: key()})
	}
}
