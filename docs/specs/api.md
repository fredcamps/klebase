# Spec: the network API and the Go SDK (M4a)

Status: draft · Milestone: M4a · Source: docs/MILESTONES.md "M4a", docs/ARCHITECTURE.md Tier 2,
known issues 13, 35, 37, 38, 40, 50 and 54

## Goal

A Go program uses one node over the network and keeps every promise of the engine. Above all,
it always knows if a write was saved, was not saved, or if nobody can tell.

Not here:
- users, login and grants (M4b); metrics (M5); the replica and AT_LEAST reads (M5+)

## API

```proto
service KlebaseService {
  rpc CreateStore(CreateStoreRequest) returns (CreateStoreResponse);
  rpc Batch(BatchRequest) returns (BatchResponse);  // the only way to write data
  rpc Get(GetRequest) returns (GetResponse);
  // part 3: DropStore, ListStores, RangeScan · part 5: Status, Health
}

message BatchRequest  { string store = 1; repeated Condition conditions = 2; repeated Write writes = 3; }
message Write         { bytes key = 1; oneof op { bytes put = 2; Delete delete = 3; } }
message Delete        {}
message Condition {
  bytes key = 1;
  oneof check {
    Exists must_exist = 2;
    NotExists must_not_exist = 3;
    uint64 expected_version = 4;
    uint64 unmodified_since = 5;
  }
}
message Exists        {}
message NotExists     {}
message BatchResponse { uint64 lsn = 1; }            // also the version of every key written
message GetRequest    { string store = 1; bytes key = 2; optional uint64 read_at = 3; }
message GetResponse   { bool found = 1; bytes value = 2; uint64 version = 3; uint64 read_lsn = 4; }
message NotSaved      {}                             // error detail, see W3
```

```go
// in pkg/client (Go names are proposals)
func Dial(addr string) (*Conn, error)
func (c *Conn) Session() *Session // M4b: Login returns it
func (s *Session) CreateStore(ctx context.Context, name string) error
func (s *Session) Put(ctx context.Context, store string, key, value []byte) (version uint64, err error)
func (s *Session) Insert(ctx context.Context, store string, key, value []byte) (version uint64, err error)
func (s *Session) Update(ctx context.Context, store string, key, value []byte) (version uint64, err error)
func (s *Session) Get(ctx context.Context, store string, key []byte) (Record, error)
```

## Rules

Requests
- A1. The server turns the store name into an id once per request. For a read, the name and the
  data come from the same snapshot (catalog.md, CT9).
- A2. Fixed limits, checked before the sequencer sees the batch: key 1 to 1,024 bytes, value
  1 MiB, 1,000 writes and 1,000 conditions per batch, message 4 MiB. They are constants, not
  settings. The log format allows more, so a batch in the limits always fits in a frame.
- A3. Put, Insert, Update and Delete are SDK functions. Each one sends one Batch:

  | Function | Condition | If it is false, the SDK returns |
  |---|---|---|
  | Put, Delete | none | – |
  | Insert | `must_not_exist` | `ErrKeyExists` |
  | Update | `must_exist` | `ErrKeyNotFound` |

  A store that does not exist is another error, `ErrStoreNotFound`.
- A4. `must_exist` needs a live value as the newest version, in the saved data or earlier in the
  same group. Update replaces the whole value; to save only over a version that was read, use
  `expected_version`.
- A5. Get answers with the version of the value and with the LSN of the read. Without `read_at`
  it reads the newest LSN.

Errors
- E1. One table, used by the server for every RPC:

  | Engine error | Code | Was the write saved? |
  |---|---|---|
  | `ErrAborted` | `ABORTED` | no |
  | `ErrInvalid`, `ErrName`, a limit of A2 | `INVALID_ARGUMENT` | no |
  | message over 4 MiB | `RESOURCE_EXHAUSTED` | no |
  | `catalog.ErrNotFound` | `NOT_FOUND` | no |
  | `catalog.ErrExists` | `ALREADY_EXISTS` | no |
  | `mvcc.ErrTooOld` | `OUT_OF_RANGE` | no |
  | `mvcc.ErrNotYet` | `FAILED_PRECONDITION` | read only |
  | `ErrStopped` | `UNAVAILABLE` with `NotSaved` | no |
  | deadline before the batch is accepted | `DEADLINE_EXCEEDED` with `NotSaved` | no |
  | `ErrUnknown`, also after a deadline | `UNAVAILABLE` | **unknown** |
  | any other | `INTERNAL` | **unknown** |

