package engine

import "context"

// Mutation is one change to the map: it sets Key to Value, or removes Key when
// Delete is true. With End, a delete removes every key in [Key, End).
type Mutation struct {
	Key, Value []byte
	Delete     bool
	End        []byte
}

// Snapshot is a view of the map that never changes. Any number of goroutines
// can read it without locks. Callers must not change the bytes it returns.
type Snapshot interface {
	// Get returns the value of key, and false if the key is not there.
	Get(ctx context.Context, key []byte) (value []byte, ok bool, err error)
	// Seek returns an iterator placed before the first key at or after key.
	Seek(ctx context.Context, key []byte) Iterator
	// Apply runs the mutations in order and returns the result as a new
	// Snapshot. The caller must not change the mutations' bytes afterwards.
	Apply(muts []Mutation) (Snapshot, error)
	// Release says that the caller has finished reading. It does nothing until M6.
	Release()
}

// Iterator walks entries in ascending key order. Next must return true before
// Key and Value are used; when it returns false, Err says if the walk failed.
type Iterator interface {
	Next() bool
	Key() []byte
	Value() []byte
	Err() error
}
