package node_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/checkpoint"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
)

// GC spec test 8: while the horizon moves and old versions go, random commits, checkpoints,
// faults, crashes and damaged checkpoints never lose an answered batch. After every action
// and every restart, each LSN from the horizon on reads as in the model, and each one below
// it is refused. TestCrashLoop checks the files; this loop checks only the data, because
// the horizon uses LSNs of its own.
//
// Catalog spec test 10 (CT2, CT7, CT12): stores are also created and dropped. No answered
// change is lost, no store shows data of another one, and a dropped store has no entries.
//
// Node spec test 14 (N10, N11): sometimes the disk is full, also during a restart. Open then
// works, or fails until there is space.
func TestGCCrashLoop(t *testing.T) {
	stats := map[string]int{
		"horizon moved": 0, "horizon failed": 0, "horizon recovered": 0, "versions removed": 0,
		"checkpoint": 0, "older checkpoint used": 0, "unknown kept": 0, "unknown lost": 0,
		"created": 0, "dropped": 0, "unknown change kept": 0, "unknown change lost": 0, "no such store": 0,
		"disk full": 0, "disk full at open": 0,
	}
	seeds := seedCount(t)
	for seed := range uint64(seeds) {
		synctest.Test(t, func(t *testing.T) { gcCrashLoopSeed(t, seed, stats) })
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	}
	t.Logf("%d seeds: %v", seeds, stats)
	if seeds >= minSeedsToCount {
		for path, n := range stats {
			if n == 0 {
				t.Errorf("path %q never ran", path)
			}
		}
	}
}

// gcModel is what the test knows about the data.
type gcModel struct {
	history  []record.Batch    // history[i] is at LSN i+1; a batch of the node itself is empty
	versions int               // how many versions history has in store 1
	stores   map[string]uint32 // the id of each store that exists; store 1 always does
	lastID   uint32            // the newest id
	lsn      uint64            // the newest LSN that was ever visible
	horizon  uint64            // the newest horizon that was ever visible
	samples  []mvcc.Sample     // of the newest snapshot that was ever visible
}

// add puts b at lsn. The LSNs that no client got before it belong to the node.
func (m *gcModel) add(b record.Batch, lsn uint64) {
	m.fill(lsn - 1)
	m.history = append(m.history, b)
	for _, op := range b.Ops {
		if op.StoreID == 1 {
			m.versions++
		}
	}
}

// change creates the store name, or drops it if it exists.
func (m *gcModel) change(name string) {
	if _, ok := m.stores[name]; ok {
		delete(m.stores, name)
		return
	}
	m.lastID++
	m.stores[name] = m.lastID
}

// exists reports whether a store has this id.
func (m *gcModel) exists(id uint32) bool {
	return slices.Contains(slices.Collect(maps.Values(m.stores)), id)
}

func (m *gcModel) fill(lsn uint64) {
	for uint64(len(m.history)) < lsn {
		m.history = append(m.history, record.Batch{})
	}
}

// check compares n with the model at the horizon, at the newest LSN and at one between.
func (m *gcModel) check(t *testing.T, n *node.Node, rng *rand.Rand, stats map[string]int) {
	t.Helper()
	synctest.Wait()
	s := n.Snapshot()
	defer s.Release()
	lsn, horizon := s.LSN(), s.GCHorizon()
	if lsn < m.lsn || horizon < m.horizon || horizon > lsn {
		t.Errorf("LSN %d, horizon %d after LSN %d, horizon %d", lsn, horizon, m.lsn, m.horizon)
		return
	}
	if horizon > m.horizon {
		stats["horizon moved"]++
	}
	wantSamplesKept(t, s, m.samples, m.horizon)
	m.lsn, m.horizon, m.samples = lsn, horizon, s.Samples()
	m.fill(lsn)
	for _, x := range []uint64{horizon, lsn, horizon + rng.Uint64N(lsn-horizon+1)} {
		for _, id := range m.stores {
			wantState(t, n, id, m.history, x)
		}
	}
	var stores []catalog.Store
	for _, name := range slices.Sorted(maps.Keys(m.stores)) {
		stores = append(stores, catalog.Store{Name: name, ID: m.stores[name]})
	}
	wantStores(t, n, stores...)
	if horizon > 0 {
		if _, err := s.Scan(t.Context(), 1, 1, nil, nil, rng.Uint64N(horizon)); !errors.Is(err, mvcc.ErrTooOld) {
			t.Errorf("scan below horizon %d = %v, want ErrTooOld", horizon, err)
		}
	}
	left := 0
	it := s.Entries(t.Context())
	for it.Next() {
		p, err := keys.ParsePrimary(it.Key())
		if err != nil {
			t.Fatal(err)
		}
		if p.DB == 1 && p.Store == 1 {
			left++
		}
		if p.DB == 1 && !m.exists(p.Store) {
			t.Errorf("an entry of store %d, which does not exist", p.Store)
			break
		}
	}
	if it.Err() != nil {
		t.Error(it.Err())
	}
	if left < m.versions {
		stats["versions removed"]++
	}
}

