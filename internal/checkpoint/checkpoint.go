package checkpoint

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/fredcamps/klebase/internal/engine"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/sim"
)

// ErrCorrupt means that a checkpoint file is damaged or incomplete.
var ErrCorrupt = errors.New("checkpoint: corrupt file")

const (
	magic     = 0x4B4C4350       // "KLCP" in ASCII
	format    = 2                // the version of the file format
	headerLen = 4 + 1 + 8 + 4    // magic, format, GC horizon and sample count
	sampleLen = 8 + 8            // LSN and second
	suffix    = ".ckpt"          // of a complete checkpoint
	tmpName   = "checkpoint.tmp" // of the one being written
	bufferLen = 64 << 10         // of reads and writes
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// fileName returns the name of the checkpoint at lsn. Sorted names are sorted by LSN.
func fileName(lsn uint64) string { return fmt.Sprintf("%016x%s", lsn, suffix) }

// Write saves snap as a checkpoint. After nil, it survives a power loss. After an error
// it does not count, whatever List says (spec K2, K9). Only one Write may run at a time;
// the database can change meanwhile.
func Write(ctx context.Context, fsys sim.FS, snap *mvcc.Snapshot) error {
	name := fileName(snap.LSN())
	if err := write(ctx, fsys, snap, name); err != nil {
		// The log may need the space of the unfinished file.
		return fmt.Errorf("checkpoint: write %s: %w", name, errors.Join(err, RemoveUnfinished(fsys)))
	}
	return nil
}

// RemoveUnfinished removes the file of a Write that did not finish, if there is one. It
// must not run during a Write.
func RemoveUnfinished(fsys sim.FS) error {
	if err := fsys.Remove(tmpName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("checkpoint: remove unfinished file: %w", err)
	}
	return nil
}

// write does the steps of spec K1, in order: the final name must never point to a file
// that is not saved.
func write(ctx context.Context, fsys sim.FS, snap *mvcc.Snapshot, name string) error {
	if err := RemoveUnfinished(fsys); err != nil {
		return err
	}
	f, err := fsys.Create(tmpName)
	if err != nil {
		return err
	}
	err = encode(ctx, f, snap)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := fsys.Rename(tmpName, name); err != nil {
		return err
	}
	return fsys.SyncDir()
}

// encode writes the whole file: header, clock samples, entries, end mark and crc.
func encode(ctx context.Context, f io.Writer, snap *mvcc.Snapshot) error {
	w := bufio.NewWriterSize(f, bufferLen)
	be := binary.BigEndian
	buf := be.AppendUint32(nil, magic)
	buf = append(buf, format)
	buf = be.AppendUint64(buf, snap.GCHorizon())
	samples := snap.Samples()
	buf = be.AppendUint32(buf, uint32(len(samples)))
	for _, s := range samples { // the last one has the LSN of the checkpoint
		buf = be.AppendUint64(buf, s.LSN)
		buf = be.AppendUint64(buf, uint64(s.Unix))
	}
	crc := uint32(0)
	entries := snap.Entries(ctx)
	for entries.Next() {
		key, value := entries.Key(), entries.Value()
		buf = be.AppendUint32(buf, uint32(len(key)))
		buf = be.AppendUint32(buf, uint32(len(value)))
		buf = append(append(buf, key...), value...)
		crc = crc32.Update(crc, castagnoli, buf)
		if _, err := w.Write(buf); err != nil {
			return err
		}
		buf = buf[:0]
	}
	if err := entries.Err(); err != nil {
		return err
	}
	buf = be.AppendUint32(buf, 0) // the end mark: no key is empty
	crc = crc32.Update(crc, castagnoli, buf)
	if _, err := w.Write(be.AppendUint32(buf, crc)); err != nil {
		return err
	}
	return w.Flush()
}

// List returns the LSNs of the checkpoints in fsys, newest first. It does not read them,
// so they can be damaged.
func List(fsys sim.FS) ([]uint64, error) {
	names, err := fsys.List()
	if err != nil {
		return nil, fmt.Errorf("checkpoint: list: %w", err)
	}
	var lsns []uint64
	for _, name := range names {
		digits, _ := strings.CutSuffix(name, suffix)
		if lsn, err := strconv.ParseUint(digits, 16, 64); err == nil && name == fileName(lsn) {
			lsns = append(lsns, lsn)
		}
	}
	slices.Reverse(lsns)
	return lsns, nil
}

// RemoveBefore removes the checkpoints below lsn, oldest first. The caller must SyncDir.
func RemoveBefore(fsys sim.FS, lsn uint64) error {
	lsns, err := List(fsys)
	if err != nil {
		return err
	}
	for _, old := range slices.Backward(lsns) {
		if old >= lsn {
			break
		}
		if err := fsys.Remove(fileName(old)); err != nil {
			return fmt.Errorf("checkpoint: remove old checkpoint: %w", err)
		}
	}
	return nil
}

// Read loads the checkpoint at lsn into empty. A damaged file is ErrCorrupt.
func Read(fsys sim.FS, lsn uint64, empty engine.Snapshot) (*mvcc.DB, error) {
	name := fileName(lsn)
	f, err := fsys.Open(name)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: read: %w", err)
	}
	db, err := decode(f, lsn, empty)
	if errors.Is(err, mvcc.ErrCorrupt) {
		err = fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("checkpoint: read %s: %w", name, err)
	}
	return db, nil
}

