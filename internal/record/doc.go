// Package record defines the Group, Batch and Op types written to the WAL and the
// binary encoding of a frame body (docs/specs/record.md). Integers are big-endian;
// op types are Put = 1 and Delete = 2 (a Delete has no value), and 3 is reserved
// for SetHorizon in M3, so it is invalid until then.
//
// AppendGroup rejects with ErrInvalidGroup everything DecodeGroup would reject (an
// empty key, a zero batch or op count, an unknown type, a body over MaxBodyLen), so
// a valid writer never produces a frame that recovery calls corrupt. DecodeGroup
// returns an error matching ErrCorrupt for a body that fails to decode, never
// panics, and copies the body once so the result does not alias its input.
// MinBodyLen is the smallest valid body; internal/wal uses it instead of a literal.
//
// It imports only the standard library and is shared by wal, mvcc, sequencer and
// replica.
package record
