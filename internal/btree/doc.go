// Package btree is an in-memory copy-on-write B+tree over raw ordered bytes
// that implements engine.Snapshot. It knows nothing about versions or LSNs:
// Apply copies the path from leaf to root and returns a new snapshot, and it
// publishes nothing. It imports only engine.
package btree
