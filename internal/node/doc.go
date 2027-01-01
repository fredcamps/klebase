// Package node opens a database directory: it loads the newest good checkpoint, applies
// the rest of the log, and then accepts commits.
//
// Spec: docs/specs/node.md.
package node
