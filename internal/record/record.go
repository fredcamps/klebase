package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

// Format constants. They are part of the on-disk format, never settings.
const (
	// Fmt is the body format written in M1; 0 is never valid, so a zero-filled page
	// never decodes.
	Fmt = 1

	// MinBodyLen is the smallest valid body: one batch with one Delete of a 1-byte
	// key (19 header bytes, 2 for op_count, 12 for the op).
	MinBodyLen = headerLen + 2 + deleteFixedLen + 1

	// MaxBodyLen is max_frame_bytes: the largest body a frame may carry.
	MaxBodyLen = 8 << 20
)

// Field sizes of the layout in docs/specs/record.md.
const (
	headerLen      = 1 + 8 + 8 + 2 // fmt, first_lsn, commit_unix_ms, batch_count
	deleteFixedLen = 1 + 4 + 4 + 2 // type, db_id, store_id, key_len
	putFixedLen    = deleteFixedLen + 4
	horizonLen     = 1 + 4 + 4 + 8          // type, db_id, store_id, horizon
	removeLen      = 1 + 4 + 4              // type, db_id, store_id: the smallest op
	minBatchLen    = 2 + deleteFixedLen + 1 // op_count and a Delete; a RemoveStore is never alone
)

// ErrCorrupt matches every error DecodeGroup returns: the body was written intact
// (its CRC verified) but is not a valid group.
var ErrCorrupt = errors.New("record: corrupt body")

// ErrInvalidGroup matches every error AppendGroup returns: the group would not
// decode, so it must never be written.
var ErrInvalidGroup = errors.New("record: invalid group")

// OpType is the kind of an Op.
type OpType uint8

// The op types.
const (
	OpPut    OpType = 1
	OpDelete OpType = 2
	// OpSetHorizon moves the GC horizon: older LSNs can no longer be read. It is the only
	// op of its group, and has no key, value, database or store.
	OpSetHorizon OpType = 3
	// OpRemoveStore removes every version of every key of one store. It has no key, and is
	// never the only op of its batch, because the catalog changes with it.
	OpRemoveStore OpType = 4
)

// Op is one change to one key of one store.
type Op struct {
	Type    OpType
	DBID    uint32
	StoreID uint32
	Key     []byte // of a Put or a Delete: at least 1 byte, at most 65,535
	Value   []byte // Put only; nil for a Delete
	Horizon uint64 // SetHorizon only, at least 1
}

// Batch is a set of ops that commit together at one LSN.
type Batch struct {
	Ops []Op
}

// Group is one WAL frame: batches committed together, batch i at LSN FirstLSN + i.
type Group struct {
	FirstLSN     uint64
	CommitUnixMs int64
	Batches      []Batch
}

// AppendGroup appends the body of g to dst. If g is not valid it returns dst
// unchanged and an error matching ErrInvalidGroup: it rejects everything
// DecodeGroup would reject, so anything it writes decodes (spec E1, E2).
func AppendGroup(dst []byte, g Group) ([]byte, error) {
	size, err := bodyLen(g)
	if err != nil {
		return dst, err
	}
	be := binary.BigEndian
	dst = slices.Grow(dst, size)
	dst = append(dst, Fmt)
	dst = be.AppendUint64(dst, g.FirstLSN)
	dst = be.AppendUint64(dst, uint64(g.CommitUnixMs))
	dst = be.AppendUint16(dst, uint16(len(g.Batches)))
	for _, b := range g.Batches {
		dst = be.AppendUint16(dst, uint16(len(b.Ops)))
		for _, op := range b.Ops {
			dst = append(dst, byte(op.Type))
			dst = be.AppendUint32(dst, op.DBID)
			dst = be.AppendUint32(dst, op.StoreID)
			switch op.Type {
			case OpSetHorizon:
				dst = be.AppendUint64(dst, op.Horizon)
				continue
			case OpRemoveStore:
				continue
			}
			dst = be.AppendUint16(dst, uint16(len(op.Key)))
			dst = append(dst, op.Key...)
			if op.Type == OpPut {
				dst = be.AppendUint32(dst, uint32(len(op.Value)))
				dst = append(dst, op.Value...)
			}
		}
	}
	return dst, nil
}

