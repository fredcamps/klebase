package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"strings"

	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sim"
)

const (
	// headerLen is the fixed segment header: magic, fmt, timeline, segment_id,
	// first_lsn and a CRC over the 25 bytes before it.
	headerLen = 4 + 1 + 4 + 8 + 8 + 4

	// magic is "KLBS" in ASCII.
	magic = 0x4B4C4253
)

// header is a segment header (spec H1).
type header struct {
	fmt      uint8
	timeline uint32
	segID    uint64
	firstLSN uint64
}

// appendHeader appends the 29 bytes of h to dst. It does not validate h, so tests
// can build invalid headers with valid CRCs.
func appendHeader(dst []byte, h header) []byte {
	start := len(dst)
	dst = binary.BigEndian.AppendUint32(dst, magic)
	dst = append(dst, h.fmt)
	dst = binary.BigEndian.AppendUint32(dst, h.timeline)
	dst = binary.BigEndian.AppendUint64(dst, h.segID)
	dst = binary.BigEndian.AppendUint64(dst, h.firstLSN)
	return binary.BigEndian.AppendUint32(dst, crc32.Checksum(dst[start:], castagnoli))
}

// parseHeader parses and validates a header (spec H1): its CRC, magic, fmt,
// timeline ≥ 1 and first_lsn ≥ 1. Any failure is ErrCorrupt.
func parseHeader(b []byte) (header, error) {
	if len(b) < headerLen {
		return header{}, fmt.Errorf("wal: header of %d bytes, want %d: %w", len(b), headerLen, ErrCorrupt)
	}
	be := binary.BigEndian
	if got, want := be.Uint32(b[25:]), crc32.Checksum(b[:25], castagnoli); got != want {
		return header{}, fmt.Errorf("wal: header crc %#x, want %#x: %w", got, want, ErrCorrupt)
	}
	h := header{fmt: b[4], timeline: be.Uint32(b[5:]), segID: be.Uint64(b[9:]), firstLSN: be.Uint64(b[17:])}
	switch {
	case be.Uint32(b) != magic:
		return header{}, fmt.Errorf("wal: header magic %#x: %w", be.Uint32(b), ErrCorrupt)
	case h.fmt != record.Fmt:
		return header{}, fmt.Errorf("wal: header fmt %d, want %d: %w", h.fmt, record.Fmt, ErrCorrupt)
	case h.timeline == 0:
		return header{}, fmt.Errorf("wal: header timeline 0: %w", ErrCorrupt)
	case h.firstLSN == 0:
		return header{}, fmt.Errorf("wal: header first_lsn 0: %w", ErrCorrupt)
	}
	return h, nil
}

// segmentName is the file name of a segment: fixed-width lowercase hex, so sorting
// names sorts segments (spec W3).
func segmentName(timeline uint32, firstLSN uint64) string {
	return fmt.Sprintf("%08x-%016x.wal", timeline, firstLSN)
}

// parseSegmentName parses a name made by segmentName: exactly 8 and 16 lowercase
// hex digits, so each segment has one name and sorting names sorts segments (W3).
func parseSegmentName(name string) (timeline uint32, firstLSN uint64, ok bool) {
	if len(name) != len("00000000-0000000000000000.wal") || name[8] != '-' || name[25:] != ".wal" {
		return 0, 0, false
	}
	for i, c := range name[:25] {
		if i != 8 && !isLowerHex(c) {
			return 0, 0, false
		}
	}
	t, err1 := strconv.ParseUint(name[:8], 16, 32)
	l, err2 := strconv.ParseUint(name[9:25], 16, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return uint32(t), l, true
}

// segmentNames returns the names of the segments in fs, oldest first.
func segmentNames(fs sim.FS) ([]string, error) {
	all, err := fs.List()
	if err != nil {
		return nil, fmt.Errorf("wal: list: %w", err)
	}
	var segments []string
	for _, name := range all {
		if !strings.HasSuffix(name, ".wal") {
			continue
		}
		if _, _, ok := parseSegmentName(name); !ok {
			return nil, fmt.Errorf("wal: malformed segment name %q: %w", name, ErrCorrupt)
		}
		segments = append(segments, name)
	}
	return segments, nil
}

// Segments returns how many segments fs holds.
func Segments(fs sim.FS) (int, error) {
	segments, err := segmentNames(fs)
	return len(segments), err
}

// RemoveBefore removes, oldest first, each segment whose next one starts at or below lsn.
// So the first one that stays has a saved group, and the last one always stays (spec T3).
// The caller must SyncDir. It is safe while the log is in use.
func RemoveBefore(fs sim.FS, lsn uint64) error {
	segments, err := segmentNames(fs)
	if err != nil {
		return err
	}
	for i := 1; i < len(segments); i++ {
		if _, next, _ := parseSegmentName(segments[i]); next > lsn {
			break
		}
		if err := fs.Remove(segments[i-1]); err != nil {
			return fmt.Errorf("wal: remove old segment: %w", err)
		}
	}
	return nil
}

// isLowerHex reports whether c is 0-9 or a-f.
func isLowerHex(c rune) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' }

// drawSegmentID reads an 8-byte id from rnd, drawing again while a zero-length
// frame's CRC under that id is 0: then a zero-filled tail (len 0, crc 0) always
// fails its CRC (spec H2). Each draw collides with probability 2^-32.
func drawSegmentID(rnd sim.Rand) (uint64, error) {
	var b [8]byte
	for {
		if _, err := io.ReadFull(rnd, b[:]); err != nil {
			return 0, fmt.Errorf("wal: draw segment id: %w", err)
		}
		if id := binary.BigEndian.Uint64(b[:]); frameCRC(id, nil) != 0 {
			return id, nil
		}
	}
}

// createSegment creates a segment crash-safely (spec H3): Create, write the header,
// Sync the file, then SyncDir, so the name and the header are durable before any
// frame is appended. On an error it closes the file and returns nil; a header-only
// file left behind is removed by recovery (spec R6).
func createSegment(fs sim.FS, rnd sim.Rand, timeline uint32, firstLSN uint64) (sim.File, header, error) {
	id, err := drawSegmentID(rnd)
	if err != nil {
		return nil, header{}, err
	}
	h := header{fmt: record.Fmt, timeline: timeline, segID: id, firstLSN: firstLSN}
	name := segmentName(timeline, firstLSN)
	f, err := fs.Create(name)
	if err != nil {
		return nil, header{}, fmt.Errorf("wal: create %s: %w", name, err)
	}
	if err := writeAndSync(fs, f, appendHeader(nil, h)); err != nil {
		return nil, header{}, errors.Join(fmt.Errorf("wal: create %s: %w", name, err), f.Close())
	}
	return f, h, nil
}

// writeAndSync writes b in one Write, Syncs f, then Syncs the directory.
func writeAndSync(fs sim.FS, f sim.File, b []byte) error {
	if err := writeFull(f, b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	if err := fs.SyncDir(); err != nil {
		return fmt.Errorf("sync dir: %w", err)
	}
	return nil
}

// writeFull writes b in one Write; a short write is an error even when the File
// reports none (io.ErrShortWrite).
func writeFull(f sim.File, b []byte) error {
	n, err := f.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}