Writes and time
- W1. Every request has at most 30 seconds. A client can choose less.
- W2. When the time ends, a batch that the sequencer has not accepted is certainly not saved.
  An accepted one is `ErrUnknown`: it can still be saved later. The process keeps running, reads
  work, and writes continue when the disk does.
- W3. The SDK returns `ErrUnknown` for a write, unless the answer proves that it was not saved:
  by its code (E1) or by the detail `NotSaved`. So a lost connection is also unknown.
- W4. The SDK never sends a write again by itself.

The process
- P1. `klebase` opens the directory, then listens. SIGINT and SIGTERM stop new requests, wait for
  the running ones, and close the node. After 10 seconds it exits anyway, like a crash.
- P2. When the sequencer stops because of a failure, the process exits with an error, so that a
  supervisor restarts it (issue 37).
- P3. Until M4b it refuses to listen on an address that is not loopback. It refuses a `Host`
  that is not loopback, and requests from other web origins (`http.CrossOriginProtection`).

Transactions (part 4)
- X1. The first read gives the read LSN, and all later reads use it. Writes stay in the SDK.
- X2. Commit sends one Batch with `unmodified_since` for the keys it read.
- X3. Without writes, Commit sends nothing: all reads came from one LSN, so they already fit
  together. It does not say that nothing changed since.

## Changes in the engine

- `internal/sequencer`: the check `MustExist` (A4). Done: conditions.md, C-D5.
- `internal/sequencer`: Submit returns `ErrUnknown` when ctx ends after the batch was accepted
  (W2). Today it waits for the real answer (sequencer.md, S7), and the caller may reuse its
  bytes (S9): after `ErrUnknown`, it may not.
- `internal/mvcc`: Get also returns the version (A5). Done: mvcc.md, V4.
- `internal/node`: `Wait`, which returns the failure that stopped the sequencer (P2).

Each change goes into its own spec, together with its code.

## Acceptance criteria (one test each, written first)

Part 1
1. CreateStore, Put, Update and Get through the SDK, with a real connection on loopback. Get
   returns the value and the version that Put returned (A1, A3, A5).
2. Update of a key that never existed, and of a deleted one, is `ErrKeyNotFound` and writes nothing.
   In one group, an update after an insert commits, and one after a delete does not (A4).
3. At each limit of A2 the request works; one more is refused, and the node has no new LSN.
4. An address that is not loopback, a foreign `Host` and a foreign origin are refused (P3).
5. Smoke test with the real binary: write, `kill -9`, start again. Every answered write is there.

Part 2
6. Every row of E1, and the SDK error for it. No test may find an engine error without a row.
7. A disk that hangs: the batch being saved is `ErrUnknown`, a waiting one is not saved, and
   reads work. When the disk continues, so do the writes (W1, W2).
8. The connection breaks before the answer: `ErrUnknown`, and the server saw one request (W3, W4).
9. SIGTERM during writes loses no answered write. A failed Sync ends the process (P1, P2).

Parts 3 to 5 get their criteria before their code. Part 4 includes oracle check 12.

## Decisions

- A-D1 (2027-01-02): one thin path first, then the rest in parts.
- A-D2 (2027-01-02): Connect-RPC and Protobuf, only in `gen/`, `pkg/client` and `internal/server`.
  `buf` runs with `go run` at a fixed version, and the generated code is committed.
- A-D3 (2027-01-02): only Batch writes data (closes issue 50 for M4a).
- A-D4 (2027-01-02): fixed limits (closes issues 13 and 38). A limit can grow later without
  breaking a client, but it cannot shrink. A key of 1 KiB can take 2 KiB when stored.
- A-D5 (2027-01-02): 30 seconds for reads and writes. It is a safety net; a shorter one makes
  more false "unknown" answers when a disk is only slow. A restart does not repair a disk.
- A-D6 (2027-01-02): a transaction without writes sends nothing at Commit.
- A-D7 (2027-01-02): `MustExist` in the sequencer, in place of Get plus `expected_version`.

## Open, decided with their part

- Part 4: also check keys that were written but not read? The plan says yes, but it aborts more
  often, and a transaction with only writes has no read LSN.
- Part 5: health checks when all connections are used (issue 35); which settings the config has.
