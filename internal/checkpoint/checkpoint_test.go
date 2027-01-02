package checkpoint

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/keys"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// apply commits n batches to db. They write a few keys of two stores again and again:
// values, empty values and deletes.
func apply(t *testing.T, db *mvcc.DB, n int) {
	t.Helper()
	for range n {
		lsn := db.Snapshot().LSN() + 1
		op := record.Op{Type: record.OpPut, DBID: 1, StoreID: uint32(1 + lsn%2), Key: []byte{byte(lsn % 7)}}
		switch lsn % 5 {
		case 0:
			op.Type = record.OpDelete
		case 1, 2, 3:
			op.Value = fmt.Append(nil, "value ", lsn)
		}
		g := record.Group{FirstLSN: lsn, CommitUnixMs: int64(lsn) * 300, Batches: []record.Batch{{Ops: []record.Op{op}}}}
		if err := db.Apply(g); err != nil {
			t.Fatal(err)
		}
	}
}

// newDB returns a database at LSN n.
func newDB(t *testing.T, n int) *mvcc.DB {
	t.Helper()
	db := mvcc.New(btree.Empty())
	apply(t, db, n)
	return db
}

// entries returns every version in s. Two snapshots with the same LSN, horizon, samples
// and entries give the same answer to every read.
func entries(t *testing.T, s *mvcc.Snapshot) (all []engine.Mutation) {
	t.Helper()
	it := s.Entries(t.Context())
	for it.Next() {
		all = append(all, engine.Mutation{Key: it.Key(), Value: it.Value()})
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	return all
}

// wantRead reads the checkpoint at the LSN of want and expects the same database.
func wantRead(t *testing.T, fsys sim.FS, want *mvcc.Snapshot) *mvcc.DB {
	t.Helper()
	db, err := Read(fsys, want.LSN(), btree.Empty())
	if err != nil {
		t.Fatal(err)
	}
	got := db.Snapshot()
	if got.LSN() != want.LSN() || got.GCHorizon() != want.GCHorizon() {
		t.Fatalf("LSN %d, horizon %d; want %d, %d", got.LSN(), got.GCHorizon(), want.LSN(), want.GCHorizon())
	}
	if !slices.Equal(got.Samples(), want.Samples()) {
		t.Fatalf("samples %v, want %v", got.Samples(), want.Samples())
	}
	if !reflect.DeepEqual(entries(t, got), entries(t, want)) {
		t.Fatalf("checkpoint at LSN %d holds other entries", want.LSN())
	}
	return db
}

// writeFile creates the checkpoint file at lsn with the bytes b.
func writeFile(t *testing.T, fsys sim.FS, lsn uint64, b []byte) {
	t.Helper()
	f, err := fsys.Create(fileName(lsn))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// encoded returns the file of a small database at LSN 8.
func encoded(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := encode(t.Context(), &b, newDB(t, 8).Snapshot()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// wantCorrupt expects that a file with the bytes b at lsn is refused.
func wantCorrupt(t *testing.T, lsn uint64, b []byte) {
	t.Helper()
	fsys := sim.NewMemFS(1)
	writeFile(t, fsys, lsn, b)
	if db, err := Read(fsys, lsn, btree.Empty()); !errors.Is(err, ErrCorrupt) || db != nil {
		t.Errorf("read = %v, %v; want no database, ErrCorrupt", db, err)
	}
}

// Spec test 1, on both file systems: every version comes back, and the next group
// commits. The large database needs more than one buffer.
func TestWriteThenRead(t *testing.T) {
	osfs, err := sim.NewOSFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, fsys := range map[string]sim.FS{"MemFS": sim.NewMemFS(1), "OSFS": osfs} {
		for _, n := range []int{1, 100, 5000} {
			t.Run(fmt.Sprintf("%s, LSN %d", name, n), func(t *testing.T) {
				s := newDB(t, n).Snapshot()
				horizon := uint64(n / 2)
				samples := slices.DeleteFunc(s.Samples(), func(s mvcc.Sample) bool { return s.LSN < horizon })
				old, err := mvcc.Restore(btree.Empty(), horizon, samples, s.Entries(t.Context()))
				if err != nil {
					t.Fatal(err)
				}
				if err := Write(t.Context(), fsys, old.Snapshot()); err != nil {
					t.Fatal(err)
				}
				apply(t, wantRead(t, fsys, old.Snapshot()), 1)
			})
		}
	}
}

// Spec test 2 (K3): a group that commits during a Write is not in the file.
func TestCommitDuringWrite(t *testing.T) {
	fsys := sim.NewMemFS(1)
	db := newDB(t, 5000)
	s := db.Snapshot()
	commits := 0
	fsys.SetFaults(func(op sim.Op, _ int) (int, error) {
		if op == sim.OpWrite {
			apply(t, db, 1)
			commits++
		}
		return 0, nil
	})
	if err := Write(t.Context(), fsys, s); err != nil {
		t.Fatal(err)
	}
	if commits < 2 {
		t.Errorf("%d commits during the Write, want more than one", commits)
	}
	wantRead(t, fsys, s)
}

// Spec test 3 (K5, K7): a flipped bit, a cut file, extra bytes, and a good file under
// the name of another LSN are all ErrCorrupt.
func TestDamagedFile(t *testing.T) {
	good := encoded(t)
	for bit := range len(good) * 8 {
		b := bytes.Clone(good)
		b[bit/8] ^= 1 << (bit % 8)
		if wantCorrupt(t, 8, b); t.Failed() {
			t.Fatalf("bit %d of %d", bit, len(good)*8)
		}
	}
	for n := range len(good) {
		if wantCorrupt(t, 8, good[:n]); t.Failed() {
			t.Fatalf("cut to %d of %d bytes", n, len(good))
		}
	}
	wantCorrupt(t, 8, append(bytes.Clone(good), 0))
	wantCorrupt(t, 9, good)
}

// Clock spec test 4 (I6): the exact bytes of a small file.
func TestGoldenFile(t *testing.T) {
	db := mvcc.New(btree.Empty())
	for lsn, op := range []record.Op{
		{Type: record.OpPut, DBID: 1, StoreID: 2, Key: []byte("k"), Value: []byte("v")},
		{Type: record.OpSetHorizon, Horizon: 1},
	} {
		g := record.Group{FirstLSN: uint64(lsn + 1), CommitUnixMs: int64(lsn+5) * 1000}
		g.Batches = []record.Batch{{Ops: []record.Op{op}}}
		if err := db.Apply(g); err != nil {
			t.Fatal(err)
		}
	}
	var got bytes.Buffer
	if err := encode(t.Context(), &got, db.Snapshot()); err != nil {
		t.Fatal(err)
	}
	const want = "4b4c4350" + "02" + "0000000000000001" + // magic, format, horizon 1
		"00000002" + // two samples
		"0000000000000001" + "0000000000000005" + // LSN 1, second 5
		"0000000000000002" + "0000000000000006" + // LSN 2, second 6
		"00000014" + "00000002" + // a key of 20 bytes, a value of 2
		"00000001" + "00000002" + "01" + "6b0001" + "fffffffffffffffe" + "0176" +
		"00000000" // the end mark
	b := got.Bytes()
	if body := hex.EncodeToString(b[:len(b)-4]); body != want {
		t.Errorf("file\n got %s\nwant %s", body, want)
	}
	if sum := binary.BigEndian.Uint32(b[len(b)-4:]); sum != crc32.Checksum(b[:len(b)-4], castagnoli) {
		t.Errorf("crc %#x", sum)
	}
}

// rawFile returns a file with a good crc, and one sample at LSN 8: the header, then the raw
// body.
func rawFile(magic uint32, format byte, body ...byte) []byte {
	return rawSamples(magic, format, 1, []uint64{8, 5}, body...)
}

// rawSamples is rawFile with horizon 3, a sample count, and the numbers of the samples.
func rawSamples(magic uint32, format byte, count uint32, numbers []uint64, body ...byte) []byte {
	b := append(binary.BigEndian.AppendUint32(nil, magic), format)
	b = binary.BigEndian.AppendUint64(b, 3)
	b = binary.BigEndian.AppendUint32(b, count)
	for _, n := range numbers {
		b = binary.BigEndian.AppendUint64(b, n)
	}
	b = append(b, body...)
	return binary.BigEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))
}

// Spec tests 4 and 5 (K5, K6): with a good crc, a wrong magic, format, length or entry is
// still ErrCorrupt, and a length of 4 GiB does not reserve that memory.
func TestWrongContent(t *testing.T) {
	end := []byte{0, 0, 0, 0}
	entry := func(lsn uint64, value byte) []byte {
		key := keys.AppendPrimary(nil, 1, 1, []byte("k"), lsn)
		b := binary.BigEndian.AppendUint32(nil, uint32(len(key)))
		return append(append(binary.BigEndian.AppendUint32(b, 1), key...), value)
	}
	fsys := sim.NewMemFS(1)
	writeFile(t, fsys, 8, rawFile(magic, format, append(entry(8, 0), end...)...))
	if _, err := Read(fsys, 8, btree.Empty()); err != nil {
		t.Fatalf("a good file: %v", err)
	}

	huge := []byte{0xFF, 0xFF, 0xFF, 0xFF}
	for name, b := range map[string][]byte{
		"magic":           rawFile(magic+1, format, end...),
		"format":          rawFile(magic, format+1, end...),
		"format 1":        rawFile(magic, 1, end...),
		"no samples":      rawSamples(magic, format, 0, nil, end...),
		"sample order":    rawSamples(magic, format, 2, []uint64{9, 4, 8, 5}, end...),
		"second order":    rawSamples(magic, format, 2, []uint64{7, 5, 8, 5}, end...),
		"below horizon":   rawSamples(magic, format, 2, []uint64{2, 4, 8, 5}, end...),
		"other LSN":       rawSamples(magic, format, 1, []uint64{7, 5}, end...),
		"huge count":      rawSamples(magic, format, 1<<32-1, []uint64{8, 5}, end...),
		"no end mark":     rawFile(magic, format, entry(8, 0)...),
		"LSN too high":    rawFile(magic, format, append(entry(9, 0), end...)...),
		"unknown tag":     rawFile(magic, format, append(entry(8, 2), end...)...),
		"repeated key":    rawFile(magic, format, slices.Concat(entry(8, 0), entry(8, 0), end)...),
		"huge key length": rawFile(magic, format, slices.Concat(huge, end, end)...),
		"huge value":      rawFile(magic, format, slices.Concat([]byte{0, 0, 0, 1}, huge, end)...),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			wantCorrupt(t, 8, b)
			runtime.ReadMemStats(&after)
			if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
				t.Errorf("read reserved %d bytes", got)
			}
		})
	}
}

