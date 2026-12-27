// Package sim separates klebase from the operating system: interfaces for the
// filesystem, clock and network, with a real implementation and a seeded,
// fault-injecting one used by deterministic simulation tests. Randomness lives in
// pkg/simrand, which stays public; this package re-exports it so engine code imports
// one sim package. It is internal: only packages of this module may import it.
package sim
