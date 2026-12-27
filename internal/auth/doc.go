// Package auth keeps users, PBKDF2 password hashes, token epochs and grants in
// the system database (db 0) and issues and verifies HMAC session tokens. It
// reads at applied_lsn through mvcc, never calls the sequencer (the server
// submits its writes as Batches) and imports only keys, mvcc, internal/sim (the
// clock for token expiry, randomness for salts) and the standard library.
package auth
