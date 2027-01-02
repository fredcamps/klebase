# Spec: the network API and the Go SDK (M4a)

Status: part 1 built, parts 2 to 5 planned · Milestone: M4a · Source: docs/MILESTONES.md "M4a", docs/ARCHITECTURE.md Tier 2,
known issues 13, 35, 37, 38, 40, 50 and 54

## Goal

A Go program uses one node over the network and keeps every promise of the engine. Above all,
it always knows if a write was saved, was not saved, or if nobody can tell.

Not here:
- users, login and grants (M4b); metrics (M5); the replica and AT_LEAST reads (M5+)

## API

The messages are in `proto/klebase/v1/klebase.proto`. `Batch` is the only way to write data. Part 1
has CreateStore, Batch and Get; part 3 adds DropStore, ListStores and RangeScan; part 5 adds
Status and Health. In GetResponse, version 0 means that the key does not exist (mvcc.md, V4).

```go
// in pkg/client (Go names of later parts are proposals)
func Dial(addr string) (*Conn, error)
func (c *Conn) Close() error
func (c *Conn) Session() *Session // M4b: Login returns it
func (s *Session) CreateStore(ctx context.Context, name string) error
func (s *Session) Store(name string) *Store // does not contact the node
func (s *Store) Put(ctx context.Context, key, value []byte) (version uint64, err error)
func (s *Store) Insert(ctx context.Context, key, value []byte) (version uint64, err error)
func (s *Store) Update(ctx context.Context, key, value []byte) (version uint64, err error)
func (s *Store) Get(ctx context.Context, key []byte) (Record, error)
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

  Get of a missing key is `ErrKeyNotFound` too. A store that does not exist is another error,
  `ErrStoreNotFound`; CreateStore with a used name is `ErrStoreExists`.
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
  | the client went away before the batch was accepted | `CANCELED` | no |
  | `ErrStopped` | `UNAVAILABLE` with `NotSaved` | no |
  | deadline before the batch is accepted | `DEADLINE_EXCEEDED` with `NotSaved` | no |
  | `ErrUnknown`, also after a deadline | `UNAVAILABLE` | **unknown** |
  | any other | `INTERNAL` | **unknown** |

- E2. `UNAVAILABLE` and `INTERNAL` tell the client nothing about the disk. The node reports why it
  stopped, and the server logs every `INTERNAL`.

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
  `localhost` is the only name that counts as loopback: DNS can move any other one. Other programs
  and users on the same machine are not stopped (issue 40).

The config file
- F1. `klebase FILE` reads one `key = value` per line. `data_dir` is required and must exist;
  `listen` is `localhost:7070` if it is not set. A `#` at the start of a line or after a space
  starts a comment. A relative `data_dir` starts at the working directory.
- F2. An unknown key, a key set twice and a key without a value are errors, with the line number.
- F3. The file is the only source of settings. There are no flags, and the file is the only
  argument; anything else ends the program with the usage text and exit code 2.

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
   4a. SIGINT and SIGTERM end the program without an error, and the next start has the data (P1).
   4b. Each mistake in the config file is refused, with its line (F1, F2), and so is a flag (F3).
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
- A-D2 (2027-01-02): Connect-RPC v2 and Protobuf, only in `gen/`, `pkg/client` and
  `internal/server`. In v2, an interceptor can check the login before the message is read (issue
  46); v1 needs HTTP middleware for that. Version 2.1.0, because 2.2.0 adds a WebSocket library
  that nobody needs here.
  `buf` runs with `go run` at a fixed version, and the generated code is committed.
- A-D3 (2027-01-02): only Batch writes data (closes issue 50 for M4a).
- A-D4 (2027-01-02): fixed limits (closes issues 13 and 38). A limit can grow later without
  breaking a client, but it cannot shrink. A key of 1 KiB can take 2 KiB when stored.
- A-D5 (2027-01-02): 30 seconds for reads and writes. It is a safety net; a shorter one makes
  more false "unknown" answers when a disk is only slow. A restart does not repair a disk.
- A-D6 (2027-01-02): a transaction without writes sends nothing at Commit.
- A-D7 (2027-01-02): `MustExist` in the sequencer, in place of Get plus `expected_version`.
- A-D8 (2027-01-02): the config file comes in part 1, not in part 5. Its keys arrive with the
  feature that needs them. No flag overrides the file: one place says how a node runs.
- A-D9 (2027-01-02): a missing `data_dir` is an error. To create it would turn a typing mistake
  or a missing disk into an empty database. An empty directory still starts a new one.
- A-D10 (2027-01-02): Dial does not contact the node, so a program can start before it. The first
  call returns the error.
- A-D11 (2027-01-02): a program chooses the store once, with `Session.Store`, and not in each
  call. One batch covers one store, and the types show it.

## Open, decided with their part

- Part 4: also check keys that were written but not read? The plan says yes, but it aborts more
  often, and a transaction with only writes has no read LSN.
- Part 5: health checks when all connections are used (issue 35); which settings the config
  gets for limits.
