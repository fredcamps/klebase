package btree

import (
	"context"
	"errors"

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

func (tree) Seek(context.Context, []byte) engine.Iterator {
	return iterator{}
}

func (t tree) Apply(muts []engine.Mutation) (engine.Snapshot, error) {
	for _, m := range muts {
		if m.Delete {
			return nil, errors.New("btree: delete is not implemented yet")
		}
		left, right, sep := t.root.put(m.Key, m.Value, t.maxLen)
		if right != nil { // the root split: a new root makes the tree one level higher
			left = &node{keys: [][]byte{sep}, children: []*node{left, right}}
		}
		t.root = left // t is a copy: the caller's tree does not change
	}
	return t, nil
}

func (tree) Release() {}

// iterator walks the leaves; with no entries it is finished from the start.
type iterator struct{}

func (iterator) Next() bool    { return false }
func (iterator) Key() []byte   { return nil }
func (iterator) Value() []byte { return nil }
func (iterator) Err() error    { return nil }