// stepFS records every step that changes the disk, and fails step number failAt. If dead is
// set, it fails every later step too, as if the process had stopped there.
type stepFS struct {
	sim.FS
	steps  []string
	failAt int // from 1; 0: never
	dead   bool
}

func (s *stepFS) step(name string) error {
	s.steps = append(s.steps, name)
	if n := len(s.steps); n == s.failAt || s.dead && s.failAt > 0 && n > s.failAt {
		return sim.ErrInjected
	}
	return nil
}

func (s *stepFS) Create(name string) (sim.File, error) {
	if err := s.step("create"); err != nil {
		return nil, err
	}
	f, err := s.FS.Create(name)
	return &stepFile{File: f, fs: s}, err
}

func (s *stepFS) Remove(name string) error {
	return then(s.step("remove"), func() error { return s.FS.Remove(name) })
}

func (s *stepFS) Rename(from, to string) error {
	return then(s.step("rename"), func() error { return s.FS.Rename(from, to) })
}

func (s *stepFS) SyncDir() error { return then(s.step("syncdir"), s.FS.SyncDir) }

type stepFile struct {
	sim.File
	fs *stepFS
}

func (f *stepFile) Write(p []byte) (int, error) {
	if err := f.fs.step("write"); err != nil {
		return 0, err
	}
	return f.File.Write(p)
}

