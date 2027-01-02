# Klebase

A key-value database written from scratch in Go, to show how real databases
stay correct when machines crash: a write-ahead log, a copy-on-write B+tree
with snapshot reads, a single-writer transaction sequencer, and (planned) an
asynchronous read replica, all tested by deterministic crash simulation.

> **Status:** work in progress. Built and tested: the log with crash recovery,
> the tree with old versions, the sequencer with group commit and conditions,
> checkpoints, with old log files deleted, and garbage collection of old
> versions, and stores that can be created and dropped. In progress: the
> server, only on localhost, and the Go SDK, which can create stores, put, update
> and get. Not built yet: transactions over the network, users, the replica and the
> web UI. See [milestones](docs/MILESTONES.md).

## Why this exists

Most databases hide the hard parts. Klebase builds them by hand, small enough
to read in an afternoon, and proves each guarantee with tests that simulate
power loss, torn writes and corrupted disks.

## How it works, in two examples

**Saving a key.** You call `Put("user:42", "Ana")`. Klebase gives the change
a number (its LSN, say 1001), writes it to an append-only log on disk and
waits until the disk confirms (fsync). Only then does it update the
in-memory tree and answer "saved, version 1001". The old value is kept for a
while, so you can still read the data as it was at version 1000.

**Losing power.** The machine dies while Klebase is writing version 1002.
On restart, Klebase reads the log, checks every record's checksum, and finds
that 1002 is only half written. Nobody was told 1002 was saved, so it is cut
off, and everything up to 1001 is served again. If a record in the *middle*
of the log were damaged, Klebase would refuse to start instead of guessing.

New to these terms? See the [glossary](docs/GLOSSARY.md): every word,
with a short example.

## How requests flow

```text
Browser ──bff.v1 + cookie──▶ BFF ──pkg/client──▶ Klebase primary ──WAL stream──▶ replica (M5+)
Go program ────────────────────────pkg/client──▶ Klebase (writes: primary; reads: any node)
```

- Users and their permissions live **inside** the database. Every call carries
  a session token, and Klebase checks it and the user's grant every time.
- Go programs use the SDK (`pkg/client`), the only way into the database.
- The web UI talks only to the BFF, which keeps the session token on the
  server and gives the browser an `HttpOnly` cookie, so injected script cannot
  steal it.

