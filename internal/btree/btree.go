package btree

import (
	"context"
	"errors"

	"github.com/fredcamps/klebase/internal/engine"
)

// tree is one immutable version of the map.
type tree struct{}

// Empty returns a snapshot with no entries, the start of every tree.
func Empty() engine.Snapshot {
	return tree{}
}

func (tree) Get(context.Context, []byte) (value []byte, ok bool, err error) {
	return nil, false, nil
}

func (tree) Seek(context.Context, []byte) engine.Iterator {
	return iterator{}
}

func (tree) Apply([]engine.Mutation) (engine.Snapshot, error) {
	return nil, errors.New("btree: Apply is not implemented yet")
}

func (tree) Release() {}

// iterator walks the leaves; with no entries it is finished from the start.
type iterator struct{}

func (iterator) Next() bool    { return false }
func (iterator) Key() []byte   { return nil }
func (iterator) Value() []byte { return nil }
func (iterator) Err() error    { return nil }
