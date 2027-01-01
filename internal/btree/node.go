package btree

import (
	"bytes"
	"slices"
)

// node is one immutable tree node: once it is part of a tree, nothing in it
// changes. A leaf has keys and values. An inner node has children, and
// keys[i] is the smallest key that may be under children[i+1].
type node struct {
	keys     [][]byte
	values   [][]byte
	children []*node // nil in a leaf
}

// find returns the value of key under n.
func (n *node) find(key []byte) (value []byte, ok bool) {
	for n.children != nil {
		n = n.children[n.childIndex(key)]
	}
	i, found := slices.BinarySearchFunc(n.keys, key, bytes.Compare)
	if !found {
		return nil, false
	}
	return n.values[i], true
}

// childIndex returns which child of an inner node holds key.
func (n *node) childIndex(key []byte) int {
	i, found := slices.BinarySearchFunc(n.keys, key, bytes.Compare)
	if found {
		return i + 1 // a key equal to keys[i] is in the child on its right
	}
	return i
}

// put returns a copy of n with key set to value. Only the nodes on the path to
// key are copied. If the copy is too big it is split: right is the second half
// and sep its smallest key; otherwise right is nil.
func (n *node) put(key, value []byte, maxLen int) (left, right *node, sep []byte) {
	if n.children == nil {
		return n.putLeaf(key, value).split(maxLen)
	}
	i := n.childIndex(key)
	child, newChild, childSep := n.children[i].put(key, value, maxLen)

	next := &node{keys: n.keys, children: slices.Clone(n.children)}
	next.children[i] = child
	if newChild != nil {
		next.keys = insertAt(n.keys, i, childSep)
		next.children = insertAt(next.children, i+1, newChild)
	}
	return next.split(maxLen)
}

// putLeaf returns a copy of the leaf n with key set to value.
func (n *node) putLeaf(key, value []byte) *node {
	i, found := slices.BinarySearchFunc(n.keys, key, bytes.Compare)
	if !found {
		return &node{keys: insertAt(n.keys, i, key), values: insertAt(n.values, i, value)}
	}
	next := &node{keys: n.keys, values: slices.Clone(n.values)}
	next.values[i] = value
	return next
}

// remove returns a copy of n without key, or nil if nothing is left in it. If
// key is not there it returns n itself, so nothing is copied.
func (n *node) remove(key []byte) *node {
	if n.children == nil {
		i, found := slices.BinarySearchFunc(n.keys, key, bytes.Compare)
		if !found {
			return n
		}
		if len(n.keys) == 1 {
			return nil
		}
		return &node{keys: removeAt(n.keys, i), values: removeAt(n.values, i)}
	}
	i := n.childIndex(key)
	child := n.children[i].remove(key)
	switch {
	case child == n.children[i]:
		return n
	case child != nil:
		next := &node{keys: n.keys, children: slices.Clone(n.children)}
		next.children[i] = child
		return next
	case len(n.children) == 1:
		return nil
	default: // the child is empty: drop it and the key that separated it
		return &node{keys: removeAt(n.keys, max(i-1, 0)), children: removeAt(n.children, i)}
	}
}

// removeRange returns a copy of n without the keys in [start, end), or nil if nothing is
// left in it. Only the nodes on the paths to start and to end are copied: every child
// between them is dropped without looking inside.
func (n *node) removeRange(start, end []byte) *node {
	if n.children == nil {
		i, _ := slices.BinarySearchFunc(n.keys, start, bytes.Compare)
		j, _ := slices.BinarySearchFunc(n.keys, end, bytes.Compare)
		if i >= j {
			return n
		}
		if j-i == len(n.keys) {
			return nil
		}
		return &node{
			keys:   slices.Concat(n.keys[:i], n.keys[j:]),
			values: slices.Concat(n.values[:i], n.values[j:]),
		}
	}
	first, last := n.childIndex(start), n.childIndex(end)
	next := &node{}
	for i, child := range n.children {
		if first < i && i < last {
			continue
		}
		if i == first || i == last {
			child = child.removeRange(start, end)
		}
		if child == nil {
			continue
		}
		if len(next.children) > 0 {
			next.keys = append(next.keys, n.keys[i-1]) // still the smallest key under child
		}
		next.children = append(next.children, child)
	}
	if len(next.children) == 0 {
		return nil
	}
	return next
}

// split cuts n into two halves if it is over maxLen. The halves are copies, so
// neither keeps the other's bytes in memory.
func (n *node) split(maxLen int) (left, right *node, sep []byte) {
	if n.children == nil {
		if len(n.keys) <= maxLen {
			return n, nil, nil
		}
		mid := len(n.keys) / 2
		left = &node{keys: slices.Clone(n.keys[:mid]), values: slices.Clone(n.values[:mid])}
		right = &node{keys: slices.Clone(n.keys[mid:]), values: slices.Clone(n.values[mid:])}
		return left, right, right.keys[0]
	}
	if len(n.children) <= maxLen {
		return n, nil, nil
	}
	// The middle key moves up to the parent, so neither half keeps it.
	mid := len(n.children) / 2
	left = &node{keys: slices.Clone(n.keys[:mid-1]), children: slices.Clone(n.children[:mid])}
	right = &node{keys: slices.Clone(n.keys[mid:]), children: slices.Clone(n.children[mid:])}
	return left, right, n.keys[mid-1]
}

// insertAt returns a new slice with v at position i; s does not change.
func insertAt[T any](s []T, i int, v T) []T {
	out := make([]T, 0, len(s)+1)
	out = append(out, s[:i]...)
	out = append(out, v)
	return append(out, s[i:]...)
}

// removeAt returns a new slice without the element at position i; s does not
// change.
func removeAt[T any](s []T, i int) []T {
	out := make([]T, 0, len(s)-1)
	out = append(out, s[:i]...)
	return append(out, s[i+1:]...)
}
