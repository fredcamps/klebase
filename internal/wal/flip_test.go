package wal

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
)

// Spec test 21 (R3, R5, R10): after random groups, faults and crashes, one flipped
// bit is ErrCorrupt, or, in the last valid frame or the torn tail, looks like a torn
// write. Recovery never returns a damaged group.
func TestCrashLoopBitFlip(t *testing.T) {
	hits := map[string]int{"header": 0, "earlier frame": 0, "last frame": 0, "torn tail": 0}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		flipSeed(t, seed, hits)
	}
	t.Logf("%d seeds: %v", seeds, hits)
	if seeds >= minSeedsToCount {
		for place, n := range hits {
			if n == 0 {
				t.Errorf("no flip in the %s", place)
			}
		}
	}
}

// flipSeed runs one crash-loop seed, flips one bit and checks what Open does.
func flipSeed(t *testing.T, seed uint64, hits map[string]int) {
	mem, acked := crashLoopSeed(t, seed, &crashStats{})
	if len(names(t, mem)) == 0 {
		return // the crash undid the creation: there is no bit to flip
	}
	b := readSegment(t, mem)
	if len(b) <= headerLen {
		return // an unfinished creation, replaced whatever its bytes say (test 17)
	}

	// Walk the valid frames; what follows them is the torn tail.
	id := segID(t, b)
	var groups []record.Group
	last, end := headerLen, headerLen // the last valid frame is b[last:end]
	for {
		body, next, ok := readFrame(b, end, id)
		if !ok {
			break
		}
		g, err := decodeFrame(body, record.Fmt)
		if err != nil {
			t.Fatalf("seed %d: before the flip: %v", seed, err)
		}
		groups = append(groups, g)
		last, end = end, next
	}
	if !bytes.HasPrefix(encodeGroups(t, groups), encodeGroups(t, acked)) {
		t.Fatalf("seed %d: before the flip, an acknowledged group is missing", seed)
	}

	// Choose the place first: the header is 29 bytes of about 40,000, so a bit chosen
	// from the whole file would almost never hit it.
	type place struct {
		name   string
		lo, hi int
		bad    bool           // Open returns ErrCorrupt and replays nothing
		want   []record.Group // otherwise, what it replays
	}
	places := []place{{name: "header", lo: 0, hi: headerLen, bad: true}}
	if last > headerLen {
		places = append(places, place{name: "earlier frame", lo: headerLen, hi: last, bad: true})
	}
	if len(groups) > 0 {
		places = append(places, place{name: "last frame", lo: last, hi: end, want: groups[:len(groups)-1]})
	}
	if end < len(b) {
		places = append(places, place{name: "torn tail", lo: end, hi: len(b), want: groups})
	}
	rng := rand.New(rand.NewPCG(seed, 0x666C6970))
	p := places[rng.IntN(len(places))]
	bit := int64(8*p.lo + rng.IntN(8*(p.hi-p.lo)))
	if err := mem.FlipBit(firstSegment, bit); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	hits[p.name]++

	got, _, err := openReplay(mem)
	if p.bad != errors.Is(err, ErrCorrupt) || !p.bad && err != nil {
		t.Fatalf("seed %d: bit %d in the %s: err = %v, want ErrCorrupt: %v", seed, bit, p.name, err, p.bad)
	}
	if !bytes.Equal(encodeGroups(t, got), encodeGroups(t, p.want)) {
		t.Fatalf("seed %d: bit %d in the %s: replayed %d groups, want %d",
			seed, bit, p.name, len(got), len(p.want))
	}
}
