package keys_test

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/pkg/simrand"
)

// TestAppendEncExamples pins the exact bytes of enc: 0x00 becomes 00 FF, and
// every key ends with 00 01.
func TestAppendEncExamples(t *testing.T) {
	cases := map[string]struct {
		key  string
		want []byte
	}{
		"empty key":          {key: "", want: []byte{0x00, 0x01}},
		"one zero byte":      {key: "\x00", want: []byte{0x00, 0xFF, 0x00, 0x01}},
		"zero in the middle": {key: "a\x00b", want: []byte{0x61, 0x00, 0xFF, 0x62, 0x00, 0x01}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := keys.AppendEnc(nil, []byte(tc.key))
			if !bytes.Equal(got, tc.want) {
				t.Errorf("AppendEnc(%q) = % x, want % x", tc.key, got, tc.want)
			}
		})
	}
}

// TestAppendEncOrder checks that encoded keys sort like the plain keys.
func TestAppendEncOrder(t *testing.T) {
	sorted := []string{"a", "a\x00", "a\x01", "ab", "b"}

	for i := 1; i < len(sorted); i++ {
		prev, next := sorted[i-1], sorted[i]
		a := keys.AppendEnc(nil, []byte(prev))
		b := keys.AppendEnc(nil, []byte(next))
		if bytes.Compare(a, b) >= 0 {
			t.Errorf("enc(%q) = % x, enc(%q) = % x: want the first to be smaller",
				prev, a, next, b)
		}
	}
}

// TestAppendEncKeepsDst checks that enc is added after the bytes already in dst.
func TestAppendEncKeepsDst(t *testing.T) {
	got := keys.AppendEnc([]byte{0x05}, []byte("a"))
	want := []byte{0x05, 0x61, 0x00, 0x01}
	if !bytes.Equal(got, want) {
		t.Errorf("AppendEnc = % x, want % x", got, want)
	}
}

// randomKey returns a key of 0 to 4 bytes, mostly bytes that can break enc.
func randomKey(r *rand.Rand) []byte {
	alphabet := []byte{0x00, 0x01, 0xFF, 'a'}
	key := make([]byte, r.IntN(5))
	for i := range key {
		key[i] = alphabet[r.IntN(len(alphabet))]
	}
	return key
}

// TestAppendEncRandomPairs checks K1 (order) and K2 (prefix-free).
func TestAppendEncRandomPairs(t *testing.T) {
	const seed = 1
	r := rand.New(simrand.NewChaCha8(seed))

	for range 10_000 {
		a, b := randomKey(r), randomKey(r)
		ea := keys.AppendEnc(nil, a)
		eb := keys.AppendEnc(nil, b)

		// K1: the encoded keys compare like the plain keys.
		if bytes.Compare(a, b) != bytes.Compare(ea, eb) {
			t.Fatalf("seed %d: order of %q and %q changed: % x, % x", seed, a, b, ea, eb)
		}

		// K2: for different keys, ea is never the start of eb.
		if !bytes.Equal(a, b) && bytes.HasPrefix(eb, ea) {
			t.Fatalf("seed %d: enc(%q) = % x is a prefix of enc(%q) = % x", seed, a, ea, b, eb)
		}
	}
}

// TestAppendPrimaryExample pins the exact bytes of one primary key.
func TestAppendPrimaryExample(t *testing.T) {
	got := keys.AppendPrimary(nil, 1, 2, []byte("a"), 5)
	want := []byte{
		0, 0, 0, 1, // db
		0, 0, 0, 2, // store
		0x01,             // space: primary
		0x61, 0x00, 0x01, // enc("a")
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFA, // ^5
	}
	if !bytes.Equal(got, want) {
		t.Errorf("AppendPrimary = % x, want % x", got, want)
	}
}

