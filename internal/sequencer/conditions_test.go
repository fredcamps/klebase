package sequencer_test

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/internal/wal"
)

// when returns a condition on key in the store that put writes to.
func when(check sequencer.Check, key string, lsn uint64) sequencer.Condition {
	return sequencer.Condition{Check: check, DBID: 1, StoreID: 1, Key: []byte(key), LSN: lsn}
}

// del returns a batch that deletes key.
func del(key string) record.Batch {
	return record.Batch{Ops: []record.Op{{Type: record.OpDelete, DBID: 1, StoreID: 1, Key: []byte(key)}}}
}

// mustSubmit commits b and returns its LSN.
func mustSubmit(t *testing.T, s *sequencer.Sequencer, b record.Batch, conds ...sequencer.Condition) uint64 {
	t.Helper()
	lsn, err := s.Submit(t.Context(), b, conds...)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return lsn
}

// Spec test 1: of two clients that read at one LSN, the first save wins.
func TestTwoClientsEditOneRecord(t *testing.T) {
	s, db := open(t, sim.NewMemFS(1))
	read := mustSubmit(t, s, put("user:42", "Ana"))
	mustSubmit(t, s, put("user:42", "Ana Silva"), when(sequencer.UnmodifiedSince, "user:42", read))

	bob := put("user:42", "Ana Souza")
	_, err := s.Submit(t.Context(), bob, when(sequencer.UnmodifiedSince, "user:42", read))
	if !errors.Is(err, sequencer.ErrAborted) {
		t.Fatalf("second save = %v, want ErrAborted", err)
	}
	read = db.Snapshot().LSN()
	wantGet(t, db, "user:42", read, "Ana Silva")
	lsn := mustSubmit(t, s, bob, when(sequencer.UnmodifiedSince, "user:42", read))
	wantGet(t, db, "user:42", lsn, "Ana Souza")
}

// Spec test 2 (C2): each check against a key in each state. The published LSN is 4.
func TestConditions(t *testing.T) {
	const unmodified, missing, expected, exists = sequencer.UnmodifiedSince, sequencer.MustNotExist,
		sequencer.ExpectedVersion, sequencer.MustExist
	for _, tc := range []struct {
		check sequencer.Check
		key   string
		lsn   uint64
		want  bool
	}{
		{unmodified, "never", 0, true},
		{unmodified, "rewritten", 1, false},
		{unmodified, "rewritten", 2, true},
		{unmodified, "deleted", 3, false}, // the delete is a version
		{unmodified, "deleted", 4, true},
		{missing, "never", 0, true},
		{missing, "rewritten", 0, false},
		{missing, "deleted", 0, true},
		{expected, "never", 0, false},
		{expected, "rewritten", 1, false},
		{expected, "rewritten", 2, true},
		{expected, "rewritten", 3, false},
		{expected, "deleted", 4, false},
		{exists, "never", 0, false},
		{exists, "rewritten", 0, true},
		{exists, "deleted", 0, false},
	} {
		s, _ := open(t, sim.NewMemFS(1))
		mustSubmit(t, s, put("rewritten", "1"))
		mustSubmit(t, s, put("rewritten", "2"))
		mustSubmit(t, s, put("deleted", "1"))
		mustSubmit(t, s, del("deleted"))
		_, err := s.Submit(t.Context(), put("x", "1"), when(tc.check, tc.key, tc.lsn))
		if tc.want && err != nil || !tc.want && !errors.Is(err, sequencer.ErrAborted) {
			t.Errorf("check %d on %q at %d: submit = %v, want true: %v", tc.check, tc.key, tc.lsn, err, tc.want)
		}
	}
}

// conditional is a batch and its conditions.
type conditional struct {
	batch record.Batch
	conds []sequencer.Condition
}

