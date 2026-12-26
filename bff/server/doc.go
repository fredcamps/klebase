// Package server implements the BFF: the bff.v1 handlers (Auth, Records,
// Timeline, Cluster, Demo), in-memory sessions behind an HttpOnly
// __Host-session cookie, the Origin and Connect protocol checks, security
// headers (CSP with Trusted Types) and, with --demo, control of two local
// nodes. It reaches the database only through github.com/fredcamps/klebase/
// pkg/client and its generated API; it can never import klebase/internal.
package server
