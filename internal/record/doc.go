// Package record defines the Group, Batch and Op types written to the WAL and
// their binary encoding (big-endian, op types Put = 1, Delete = 2; 3 is
// reserved for SetHorizon in M3 and is ErrCorrupt until then). A body that fails to decode returns record.ErrCorrupt. It
// imports only the standard library and is shared by wal, mvcc, sequencer and
// replica.
package record