// submitAsGroup submits all as one group, in order: they wait, one after another,
// during the Sync of a batch that is already saved when it returns.
func submitAsGroup(t *testing.T, mem *sim.MemFS, s *sequencer.Sequencer, all ...conditional) (
	answers []answer, writes int,
) {
	t.Helper()
	release := make(chan struct{})
	syncs := 0
	mem.SetFaults(func(op sim.Op, _ int) (int, error) {
		if op == sim.OpWrite {
			writes++
		} else if syncs++; syncs == 1 {
			<-release
		}
		return 0, nil
	})
	go func() {
		if _, err := s.Submit(t.Context(), put("first", "1")); err != nil {
			t.Errorf("first submit: %v", err)
		}
	}()
	synctest.Wait()
	answers = make([]answer, len(all))
	for i, c := range all {
		go func() { answers[i].lsn, answers[i].err = s.Submit(t.Context(), c.batch, c.conds...) }()
		synctest.Wait()
	}
	close(release)
	synctest.Wait()
	mem.SetFaults(nil)
	return answers, writes - 1
}

// Spec tests 3, 4 and 5 (C1, C3): inside one group, each batch sees the ones accepted
// before it, and not its own writes. An aborted batch leaves no trace.
func TestConditionsInsideOneGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		mustSubmit(t, s, put("a", "old")) // LSN 1; the first batch of the group gets 3
		since, missing := sequencer.UnmodifiedSince, sequencer.MustNotExist
		answers, writes := submitAsGroup(t, mem, s,
			conditional{put("a", "Anna"), []sequencer.Condition{when(since, "a", 1)}},
			conditional{put("a", "Bob"), []sequencer.Condition{when(since, "a", 1)}},
			conditional{put("b", "x"), []sequencer.Condition{when(missing, "b", 0), when(missing, "a", 0)}},
			conditional{del("a"), nil},
			conditional{put("a", "new"), []sequencer.Condition{when(missing, "a", 0)}},
			conditional{put("b", "y"), []sequencer.Condition{when(missing, "b", 0)}}, // batch 2 left no trace
		)
		want := []uint64{3, 0, 0, 4, 5, 6} // 0: aborted
		for i, a := range answers {
			if a.lsn != want[i] || (want[i] == 0) != errors.Is(a.err, sequencer.ErrAborted) {
				t.Errorf("batch %d = %d, %v; want %d", i, a.lsn, a.err, want[i])
			}
		}
		if writes != 1 {
			t.Errorf("%d writes, want one frame", writes)
		}
		wantGet(t, db, "a", 3, "Anna")
		wantGet(t, db, "a", 4, "")
		wantGet(t, db, "a", 5, "new")
		wantGet(t, db, "b", 5, "")
		wantGet(t, db, "b", 6, "y")

		aborted := conditional{put("a", "x"), []sequencer.Condition{when(missing, "a", 0)}}
		answers, writes = submitAsGroup(t, mem, s, aborted, aborted)
		if writes != 0 {
			t.Errorf("a group of aborted batches: %d writes, want none", writes)
		}
		for _, a := range answers {
			if !errors.Is(a.err, sequencer.ErrAborted) {
				t.Errorf("a group of aborted batches: %v, want ErrAborted", a.err)
			}
		}
	})
}

// Spec test 3 (C1): inside one group, an update after an insert commits, and an update after
// a delete does not.
func TestUpdateInsideOneGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		exists := []sequencer.Condition{when(sequencer.MustExist, "a", 0)}
		answers, _ := submitAsGroup(t, mem, s, // LSN 1 is the batch before the group
			conditional{put("a", "too early"), exists},
			conditional{put("a", "new"), nil},
			conditional{put("a", "updated"), exists},
			conditional{del("a"), nil},
			conditional{put("a", "too late"), exists},
		)
		want := []uint64{0, 2, 3, 4, 0} // 0: aborted
		for i, a := range answers {
			if a.lsn != want[i] || (want[i] == 0) != errors.Is(a.err, sequencer.ErrAborted) {
				t.Errorf("batch %d = %d, %v; want %d", i, a.lsn, a.err, want[i])
			}
		}
		wantGet(t, db, "a", 3, "updated")
		wantGet(t, db, "a", 4, "")
	})
}