// bodyLen validates g and returns the length of its body.
func bodyLen(g Group) (int, error) {
	switch {
	case g.FirstLSN == 0:
		return 0, invalid("first LSN is 0")
	case len(g.Batches) == 0 || len(g.Batches) > math.MaxUint16:
		return 0, invalid("%d batches, want 1 to %d", len(g.Batches), math.MaxUint16)
	case g.FirstLSN > math.MaxUint64-uint64(len(g.Batches)-1):
		return 0, invalid("the last batch's LSN overflows")
	}
	size := headerLen
	for i, b := range g.Batches {
		if len(b.Ops) == 0 || len(b.Ops) > math.MaxUint16 {
			return 0, invalid("batch %d: %d ops, want 1 to %d", i, len(b.Ops), math.MaxUint16)
		}
		size += 2
		for j, op := range b.Ops {
			if op.Type == OpSetHorizon {
				if len(g.Batches) > 1 || len(b.Ops) > 1 {
					return 0, invalid("batch %d op %d: a SetHorizon is not alone", i, j)
				}
				if op.DBID != 0 || op.StoreID != 0 || op.Key != nil || op.Value != nil || op.Horizon == 0 {
					return 0, invalid("batch %d op %d: a SetHorizon needs only a horizon", i, j)
				}
				size += horizonLen
				continue
			}
			if op.Horizon != 0 {
				return 0, invalid("batch %d op %d: a horizon in op type %d", i, j, op.Type)
			}
			if op.Type != OpRemoveStore && (len(op.Key) == 0 || len(op.Key) > math.MaxUint16) {
				return 0, invalid("batch %d op %d: key of %d bytes, want 1 to %d",
					i, j, len(op.Key), math.MaxUint16)
			}
			switch op.Type {
			case OpPut:
				size += putFixedLen + len(op.Key) + len(op.Value)
			case OpDelete:
				if op.Value != nil {
					return 0, invalid("batch %d op %d: a Delete with a value", i, j)
				}
				size += deleteFixedLen + len(op.Key)
			case OpRemoveStore:
				if len(b.Ops) == 1 || op.DBID == 0 || op.Key != nil || op.Value != nil {
					return 0, invalid("batch %d op %d: bad RemoveStore: %d ops, db %d, or a key or value",
						i, j, len(b.Ops), op.DBID)
				}
				size += removeLen
			default:
				return 0, invalid("batch %d op %d: unknown op type %d", i, j, op.Type)
			}
			if size > MaxBodyLen { // checked per op, so size never overflows int
				return 0, invalid("body over %d bytes", MaxBodyLen)
			}
		}
	}
	return size, nil
}

// DecodeGroup decodes one whole body. Any error matches ErrCorrupt. The returned
// group does not alias body: the decoder copies it once, and keys and values point
// into that copy (spec D3).
func DecodeGroup(body []byte) (Group, error) {
	if len(body) < MinBodyLen || len(body) > MaxBodyLen {
		return Group{}, corrupt("body of %d bytes, want %d to %d", len(body), MinBodyLen, MaxBodyLen)
	}
	d := decoder{b: bytes.Clone(body)}
	if f := d.u8(); f != Fmt {
		return Group{}, corrupt("fmt %d, want %d", f, Fmt)
	}
	g := Group{FirstLSN: d.u64(), CommitUnixMs: int64(d.u64())}
	count := int(d.u16())
	switch {
	case g.FirstLSN == 0:
		return Group{}, corrupt("first LSN is 0")
	case count == 0:
		return Group{}, corrupt("batch_count is 0")
	case g.FirstLSN > math.MaxUint64-uint64(count-1):
		return Group{}, corrupt("the last batch's LSN overflows")
	case count*minBatchLen > d.left(): // checked before allocating (spec D2)
		return Group{}, corrupt("%d batches cannot fit in %d bytes", count, d.left())
	}
	g.Batches = make([]Batch, count)
	for i := range g.Batches {
		ops, err := d.batch(count)
		if err != nil {
			return Group{}, fmt.Errorf("batch %d: %w", i, err)
		}
		g.Batches[i].Ops = ops
	}
	if d.left() != 0 {
		return Group{}, corrupt("%d trailing bytes", d.left())
	}
	return g, nil
}

