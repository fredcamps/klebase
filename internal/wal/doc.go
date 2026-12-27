// Package wal is the write-ahead log: segments of checksummed frames, one frame
// per group of batches, with consecutive LSNs. Recovery truncates only a torn
// tail; a bad frame followed by a valid one, an LSN gap or a CRC-valid frame
// that fails to decode is wal.ErrCorrupt. A failed write or sync poisons the
// log. It imports record and internal/sim.
package wal
