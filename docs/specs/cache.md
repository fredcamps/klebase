# Spec: in-memory cache and counters (draft)

Status: draft, not approved (2026-12-28) · Milestone: none yet; not before M2 is done;
clients can use it only after the server exists (M4a) · Package: `internal/cache`

## Goal

Fast temporary values and counters that may be lost at any time, inside a fixed memory
limit, without touching the WAL, the tree or LSNs.

## Scope

In: Get, Set, Delete, Incr; expiry (TTL); a memory limit with eviction.
Not here: durability, replication, Batches with database keys, the Redis protocol, other
data types, scans, events when a key expires.

## API (Go names are proposals)

    Get(key) -> value, found
    Set(key, value, ttl)              ttl = 0: no expiry, but it can still be evicted
    Delete(key)
    Incr(key, delta, ttl) -> int64    ttl is used only when the counter is created

## Rules

- K1. Nothing is written to disk. A restart starts empty.
- K2. Keys are split over a fixed number of shards by hash. Each shard has its own map,
  lock and share of the memory limit.
- K3. An expired key is never returned. Get checks the time; a background sweep frees the
  memory in small steps, so it never holds a lock for long.
- K4. Time comes from an injected monotonic clock.
- K5. When a shard is full, Set and Incr evict its least recently used keys first. An
  entry larger than a shard's share is `ErrTooLarge` and changes nothing.
- K6. An entry's size is its key, its value and a fixed overhead.
- K7. Incr is atomic. A missing or expired counter starts at 0. On a value that is not a
  counter it is `ErrNotCounter`; past int64 it is `ErrOverflow`. Both change nothing.
- K8. Set copies the value and Get returns a copy, so callers cannot change cached data.

## Acceptance criteria (one test each, written first)

1. Set then Get returns the value; Delete removes it.
2. A key is found just before its TTL ends and not found at the end (K3, K4).
3. The accounted size never passes the limit, for random operations (K5, K6).
4. The least recently used key is evicted first; a Get protects a key (K5).
5. 100 goroutines, 1,000 Incr each, give exactly 100,000, with `-race` (K7).
6. A second Incr does not extend the TTL (K7).
7. Each error leaves the old value unchanged (K5, K7).
8. Changing a slice after Set or Get does not change the cache (K8).
9. The sweep frees expired keys that nobody reads (K3).

## Limits (documented, not bugs)

- Counters can be evicted or lost: fine for rate limits, never for money or billing.
- Real memory use is higher than the limit, because of Go's garbage collector.
- A slow reader can Set an old value just after a Delete; the TTL bounds how long it stays.

## Open questions

1. Same process as the database, or its own? Same is simpler, but shares its memory.
2. Default limit and number of shards. Decide with a benchmark.
3. How grants apply to cache keys (M4b).
