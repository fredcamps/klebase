// Package client is the Go SDK and the only way programs reach the database.
// A Conn is the connection to one node. A Session creates and opens stores;
// from M4b on, a user logs in to get one. A Store reads and writes data. Each
// write is one request, which saves everything or nothing. The package imports
// only gen/klebase/v1 and Connect-RPC, never internal/.
package client