// wantSamplesKept checks the clock samples of s against those of an earlier snapshot of the
// same database (clock spec, I8). Without new commits they are the same.
func wantSamplesKept(t *testing.T, s *mvcc.Snapshot, before []mvcc.Sample, horizon uint64) {
	t.Helper()
	got := s.Samples()
	if len(before) == 0 {
		return
	}
	newest := before[len(before)-1]
	if s.LSN() == newest.LSN && s.GCHorizon() == horizon && !slices.Equal(got, before) {
		t.Errorf("samples %v, want %v", got, before)
	}
	for _, old := range before {
		lsn, err := s.LSNAt(old.Unix)
		switch {
		case old.LSN < s.GCHorizon() && old != newest: // it may be gone
		case err != nil || lsn < old.LSN || lsn > old.LSN && old != newest:
			t.Errorf("newest LSN at second %d is %d, %v; want %d", old.Unix, lsn, err, old.LSN)
		}
	}
}

// changeStore creates the store name in n and in the model, or drops it if it exists.
func (m *gcModel) changeStore(t *testing.T, n *node.Node, name string, stats map[string]int) error {
	t.Helper()
	path := "dropped"
	if _, ok := m.stores[name]; ok {
		if err := n.DropStore(t.Context(), name); err != nil {
			return err
		}
	} else {
		id, err := n.CreateStore(t.Context(), name)
		if err != nil {
			return err
		}
		if id != m.lastID+1 {
			t.Errorf("new store has id %d, want %d", id, m.lastID+1)
		}
		path = "created"
	}
	m.change(name)
	stats[path]++
	return nil
}

// submit commits b in n and in the model. If the store id does not exist, b must be refused,
// and that is no error.
func (m *gcModel) submit(t *testing.T, n *node.Node, b record.Batch, id uint32, stats map[string]int) error {
	t.Helper()
	lsn, err := n.Submit(t.Context(), b)
	switch {
	case err == nil && !m.exists(id):
		t.Errorf("write to store %d, which does not exist, at LSN %d", id, lsn)
	case err == nil:
		m.add(b, lsn)
	case errors.Is(err, catalog.ErrNotFound) && !m.exists(id):
		stats["no such store"]++
		return nil
	}
	return err
}

// randomStore returns a store that exists, or sometimes any id up to the next new one.
func (m *gcModel) randomStore(rng *rand.Rand) uint32 {
	if rng.IntN(6) == 0 {
		return 1 + rng.Uint32N(m.lastID+1)
	}
	ids := slices.Sorted(maps.Values(m.stores))
	return ids[rng.IntN(len(ids))]
}

