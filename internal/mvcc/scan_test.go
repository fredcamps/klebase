package mvcc_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// seedCount returns how many seeds a randomized test runs: KLEBASE_SEEDS, or 200.
func seedCount(t *testing.T) int {
	t.Helper()
	v := os.Getenv("KLEBASE_SEEDS")
	if v == "" {
		return 200
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("KLEBASE_SEEDS=%q: want a positive integer", v)
	}
	return n
}

// history is the reference model: every state the store had, one map per LSN.
type history []map[string]string

// TestReadsMatchModel checks criterion 3: after random groups, Get and Scan at
// every LSN, and Newest, give the same answers as the model,
// also in a restored copy.
func TestReadsMatchModel(t *testing.T) {
	for seed := range uint64(seedCount(t)) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(simrand.NewChaCha8(seed))
			d := mvcc.New(btree.Empty())
			model := history{{}}           // LSN 0: no keys
			written := map[string]uint64{} // the LSN of the newest write of each key

			for len(model) < 100 {
				g := record.Group{FirstLSN: uint64(len(model))}
				for range 1 + r.IntN(4) {
					state := maps.Clone(model[len(model)-1])
					var ops []record.Op
					for range 1 + r.IntN(3) {
						op := randomOp(r, state)
						if op.StoreID == users {
							written[string(op.Key)] = uint64(len(model))
						}
						ops = append(ops, op)
					}
					g.Batches = append(g.Batches, record.Batch{Ops: ops})
					model = append(model, state)
				}
				if err := d.Apply(g); err != nil {
					t.Fatal(err)
				}
			}

			s := d.Snapshot()
			if seed%2 == 1 { // read from a restored copy instead
				restored, err := mvcc.Restore(btree.Empty(), 0, s.Samples(), s.Entries(t.Context()))
				if err != nil {
					t.Fatal(err)
				}
				s = restored.Snapshot()
			}
			for range 50 {
				key := randomKey(r)
				lsn, live, err := s.Newest(t.Context(), userDB, users, []byte(key))
				_, wantLive := model[len(model)-1][key]
				if err != nil || lsn != written[key] || live != wantLive {
					t.Fatalf("Newest(%q) = %d, %v, %v; want %d, %v", key, lsn, live, err, written[key], wantLive)
				}
			}
			for lsn, state := range model {
				x := uint64(lsn)
				for range 5 {
					key := randomKey(r)
					var want *string
					if value, ok := state[key]; ok {
						want = &value
					}
					wantGet(t, s, key, x, want)
				}
				checkScan(t, s, x, "", "", state)
				checkScan(t, s, x, randomKey(r), randomKey(r), state)
			}
		})
	}
}

// randomOp returns a write to a random key and applies it to state. Some writes go
// to another store, which state does not hold.
func randomOp(r *rand.Rand, state map[string]string) record.Op {
	key := randomKey(r)
	switch r.IntN(6) {
	case 0:
		op := put(key, "other store")
		op.StoreID = users + 1
		return op
	case 1, 2:
		delete(state, key)
		return del(key)
	default:
		value := fmt.Sprint(r.IntN(1000))
		state[key] = value
		return put(key, value)
	}
}

// randomKey returns one of a few short keys, with the bytes that can break enc.
func randomKey(r *rand.Rand) string {
	alphabet := []byte{0x00, 0x01, 0xFF, 'a'}
	key := make([]byte, 1+r.IntN(2))
	for i := range key {
		key[i] = alphabet[r.IntN(len(alphabet))]
	}
	return string(key)
}

// checkScan fails unless a scan of [from, to) at x returns exactly the keys and
// values of state, in order.
func checkScan(t *testing.T, s *mvcc.Snapshot, x uint64, from, to string, state map[string]string) {
	t.Helper()
	var want, got []string
	for _, key := range slices.Sorted(maps.Keys(state)) {
		if key >= from && (to == "" || key < to) {
			want = append(want, fmt.Sprintf("%q=%q", key, state[key]))
		}
	}
	it, err := s.Scan(t.Context(), userDB, users, []byte(from), []byte(to), x)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
		got = append(got, fmt.Sprintf("%q=%q", it.Key(), it.Value()))
	}
	if it.Err() != nil || !slices.Equal(got, want) {
		t.Fatalf("Scan [%q, %q) at %d = %v, %v; want %v", from, to, x, got, it.Err(), want)
	}
}

// TestScanErrors checks criterion 6 for scans: a damaged entry stops the scan.
func TestScanErrors(t *testing.T) {
	key := keys.AppendPrimary(nil, userDB, users, []byte("k"), 0)
	cases := map[string]engine.Mutation{
		"unknown tag": {Key: key, Value: []byte{0x02}},
		"damaged key": {Key: append(bytes.Clone(key), 0), Value: []byte{0x01}},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			tree, err := btree.Empty().Apply([]engine.Mutation{m})
			if err != nil {
				t.Fatal(err)
			}
			it, err := mvcc.New(tree).Snapshot().Scan(t.Context(), userDB, users, nil, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			if it.Next() || !errors.Is(it.Err(), mvcc.ErrCorrupt) {
				t.Errorf("scan returned key %q, error %v; want ErrCorrupt", it.Key(), it.Err())
			}
		})
	}
	if _, err := mvcc.New(btree.Empty()).Snapshot().Scan(t.Context(), userDB, users, nil, nil, 1); !errors.Is(err, mvcc.ErrNotYet) {
		t.Errorf("Scan above the LSN = %v, want ErrNotYet", err)
	}
}

// TestScanStopsWhenCancelled checks criterion 8, on one key with a long history:
// passing over versions must notice a cancel too.
func TestScanStopsWhenCancelled(t *testing.T) {
	d := mvcc.New(btree.Empty())
	for range 300 {
		applyNext(t, d, put("a", "x"))
	}
	applyNext(t, d, put("b", "x"))
	ctx, cancel := context.WithCancel(t.Context())
	it, err := d.Snapshot().Scan(ctx, userDB, users, nil, nil, d.Snapshot().LSN())
	if err != nil {
		t.Fatal(err)
	}
	if !it.Next() {
		t.Fatal("no first key")
	}
	cancel()
	if it.Next() || !errors.Is(it.Err(), context.Canceled) {
		t.Errorf("after a cancel: key %q, error %v; want context.Canceled", it.Key(), it.Err())
	}
}
