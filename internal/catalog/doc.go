// Package catalog keeps the stores (name → id) in the system database (db 0), and index
// definitions after M5. Ids are never used again. It only builds the batches: internal/node
// submits them, and this package never calls the sequencer. It imports mvcc and record.
package catalog