func gcCrashLoopSeed(t *testing.T, seed uint64, stats map[string]int) {
	rng := rand.New(rand.NewPCG(seed, 0x6763))
	fsys := newFaultFS(seed)
	segmentLen := 1 + rng.Int64N(6000)
	keep := time.Duration(10+rng.IntN(50)) * time.Second
	model := gcModel{stores: map[string]uint32{}}
	var unknown []record.Batch // the batch whose Submit returned ErrUnknown, if any
	unknownStore := ""         // the store whose create or drop returned ErrUnknown, if any
	count := 0                 // every batch sets the key count to its own number

	for range crashRounds {
		if damageNewest(t, fsys.MemFS, rng) {
			stats["older checkpoint used"]++
		}
		fsys.arm(0)
		var reports bytes.Buffer
		open := func() (*node.Node, error) {
			return node.OpenLimit(fsys, sim.NewSeededRand(rng.Uint64()), btree.Empty(),
				slog.New(slog.NewTextHandler(&reports, nil)), segmentLen, keep)
		}
		n, err := open()
		if errors.Is(err, syscall.ENOSPC) {
			stats["disk full at open"]++
			fsys.SetFreeSpace(-1)
			n, err = open()
		}
		fsys.SetFreeSpace(-1)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		if len(unknown) > 0 { // is it there?
			s := n.Snapshot()
			value, _, err := s.Get(t.Context(), 1, 1, []byte("count"), s.LSN())
			lsn, _, err2 := s.Newest(t.Context(), 1, 1, []byte("count"))
			s.Release()
			if err := errors.Join(err, err2); err != nil {
				t.Error(err)
			}
			if string(value) == fmt.Sprint(count) {
				model.add(unknown[0], lsn)
				stats["unknown kept"]++
			} else {
				stats["unknown lost"]++
			}
			unknown = nil
		}
		if unknownStore != "" { // did it change?
			s := n.Snapshot()
			_, err := catalog.Lookup(t.Context(), s, unknownStore)
			s.Release()
			if err != nil && !errors.Is(err, catalog.ErrNotFound) {
				t.Error(err)
			}
			if _, before := model.stores[unknownStore]; before != (err == nil) {
				model.change(unknownStore)
				stats["unknown change kept"]++
			} else {
				stats["unknown change lost"]++
			}
			unknownStore = ""
		}
		if n.Snapshot().GCHorizon() > 0 {
			stats["horizon recovered"]++
		}
		if n.Snapshot().LSN() == 0 {
			createStore(t, n, "test", 1)
			model.change("test")
		}
		model.check(t, n, rng, stats)

		if rng.IntN(4) == 0 {
			fsys.SetFreeSpace(rng.Int64N(20_000))
		}
		horizonFailed := false
		for range rng.IntN(16) {
			if t.Failed() {
				break
			}
			fail := 0
			if rng.IntN(6) == 0 {
				fail = 1 + rng.IntN(6)
			}
			fsys.arm(fail)
			if rng.IntN(3) == 0 {
				time.Sleep([]time.Duration{10 * time.Second, 30 * time.Second, 5 * time.Minute}[rng.IntN(3)])
				model.check(t, n, rng, stats)
				continue
			}
			var batch []record.Batch
			name := ""
			if rng.IntN(4) == 0 {
				name = []string{"a", "b"}[rng.IntN(2)]
				err = model.changeStore(t, n, name, stats)
			} else {
				count++
				b := put(fmt.Sprint(count))
				b.Ops[0].Key = []byte("count")
				id := model.randomStore(rng)
				for _, op := range randomBatch(rng).Ops {
					op.StoreID = id
					b.Ops = append(b.Ops, op)
				}
				batch = []record.Batch{b}
				err = model.submit(t, n, b, id, stats)
			}
			model.check(t, n, rng, stats)
			if err == nil {
				continue
			}
			if errors.Is(err, syscall.ENOSPC) {
				stats["disk full"]++
			}
			if errors.Is(err, sequencer.ErrUnknown) && diskFault(err) {
				unknown, unknownStore = batch, name
			} else if errors.Is(err, sequencer.ErrStopped) {
				horizonFailed = true // no client got ErrUnknown, so it was not a commit
				stats["horizon failed"]++
			} else {
				t.Errorf("commit: %v", err)
			}
			break
		}
		fsys.arm(0)
		if lsns, err := checkpoint.List(fsys); err != nil || len(lsns) > 0 {
			stats["checkpoint"]++
		}
		switch rng.IntN(4) {
		case 0:
			fsys.Restart()
		case 1, 2:
			fsys.PowerLoss()
		}
		switch rng.IntN(3) {
		case 0:
			fsys.SetFreeSpace(-1)
		case 1:
			fsys.SetFreeSpace(rng.Int64N(60)) // too little for a new segment
		}
		err = n.Close()
		if err != nil && !errors.Is(err, sim.ErrCrashed) && !diskFault(err) || horizonFailed && !diskFault(err) {
			t.Errorf("close, horizon failed %v: %v", horizonFailed, err)
		}
		if t.Failed() {
			return
		}
	}
}

// diskFault reports whether err comes from a fault of the test.
func diskFault(err error) bool {
	return errors.Is(err, sim.ErrInjected) || errors.Is(err, syscall.ENOSPC)
}

// damageNewest sometimes flips a bit in the newest checkpoint, if the one before it is good.
// The log still has everything after that one.
func damageNewest(t *testing.T, mem *sim.MemFS, rng *rand.Rand) bool {
	t.Helper()
	lsns, err := checkpoint.List(mem)
	if err != nil {
		t.Fatal(err)
	}
	if len(lsns) < 2 || rng.IntN(3) > 0 {
		return false
	}
	if _, err := checkpoint.Read(mem, lsns[1], btree.Empty()); err != nil {
		return false
	}
	damage(t, mem, ckptName(lsns[0]))
	return true
}
