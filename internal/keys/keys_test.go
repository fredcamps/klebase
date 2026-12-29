package keys_test

import (
	"bytes"
	"testing"

	"github.com/fredcamps/klebase/internal/keys"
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
