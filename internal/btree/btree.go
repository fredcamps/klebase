package btree

import (
	"context"

	"github.com/fredcamps/klebase/internal/engine"
)

// maxNodeLen is the most entries in a leaf and children in an inner node.
const maxNodeLen = 64

// tree is one immutable version of the map.
type tree struct {
	root   *node
	maxLen int // maxNodeLen, or less in tests so that nodes split often
}

// Empty returns a snapshot with no entries, the start of every tree.
func Empty() engine.Snapshot {
	return newTree(maxNodeLen)
}

func newTree(maxLen int) tree {
	return tree{root: &node{}, maxLen: maxLen}
}

func (t tree) Get(_ context.Context, key []byte) (value []byte, ok bool, err error) {
	value, ok = t.root.find(key)
	return value, ok, nil
}

func (t tree) Seek(ctx context.Context, key []byte) engine.Iterator {
	return newIterator(ctx, t.root, key)
}

func (t tree) Apply(muts []engine.Mutation) (engine.Snapshot, error) {
	for _, m := range muts { // t is a copy: the caller's tree does not change
		if m.Delete {
			if m.End != nil {
				t.root = t.root.removeRange(m.Key, m.End)
			} else {
				t.root = t.root.remove(m.Key)
			}
			if t.root == nil {
				t.root = &node{}
			}
			for len(t.root.children) == 1 { // the root has no choice to make: drop a level
				t.root = t.root.children[0]
			}
			continue
		}
		left, right, sep := t.root.put(m.Key, m.Value, t.maxLen)
		if right != nil { // the root split: a new root makes the tree one level higher
			left = &node{keys: [][]byte{sep}, children: []*node{left, right}}
		}
		t.root = left
	}
	return t, nil
}

func (tree) Release() {}