// TestAppendPrimaryOrder checks K3: user key ascending, then newest LSN first.
func TestAppendPrimaryOrder(t *testing.T) {
	const seed = 2
	r := rand.New(simrand.NewChaCha8(seed))
	lsns := []uint64{1, 2, 255, 256, math.MaxUint64}

	for range 10_000 {
		a, b := randomKey(r), randomKey(r)
		la, lb := lsns[r.IntN(len(lsns))], lsns[r.IntN(len(lsns))]

		want := bytes.Compare(a, b)
		if want == 0 {
			want = cmp.Compare(lb, la) // swapped: the bigger LSN comes first
		}
		pa := keys.AppendPrimary(nil, 1, 2, a, la)
		pb := keys.AppendPrimary(nil, 1, 2, b, lb)
		if got := bytes.Compare(pa, pb); got != want {
			t.Fatalf("seed %d: (%q, %d) vs (%q, %d): got %d, want %d",
				seed, a, la, b, lb, got, want)
		}
	}
}

// TestStoreRange checks K4: a key is inside the range of its own store and
// outside the range of every other store.
func TestStoreRange(t *testing.T) {
	const seed = 3
	r := rand.New(simrand.NewChaCha8(seed))
	const last = math.MaxUint32
	stores := []struct{ db, store uint32 }{{0, 0}, {0, 1}, {1, 0}, {0, last}, {last, last}}
	tags := []byte{keys.SpacePrimary, keys.SpaceSecondary} // add every new tag here

	for range 1_000 {
		for _, own := range stores {
			for _, tag := range tags {
				key := keys.AppendPrefix(nil, own.db, own.store, tag)
				key = keys.AppendEnc(key, randomKey(r))

				for _, s := range stores {
					start, end := keys.StoreRange(s.db, s.store)
					inside := inRange(key, start, end)
					if want := s == own; inside != want {
						t.Fatalf("seed %d: key % x in StoreRange(%d, %d) = %v, want %v",
							seed, key, s.db, s.store, inside, want)
					}
				}
			}
		}
	}
}

// TestVersionSeek checks K5: a seek lands on the newest version at or below x.
func TestVersionSeek(t *testing.T) {
	userKey := []byte("k")
	var tree [][]byte // sorted, like the leaves of the tree
	for _, lsn := range []uint64{20, 10, 5} {
		tree = append(tree, keys.AppendPrimary(nil, 1, 2, userKey, lsn))
	}
	next := keys.AppendPrimary(nil, 1, 2, []byte("l"), 1) // the next user key
	tree = append(tree, next)

	cases := []struct {
		x    uint64
		want []byte
	}{
		{x: 4, want: next}, // no version of k is old enough
		{x: 5, want: tree[2]},
		{x: 9, want: tree[2]},
		{x: 10, want: tree[1]},
		{x: 25, want: tree[0]},
	}
	for _, tc := range cases {
		seek := keys.VersionSeek(1, 2, userKey, tc.x)
		i, _ := slices.BinarySearchFunc(tree, seek, bytes.Compare)
		if i == len(tree) || !bytes.Equal(tree[i], tc.want) {
			t.Errorf("seek at LSN %d landed on index %d, want key % x", tc.x, i, tc.want)
		}
	}
}

// TestUserKeyRange checks K6: the range holds exactly the versions of the user
// keys in [from, to), and an empty to means no upper limit.
func TestUserKeyRange(t *testing.T) {
	const seed = 4
	r := rand.New(simrand.NewChaCha8(seed))
	lsns := []uint64{1, math.MaxUint64}

	for range 10_000 {
		from, to, u := randomKey(r), randomKey(r), randomKey(r)
		start, end := keys.UserKeyRange(1, 2, from, to)

		want := bytes.Compare(from, u) <= 0 && (len(to) == 0 || bytes.Compare(u, to) < 0)
		for _, lsn := range lsns {
			key := keys.AppendPrimary(nil, 1, 2, u, lsn)
			if got := inRange(key, start, end); got != want {
				t.Fatalf("seed %d: %q in [%q, %q) = %v, want %v", seed, u, from, to, got, want)
			}
		}

		// Without a limit, the range still ends before the secondary keys.
		secondary := keys.AppendPrefix(nil, 1, 2, keys.SpaceSecondary)
		if inRange(secondary, start, end) {
			t.Fatalf("seed %d: secondary key in [%q, %q)", seed, from, to)
		}
	}
}