// Spec test 6 (C4): a condition that can never be right is ErrInvalid.
func TestBadConditions(t *testing.T) {
	s, _ := open(t, sim.NewMemFS(1))
	for name, c := range map[string]sequencer.Condition{
		"no check":       when(0, "a", 0),
		"unknown check":  when(5, "a", 0),
		"empty key":      when(sequencer.MustNotExist, "", 0),
		"too long key":   when(sequencer.MustNotExist, string(make([]byte, 1<<16)), 0),
		"future version": when(sequencer.UnmodifiedSince, "a", 1),
	} {
		if _, err := s.Submit(t.Context(), put("a", "1"), c); !errors.Is(err, sequencer.ErrInvalid) {
			t.Errorf("%s: submit = %v, want ErrInvalid", name, err)
		}
	}
	good := when(sequencer.MustNotExist, "a", 0)
	if _, err := s.Submit(t.Context(), record.Batch{}, good); !errors.Is(err, sequencer.ErrInvalid) {
		t.Errorf("conditions without writes: submit = %v, want ErrInvalid", err)
	}
	mustSubmit(t, s, put("a", "1"), good)
}

// Spec test 7: two clients that scan a range and insert into it both commit, which is
// the phantom; a condition on a guard key that every insert writes stops the second.
func TestGuardKeyStopsAPhantom(t *testing.T) {
	for _, guard := range []bool{false, true} {
		s, db := open(t, sim.NewMemFS(1))
		bookings := func() (n int) {
			snap := db.Snapshot()
			defer snap.Release()
			it, err := snap.Scan(t.Context(), 1, 1, []byte("room:7:b"), []byte("room:7:c"), snap.LSN())
			if err != nil {
				t.Fatal(err)
			}
			for it.Next() {
				n++
			}
			if it.Err() != nil {
				t.Fatal(it.Err())
			}
			return n
		}
		read := mustSubmit(t, s, put("room:7:b1", "x"))
		if bookings() != 1 {
			t.Fatal("want one booking at the start")
		}
		// Both clients saw one booking at the LSN read, and the limit is 2.
		for _, key := range []string{"room:7:b2", "room:7:b3"} {
			b, conds := put(key, "x"), []sequencer.Condition(nil)
			if guard {
				b.Ops = append(b.Ops, put("room:7:guard", "x").Ops...)
				conds = append(conds, when(sequencer.UnmodifiedSince, "room:7:guard", read))
			}
			var want error
			if guard && key == "room:7:b3" {
				want = sequencer.ErrAborted
			}
			if _, err := s.Submit(t.Context(), b, conds...); !errors.Is(err, want) {
				t.Errorf("guard %v: insert %s = %v, want %v", guard, key, err, want)
			}
		}
		if got, want := bookings(), map[bool]int{false: 3, true: 2}[guard]; got != want {
			t.Errorf("guard %v: %d bookings, want %d", guard, got, want)
		}
	}
}

