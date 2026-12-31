package btree_test

import (
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
)

// TestEmpty checks criterion 1: an empty tree has no entries to get or walk.
func TestEmpty(t *testing.T) {
	snap := btree.Empty()
	defer snap.Release()

	for _, key := range []string{"", "a"} {
		value, ok, err := snap.Get(t.Context(), []byte(key))
		if value != nil || ok || err != nil {
			t.Errorf("Get(%q) = %q, %v, %v; want nothing", key, value, ok, err)
		}
		it := snap.Seek(t.Context(), []byte(key))
		if it.Next() {
			t.Errorf("Seek(%q) found %q; want no entry", key, it.Key())
		}
		if err := it.Err(); err != nil {
			t.Errorf("Seek(%q): %v", key, err)
		}
	}
}