// inRange reports whether start <= key < end.
func inRange(key, start, end []byte) bool {
	return bytes.Compare(start, key) <= 0 && bytes.Compare(key, end) < 0
}

// TestParsePrimaryRoundTrip checks K7: parsing returns the parts that were
// written, and the user key is a copy.
func TestParsePrimaryRoundTrip(t *testing.T) {
	const seed = 5
	r := rand.New(simrand.NewChaCha8(seed))
	ids := []uint32{0, 1, math.MaxUint32}
	lsns := []uint64{0, 1, 256, math.MaxUint64}

	for range 10_000 {
		db, store := ids[r.IntN(len(ids))], ids[r.IntN(len(ids))]
		userKey, lsn := randomKey(r), lsns[r.IntN(len(lsns))]
		b := keys.AppendPrimary(nil, db, store, userKey, lsn)

		got, err := keys.ParsePrimary(b)
		if err != nil {
			t.Fatalf("seed %d: parse % x: %v", seed, b, err)
		}
		clear(b) // a UserKey that shared memory with b would change here
		if got.DB != db || got.Store != store || got.LSN != lsn || !bytes.Equal(got.UserKey, userKey) {
			t.Fatalf("seed %d: got %+v, want {%d %d %q %d}", seed, got, db, store, userKey, lsn)
		}
	}
}

// TestParsePrimaryRejects checks K7: every damaged key is ErrCorrupt.
func TestParsePrimaryRejects(t *testing.T) {
	prefix := keys.AppendPrefix(nil, 1, 2, keys.SpacePrimary)
	lsn := bytes.Repeat([]byte{0xFF}, 8)
	valid := slices.Concat(prefix, []byte{'a', 0x00, 0xFF, 0x00, 0x01}, lsn)
	if _, err := keys.ParsePrimary(valid); err != nil {
		t.Fatalf("valid key: %v", err)
	}
	withSpace := func(space byte) []byte {
		b := bytes.Clone(valid)
		b[keys.PrefixLen-1] = space
		return b
	}
	cases := map[string][]byte{
		"space 0":          withSpace(0x00),
		"space secondary":  withSpace(keys.SpaceSecondary),
		"space unknown":    withSpace(0x07),
		"zero before 0x02": slices.Concat(prefix, []byte{'a', 0x00, 0x02, 0x00, 0x01}, lsn),
		"no end mark":      slices.Concat(prefix, []byte("abc"), lsn),
		"one extra byte":   append(bytes.Clone(valid), 0x00),
	}
	for n := range valid {
		cases[fmt.Sprintf("first %d bytes", n)] = valid[:n]
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := keys.ParsePrimary(b); !errors.Is(err, keys.ErrCorrupt) {
				t.Errorf("ParsePrimary(% x) = %+v, %v; want ErrCorrupt", b, got, err)
			}
		})
	}
}

// FuzzParsePrimary checks K7 for any input: ParsePrimary accepts only bytes that
// AppendPrimary builds, and never panics.
func FuzzParsePrimary(f *testing.F) {
	f.Add([]byte{})
	f.Add(keys.AppendPrimary(nil, 1, 2, []byte("a\x00b"), 5))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := keys.ParsePrimary(b)
		if err != nil {
			if !errors.Is(err, keys.ErrCorrupt) {
				t.Fatalf("error %v does not match ErrCorrupt", err)
			}
			return
		}
		if again := keys.AppendPrimary(nil, p.DB, p.Store, p.UserKey, p.LSN); !bytes.Equal(again, b) {
			t.Fatalf("accepted % x, but it encodes as % x", b, again)
		}
	})
}

// BenchmarkAppendPrimary shows the time and allocations of building one key.
func BenchmarkAppendPrimary(b *testing.B) {
	cases := map[string][]byte{
		"text":  []byte("user:0000000042"),
		"zeros": make([]byte, 16),
	}
	for name, key := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				keys.AppendPrimary(nil, 1, 2, key, 5)
			}
		})
	}
}
