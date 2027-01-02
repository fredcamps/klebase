// Package sim separates klebase from the operating system: an interface for the
// filesystem, with a real implementation (OSFS) and a seeded, fault-injecting one
// (MemFS) used by deterministic simulation tests. The network link of the replica
// comes in M5+; time has no interface, because tests use testing/synctest. Randomness lives in
// pkg/simrand, which stays public; this package re-exports it so engine code imports
// one sim package. It is internal: only packages of this module may import it.
package sim
