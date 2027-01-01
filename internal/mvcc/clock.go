package mvcc

import (
	"fmt"
	"slices"
	"sort"
)

// Sample says that LSN was the newest one at the end of the second Unix.
type Sample struct {
	LSN  uint64
	Unix int64
}

// Samples returns one sample for each second with a commit, oldest first, without the ones
// below the GC horizon. The last one is s itself. At LSN 0 there is none.
func (s *Snapshot) Samples() []Sample {
	if s.lsn == 0 {
		return nil
	}
	return append(slices.Clip(s.samples), Sample{s.lsn, s.second})
}

// LSNAt returns the newest LSN at the end of the second unix: 0 before the first commit, and
// the LSN of s for a second in the future. If GC removed the answer, it returns ErrTooOld.
func (s *Snapshot) LSNAt(unix int64) (uint64, error) {
	if unix >= s.second {
		return s.lsn, nil
	}
	after := sort.Search(len(s.samples), func(i int) bool { return s.samples[i].Unix > unix })
	if after > 0 {
		return s.samples[after-1].LSN, nil
	}
	if s.gcHorizon > 0 {
		return 0, fmt.Errorf("%w: second %d, horizon at %d", ErrTooOld, unix, s.gcHorizon)
	}
	return 0, nil
}

// nextSamples returns the closed samples of the snapshot after s, whose newest group is in
// the given second. It appends after the end of s.samples, which readers of s never see
// (clock spec, I2).
func (s *Snapshot) nextSamples(second int64, horizon uint64) ([]Sample, error) {
	samples := s.samples
	switch {
	case s.lsn == 0:
		return nil, nil
	case second < s.second:
		return nil, fmt.Errorf("%w: commit in second %d after second %d", ErrCorrupt, second, s.second)
	case second > s.second:
		samples = append(samples, Sample{s.lsn, s.second})
	}
	for len(samples) > 0 && samples[0].LSN < horizon {
		samples = samples[1:]
	}
	return samples, nil
}
