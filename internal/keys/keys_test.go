package keys_test

import (
	"bytes"
	"math/rand/v2"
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
