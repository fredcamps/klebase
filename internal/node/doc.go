// Package node opens a database directory: it locks it, loads the newest good checkpoint,
// applies the rest of the log, and then accepts commits. While it runs, it writes
// checkpoints, deletes the files they replace, and creates and drops stores.
//
// Spec: docs/specs/node.md.
package node
