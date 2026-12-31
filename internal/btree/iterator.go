package btree

import (
	"bytes"
	"context"
	"slices"
)

// ctxCheckEvery is how many entries an iterator returns between two checks of
// its context.
const ctxCheckEvery = 64

// iterator walks the entries of one tree in key order. Leaves have no link to
// the next leaf, so it keeps the path from the root to its position.
type iterator struct {
	ctx        context.Context
	path       []position // root first, leaf last
	key, value []byte
	entries    int // returned so far
	err        error
}

// position is a node and the index of the next entry or child to visit in it.
type position struct {
	node *node
	next int
}

// newIterator returns an iterator placed before the first key at or after key.
func newIterator(ctx context.Context, root *node, key []byte) *iterator {
	it := &iterator{ctx: ctx}
	n := root
	for n.children != nil {
		i := n.childIndex(key)
		it.path = append(it.path, position{node: n, next: i + 1})
		n = n.children[i]
	}
	i, _ := slices.BinarySearchFunc(n.keys, key, bytes.Compare)
	it.path = append(it.path, position{node: n, next: i})
	return it
}

func (it *iterator) Next() bool {
	it.key, it.value = nil, nil
	if it.err == nil && it.entries%ctxCheckEvery == 0 {
		it.err = it.ctx.Err()
	}
	if it.err != nil {
		return false
	}
	for len(it.path) > 0 {
		pos := &it.path[len(it.path)-1]
		i := pos.next
		pos.next++
		switch {
		case i < len(pos.node.children): // go down into the next child
			it.path = append(it.path, position{node: pos.node.children[i]})
		case i < len(pos.node.values): // the next entry of this leaf
			it.key, it.value = pos.node.keys[i], pos.node.values[i]
			it.entries++
			return true
		default: // this node is finished: go back up
			it.path = it.path[:len(it.path)-1]
		}
	}
	return false
}

func (it *iterator) Key() []byte   { return it.key }
func (it *iterator) Value() []byte { return it.value }
func (it *iterator) Err() error    { return it.err }
