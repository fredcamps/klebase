package keys

// AppendEnc appends the order-preserving encoding of userKey to dst and
// returns the extended slice.
func AppendEnc(dst, userKey []byte) []byte {
	for _, c := range userKey {
		if c == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, c)
		}
	}
	return append(dst, 0x00, 0x01)
}
