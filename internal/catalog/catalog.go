package catalog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
)

var (
	// ErrNotFound means that no store has this name.
	ErrNotFound = errors.New("catalog: store not found")
	// ErrExists means that a store already has this name.
	ErrExists = errors.New("catalog: store already exists")
	// ErrName means that the name breaks a rule (spec CT1).
	ErrName = errors.New("catalog: invalid store name")
)

// UserDB is the database that holds the stores of clients.
const UserDB uint32 = 1

// The catalog is store 1 of the system database.
const (
	systemDB     uint32 = 0
	catalogStore uint32 = 1
)

// The first byte of a key says what the entry is (spec "Keys").
const (
	nameKey  = 'n' // and the name → the id of the store
	storeKey = 's' // and the id → empty: the store exists
	nextKey  = 'c' // → the next free id
)

const maxNameLen = 64

// Store is one store that exists.
type Store struct {
	Name string
	ID   uint32
}

// Lookup returns the id of the store with this name in s, or ErrNotFound.
func Lookup(ctx context.Context, s *mvcc.Snapshot, name string) (uint32, error) {
	id, ok, err := getID(ctx, s, byName(name))
	if err == nil && !ok {
		err = fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	return id, err
}

// List returns the stores in s, in the order of their names.
func List(ctx context.Context, s *mvcc.Snapshot) ([]Store, error) {
	it, err := s.Scan(ctx, systemDB, catalogStore, []byte{nameKey}, []byte{nameKey + 1}, s.LSN())
	if err != nil {
		return nil, fmt.Errorf("catalog: list: %w", err)
	}
	var stores []Store
	for it.Next() {
		id, err := parseID(it.Key(), it.Value())
		if err != nil {
			return nil, err
		}
		stores = append(stores, Store{Name: string(it.Key()[1:]), ID: id})
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("catalog: list: %w", err)
	}
	return stores, nil
}

// Create returns the batch that creates a store, and the store's id. The batch is right
// only if none of its keys changed after s (spec CT3).
func Create(ctx context.Context, s *mvcc.Snapshot, name string) (record.Batch, uint32, error) {
	if !validName(name) {
		return record.Batch{}, 0, fmt.Errorf("%w: %q", ErrName, name)
	}
	_, exists, err := getID(ctx, s, byName(name))
	if err != nil {
		return record.Batch{}, 0, err
	}
	if exists {
		return record.Batch{}, 0, fmt.Errorf("%w: %q", ErrExists, name)
	}
	id, ok, err := getID(ctx, s, []byte{nextKey})
	if err != nil {
		return record.Batch{}, 0, err
	}
	if !ok {
		id = 1
	}
	if id == math.MaxUint32 {
		return record.Batch{}, 0, errors.New("catalog: no store ids left")
	}
	return record.Batch{Ops: []record.Op{
		put(byName(name), appendID(nil, id)),
		put(byID(id), nil),
		put([]byte{nextKey}, appendID(nil, id+1)),
	}}, id, nil
}

// Drop returns the batch that drops a store and removes its data. The batch is right
// only if none of its keys changed after s (spec CT4).
func Drop(ctx context.Context, s *mvcc.Snapshot, name string) (record.Batch, error) {
	id, err := Lookup(ctx, s, name)
	if err != nil {
		return record.Batch{}, err
	}
	return record.Batch{Ops: []record.Op{
		del(byName(name)),
		del(byID(id)),
		{Type: record.OpRemoveStore, DBID: UserDB, StoreID: id},
	}}, nil
}

// StoreEntry returns where the catalog says that the store id exists. The key is live while
// the store exists, and its version is the LSN that created the store.
func StoreEntry(id uint32) (dbID, storeID uint32, key []byte) {
	return systemDB, catalogStore, byID(id)
}

func validName(name string) bool {
	return 0 < len(name) && len(name) <= maxNameLen &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func byName(name string) []byte { return append([]byte{nameKey}, name...) }

func byID(id uint32) []byte { return appendID([]byte{storeKey}, id) }

func appendID(dst []byte, id uint32) []byte { return binary.BigEndian.AppendUint32(dst, id) }

// getID returns the id stored at key, and false if the key does not exist.
func getID(ctx context.Context, s *mvcc.Snapshot, key []byte) (id uint32, ok bool, err error) {
	value, version, err := s.Get(ctx, systemDB, catalogStore, key, s.LSN())
	if err != nil {
		return 0, false, fmt.Errorf("catalog: read %q: %w", key, err)
	}
	if version == 0 {
		return 0, false, nil
	}
	id, err = parseID(key, value)
	return id, err == nil, err
}

// parseID reads the id in the value of key. No store has the id 0.
func parseID(key, value []byte) (uint32, error) {
	if len(value) != 4 || binary.BigEndian.Uint32(value) == 0 {
		return 0, fmt.Errorf("%w: catalog key %q has the value % x", mvcc.ErrCorrupt, key, value)
	}
	return binary.BigEndian.Uint32(value), nil
}

func put(key, value []byte) record.Op {
	return record.Op{Type: record.OpPut, DBID: systemDB, StoreID: catalogStore, Key: key, Value: value}
}

func del(key []byte) record.Op {
	return record.Op{Type: record.OpDelete, DBID: systemDB, StoreID: catalogStore, Key: key}
}