func (f *stepFile) Sync() error { return then(f.fs.step("sync"), f.File.Sync) }

func (f *stepFile) Close() error { return errors.Join(f.fs.step("close"), f.File.Close()) }

// then returns err, or the result of next if err is nil.
func then(err error, next func() error) error {
	if err != nil {
		return err
	}
	return next()
}

// Spec test 6 (K1, K2): Write does its steps in order. When one fails, the error is
// returned, the older checkpoint still reads, and the next Write works.
func TestFailedWrite(t *testing.T) {
	db := newDB(t, 10)
	first := db.Snapshot()
	apply(t, db, 10)
	second := db.Snapshot()
	want := []string{"remove", "create", "write", "sync", "close", "rename", "syncdir"}
	for failAt := range len(want) + 1 {
		mem := sim.NewMemFS(1)
		if err := Write(t.Context(), mem, first); err != nil {
			t.Fatal(err)
		}
		fsys := &stepFS{FS: mem, failAt: failAt}
		err := Write(t.Context(), fsys, second)
		if failAt == 0 {
			if err != nil || !slices.Equal(fsys.steps, want) {
				t.Fatalf("steps %v, %v; want %v", fsys.steps, err, want)
			}
			continue
		}
		if !errors.Is(err, sim.ErrInjected) || slices.Contains(fsys.steps[failAt:], "rename") {
			t.Errorf("failed %s: %v, steps %v; want ErrInjected and no rename", want[failAt-1], err, fsys.steps)
		}
		wantRead(t, mem, first)
		if names, err := mem.List(); err != nil || slices.Contains(names, tmpName) {
			t.Errorf("files after a failed %s: %v, %v; want no temporary file", want[failAt-1], names, err)
		}
		if err := Write(t.Context(), mem, second); err != nil {
			t.Errorf("write after a failed %s: %v", want[failAt-1], err)
		}
		wantRead(t, mem, second)
	}
}

