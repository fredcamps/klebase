// Package catalog keeps store definitions (name → store_id and state) and,
// after M5, index definitions in the system database (db 0). Ids are never
// reused. It never calls the sequencer: the server submits catalog writes as
// Batches. It imports keys and mvcc.
package catalog
