package wal

import (
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

const firstSegment = "00000001-0000000000000001.wal"

// groupAt builds a group at lsn with one Put per batch.
func groupAt(lsn uint64, batches int) record.Group {
	g := record.Group{FirstLSN: lsn, CommitUnixMs: int64(lsn) * 10}
	for i := range batches {
		key := []byte{'k', byte('0' + i)}
		g.Batches = append(g.Batches, record.Batch{Ops: []record.Op{
			{Type: record.OpPut, DBID: 1, StoreID: 2, Key: key, Value: []byte("v")},
		}})
	}
	return g
}

// open opens the log in fs and returns it with the groups it replayed.
func open(t *testing.T, fs sim.FS) (*Log, []record.Group) {
	t.Helper()
	var replayed []record.Group
	l, err := Open(fs, sim.NewSeededRand(1), MaxSegmentLen, 0, func(g record.Group) error {
		replayed = append(replayed, g)
		return nil
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return l, replayed
}

// appendOK appends g and fails the test on an error.
func appendOK(t *testing.T, l *Log, g record.Group) {
	t.Helper()
	if err := l.Append(g); err != nil {
		t.Fatalf("append at lsn %d: %v", g.FirstLSN, err)
	}
}

// segmentSize returns the size of the first segment as reads see it.
func segmentSize(t *testing.T, fs sim.FS) int64 {
	t.Helper()
	f, err := fs.Open(firstSegment)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	size, err := f.Size()
	if err != nil {
		t.Fatalf("size: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return size
}

// Spec test 10 (H4, A1, A2, R9): an empty directory gets the first segment; groups
// appended before a clean Close are replayed in order on the next Open.
func TestAppendThenReopenReplaysInOrder(t *testing.T) {
	fs := sim.NewMemFS(1)
	l, replayed := open(t, fs)
	if len(replayed) != 0 {
		t.Fatalf("empty log replayed %d groups", len(replayed))
	}
	if names, err := fs.List(); err != nil || !slices.Equal(names, []string{firstSegment}) {
		t.Fatalf("list %v, %v; want [%s]", names, err, firstSegment)
	}
	if got := l.NextLSN(); got != 1 {
		t.Fatalf("NextLSN of an empty log = %d, want 1", got)
	}

	want := []record.Group{groupAt(1, 1), groupAt(2, 2), groupAt(4, 1)} // 2 batches: LSNs 2, 3
	for _, g := range want {
		appendOK(t, l, g)
	}
	if got := l.NextLSN(); got != 5 {
		t.Fatalf("NextLSN = %d, want 5", got)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	l, replayed = open(t, fs)
	if !reflect.DeepEqual(replayed, want) {
		t.Fatalf("replayed %+v\nwant %+v", replayed, want)
	}
	if got := l.NextLSN(); got != 5 {
		t.Fatalf("NextLSN after reopen = %d, want 5", got)
	}
	appendOK(t, l, groupAt(5, 1))
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// Spec R9: an error from replay is returned as is, and no log is returned.
func TestReplayErrorIsReturned(t *testing.T) {
	fs := sim.NewMemFS(1)
	l, _ := open(t, fs)
	appendOK(t, l, groupAt(1, 1))
	appendOK(t, l, groupAt(2, 1))
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	errStop := errors.New("stop")
	calls := 0
	l, err := Open(fs, sim.NewSeededRand(1), MaxSegmentLen, 0, func(record.Group) error {
		calls++
		return errStop
	})
	if !errors.Is(err, errStop) || l != nil || calls != 1 {
		t.Fatalf("err %v, log %v, calls %d; want errStop, nil, 1", err, l, calls)
	}
}

// lyingFS wraps a FS whose files, once lie is set, write one byte less than asked
// and report it with a nil error, breaking the io.Writer contract.
type lyingFS struct {
	sim.FS
	lie bool
}

func (l *lyingFS) Create(name string) (sim.File, error) { return l.wrap(l.FS.Create(name)) }
func (l *lyingFS) Open(name string) (sim.File, error)   { return l.wrap(l.FS.Open(name)) }

func (l *lyingFS) wrap(f sim.File, err error) (sim.File, error) {
	if err != nil {
		return nil, err
	}
	return &lyingFile{File: f, fs: l}, nil
}

type lyingFile struct {
	sim.File
	fs *lyingFS
}

func (f *lyingFile) Write(p []byte) (int, error) {
	if !f.fs.lie || len(p) == 0 {
		return f.File.Write(p)
	}
	return f.File.Write(p[:len(p)-1])
}

// Spec test 11 (A3): a failed write, a short write, a short write reported with a
// nil error and a failed Sync each poison the log: that Append and every later one
// return ErrPoisoned, wrapping the first error.
func TestFailuresPoisonTheLog(t *testing.T) {
	shortWrite := func(op sim.Op, n int) (int, error) {
		if op == sim.OpWrite {
			return n / 2, sim.ErrInjected
		}
		return 0, nil
	}
	cases := map[string]struct {
		hook  sim.FaultHook
		cause error
	}{
		"failed write": {sim.FailNth(sim.OpWrite, 1), sim.ErrInjected},
		"short write":  {shortWrite, sim.ErrInjected},
		"failed sync":  {sim.FailNth(sim.OpSync, 1), sim.ErrInjected},
		"lying write":  {nil, io.ErrShortWrite},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			mem := sim.NewMemFS(1)
			lfs := &lyingFS{FS: mem}
			l, _ := open(t, lfs)
			appendOK(t, l, groupAt(1, 1))
			if c.hook != nil {
				mem.SetFaults(c.hook)
			} else {
				lfs.lie = true
			}

			for i, lsn := range []uint64{2, 3} { // the failing Append, then a later one
				err := l.Append(groupAt(lsn, 1))
				if !errors.Is(err, ErrPoisoned) || !errors.Is(err, c.cause) {
					t.Fatalf("append %d: err = %v, want ErrPoisoned wrapping %v", i, err, c.cause)
				}
				mem.SetFaults(nil)
				lfs.lie = false // later Appends fail because of the poison alone
			}
		})
	}
}

// Spec test 12 (A1, A5): a wrong FirstLSN, an invalid group and an oversized group
// are rejected before any write, and the log stays usable.
func TestRejectedGroupsWriteNothing(t *testing.T) {
	invalid := groupAt(2, 1)
	invalid.Batches[0].Ops[0].Key = nil
	oversized := groupAt(2, 1)
	oversized.Batches[0].Ops[0].Value = []byte(strings.Repeat("v", record.MaxBodyLen))

	cases := map[string]struct {
		g    record.Group
		want error
	}{
		"lsn behind":   {groupAt(1, 1), ErrBadLSN},
		"lsn ahead":    {groupAt(3, 1), ErrBadLSN},
		"empty key":    {invalid, record.ErrInvalidGroup},
		"over MaxBody": {oversized, record.ErrInvalidGroup},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fs := sim.NewMemFS(1)
			l, _ := open(t, fs)
			appendOK(t, l, groupAt(1, 1))
			before := segmentSize(t, fs)

			if err := l.Append(c.g); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if after := segmentSize(t, fs); after != before {
				t.Fatalf("segment grew from %d to %d bytes", before, after)
			}
			appendOK(t, l, groupAt(2, 1)) // not poisoned
		})
	}
}
