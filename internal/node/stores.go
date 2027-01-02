package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
)

// CreateStore creates a store and returns its id. It returns catalog.ErrName for an invalid
// name and catalog.ErrExists for one that is used. Other errors are those of Submit.
func (n *Node) CreateStore(ctx context.Context, name string) (id uint32, err error) {
	err = n.changeCatalog(ctx, func(s *mvcc.Snapshot) (b record.Batch, err error) {
		b, id, err = catalog.Create(ctx, s, name)
		return b, err
	})
	if err != nil {
		return 0, fmt.Errorf("node: create store: %w", err)
	}
	return id, nil
}

// DropStore drops a store and removes its data. It returns catalog.ErrNotFound if no store has this name. Other
// errors are those of Submit. A drop cannot be undone.
func (n *Node) DropStore(ctx context.Context, name string) error {
	err := n.changeCatalog(ctx, func(s *mvcc.Snapshot) (record.Batch, error) {
		return catalog.Drop(ctx, s, name)
	})
	if err != nil {
		return fmt.Errorf("node: drop store: %w", err)
	}
	return nil
}

// changeCatalog commits the batch that build makes from the newest snapshot. If one of its
// keys changed meanwhile, it starts again (catalog spec, CT5).
func (n *Node) changeCatalog(ctx context.Context, build func(*mvcc.Snapshot) (record.Batch, error)) error {
	for {
		s := n.Snapshot()
		lsn := s.LSN()
		b, err := build(s)
		s.Release()
		if err != nil {
			return err
		}
		var conds []sequencer.Condition
		for _, op := range b.Ops {
			if op.Type == record.OpRemoveStore {
				continue // it has no key
			}
			conds = append(conds, sequencer.Condition{
				Check: sequencer.UnmodifiedSince, DBID: op.DBID, StoreID: op.StoreID, Key: op.Key, LSN: lsn,
			})
		}
		if _, err = n.seq.Submit(ctx, b, conds...); !errors.Is(err, sequencer.ErrAborted) {
			return err
		}
	}
}
