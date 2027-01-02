package wal

import "hash/crc32"

// partialBlock is the distance between two saved CRCs.
const partialBlock = 1024

// partialCRCs gives the CRC of any range of buf after reading at most two blocks. It uses
// crc(A ‖ B) = shiftCRC(crc(A), len(B)) ^ crc(B), for A = buf[:from] and B = buf[from:to].
type partialCRCs struct {
	buf  []byte
	sums []uint32 // sums[i] is the CRC of the first i blocks
}

func newPartialCRCs(buf []byte) partialCRCs {
	sums := make([]uint32, 1, len(buf)/partialBlock+1)
	for end := partialBlock; end <= len(buf); end += partialBlock {
		sums = append(sums, crc32.Update(sums[len(sums)-1], castagnoli, buf[end-partialBlock:end]))
	}
	return partialCRCs{buf, sums}
}

// upTo returns the CRC of buf[:end].
func (c partialCRCs) upTo(end int) uint32 {
	i := end / partialBlock
	return crc32.Update(c.sums[i], castagnoli, c.buf[i*partialBlock:end])
}

// update returns crc32.Update(crc, castagnoli, buf[from:to]).
func (c partialCRCs) update(crc uint32, from, to int) uint32 {
	return shiftCRC(crc^c.upTo(from), to-from) ^ c.upTo(to)
}

// A CRC is a polynomial over GF(2), reduced modulo the Castagnoli polynomial. Bit 31 is the
// coefficient of x^0. Each byte after A multiplies the CRC of A by x^8.

// shiftCRC returns crc · x^(8n).
func shiftCRC(crc uint32, n int) uint32 {
	for k := 0; n > 0; k++ {
		if n&1 != 0 {
			crc = mulCRC(crc, shifts[k])
		}
		n >>= 1
	}
	return crc
}

// shifts[k] is x^(8 · 2^k): one factor for each bit of n.
var shifts = func() (t [32]uint32) {
	t[0] = 1 << (31 - 8)
	for k := 1; k < len(t); k++ {
		t[k] = mulCRC(t[k-1], t[k-1])
	}
	return t
}()

// mulCRC multiplies two polynomials: for each x^i in a, it adds b · x^i.
func mulCRC(a, b uint32) (product uint32) {
	for ; a != 0; a <<= 1 {
		if a&(1<<31) != 0 {
			product ^= b
		}
		carry := b & 1 // the coefficient of x^31, which becomes x^32
		b >>= 1
		if carry != 0 {
			b ^= crc32.Castagnoli
		}
	}
	return product
}
