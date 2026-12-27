package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/pkg/sim"
)

// ErrPoisoned is returned by every Append after a write or Sync failed. It wraps
// the first such error. The failed group's outcome is unknown: after recovery it
// is present as one whole frame at its LSNs, or absent (spec A3).
var ErrPoisoned = errors.New("wal: log poisoned by a failed write or sync")

// ErrBadLSN is returned by Append for a group whose FirstLSN is not NextLSN.
var ErrBadLSN = errors.New("wal: group is not at the next LSN")

// Log is an open write-ahead log with one segment (M1). It is not safe for
// concurrent use: the sequencer is its only writer.
type Log struct {
	f      sim.File
	h      header
	next   uint64 // the LSN of the next batch
	body   []byte // reused encode buffers
	frame  []byte
	poison error // the first failed write or Sync, wrapped
}

// Open recovers the log in fs, Syncs it, then calls replay once per recovered group
// in LSN order (spec R1-R9). With no segment it creates the first one (H4). An
// error from replay is returned as is, and no Log is returned on any error.
//
// Until step 4b, a short or header-only segment, or more than one segment, is
// ErrCorrupt.
func Open(fs sim.FS, rnd sim.Rand, replay func(record.Group) error) (*Log, error) {
	names, err := fs.List()
	if err != nil {
		return nil, fmt.Errorf("wal: list: %w", err)
	}
	var segments []string
	for _, name := range names {
		if strings.HasSuffix(name, ".wal") {
			segments = append(segments, name)
		}
	}
	switch len(segments) {
	case 0:
		f, h, err := createSegment(fs, rnd, 1, 1)
		if err != nil {
			return nil, err
		}
		return &Log{f: f, h: h, next: h.firstLSN}, nil
	case 1:
	default:
		return nil, fmt.Errorf("wal: %d segments, M1 allows 1: %w", len(segments), ErrCorrupt)
	}

	f, err := fs.Open(segments[0])
	if err != nil {
		return nil, fmt.Errorf("wal: open %s: %w", segments[0], err)
	}
	l, groups, err := recoverSegment(f)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("wal: %s: %w", segments[0], err), f.Close())
	}
	for _, g := range groups {
		if err := replay(g); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	return l, nil
}

// recoverSegment reads f whole, checks its header and frames, and Syncs it before
// returning, so nothing is replayed that is not durable (spec R8).
func recoverSegment(f sim.File) (*Log, []record.Group, error) {
	buf, err := readAll(f)
	if err != nil {
		return nil, nil, err
	}
	if len(buf) <= headerLen {
		return nil, nil, fmt.Errorf("%d bytes, header-only (until step 4): %w", len(buf), ErrCorrupt)
	}
	h, err := parseHeader(buf)
	if err != nil {
		return nil, nil, err
	}
	next := h.firstLSN
	var groups []record.Group
	for off := headerLen; off < len(buf); {
		body, end, ok := readFrame(buf, off, h.segID)
		if !ok {
			if p, found := validFrameAfter(buf, off+1, h); found {
				return nil, nil, fmt.Errorf("valid frame at offset %d after a bad frame at %d: %w",
					p, off, ErrCorrupt)
			}
			if err := f.Truncate(int64(off)); err != nil { // a torn tail (R5)
				return nil, nil, fmt.Errorf("truncate torn tail at %d: %w", off, err)
			}
			break
		}
		g, err := decodeFrame(body, h.fmt)
		if err != nil {
			return nil, nil, fmt.Errorf("frame at offset %d: %w", off, err)
		}
		if g.FirstLSN != next {
			return nil, nil, fmt.Errorf("frame at offset %d has lsn %d, want %d: %w",
				off, g.FirstLSN, next, ErrCorrupt)
		}
		next += uint64(len(g.Batches))
		groups = append(groups, g)
		off = end
	}
	if err := f.Sync(); err != nil {
		return nil, nil, fmt.Errorf("sync: %w", err)
	}
	return &Log{f: f, h: h, next: next}, groups, nil
}

// validFrameAfter is the resync scan (spec R5): it looks for a valid frame at any
// offset from start on. An offset is a candidate only if its len fits in the
// limit and in the bytes left and, unless len = 0, the byte after the prefix is
// the segment's fmt; only candidates get a CRC check. The segment_id in the CRC
// means bytes from another segment never pass.
func validFrameAfter(buf []byte, start int, h header) (int, bool) {
	for p := start; len(buf)-p >= frameHeaderLen; p++ {
		n := binary.BigEndian.Uint32(buf[p:])
		if n > record.MaxBodyLen || int(n) > len(buf)-p-frameHeaderLen {
			continue
		}
		if n > 0 && buf[p+frameHeaderLen] != h.fmt {
			continue
		}
		if _, _, ok := readFrame(buf, p, h.segID); ok {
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
	if n, err := f.ReadAt(buf, 0); err != nil && !(errors.Is(err, io.EOF) && n == len(buf)) {
		return nil, fmt.Errorf("read: %w", err)
	}
	return buf, nil
}

// NextLSN returns the LSN the next appended group must start at.
func (l *Log) NextLSN() uint64 { return l.next }

// Append writes g as one frame with one Write and one Sync, and returns nil only
// once the frame is durable (spec A1, A2). A group not at NextLSN is ErrBadLSN and
// an invalid one record.ErrInvalidGroup; both write nothing. A failed write or Sync
// poisons the log (A3); M1 never retries a Sync (A4).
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
	l.frame = appendFrame(l.frame[:0], l.h.segID, body)

	err = writeFull(l.f, l.frame)
	if err == nil {
		err = l.f.Sync()
	}
	if err != nil {
		l.poison = fmt.Errorf("wal: append at lsn %d: %w", g.FirstLSN, err)
		return fmt.Errorf("%w: %w", ErrPoisoned, l.poison)
	}
	l.next += uint64(len(g.Batches))
	return nil
}

// Close closes the segment file.
func (l *Log) Close() error {
	return l.f.Close()
}