// Spec test 8: clients that add 1 to a counter, and retry when aborted, lose nothing. Each one
// saves only over the version that it read.
func TestCounterLosesNoUpdate(t *testing.T) {
	const clients, adds = 8, 25
	s, db := open(t, sim.NewMemFS(1))
	add := func() error {
		snap := db.Snapshot()
		defer snap.Release()
		value, version, err := snap.Get(t.Context(), 1, 1, []byte("n"), snap.LSN())
		if err != nil {
			return err
		}
		n, cond := 0, when(sequencer.MustNotExist, "n", 0)
		if version != 0 {
			if n, err = strconv.Atoi(string(value)); err != nil {
				return err
			}
			cond = when(sequencer.ExpectedVersion, "n", version)
		}
		_, err = s.Submit(t.Context(), put("n", strconv.Itoa(n+1)), cond)
		return err
	}
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for done := 0; done < adds; {
				switch err := add(); {
				case err == nil:
					done++
				case !errors.Is(err, sequencer.ErrAborted):
					t.Errorf("add: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	wantGet(t, db, "n", db.Snapshot().LSN(), fmt.Sprint(clients*adds))
}

// Spec C6: if the state cannot be read, nothing is written and the sequencer stops. The
// catalog is part of the state.
func TestFailedLookupStopsTheSequencer(t *testing.T) {
	for name, key := range map[string][]byte{
		"condition": keys.AppendPrimary(nil, 1, 1, []byte("a"), 0),
		"store":     keys.AppendPrimary(nil, 0, 1, entry(1), 0),
	} {
		t.Run(name, func(t *testing.T) {
			tree, err := withStores(t).Apply([]engine.Mutation{{Key: key, Value: []byte{0x02}}})
			if err != nil {
				t.Fatal(err)
			}
			db := mvcc.New(tree)
			s, err := sequencer.Open(sim.NewMemFS(1), sim.NewSeededRand(1), time.Now, wal.MaxSegmentLen, keep, db)
			if err != nil {
				t.Fatal(err)
			}
			var conds []sequencer.Condition
			if name == "condition" {
				conds = append(conds, when(sequencer.MustNotExist, "a", 0))
			}
			for range 2 {
				if _, err = s.Submit(t.Context(), put("b", "1"), conds...); !errors.Is(err, sequencer.ErrStopped) {
					t.Errorf("submit = %v, want ErrStopped", err)
				}
			}
			if got := db.Snapshot().LSN(); got != 0 {
				t.Errorf("published LSN %d, want 0", got)
			}
			if err := s.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
	}
}

// GC spec test 7 (GC13): after GC removed a delete, UnmodifiedSince from before it must not
// pass. Only that batch is refused, and the other checks still give the right answer,
// also for a live version from before the horizon (known issue 15).
func TestConditionsBelowTheHorizon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		mustSubmit(t, s, put("live", "1")) // LSN 1
		mustSubmit(t, s, put("k", "2"))    // LSN 2
		mustSubmit(t, s, del("k"))         // LSN 3
		after(t, db, 11*time.Minute, 4, 3)
		wantEntries(t, db, 1) // nothing of k is left

		for _, tc := range []struct {
			cond sequencer.Condition
			want error
		}{
			{when(sequencer.UnmodifiedSince, "k", 1), mvcc.ErrTooOld},
			{when(sequencer.UnmodifiedSince, "k", 2), mvcc.ErrTooOld},
			{when(sequencer.UnmodifiedSince, "k", 3), nil},
			{when(sequencer.ExpectedVersion, "k", 2), sequencer.ErrAborted},
			{when(sequencer.ExpectedVersion, "live", 1), nil},
			{when(sequencer.MustNotExist, "k", 0), nil},
			{when(sequencer.MustExist, "k", 0), sequencer.ErrAborted},
			{when(sequencer.MustExist, "live", 0), nil},
		} {
			_, err := s.Submit(t.Context(), put("other", "v"), tc.cond)
			if !errors.Is(err, tc.want) {
				t.Errorf("%+v: submit = %v, want %v", tc.cond, err, tc.want)
			}
		}
	})
}

// GC spec GC13: the horizon that counts is the one at the commit, not at the Submit.
func TestHorizonMovesWhileABatchWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := sim.NewMemFS(1)
		s, db := open(t, mem)
		mustSubmit(t, s, put("k", "1"))
		mustSubmit(t, s, del("k"))
		time.Sleep(11 * time.Second) // the tick at 10 s saw LSN 2
		slow := true
		mem.SetFaults(func(op sim.Op, _ int) (int, error) {
			if op == sim.OpSync && slow {
				slow = false
				time.Sleep(11 * time.Minute)
			}
			return 0, nil
		})
		var clients sync.WaitGroup
		submit := func(b record.Batch, want error, conds ...sequencer.Condition) {
			clients.Go(func() {
				if _, err := s.Submit(t.Context(), b, conds...); !errors.Is(err, want) {
					t.Errorf("submit = %v, want %v", err, want)
				}
			})
			synctest.Wait()
		}
		submit(put("first", "v"), nil) // LSN 3, in its Sync
		submit(put("k", "lost update"), mvcc.ErrTooOld, when(sequencer.UnmodifiedSince, "k", 1))
		submit(put("same group", "v"), nil)
		clients.Wait()
		after(t, db, 0, 5, 2) // SetHorizon is LSN 4
		wantGet(t, db, "k", 5, "")
		wantGet(t, db, "same group", 5, "v")
	})
}