Every flow, step by step with its responses and errors, is in
[Request flows](docs/ARCHITECTURE.md#request-flows).

## Design at a glance

Klebase follows the classic DBMS layers: transport, query processing,
execution engine and storage engine. The
[DBMS layers](docs/ARCHITECTURE.md#dbms-layers) map shows which package does
each job, and which textbook parts (optimizer, lock manager, buffer manager)
are left out on purpose.

| Part | What it does |
|---|---|
| Write-ahead log | Checksummed frames; one fsync per group of commits |
| Copy-on-write B+tree | Readers walk an immutable snapshot with no locks |
| MVCC | Old versions are kept for a retention window; time-travel reads |
| Sequencer | One writer: group commit, compare-and-set batches, GC in small steps |
| Checkpoints | A full copy every 5 minutes, so a restart applies only the newer log |
| Replica (M5+) | Streams the WAL and serves reads; manual promotion |
| `internal/sim` | Seeded simulation of crashes, torn writes, failed fsyncs and full disks (the network comes with the replica) |

Full design and the reasoning behind each choice:
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Guarantees

Each guarantee is checked by a simulation test over thousands of seeds, once
its part is built (the last one comes with the replica, M5+).

- An acknowledged write is never lost after a crash. (A bit flip in the very last
  synced log frame is indistinguishable from a torn write; see the architecture.)
  This assumes the disk never damages data it has already synced when it writes
  other data later.
- A batch is all-or-nothing.
- Reads see a consistent snapshot (snapshot isolation).
- A replica's history is always a prefix of the primary's.

### ACID, in short

Klebase is **ACID per batch, with snapshot isolation**. SDK transactions are
serializable when they use point reads (`Get`). A batch, and so a
transaction, covers one store.

- **Atomicity:** a batch lives whole inside one checksummed log frame. After
  a crash it is either fully there or not there at all.
- **Consistency:** the client states the rules as conditions on the batch,
  e.g. "this key must not exist" or "this key is still version 1001".
  `Insert` makes key uniqueness the default for new records (M4a). Unique
  field values, such as one account per email, come with unique indexes
  after M5. There is no schema and there are no foreign keys.
- **Isolation:** every read sees one snapshot. A transaction commits only if
  no key it read or wrote changed since its snapshot, so lost updates and
  write skew are prevented for keys read with `Get` (by the SDK, M4a; without it,
  the client adds the conditions). Ranges read with `Scan`
  are not re-checked, so phantoms are possible.
- **Durability:** a write is acknowledged only after the disk confirms it
  (`fsync`; `F_FULLFSYNC` on macOS). This holds per node: replication is
  asynchronous, so after a failover the new primary can miss the last few
  acknowledged writes.

Example: two users edit `user:42` at version 1001. The first save commits
as version 1002. The second save asked for "still version 1001", so it
fails with `ABORTED` and nothing is written. The caller (the application code
using the SDK) re-reads and retries.

## Known limitations (on purpose)

One node until the replica is built (M5+), and only one process on a data
directory. All data must fit in memory until M6. Linux and macOS only. No automatic failover (manual
promote only; Raft is a stretch goal), no sharding, no locking transactions (interactive transactions are optimistic,
in the Go SDK), no protection against phantom reads, no foreign keys, a single
database (stores are the namespace, and cannot be renamed), no
secondary indexes yet (planned after M5), no built-in TLS (run it behind a
TLS-terminating proxy), one BFF instance (sessions in memory), no
point-in-time recovery (planned as a stretch, M9).
See "Deliberately not built" and "Limits of the current version" in the
[architecture document](docs/ARCHITECTURE.md) for the reasons and the full list.

## Repository layout

| Path | Contents |
|---|---|
| `cmd/klebase` | The server binary (M4a) |
| `internal/wal` | Write-ahead log |
| `internal/record` | Group, Batch and Op types shared by the log, mvcc and the sequencer |
| `internal/engine` | Engine interface: ordered bytes and snapshots |
| `internal/keys` | Order-preserving key encoding |
| `internal/btree` | Copy-on-write B+tree over raw ordered bytes |
| `internal/mvcc` | Versions on top of the tree: visibility, GC rule, clock index (secondary indexes after M5) |
| `internal/checkpoint` | Checkpoint files |
| `internal/catalog` | Stores (in the system database) |
| `internal/sequencer` | Single writer: group commit, validation, GC |
| `internal/node` | Opens a data directory: lock, recovery, checkpoint timer, deleting old files, stores |
| `internal/auth` | Users, grants and session tokens (in the system database) (M4b) |
| `internal/replica` | Replica apply loop and re-seeding (M5+) |
| `internal/server` | Connect-RPC API (M4a) |
| `internal/sim` | File system, real and simulated, with crashes and fault injection |
| `pkg/simrand` | Randomness: the OS source and a seeded one (public, for the BFF) |
| `pkg/client` | Go SDK: login, data, optimistic transactions; the only way in (M4a) |
| `proto/`, `gen/` | API definitions and generated code (M4a) |
| `bff/` | Backend for the web UI, a separate Go module `klebase-bff` (M5) |
| `bff/cmd/klebase-bff` | The BFF binary; embeds the web build from its `dist/` folder |
| `bff/server` | `bff.v1` handlers, sessions and cookies, security headers, `--demo` |
| `bff/proto/bff/v1`, `bff/gen/bff/v1` | The UI-shaped API and its generated code |
| `web/` | React web UI, talks only to the BFF (M5) |
| `go.work` | Joins the database and BFF modules for local development (M5) |
| `deploy/` | Dockerfile, compose and Kubernetes manifests (M5) |
| `docs` | Architecture, milestones, deployment, glossary and common Q&A (`Q_and_A.md`) |
| `docs/specs` | One spec for each built part: rules, tests, decisions and limits |
| `docs/adr` | Architecture decision records: why each main choice was made |
| `.github` | CI workflow and pull request template |

## Running it

Running locally, in Docker and (planned) on Kubernetes is described in
[docs/DEPLOYMENT.md](docs/DEPLOYMENT.md). In short: keep the data directory
on a persistent volume, and make durability claims only on a Linux host,
because Docker on macOS adds a VM between `fsync` and the disk.

## Running the tests

Requires Go 1.26 or newer.

```bash
make test     # go test ./...
make race     # with the race detector
make cover    # coverage summary
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow, code guidelines and
commit conventions.

## License

MIT, see [LICENSE](LICENSE).