// decode reads the whole file. The crc comes last, so the database is not returned
// before it is checked (spec K7).
func decode(f sim.File, lsn uint64, empty engine.Snapshot) (*mvcc.DB, error) {
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	r := &reader{r: bufio.NewReaderSize(io.NewSectionReader(f, 0, size), bufferLen), left: size}
	be := binary.BigEndian
	h, err := r.read(headerLen)
	if err != nil {
		return nil, err
	}
	if be.Uint32(h) != magic || h[4] != format {
		return nil, fmt.Errorf("%w: header % x", ErrCorrupt, h)
	}
	b, err := r.read(int64(be.Uint32(h[13:])) * sampleLen)
	if err != nil {
		return nil, err
	}
	samples := make([]mvcc.Sample, 0, len(b)/sampleLen)
	for s := range slices.Chunk(b, sampleLen) {
		samples = append(samples, mvcc.Sample{LSN: be.Uint64(s), Unix: int64(be.Uint64(s[8:]))})
	}
	if len(samples) == 0 || samples[len(samples)-1].LSN != lsn {
		return nil, fmt.Errorf("%w: samples %v in the checkpoint at LSN %d", ErrCorrupt, samples, lsn)
	}
	db, err := mvcc.Restore(empty, be.Uint64(h[5:]), samples, r)
	if err != nil {
		return nil, err
	}
	want := r.crc
	sum, err := r.read(4)
	if err != nil {
		return nil, err
	}
	if got := be.Uint32(sum); got != want {
		return nil, fmt.Errorf("%w: crc %#x, want %#x", ErrCorrupt, got, want)
	}
	if r.left != 0 {
		return nil, fmt.Errorf("%w: %d bytes after the crc", ErrCorrupt, r.left)
	}
	return db, nil
}

// reader is an engine.Iterator over the entries of a file. It stops after the end mark.
type reader struct {
	r          io.Reader
	left       int64  // bytes not read yet
	crc        uint32 // of every byte read so far
	key, value []byte
	err        error
}

// read returns the next n bytes in new memory. It checks n first, because a damaged
// length can be very large.
func (r *reader) read(n int64) ([]byte, error) {
	if n > r.left {
		return nil, fmt.Errorf("%w: %d bytes expected, %d left", ErrCorrupt, n, r.left)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r.r, b); err != nil {
		return nil, err
	}
	r.left -= n
	r.crc = crc32.Update(r.crc, castagnoli, b)
	return b, nil
}

func (r *reader) Next() bool {
	var b []byte
	if b, r.err = r.read(4); r.err != nil {
		return false
	}
	keyLen := int64(binary.BigEndian.Uint32(b))
	if keyLen == 0 {
		return false
	}
	if b, r.err = r.read(4); r.err != nil {
		return false
	}
	if b, r.err = r.read(keyLen + int64(binary.BigEndian.Uint32(b))); r.err != nil {
		return false
	}
	r.key, r.value = b[:keyLen:keyLen], b[keyLen:]
	return true
}

func (r *reader) Key() []byte   { return r.key }
func (r *reader) Value() []byte { return r.value }
func (r *reader) Err() error    { return r.err }