// Spec test 6 (K3): a cancelled context stops a Write, which leaves no checkpoint.
func TestCancelledWrite(t *testing.T) {
	fsys := sim.NewMemFS(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Write(ctx, fsys, newDB(t, 5).Snapshot()); !errors.Is(err, context.Canceled) {
		t.Errorf("write = %v, want context.Canceled", err)
	}
	if lsns, err := List(fsys); err != nil || len(lsns) != 0 {
		t.Errorf("list = %v, %v; want none", lsns, err)
	}
}

// failedRead is a file system whose files cannot be read.
type failedRead struct{ sim.FS }

type failedFile struct{ sim.File }

func (f failedRead) Open(name string) (sim.File, error) {
	file, err := f.FS.Open(name)
	return failedFile{file}, err
}

func (failedFile) ReadAt([]byte, int64) (int, error) { return 0, io.ErrNoProgress }

// A read that fails is not ErrCorrupt: the file may be good.
func TestReadErrors(t *testing.T) {
	fsys := sim.NewMemFS(1)
	writeFile(t, fsys, 8, encoded(t))
	_, err := Read(failedRead{fsys}, 8, btree.Empty())
	if !errors.Is(err, io.ErrNoProgress) || errors.Is(err, ErrCorrupt) {
		t.Errorf("failed read = %v, want the error of the file", err)
	}
}

// Spec test 7 (K8): List returns the newest LSN first and ignores every other name.
func TestList(t *testing.T) {
	fsys := sim.NewMemFS(1)
	for _, name := range []string{
		fileName(9), fileName(300), fileName(10), tmpName, "00000001-0000000000000001.wal",
		"9.ckpt", "00000000000000AB.ckpt", "+000000000000001.ckpt", "0000000000000001", ".ckpt",
	} {
		if _, err := fsys.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := List(fsys); err != nil || !slices.Equal(got, []uint64{300, 10, 9}) {
		t.Errorf("list = %v, %v; want [300 10 9]", got, err)
	}
}

// Retention spec test 1 (T2): RemoveBefore removes exactly the checkpoints below the LSN,
// and returns the error of a failed Remove.
func TestRemoveBefore(t *testing.T) {
	all := []uint64{300, 10, 9}
	for lsn, keep := range map[uint64]int{0: 3, 9: 3, 10: 2, 11: 1, 300: 1, 301: 0} {
		fsys := sim.NewMemFS(1)
		for _, old := range all {
			writeFile(t, fsys, old, nil)
		}
		if err := RemoveBefore(fsys, lsn); err != nil {
			t.Fatal(err)
		}
		if got, err := List(fsys); err != nil || !slices.Equal(got, all[:keep]) {
			t.Errorf("before LSN %d: %v, %v; want %v", lsn, got, err, all[:keep])
		}
	}
	fsys := sim.NewMemFS(1)
	writeFile(t, fsys, 9, nil)
	if err := RemoveBefore(&stepFS{FS: fsys, failAt: 1}, 10); !errors.Is(err, sim.ErrInjected) {
		t.Errorf("err = %v, want ErrInjected", err)
	}
}
