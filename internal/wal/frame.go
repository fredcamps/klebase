package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/fredcamps/klebase/internal/record"
)

// frameHeaderLen is the frame prefix: len u32 and crc u32.
const frameHeaderLen = 8

// ErrCorrupt matches every error recovery returns for corruption: bytes that were
// written intact but are not a valid log. It also matches a wrapped
// record.ErrCorrupt.
var ErrCorrupt = errors.New("wal: corrupt log")

// castagnoli is the CRC-32C table; hardware-accelerated on amd64 and arm64.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// frameCRC returns crc32c(segID ‖ len ‖ body) without allocating.
func frameCRC(segID uint64, body []byte) uint32 {
	return crc32.Update(prefixCRC(segID, uint32(len(body))), castagnoli, body)
}

// prefixCRC returns crc32c(segID ‖ n), the part of a frame's CRC before the body.
func prefixCRC(segID uint64, n uint32) uint32 {
	var prefix [12]byte
	binary.BigEndian.PutUint64(prefix[:8], segID)
	binary.BigEndian.PutUint32(prefix[8:], n)
	return crc32.Update(0, castagnoli, prefix[:])
}

// appendFrame appends the frame [len | crc | body] of body to dst, CRC'd with the
// segment's id (spec F2). Callers keep body within record.MaxBodyLen.
func appendFrame(dst []byte, segID uint64, body []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(body)))
	dst = binary.BigEndian.AppendUint32(dst, frameCRC(segID, body))
	return append(dst, body...)
}

// readFrame reads the frame at buf[off:]. It returns the body, a sub-slice of buf,
// and the offset after the frame, or ok = false for a bad frame: a prefix cut
// short (F4), len over record.MaxBodyLen or past the end (F1), or a CRC mismatch
// (F2). It checks len before touching the body and never allocates.
func readFrame(buf []byte, off int, segID uint64) (body []byte, next int, ok bool) {
	if off < 0 || len(buf)-off < frameHeaderLen {
		return nil, 0, false
	}
	n := binary.BigEndian.Uint32(buf[off:])
	if n > record.MaxBodyLen || int(n) > len(buf)-off-frameHeaderLen {
		return nil, 0, false
	}
	start := off + frameHeaderLen
	body = buf[start : start+int(n) : start+int(n)]
	if frameCRC(segID, body) != binary.BigEndian.Uint32(buf[off+4:]) {
		return nil, 0, false
	}
	return body, start + int(n), true
}

// decodeFrame decodes the body of a CRC-valid frame. A body whose fmt is not its
// segment's, or that record.DecodeGroup rejects, is ErrCorrupt: it was written
// intact, so it is never a torn tail (F3, F5).
func decodeFrame(body []byte, segFmt uint8) (record.Group, error) {
	if len(body) > 0 && body[0] != segFmt {
		return record.Group{}, fmt.Errorf("wal: frame fmt %d, segment fmt %d: %w",
			body[0], segFmt, ErrCorrupt)
	}
	g, err := record.DecodeGroup(body)
	if err != nil {
		return record.Group{}, fmt.Errorf("wal: %w: %w", ErrCorrupt, err)
	}
	return g, nil
}
