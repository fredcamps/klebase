package sequencer_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"testing/synctest"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// model is the reference model: the newest version of each key.
type model map[string]modelVersion

type modelVersion struct {
	lsn   uint64 // 0 if the key has no version
	value string // "" if it is deleted
}

// apply writes b at lsn.
func (m model) apply(b record.Batch, lsn uint64) {
	for _, op := range b.Ops {
		v := modelVersion{lsn: lsn}
		if op.Type == record.OpPut {
			v.value = string(op.Value)
		}
		m[string(op.Key)] = v
	}
}

// randomConditional returns a batch with 0-2 random conditions, and whether they are
// all true in m. published is the newest LSN a client can have read.
func (m model) randomConditional(rng *rand.Rand, published uint64) (c conditional, ok bool) {
	c.batch, ok = randomBatch(rng), true
	for range rng.IntN(3) {
		cond := when(sequencer.Check(1+rng.IntN(4)), fmt.Sprintf("key%d", rng.IntN(8)), rng.Uint64N(published+1))
		v := m[string(cond.Key)]
		if cond.Check == sequencer.ExpectedVersion && rng.IntN(2) == 0 {
			cond.LSN = v.lsn // a random version is almost never the right one
		}
		switch cond.Check {
		case sequencer.UnmodifiedSince:
			ok = ok && v.lsn <= cond.LSN
		case sequencer.MustNotExist:
			ok = ok && v.value == ""
		case sequencer.ExpectedVersion:
			ok = ok && v.value != "" && v.lsn == cond.LSN
		case sequencer.MustExist:
			ok = ok && v.value != ""
		}
		c.conds = append(c.conds, cond)
	}
	return c, ok
}

// Spec test 9: random groups of batches with random conditions get the same answers,
// and leave the same data, as a model that runs them one by one.
func TestConditionsMatchModel(t *testing.T) {
	stats := map[string]int{"saved": 0, "aborted": 0}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		synctest.Test(t, func(t *testing.T) { conditionsSeed(t, seed, stats) })
	}
	t.Logf("%d seeds: %v", seeds, stats)
	if stats["saved"] == 0 || stats["aborted"] == 0 {
		t.Errorf("a result never happened: %v", stats)
	}
}

func conditionsSeed(t *testing.T, seed uint64, stats map[string]int) {
	rng := rand.New(rand.NewPCG(seed, 0x636F6E64))
	mem := sim.NewMemFS(seed)
	s, db := open(t, mem)
	m := model{}
	lsn := uint64(0)

	for range 4 {
		published := lsn
		lsn++ // submitAsGroup saves one batch of its own first
		group := make([]conditional, 1+rng.IntN(6))
		want := make([]uint64, len(group)) // 0: aborted
		for i := range group {
			var ok bool
			if group[i], ok = m.randomConditional(rng, published); !ok {
				stats["aborted"]++
				continue
			}
			stats["saved"]++
			lsn++
			want[i] = lsn
			m.apply(group[i].batch, lsn)
		}

		answers, _ := submitAsGroup(t, mem, s, group...)
		for i, a := range answers {
			if a.lsn != want[i] || (want[i] == 0) != errors.Is(a.err, sequencer.ErrAborted) {
				t.Fatalf("seed %d: batch %d with %+v = %d, %v; want %d (0: aborted)",
					seed, i, group[i].conds, a.lsn, a.err, want[i])
			}
		}
		for key, v := range m {
			wantGet(t, db, key, lsn, v.value)
			wantVersion := v.lsn
			if v.value == "" {
				wantVersion = 0 // deleted
			}
			_, version, err := db.Snapshot().Get(t.Context(), 1, 1, []byte(key), lsn)
			if version != wantVersion || err != nil {
				t.Fatalf("seed %d: %s has version %d, %v; want %d", seed, key, version, err, wantVersion)
			}
		}
	}
}
