// Package server exposes klebase over Connect-RPC on one port (HTTP/1.1 and
// h2c): request handlers, the interceptors that check session tokens, grants
// and the replica token, the Connect adapter for the replica's FrameSource,
// limits and OpenMetrics. It is the only internal package with external
// dependencies and is imported only by cmd/klebase.
package server
