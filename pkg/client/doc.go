// Package client is the Go SDK and the only way programs reach the database.
// A Conn (one per cluster) logs users in; each Session holds that user's
// session token and latest AT_LEAST token, offers Insert (Put that fails if
// the key exists) and runs optimistic transactions that commit as one Batch.
// It imports only gen/klebase/v1 and Connect-RPC, never internal/.
package client
