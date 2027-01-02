package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

// ErrPoisoned is returned by every Append after a write or Sync failed. It wraps
// the first such error. The failed group's outcome is unknown: after recovery it
// is present as one whole frame at its LSNs, or absent (spec A3).
var ErrPoisoned = errors.New("wal: log poisoned by a failed write or sync")

// ErrBadLSN is returned by Append for a group whose FirstLSN is not NextLSN.
var ErrBadLSN = errors.New("wal: group is not at the next LSN")

// MaxSegmentLen is the most bytes a segment of a real database holds (spec G1).
const MaxSegmentLen = 64 << 20

// Log is an open write-ahead log. It appends to its last segment. It is not safe for
// concurrent use: the sequencer is its only writer.
type Log struct {
	fs     sim.FS
	rnd    sim.Rand
	limit  int64    // the most bytes of a segment
	f      sim.File // the last segment
	h      header   // its header
	size   int64    // its size
	next   uint64   // the LSN of the next batch
	body   []byte   // reused encode buffers
	frame  []byte
	poison error // the first failed write or Sync, wrapped
}

// Open recovers the log in fs and calls replay once per recovered group in LSN
// order, only with groups that are durable (spec R1-R9, G4-G7). Groups up to from may be
// missing: a checkpoint has them (T6). New segments hold at most limit bytes. With no
// segment, or an unfinished last one, it creates one (H4, R6). An error from replay is
// returned as is. On any error no Log is returned, and replay may have run for some
// groups: the caller must throw its state away.
func Open(fs sim.FS, rnd sim.Rand, limit int64, from uint64, replay func(record.Group) error) (*Log, error) {
	segments, err := segmentNames(fs)
	if err != nil {
		return nil, err
	}
	l := &Log{fs: fs, rnd: rnd, limit: limit, h: header{timeline: 1}, next: 1}
	for i, name := range segments {
		if err := l.openSegment(name, i == len(segments)-1, from, replay); err != nil {
			return nil, err
		}
	}
	if l.f == nil {
		if err := l.rotate(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// openSegment recovers one segment and replays it. The last one stays open as l.f,
// unless it was an unfinished creation: that one is removed.
func (l *Log) openSegment(name string, last bool, from uint64, replay func(record.Group) error) error {
	// Names sort by timeline first, so a lower timeline after a higher one fails here too.
	_, firstLSN, _ := parseSegmentName(name)
	hole := firstLSN > l.next
	if firstLSN < l.next || hole && firstLSN > from+1 {
		return fmt.Errorf("wal: %s does not start at lsn %d, checkpoint at %d: a segment is missing: %w",
			name, l.next, from, ErrCorrupt)
	}
	f, err := l.fs.Open(name)
	if err != nil {
		return fmt.Errorf("wal: open %s: %w", name, err)
	}
	groups, err := l.recoverSegment(f, name, last)
	switch {
	case last && !hole && errors.Is(err, errHeaderOnly):
		// An unfinished creation (R6): its header or directory entry may never have
		// been synced. Remove it durably.
		if err := errors.Join(f.Close(), l.fs.Remove(name), l.fs.SyncDir()); err != nil {
			return fmt.Errorf("wal: remove header-only %s: %w", name, err)
		}
		return nil
	case err != nil:
		return errors.Join(fmt.Errorf("wal: %s: %w", name, err), f.Close())
	}
	for _, g := range groups {
		if err := replay(g); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	if last {
		l.f = f
		return nil
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("wal: close %s: %w", name, err)
	}
	return nil
}

// rotate creates the next segment and makes it the last one. The old one needs no
// Sync: each of its frames already had one (spec G2).
func (l *Log) rotate() error {
	f, h, err := createSegment(l.fs, l.rnd, l.h.timeline, l.next)
	if err != nil {
		return err
	}
	old := l.f
	l.f, l.h, l.size = f, h, headerLen
	if old == nil {
		return nil
	}
	if err := old.Close(); err != nil {
		return fmt.Errorf("wal: close full segment: %w", err)
	}
	return nil
}

// errHeaderOnly marks a segment no longer than its header, possibly after a torn
// tail was truncated (R6). In an earlier segment it is corruption (G5).
var errHeaderOnly = fmt.Errorf("header-only segment: %w", ErrCorrupt)

// recoverSegment reads f whole and applies the recovery rules in order: header
// (R3), frames and the resync scan (R4, R5), the header-only rule (R6) and the name
// check (R7). Only the last segment may have a torn tail (G5); it also gets a Rewrite
// and a Sync (R8), so nothing is replayed that is not durable. On success l stands at
// the end of this segment.
func (l *Log) recoverSegment(f sim.File, name string, last bool) ([]record.Group, error) {
	buf, err := readAll(f)
	if err != nil {
		return nil, err
	}
	if len(buf) <= headerLen {
		return nil, errHeaderOnly
	}
	h, err := parseHeader(buf)
	if err != nil {
		return nil, err
	}
	next := h.firstLSN
	var groups []record.Group
	size := len(buf)
	for off := headerLen; off < len(buf); {
		body, end, ok := readFrame(buf, off, h.segID)
		if !ok && !last {
			return nil, fmt.Errorf("bad frame at offset %d, not in the last segment: %w", off, ErrCorrupt)
		}
		if !ok {
			if left := len(buf) - off; left > frameHeaderLen+record.MaxBodyLen {
				return nil, fmt.Errorf("%d bytes after a bad frame at %d, more than one torn frame: %w",
					left, off, ErrCorrupt)
			}
			if p, found := validFrameAfter(buf, off+1, h); found {
				return nil, fmt.Errorf("valid frame at offset %d after a bad frame at %d: %w",
					p, off, ErrCorrupt)
			}
			if err := f.Truncate(int64(off)); err != nil { // a torn tail (R5)
				return nil, fmt.Errorf("truncate torn tail at %d: %w", off, err)
			}
			size = off
			break
		}
		g, err := decodeFrame(body, h.fmt)
		if err != nil {
			return nil, fmt.Errorf("frame at offset %d: %w", off, err)
		}
		if g.FirstLSN != next {
			return nil, fmt.Errorf("frame at offset %d has lsn %d, want %d: %w",
				off, g.FirstLSN, next, ErrCorrupt)
		}
		next += uint64(len(g.Batches))
		groups = append(groups, g)
		off = end
	}
	if size <= headerLen {
		return nil, errHeaderOnly
	}
	if timeline, firstLSN, _ := parseSegmentName(name); timeline != h.timeline || firstLSN != h.firstLSN {
		return nil, fmt.Errorf("name says timeline %d first_lsn %d, header says %d %d: %w",
			timeline, firstLSN, h.timeline, h.firstLSN, ErrCorrupt)
	}
	if last {
		if err := f.Rewrite(); err != nil { // a Sync alone may skip bytes an earlier one lost
			return nil, fmt.Errorf("rewrite: %w", err)
		}
		if err := f.Sync(); err != nil {
			return nil, fmt.Errorf("sync: %w", err)
		}
	}
	l.h, l.size, l.next = h, int64(size), next
	return groups, nil
}

// validFrameAfter is the resync scan (spec R5): it looks for a valid frame at any
// offset from start on. An offset is a candidate only if its len fits in the
// limit and in the bytes left and, unless len = 0, the byte after the prefix is
// the segment's fmt; only candidates get a CRC check. The segment_id in the CRC
// means bytes from another segment pass only by chance (R11). Stored values can hold
// any number of candidates, so a check must not read the whole body.
func validFrameAfter(buf []byte, start int, h header) (int, bool) {
	partial := newPartialCRCs(buf)
	for p := start; len(buf)-p >= frameHeaderLen; p++ {
		n := binary.BigEndian.Uint32(buf[p:])
		if n > record.MaxBodyLen || int(n) > len(buf)-p-frameHeaderLen {
			continue
		}
		if n > 0 && buf[p+frameHeaderLen] != h.fmt {
			continue
		}
		body := p + frameHeaderLen
		crc := partial.update(prefixCRC(h.segID, n), body, body+int(n))
		if crc == binary.BigEndian.Uint32(buf[p+4:]) {
			return p, true
		}
	}
	return 0, false
}

// readAll reads the whole file with one ReadAt (spec W4).
func readAll(f sim.File) ([]byte, error) {
	size, err := f.Size()
	if err != nil {
		return nil, fmt.Errorf("size: %w", err)
	}
	buf := make([]byte, size)
	if n, err := f.ReadAt(buf, 0); err != nil && (!errors.Is(err, io.EOF) || n != len(buf)) {
		return nil, fmt.Errorf("read: %w", err)
	}
	return buf, nil
}

// NextLSN returns the LSN the next appended group must start at.
func (l *Log) NextLSN() uint64 { return l.next }

// Append writes g as one frame with one Write and one Sync, and returns nil only
// once the frame is durable (spec A1, A2). If the frame does not fit in the segment, it
// starts a new one first (G1). A group not at NextLSN is ErrBadLSN and
// an invalid one record.ErrInvalidGroup; both write nothing. A failed write, Sync or
// rotation poisons the log (A3, G3); a Sync is never retried (A4).
func (l *Log) Append(g record.Group) error {
	if l.poison != nil {
		return fmt.Errorf("%w: %w", ErrPoisoned, l.poison)
	}
	if g.FirstLSN != l.next {
		return fmt.Errorf("wal: group at lsn %d, next is %d: %w", g.FirstLSN, l.next, ErrBadLSN)
	}
	body, err := record.AppendGroup(l.body[:0], g)
	if err != nil {
		return fmt.Errorf("wal: %w", err)
	}
	l.body = body
	if err := l.write(body); err != nil {
		l.poison = fmt.Errorf("wal: append at lsn %d: %w", g.FirstLSN, err)
		return fmt.Errorf("%w: %w", ErrPoisoned, l.poison)
	}
	l.next += uint64(len(g.Batches))
	return nil
}

// write saves body as one frame, in a new segment if this one is full. A segment
// without frames never rotates: the next one would have the same name.
func (l *Log) write(body []byte) error {
	n := int64(frameHeaderLen + len(body))
	if l.size > headerLen && l.size+n > l.limit {
		if err := l.rotate(); err != nil {
			return err
		}
	}
	l.frame = appendFrame(l.frame[:0], l.h.segID, body)
	if err := writeFull(l.f, l.frame); err != nil {
		return err
	}
	l.size += n
	return l.f.Sync()
}

// Close closes the last segment.
func (l *Log) Close() error {
	return l.f.Close()
}
