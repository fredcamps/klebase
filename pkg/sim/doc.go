// Package sim separates klebase from the operating system: interfaces for the
// filesystem, clock, randomness and network, with a real implementation and a
// seeded, fault-injecting one used by deterministic simulation tests.
package sim