// decoder reads big-endian fields from b. A read past the end returns zero and
// marks the decoder as short; callers check d.short before trusting a value.
type decoder struct {
	b     []byte
	off   int
	short bool
}

func (d *decoder) left() int { return len(d.b) - d.off }

// take returns the next n bytes, or nil and marks the decoder short.
func (d *decoder) take(n int) []byte {
	if n < 0 || n > d.left() {
		d.short = true
		d.off = len(d.b)
		return nil
	}
	p := d.b[d.off : d.off+n : d.off+n]
	d.off += n
	return p
}

func (d *decoder) u8() uint8 {
	if p := d.take(1); p != nil {
		return p[0]
	}
	return 0
}

func (d *decoder) u16() uint16 {
	if p := d.take(2); p != nil {
		return binary.BigEndian.Uint16(p)
	}
	return 0
}

func (d *decoder) u32() uint32 {
	if p := d.take(4); p != nil {
		return binary.BigEndian.Uint32(p)
	}
	return 0
}

func (d *decoder) u64() uint64 {
	if p := d.take(8); p != nil {
		return binary.BigEndian.Uint64(p)
	}
	return 0
}

// batch decodes one of the batches of a group: op_count, then its ops.
func (d *decoder) batch(batches int) ([]Op, error) {
	count := int(d.u16())
	switch {
	case d.short:
		return nil, corrupt("op_count runs past the end")
	case count == 0:
		return nil, corrupt("op_count is 0")
	case count*removeLen > d.left(): // checked before allocating (spec D2)
		return nil, corrupt("%d ops cannot fit in %d bytes", count, d.left())
	}
	ops := make([]Op, count)
	for i := range ops {
		op, err := d.op()
		if err != nil {
			return nil, fmt.Errorf("op %d: %w", i, err)
		}
		if op.Type == OpSetHorizon && (batches > 1 || count > 1) {
			return nil, corrupt("op %d: a SetHorizon is not alone", i)
		}
		if op.Type == OpRemoveStore && count == 1 {
			return nil, corrupt("op %d: a RemoveStore is alone", i)
		}
		ops[i] = op
	}
	return ops, nil
}

// op decodes one op.
func (d *decoder) op() (Op, error) {
	op := Op{Type: OpType(d.u8()), DBID: d.u32(), StoreID: d.u32()}
	if op.Type == OpSetHorizon {
		op.Horizon = d.u64()
		if d.short || op.DBID != 0 || op.StoreID != 0 || op.Horizon == 0 {
			return Op{}, corrupt("bad SetHorizon: db %d, store %d, horizon %d", op.DBID, op.StoreID, op.Horizon)
		}
		return op, nil
	}
	if op.Type == OpRemoveStore {
		if d.short || op.DBID == 0 {
			return Op{}, corrupt("bad RemoveStore: db %d, store %d", op.DBID, op.StoreID)
		}
		return op, nil
	}
	keyLen := int(d.u16())
	switch {
	case d.short:
		return Op{}, corrupt("op header runs past the end")
	case op.Type != OpPut && op.Type != OpDelete:
		return Op{}, corrupt("unknown op type %d", op.Type)
	case keyLen == 0:
		return Op{}, corrupt("key_len is 0")
	}
	if op.Key = d.take(keyLen); d.short {
		return Op{}, corrupt("key of %d bytes runs past the end", keyLen)
	}
	if op.Type == OpPut {
		valueLen := int(d.u32())
		if op.Value = d.take(valueLen); d.short {
			return Op{}, corrupt("value of %d bytes runs past the end", valueLen)
		}
	}
	return op, nil
}

func corrupt(format string, args ...any) error {
	return fmt.Errorf("record: "+format+": %w", append(args, ErrCorrupt)...)
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("record: "+format+": %w", append(args, ErrInvalidGroup)...)
}
