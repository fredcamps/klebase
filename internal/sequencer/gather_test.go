package sequencer

import (
	"math"
	"testing"
)

// Spec test 4 (S3): a frame counts its batches in a u16, so a group stops there.
func TestGatherStopsAtTheBatchCountLimit(t *testing.T) {
	s := &Sequencer{in: make(chan request, math.MaxUint16)}
	for range math.MaxUint16 {
		s.in <- request{size: 1}
	}
	group, held := s.gather([]request{{size: 1}})
	if len(group) != math.MaxUint16 || len(held) != 0 || len(s.in) != 1 {
		t.Errorf("group of %d, %d held, %d waiting; want %d, 0 and 1",
			len(group), len(held), len(s.in), math.MaxUint16)
	}
}
