# Klebase Architecture

A single-writer MVCC key-value store with an asynchronous read replica.
Written in Go, with Connect-RPC, a from-scratch WAL and copy-on-write B+tree, and deterministic
simulation testing.

## Read this first

This section explains the design in plain words, with examples. The
[blueprint](#blueprint) below is the exact specification: if the two ever
disagree, the blueprint wins. Unfamiliar terms are explained in the
[glossary](GLOSSARY.md).

### The big picture

Klebase stores keys and values in named **stores** (think of a store as a
table). Every change gets a number, the **LSN**, which grows by one per
committed batch. The LSN is the version of a record and also a point in time
you can read from.

There is exactly **one writer**, the sequencer. It takes every write that waited
during the last fsync (there is no timer), checks them for conflicts, and saves the
whole group to the **write-ahead log** with a single fsync. Only then does it change the
in-memory **B+tree** and answer the clients.

The tree is **copy-on-write**: a change copies the few nodes on its path and
creates a new root, while the old root stays intact. Each root is a frozen
**snapshot**, so readers never take locks. Old versions stay in the tree itself
(every key carries the LSN that wrote it), so the current snapshot can answer a
read "as of" any LSN that garbage collection has not removed yet (at least 10
minutes).

Every 5 minutes, or earlier when the log is large, a **checkpoint** saves the whole tree in
one file. A restart loads the newest good checkpoint and applies only the log after it.
Log files that no kept checkpoint needs are deleted.

A **replica** streams the log from the primary and applies it with the same
code that crash recovery uses, so a replica is "a node that is always
recovering". If the primary dies, you **promote** the replica by restarting
it as primary. The replica comes in M5+: until then Klebase runs on one node, and
everything below about a second node is design.

Everything that touches the disk goes through `internal/sim`; the network will too, with the
replica. Tests swap in a fake disk that can crash at any point, and control the time with Go's
`testing/synctest`, so 10,000
random crash scenarios can run, and be replayed exactly, in CI on every push.

### Example 1: a write, step by step

A client sends `Put(store = "users", key = "user:42", value = "Ana")`.

1. The sequencer takes it into the next group, with every other write that
   waited while the previous group was synced. The batch gets LSN 1001.
2. The group is encoded as one WAL frame `[length | checksum | body]`,
   written, and synced. If the sync fails, the client gets `UNAVAILABLE`
   ("outcome unknown") and the node stops accepting writes.
3. The tree gets a new entry: key `users/user:42`, version 1001, value
   "Ana". The previous version, say "Anna" at LSN 900, is still there.
4. The new snapshot (root + LSN 1001) is published with one atomic store.
   Readers that started earlier keep their old snapshot.
5. The client receives token 1001. Reading with `AT_LEAST(1001)` from any
   node is guaranteed to see "Ana".
6. The replica receives the frame through `WatchWAL`, appends it to its own
   log, syncs, and applies it.

### Example 2: the power goes out

Klebase is writing the frame for LSN 1002 when the machine loses power.
After the reboot:

1. Recovery reads the log frame by frame, checking each checksum and that
   LSNs are consecutive.
2. Frames up to LSN 1001 check out. The frame for LSN 1002 is half written
   (a **torn tail**): its checksum fails and nothing valid follows it.
3. That frame was never synced, so no client was told it was saved.
   Recovery cuts the file at that point.
4. If instead a *middle* frame were damaged, with valid frames after it, the
   damage could not come from a crash. Klebase would refuse to start with
   `ErrCorrupt` rather than serve wrong data.

The crash-loop test does exactly this 10,000 times with random crash points
and checks that every acknowledged write survives.

### Example 3: reading the past, on the replica

A user drags the time-travel slider to "3 minutes ago".

1. The UI maps "3 minutes ago" to an LSN, say 950, using the (LSN, time)
   samples from `Status`.
2. It sends `Get(store = "users", key = "user:42", read_at = 950)` to the
   replica.
3. The replica takes one snapshot and finds the newest version of
   `user:42` with LSN ≤ 950: "Anna" (LSN 900).
4. If 950 were older than the retention window, the answer would be
   `OUT_OF_RANGE`: those versions may already have been deleted.

### Request flows

Who may talk to whom. Every arrow is an RPC; every call into Klebase carries a
token that Klebase checks.

```text
Browser ──bff.v1 + cookie──▶ BFF ──pkg/client + session token──▶ Klebase nodes
Go program ─────────────────────pkg/client + session token──▶ Klebase nodes
grpcurl (admin) ────────────────klebase.v1 + session token──▶ Klebase nodes
Replica ──────WatchWAL, AckWAL, FetchCheckpoint + replica token──▶ primary
```

- The browser knows only `bff.v1`; it has no code for the database API at all.
- The BFF (`bff/`, Go module `klebase-bff`) reaches the database only through
  `pkg/client` (it may also use `pkg/simrand`'s Rand, which is not the database).
  The compiler refuses any import of
  `github.com/fredcamps/klebase/internal/...`.
- `pkg/client` speaks the public `klebase.v1` API and never imports
  `internal/`.
- Klebase checks the session token and the user's grant on every call, so a
  bug in the BFF can never do more than the logged-in user may.

#### Flow 1: logging in from the browser

Request:
```text
1  Browser ── Auth.Login{user, password} ──▶ BFF
2  BFF        check Origin; rate limit per IP and per user
3  BFF ── conn.Login(user, password) ──▶ pkg/client ── Login RPC ──▶ Klebase node
4  Klebase    read the user at applied_lsn; PBKDF2-SHA256 check (a dummy hash when the
              user does not exist, so the time taken reveals nothing)
```
Response:
```text
5  Klebase ── token = user_id ‖ token_epoch ‖ expiry ‖ HMAC, plus superuser flag ──▶ pkg/client
6  pkg/client ── Session (holds the token) ──▶ BFF
7  BFF        session id = 32 random bytes → {Session, user, idle 30 min, max 12 h}
8  BFF ── 200 + Set-Cookie: __Host-session=<id>; Path=/; HttpOnly; Secure; SameSite=Strict ──▶ Browser
```
- Wrong user *or* wrong password: `UNAUTHENTICATED`, with the same message for
  both. Too many attempts: `RESOURCE_EXHAUSTED`.
- The Klebase token never leaves the BFF. Script in the page, including
  injected script, cannot read the cookie.

#### Flow 2: logging in from a Go program

```go
conn, err := client.Dial("klebase-0.klebase:7070")
sess, err := conn.Login(ctx, "ana", password) // Login RPC, same checks as step 4
defer sess.Close()                            // forgets the token here; no RPC
```
- Request: `pkg/client` sends `Login` to any node; Klebase checks as above.
- Response: the session token stays inside `sess`. Every call on `sess` adds
  `authorization: Bearer <token>` and remembers the newest `AT_LEAST` token.
- `sess.LogoutAll(ctx)` bumps `token_epoch`, ending every token of "ana" on every
  client. A closed token is not revoked: it stays valid until it expires (12 h), the
  price of tokens that need no session table.
- Errors: `UNAUTHENTICATED` for bad credentials, an expired token or a bumped
  `token_epoch` (log in again); `PERMISSION_DENIED` for a missing grant.

#### Flow 3: reading and saving records through the BFF

`Records.Load`, request:
```text
1  Browser ── Records.Load{store, keys, read_at?} + cookie ──▶ BFF
2  BFF        cookie → session; Origin and Connect protocol header checks
3  BFF ── sess.Store(store).Get(key, read_at) for each key ──▶ pkg/client ── Get RPC ──▶ node
4  Klebase    token valid? grant READ on store? one snapshot; newest version ≤ read_at
```
`Records.Load`, response:
```text
5  node ── {value, version, read_lsn, served_by} ──▶ pkg/client (keeps the AT_LEAST token)
6  BFF ── {records with versions, read_lsn} ──▶ Browser
```
All keys of one Load are read at the same `read_lsn`: the BFF passes the first
answer's `read_lsn` to the following Gets.

`Records.Save`, request:
```text
1  Browser ── Records.Save{store, edits, read_lsn} + cookie ──▶ BFF
2  BFF        tx := sess.Store(store).Begin(read_lsn); tx.Put(...) for every edit
3  BFF ── tx.Commit() ──▶ pkg/client ── Batch RPC with unmodified_since(read_lsn) ──▶ primary
4  primary    grant WRITE? sequencer checks committed state ∪ group overlay; one WAL
              frame + fsync; apply; publish
```
`Records.Save`, the three possible responses:
```text
5a saved     primary ── token {LSN} ──▶ pkg/client ──▶ BFF ── {saved, version} ──▶ Browser
5b conflict  primary ── ABORTED ──▶ pkg/client ──▶ BFF re-reads the keys ──▶
             {conflict, current values} ──▶ Browser   (nothing was written; the user decides)
5c unknown   primary ── UNAVAILABLE ──▶ pkg/client ──▶ BFF ── {outcome unknown} ──▶ Browser
```
If a write reaches a replica, the replica answers `FAILED_PRECONDITION` with the
primary's `advertise_addr`, and `pkg/client` sends it there once.

#### Flow 4: a Go program, without the BFF

```go
users := sess.Store("users")
tok, err := users.Put(ctx, "user:42", "Ana") // Batch RPC → primary
v, err := users.Get(ctx, "user:42")          // any node, AT_LEAST(tok)
```
Request and response:
```text
1  pkg/client ── Batch{Put user:42} + Bearer token ──▶ primary
2  primary    grant WRITE; group commit; fsync; apply
3  primary ── token 1001 ──▶ pkg/client (sess remembers 1001)
4  pkg/client ── Get{user:42, AT_LEAST(1001)} ──▶ replica
5  replica    waits until its applied_lsn ≥ 1001 (bounded)
6  replica ── {"Ana", version 1001, served_by replica} ──▶ pkg/client
```
If the replica cannot catch up in time: `DEADLINE_EXCEEDED`, and the caller
can retry on the primary.

#### Flow 5: replication

```text
1  replica ── WatchWAL{from = applied_lsn + 1, cluster_id, timeline, last LSN + its wire CRC}
              + replica token ──▶ primary
2  primary    check the replica token and the handshake (cluster_id, timeline, and the wire
              CRC crc32c(len ‖ body) of that frame, recomputed on each side, because the
              stored CRC covers each node's own segment_id)
3  primary ── stream: one frame [len | crc | body] per message ──▶ replica
4  replica    check the CRC; re-frame with its own segment_id; append; fsync; mvcc.Apply
5  replica ── AckWAL{lsn} (fsynced only; unary, replica token) ──▶ primary   (WAL retention)
```
- `from` is older than the log the primary still holds, on the same history:
  `OUT_OF_RANGE`. The replica then calls `FetchCheckpoint` (replica token), loads
  the checkpoint and starts `WatchWAL` again.
- The histories differ (cluster_id, timeline or the CRC at the replica's last LSN), or the
  replica is ahead of the primary: `FAILED_PRECONDITION`. The replica stops and
  keeps its data; only an operator restart with `--reseed` throws it away. Example:
  a primary restarted on an empty disk must never wipe a healthy replica.
- The link drops: the replica reconnects with backoff and resolves
  `primary_addr` again.

#### Flow 6: demo control (`--demo` only)

In M5, `--demo` runs one node, with Kill and the second Restart below. Promote, and the
Restart after it, come with the replica (M5+).

```text
Kill
1  Browser ── Demo.Kill{node: "klebase-0"} + cookie ──▶ BFF (listening on loopback)
2  BFF        sess.WhoAmI() → superuser? (asked fresh); if no node answers, the superuser
              flag from Login (--demo only, loopback), so Restart works with both nodes down
3  BFF        SIGKILL the child process klebase-0: a real crash
4  BFF ── {killed} ──▶ Browser; the Cluster.Watch stream now shows klebase-0 down

Promote
1  Browser ── Demo.Promote{node: "klebase-1"} + cookie ──▶ BFF
2  BFF        superuser check; fence klebase-0 (it stays stopped)
3  BFF        stop klebase-1 and start it with role = primary
4  klebase-1  recovery; new segment with timeline + 1; accepts writes
5  BFF        its Conn now uses klebase-1 as the primary
6  BFF ── {promoted, timeline} ──▶ Browser

Restart (after a Promote)
1  Browser ── Demo.Restart{node: "klebase-0"} + cookie ──▶ BFF
2  BFF        superuser check; start klebase-0 with role = replica and --reseed (demo
              only): its history differs from klebase-1's, so it re-seeds and rejoins
3  BFF ── {restarted, re-seeding} ──▶ Browser; the replication panel shows the catch-up

Restart (no Promote since the Kill)
1  Browser ── Demo.Restart{node} + cookie ──▶ BFF
2  BFF        superuser check; start the node with its previous role, no --reseed
3  BFF ── {restarted} ──▶ Browser
```
- Not a superuser: `PERMISSION_DENIED`.
- BFF started without `--demo`: the Demo service does not exist
  (`UNIMPLEMENTED`), and the BFF never starts or stops nodes.

### DBMS layers

Klebase follows the classic four-layer DBMS architecture. Calls only go
downward, and a layer may skip one (catalog, auth and reads go straight to mvcc
snapshots); the blueprint's tiers are these layers in more detail. One exception:
the sequencer re-checks store liveness through `catalog` at commit, so in package
terms `catalog` sits below the sequencer.

```text
1. TRANSPORT & CONNECTIONS                                     (blueprint tiers 1 and 2)
   clients   Browser ──bff.v1──▶ BFF · Go programs ──pkg/client──▶ node · grpcurl (admin)
   server    internal/server: Connect-RPC on one port (HTTP/1.1 + h2c), session and
             replica-token interceptors, request and connection limits
   cluster   WatchWAL · AckWAL · FetchCheckpoint (internal/replica over a FrameSource)
        │
        ▼
2. QUERY PROCESSING                                                     (blueprint tier 2)
   parse     protobuf decode, then validation: sizes, one store per Batch, no key twice
   resolve   store name → store_id (catalog), user → grants (auth), both at applied_lsn
   plan      none needed: every request is already a point or a range on one store's
             key prefix; an index is named by the caller (IndexScan, after M5)
        │
        ▼
3. EXECUTION ENGINE                                                 (blueprint tiers 2 and 3)
   writes    local, primary only: the sequencer groups Batches, checks their conditions
             against committed state ∪ group overlay, logs one frame, applies, publishes
   reads     local, any node: one mvcc snapshot; Get and Scan at X, no locks
   remote    pkg/client routes writes → primary, reads → any node with AT_LEAST; the
             replica executes the primary's frames with the same mvcc.Apply
   tasks     GC as budgeted maintenance steps; checkpoints in the background
        │
        ▼
4. STORAGE ENGINE                                                (blueprint tiers 3 and 4)
   transaction manager   LSN order, snapshot isolation, OCC validation (sequencer, mvcc)
   lock manager          none: one writer and immutable snapshots, so nothing waits
   access methods        keys (order-preserving encoding) · engine (interface) ·
                         btree (copy-on-write B+tree) · mvcc (versions, visibility, GC)
   buffer manager        none in Stage 1 (the tree lives in memory); a page cache with
                         clock eviction in Stage 2 (M6)
   recovery manager      redo-only: wal (checksums, torn tail) · checkpoint · mvcc.Apply ·
                         node (startup order)
   files                 WAL segments and checkpoints, through internal/sim's FS; later an
                         object-store archive (M9) and a raw block device (M8)
        │
        ▼
   internal/sim: the disk, real or simulated (the network with the replica, M5+);
   pkg/simrand: randomness (public, so the BFF can share it)  (blueprint tier 5)
```

| Layer | Component | Klebase | When |
|---|---|---|---|
| Transport | Client connections | `internal/server`, `pkg/client`, `bff/` | M4a, M5 |
| Transport | Cluster connections | `internal/replica` (`FrameSource`), WatchWAL, AckWAL | M5+ |
| Query processing | Parser | Protobuf decoding and validation; no query language | M4a |
| Query processing | Optimizer | **None**: each request is already a plan | — |
| Query processing | Name and permission resolution | `internal/catalog`, `internal/auth` | M3, M4b |
| Execution | Local writes | `internal/sequencer` | M3 |
| Execution | Local reads | `internal/mvcc` snapshots | M2 |
| Execution | Remote | `pkg/client` routing; the replica's apply loop | M4a, M5+ |
| Storage | Transaction manager | `internal/sequencer` (OCC, group commit), SDK transactions | M3, M4a |
| Storage | Lock manager | **None**: single writer, OCC, immutable snapshots | — |
| Storage | Access methods | `internal/keys`, `internal/engine`, `internal/btree`, `internal/mvcc` | M2 |
| Storage | Buffer manager | **None in Stage 1**; page cache in Stage 2 | M6 |
| Storage | Recovery manager | `internal/wal`, `internal/checkpoint`, `mvcc.Apply`, `internal/node` | M1–M3 |
| Below all layers | Simulation substrate | `internal/sim` | M1 |

The three "none" rows are deliberate: a key-value API needs no optimizer, a
single writer with optimistic validation needs no locks, and an in-memory tree
needs no buffer manager. Why each was left out
is in [Deliberately not built](#deliberately-not-built-reasons).

### Where each idea lives

| Idea | Package | Milestone |
|---|---|---|
| Fake disk with crashes | `internal/sim` | M1 |
| Log frames and recovery | `internal/record`, `internal/wal` | M1 |
| Sorted keys and the tree | `internal/keys`, `internal/engine`, `internal/btree` | M2 |
| Versions, snapshots, time travel | `internal/mvcc` | M2 |
| One writer, conflicts, GC | `internal/sequencer` | M3 |
| Stores and dropping them | `internal/catalog` | M3 |
| Opening a directory: lock, checkpoints, recovery, old files | `internal/node`, `internal/checkpoint` | M3 |
| API, users and sessions, replica | `internal/server`, `internal/auth`, `internal/replica` | M4a, M4b, M5+ |
| The only way into the database | `pkg/client` (Go SDK), `proto/klebase/v1` | M4a |
| BFF and Web IDE | `bff/` (module `klebase-bff`), `web/` | M5 |
| Crash recovery, redo-only (whole committed frames, no undo) | `internal/wal`, `mvcc.Apply`, `internal/checkpoint`, `internal/node` (known issue 31) | M1–M3 |
| Buffer manager: none in Stage 1 (the tree lives in memory); page cache with clock eviction in Stage 2 | Stage 2 engine | M6 |

## Blueprint

```text
====================================================================================================
[ TIER 1: CLIENTS & CONNECTIONS (transport, client side): BFF, Web IDE, Go SDK ]
  Web UI (React + Vite) ──bff.v1──▶ BFF ──pkg/client──▶ nodes  |  Go programs ──pkg/client──▶
  nodes  |  grpcurl ──klebase.v1──▶ nodes (admin). Connect-RPC, binary protobuf (JSON in dev)
  Request : store       = name (every data RPC; one implicit user database)
            consistency = LATEST | AT_LEAST(token)
            read_at     = X (optional; time-travel read at LSN X)
            header "authorization: Bearer <session token>" (every RPC except Login, Status,
            Health); the replica uses the replica token
  Response: token {applied_lsn}, read_lsn, served_by {primary | replica}
  Every record carries version = begin_lsn of its last change.
  SDK = client.Conn (one per cluster) + client.Session (one per user: its session token and
  its latest AT_LEAST token, sent by default); pkg/client is the only way programs reach the
  database (grpcurl is the operator's manual path) and never imports internal/
  SDK Insert(k, v) = Put + must_not_exist(k): fails if k exists (key uniqueness); Update(k, v)
  = Put + must_exist(k): fails if it does not; Put stays an upsert. Unique field
  values come with unique indexes (after M5)
  SDK transactions: Begin → Get/Scan at one read_lsn, Put/Delete buffered → Commit = one
  Batch that checks every key read and written; ABORTED → the caller retries (see Tier 2);
  one store per transaction, because a Batch covers one store

  Web IDE
   1. Record editor: edit several records of one store; Save = one Batch with
      unmodified_since(read_lsn) on every key written (flow 3). "Simulate Concurrent Edit"
      commits a competing write first, so the Save fails with ABORTED and the UI shows the
      current values; the user decides.
   2. Time-travel slider: pick any X ≥ gc_horizon (demo retention 10 min, mapped to LSNs
      through the (lsn, time) samples in Status); every view re-renders as of X.
   3. Replication panel (M5+): primary applied_lsn vs replica applied_lsn, lag, re-seed status;
      kill / restart (M5) and promote (M5+) buttons call the BFF's Demo service (--demo only).
   Telemetry numbers come from Status; the crash-loop simulation is shown as a recording of
   the 10,000-seed test, not run from the UI; stores are managed with grpcurl or the SDK.
  BFF (bff/, Go module klebase-bff; imports only pkg/client, pkg/simrand's Rand, gen/klebase/v1 and its own code)
   • serves the built UI and its own UI-shaped API bff.v1 (Auth, Records, Timeline, Cluster,
     Demo) from one origin; the browser is generated from bff.v1 only
   • Auth.Login → pkg/client Login → the Klebase session token stays in the BFF session;
     the browser gets only __Host-session (HttpOnly; Secure; SameSite=Strict), 30 min idle,
     12 h at most
   • every bff.v1 call: session from the cookie, Origin check, Connect protocol header, then
     pkg/client on that user's Session; Klebase still checks the user's grants
   • headers: CSP default-src 'self'; script-src 'self'; object-src 'none'; base-uri 'none';
     frame-ancestors 'none'; require-trusted-types-for 'script'; nosniff; no-referrer
   • --demo: runs the nodes (one in M5, two from M5+) as child processes, loopback only, and
     adds Demo.Kill, Restart and Promote (M5+) for superusers; without --demo the BFF never controls nodes
====================================================================================================
                                               │ HTTP/1.1 + h2c, one port; TLS ends at a proxy
                                               ▼
====================================================================================================
[ TIER 2: TRANSPORT (server), QUERY PROCESSING & TRANSACTION RULES (same binary on every node) ]
  RPC  data   : Batch (the only write; Put, Insert, Update, Delete are SDK functions) · Get ·
                RangeScan (IndexScan after M5)
       schema : CreateStore · DropStore · ListStores
       auth   : Login · LogoutAll · ChangePassword · WhoAmI
       users  : CreateUser · DropUser · ListUsers · Grant · Revoke
       ops    : WatchWAL(from_lsn) · AckWAL(lsn) · FetchCheckpoint · Status · Health

  Batch rules
   • a Batch = one store + list of conditions (key, expected_version | must_exist |
     must_not_exist | unmodified_since L, i.e. no version of key newer than L) + list of Put/Delete
   • the sequencer re-checks at commit that the Batch's store_id is live (committed state ∪
     group overlay); a dropped store → NOT_FOUND, so no write lands in a swept prefix
   • every condition is evaluated against the state BEFORE the batch; then all writes apply
   • the same key twice in the write list → INVALID_ARGUMENT
   • all-or-nothing: one failed condition → ABORTED, nothing written

  Isolation (documented in the README exactly like this)
   • reads: snapshot isolation at read_lsn X
   • writes: per-key compare-and-set; lost updates are impossible on checked keys
   • write skew is prevented only when the client checks every key it read
   • no phantom protection: a range that was read is not re-validated

  Interactive transactions (optimistic, in the SDK; no server state)
   • Begin fixes read_lsn X; Get and Scan read at X; Put/Delete are buffered in the SDK
   • Commit sends one Batch with unmodified_since(X) on every key read and every key written,
     so blind writes need no extra Get → write skew is prevented for keys read with Get
   • ranges read with Scan are not re-validated (no phantom protection, as above)
   • a transaction older than the retention fails with OUT_OF_RANGE
   • no locks and no Begin/Commit RPCs: to the server, a transaction is just a Batch

  Authentication and access (users inside the database; one static token for the replica)
   • users, password hashes (PBKDF2-SHA256, 600k iterations, 16-byte salt), token_epoch and
     grants live in the system database (db_id 0): durable, versioned and replicated
   • first start (empty WAL, primary only): superuser admin from admin_password_file
   • every user has a user_id from a counter, never reused
   • Login → session token = user_id ‖ token_epoch ‖ expiry (12 h) ‖ HMAC-SHA256 (key from
     hmac_key_file, the same on every node): any node verifies it without a session table;
     a re-created user gets a new user_id, so old tokens never revive
   • every RPC reads the user's grants and token_epoch at applied_lsn: Revoke and DropUser
     apply on the next call; ChangePassword and LogoutAll bump token_epoch (ending every
     token of that user); closing a session only forgets the token on the client
   • grants: READ < WRITE < ADMIN per store or *, stored by store_id; superusers do store
     and user admin; the last superuser cannot be dropped; permission before existence
   • unknown users are checked against a dummy hash, so Login time does not reveal them
   • Login limits on the node itself (not only in the BFF): attempts per user and per
     caller address, and a cap on concurrent PBKDF2 checks → RESOURCE_EXHAUSTED, so password
     guessing and CPU exhaustion fail for Go programs and grpcurl too
   • replica token (replica_token_file): WatchWAL, AckWAL and FetchCheckpoint only
     (the streams carry every store); compared as SHA-256 digests with subtle.ConstantTimeCompare
   • secret files (admin_password_file, hmac_key_file, replica_token_file) are named in
     klebase.conf, which never holds the secret itself; readable by group or others → refuse to start
   • Status, Health and /metrics: no token; only counters, LSNs, (lsn, time) samples and the
     role, never store names or keys

  Limits and lifecycle (klebase.conf, one key = value per line; the only source of settings)
   • fixed: key 1 KiB, value 1 MiB, 1 000 writes and 1 000 conditions per Batch, message 4 MiB
     (specs/api.md, A2); setting: 1 000 connections; over a limit →
     INVALID_ARGUMENT or RESOURCE_EXHAUSTED, before the sequencer sees it
   • the replica link has its own limit: one WatchWAL message holds one frame, up to
     max_frame_bytes + 64 KiB
   • SIGINT/SIGTERM: stop accepting, finish the open group, fsync, close the WAL, exit

  Transport and TLS (TLS is not built in: it ends at a proxy)
   • one port serves HTTP/1.1 and h2c (http.Server.Protocols with HTTP1 + UnencryptedHTTP2,
     standard library since Go 1.24): browsers never speak h2c, and
     Connect unary and server-streaming calls work over HTTP/1.1
   • in production a TLS-terminating proxy (Caddy, nginx, Envoy) sits in front of clients,
     and a TLS sidecar on each end protects the replica link
   • listening on a non-loopback address logs a warning at start: without the proxy,
     passwords and session tokens cross the network in clear

  Reads and deadlines
   • every read takes ONE Snapshot and uses only it; each snapshot records the gc_horizon
     it was built with; X < snap.gc_horizon → OUT_OF_RANGE (no race: the snapshot is
     immutable)
   • X > snap.LSN(): a replica waits as for AT_LEAST(X) (bounded, else DEADLINE_EXCEEDED);
     the primary answers FAILED_PRECONDITION. For reads, OUT_OF_RANGE only means "below
     gc_horizon"
   • Stage 1: client RPC reads run under a 30 s context deadline → DEADLINE_EXCEEDED; this
     bounds the memory a hung reader keeps alive through its old root (up to a full old
     copy of the tree). Checkpoints and re-seeding take no deadline. No registry is needed:
     the old root still holds every version the read can see, whatever GC does meanwhile
   • RangeScan is paged: each page is a short read at the same fixed read_at, resumed from
     the last key, so a long scan never hits the deadline
   • Stage 2: Release() feeds a reader registry; GC never advances past the oldest
     registered X, and freed pages wait for older readers (see Stage 2)

  IndexScan(idx, range, X) (deferred until after M5; the design is kept)
   • walk index entries (attr, K, lsn) in order; skip K if it equals the previous K
   • load the row of K visible at X
   • emit only if row.attr == entry.attr AND pred(row) holds
     → each row comes out exactly once, from the one attribute group matching its value at X;
       stale entries are filtered; no seen-map, constant memory

  Routing
   • writes on a replica → FAILED_PRECONDITION with the primary's address
   • AT_LEAST(token) on a replica: wait until applied_lsn ≥ token (bounded), else
     DEADLINE_EXCEEDED
   • promote: stop the replica and restart it with role = primary; startup opens a new
     segment with timeline + 1. There is no promote RPC, so no token can trigger it
====================================================================================================
                                               │
                                               ▼
====================================================================================================
[ TIER 3: EXECUTION ENGINE (writes): SEQUENCER, one goroutine; nothing else changes the tree ]
  Input queue of two group kinds:

  A) CLIENT WRITE GROUP (every Batch waiting when the previous group ends, up to the frame limits; no timer)
     1. validate each Batch against  committed state ∪ writes accepted earlier in this group
        conflict → that Batch gets ABORTED; accepted → its writes join the group overlay
        a Batch that would push the frame past max_frame_bytes closes the group first and is
        validated in the next one; a Batch with no writes is refused until the SDK needs it
        (M4a): then it is checked against committed state only (never the overlay) and
        answered at once with token = applied_lsn, without an LSN; a group with
        no accepted Batch is never written
     2. assign consecutive LSNs (one per Batch), encode the group as ONE frame stamped with
        commit_unix_ms = max(previous, now), one write() + File.Sync()
        a failed write or sync poisons the log: every Batch in the group gets UNAVAILABLE
        ("outcome unknown", never ABORTED: the frame may be durable), the node stops
        accepting writes, and only a restart (recovery) decides what survived
     3. apply the whole group to the tree (copy-on-write path copying)
     4. publish ONE immutable {root, lsn, gc_horizon, clock samples} through a single atomic.Pointer; never
        two stores (a reader could pair an old root with a new LSN). gc_horizon is the
        horizon of the last applied SetHorizon op, on every node
     5. ack each client with token = its LSN
  B) MAINTENANCE TASK STEP
     GC and (after M5) index backfill: each resumes from its own cursor, looks at ≤ 64
     entries (GC: more after a large group, specs/gc.md, GC9), then yields to client groups
  Checkpoints need no step here: taking the current Snapshot is one atomic read, and the
  file is written by another goroutine (internal/node)

  Time index: every frame carries commit_unix_ms, so (lsn, time) pairs, one per second with a
  commit, are rebuilt by replay; the checkpoint holds the older ones. They are in the Snapshot
  and reach the replica with the primary's clock; they map "10 minutes ago" to an LSN for the
  slider. Retention uses the monotonic clock instead.
  Readers only ever take X ≤ applied_lsn, so they can never see a half-applied group.
====================================================================================================
              │ fsynced frames                                        ▲ WatchWAL(applied_lsn + 1)
              ▼                                                       │
┌─────────────────────────────────────────────────┐   ┌───────────────┴─────────────────────────────┐
│ PRIMARY                                         │   │ REPLICA (read-only, asynchronous)           │
│ • sequencer, WAL, tree as above                 │──▶│ • stream frames → append to own WAL → fsync │
│ • WatchWAL serves from the LSNs it still holds; │   │ • Apply(), the same code as crash recovery  │
│   older from_lsn → OUT_OF_RANGE                 │   │ • publishes its own applied_lsn             │
│ • tracks each replica's acknowledged LSN        │   │ • OUT_OF_RANGE → FetchCheckpoint,           │
│   for the retention rule                        │   │   load it, resume streaming (re-seed)       │
│                                                 │   │ • reconnects with backoff                   │
│                                                 │   │ • manual promote; no automatic failover     │
└─────────────────────────────────────────────────┘   └─────────────────────────────────────────────┘
  Stated trade-off: a write acknowledged by the primary can be lost if the primary dies before
  the replica receives it. Automatic failover needs consensus (Raft: the M7 stretch).
====================================================================================================
[ TIER 4: STORAGE ENGINE: access methods, recovery, files (per node, written from scratch) ]

  WAL — segmented, append-only
   frame = [ len u32 | crc32c u32 (over segment_id ‖ len ‖ body) | body ]   one frame = one group
   body  = [ fmt u8 | first_lsn u64 | commit_unix_ms i64 | batch_count u16 | batches… ]
   batch = [ op_count u16 | ops… ]; batch i has LSN first_lsn + i; ≤ 65,535 of each
   op    = [ type u8 | db_id u32 | store_id u32 | key_len u16 | key | value_len u32 | value ]
           key_len ≥ 1: the encoder rejects an empty key
           Put = 1 · Delete = 2 (no value_len, no value)
           SetHorizon = 3: [ type | db_id = 0 | store_id = 0 | horizon u64 ] (no key), the only
           op of its group and taking one LSN. mvcc.Apply publishes the horizon and errors on
           one that goes backwards or exceeds its batch's LSN
           RemoveStore = 4: [ type | db_id | store_id ] (no key), never the only op of its
           batch. mvcc.Apply removes every entry of the store
           an unknown type, batch_count = 0 or op_count = 0 is corruption (ErrCorrupt)
   all integers are big-endian (WAL, keys, checkpoints); len ≤ max_frame_bytes = 8 MiB, a
   format constant (never a setting), checked before any allocation
   magic = 0x4B4C4253 ("KLBS"); fmt starts at 1 (0 is invalid, so zero-filled pages never
   pass "fmt matches"); the first timeline is 1
   header   = [ magic u32 | fmt u8 | timeline u32 | segment_id u64 (random) | first_lsn u64
              | crc32c u32 ] (29 bytes, fixed); every frame's fmt must equal its segment's
              fmt, and a new fmt starts a new segment; segment_id is drawn again at creation
              while crc32c(segment_id ‖ len = 0) = 0, so a zero-filled tail always fails its CRC
   segment  = [ header | frames… ], at most 64 MiB, file <timeline>-<first_lsn>.wal (hex);
              header first_lsn = its first frame's first_lsn; segment N+1's first_lsn must be
              segment N's last LSN + 1, and its timeline must be ≥ segment N's; promote always
              starts a new segment with timeline + 1; an empty segment's last LSN is its
              first_lsn − 1
   bad header: in the last segment, a file no longer than the header is an unfinished
              creation → delete it; any other bad header → ErrCorrupt. A valid header-only
              last segment is deleted too (its header or directory entry may never have been
              synced). If no segment is left, a new one is created (create → Sync file → Sync
              directory) with first_lsn = last recovered LSN + 1, or 1 if the log is empty
   segment_id in the CRC: a frame CRC'd with another segment's id (copied from another
              segment, or forged inside a stored value) fails its CRC; segment_id is random
              and never exposed, so a client can forge one only by chance (2⁻³² for each try)
   WatchWAL ships [ len | crc32c(len ‖ body) | body ]; the replica checks it, then re-frames
              with its own segment_id before appending
   rotation = create the next segment with its header → Sync it → Sync the directory → only
              then write to it (the full one is already synced, frame by frame). Segments
              are never preallocated or recycled, so no stale valid frame can sit after the
              tail
   sync     = File.Sync (F_FULLFSYNC on macOS, fsync on Linux); never fdatasync (not on darwin)
   recovery: read frames in order, checking CRC and consecutive LSNs.
             bad frame = len over max_frame_bytes or past the end, a tail shorter than the
             8-byte len|crc prefix, or a CRC mismatch (a len too short to decode is decided
             by the CRC alone). A frame
             whose CRC verifies but whose body fails to decode (wrong fmt, unknown type, zero
             count, key_len = 0, SetHorizon not alone, a length that overruns the body, trailing bytes)
             was written intact: always ErrCorrupt, never torn. Each package owns its own
             sentinel (record.ErrCorrupt, wal.ErrCorrupt, keys.ErrCorrupt), matched with
             errors.Is; wal wraps a record decode error so it also matches wal.ErrCorrupt
             A bad frame in the last segment with no valid frame after it is a torn tail
             (never acknowledged): truncate there. Truncated or not, Sync the last segment
             before recovery returns (an unsynced truncate may revert on a crash, and a
             killed process leaves unsynced bytes readable); a failed Sync there returns
             the I/O error. Anything else (a bad
             frame in an earlier segment, a valid frame after a bad one, an LSN gap) is
             corruption: refuse to
             start with ErrCorrupt. Before the first append (known issue 22),
             recovery rewrites the last segment, header included, in place (same bytes, so
             the pages are dirty again) and Syncs it: after a failed fsync, Linux marks the
             pages clean, so a restarted process reads never-durable bytes from the page
             cache and a plain Sync persists nothing; acknowledging frames after them would
             turn a later power loss into "valid frame after a bad one"
             "valid frame after": scan every later offset of the segment for a candidate (fmt
             matches unless len = 0, len ≤ max_frame_bytes and ≤ remaining bytes); only
             candidates get a CRC
             check, calculated from saved CRCs of parts of the tail, so fake headers in
             stored values cannot make the scan quadratic. A CRC finds accidents, not
             attacks: a fake frame passes only by chance (2⁻³²), because clients do not know
             segment_id. A group is written only after the previous Sync, so a torn tail is
             always the last frame; a tail longer than one frame is ErrCorrupt, with no scan
             Limit: a bit flip in the LAST synced frame looks exactly like a torn tail and is
             truncated. No log that syncs once per commit can tell them apart; the guarantee
             covers every other frame
   crash model (an assumption, stated in the README too): a later write never damages bytes
             that were already synced (sectors are overwritten atomically); only bytes written
             after the last Sync can be lost or garbled. Frames are not padded
   retention: keep segments from min(older checkpoint's lsn, replica's acked lsn).
              Over max_wal_bytes, ignore the replica (it re-seeds); never delete below the
              older checkpoint's lsn: if still over the cap, start a checkpoint

  B+tree — own implementation, in memory (Stage 1)
   • immutable nodes: Apply copies the path leaf → root and returns a new engine.Snapshot;
     btree publishes nothing
   • readers take one mvcc.Snapshot (one atomic load), then walk with no locks; Go's GC frees
     unreachable nodes
   • internal/engine is only extended for Stage 2 (DurableLSN; on-disk copy-on-write pages)

  Engine and MVCC layers (the only way upward code sees the tree)
   • internal/engine holds the interfaces plus the Mutation and iterator types (standard
     library only): engine.Snapshot =
     Get(ctx, k) · Seek(ctx, k) → raw ordered iterator (checks ctx every 64 raw entries; Get takes
     ctx for one signature but, in memory, need not check it) · Release() ·
     Apply([]Mutation) → (new engine.Snapshot, error) (pure: publishes nothing). DurableLSN() waits
     for Stage 2
   • internal/btree implements engine.Snapshot as an MVCC-unaware ordered byte map;
     btree.Empty() returns the first snapshot
   • mvcc (internal/mvcc) owns the only atomic.Pointer and the one Apply(group) that recovery,
     the sequencer and the replica's apply loop all call (one caller per node at a time);
     it adds visibility at X, the GC rule, index maintenance and the checkpoint walk on top
     of the raw iterator. mvcc.Snapshot = Get(ctx, key, X) ·
     Scan(ctx, range, X) · LSN() · GCHorizon() · Samples() · LSNAt(second) · Release(),
     published as one {engine snapshot, lsn, gc_horizon, clock samples}
   • reads, IndexScan, checkpoints and re-seeding use an mvcc.Snapshot, never a root; another
     engine (Stage 2 pages, an LSM) supplies only ordered bytes and snapshots, so oracle
     check 3 and GC are written and tested once
   • Release() is a no-op in Stage 1; in Stage 2 it lets the reader registry free pages

  Key encoding — order-preserving, no length prefixes
   enc(s)    = s with each 0x00 → 0x00 0xFF, followed by 0x00 0x01
   prefix    = db_id u32 ‖ store_id u32 ‖ space u8
               space: 0x01 primary · 0x02 secondary · others reserved (unknown → ErrCorrupt)
   primary   = prefix(0x01) ‖ enc(user_key) ‖ ^begin_lsn (u64 big-endian, bits inverted)
               → tag u8 ‖ value: mvcc writes 0x01 = live value, 0x00 = tombstone (no value),
                 so Put(K, "") and Delete(K) store different bytes
   secondary = prefix(0x02) ‖ idx_id u32 ‖ enc(attr_val) ‖ enc(user_key) ‖ ^begin_lsn → ∅
               enc(attr_val) ≤ 1 KiB: a Put whose indexed attribute exceeds it → INVALID_ARGUMENT
   ⇒ byte order = database, store, space, then user_key ascending, newest version first
   ⇒ primary and secondary entries share one tree and never collide; one store is one
     contiguous range, so DropStore cuts out a single range
   db_id: 0 = system database, 1 = the one user database; more databases later need no
     format change
   e.g. enc("a") = 61 00 01  <  enc("ab") = 61 62 00 01

  Stores (namespaces)
   • catalog in the system database (db_id 0): store name → store_id, and one
     entry for each id that exists (docs/specs/catalog.md); ids come from
     a counter and are never reused, so a new store never sees an old one's versions
   • every read and write is confined to its db_id ‖ store_id prefix; indexes belong to a store
   • names resolve at applied_lsn, data is read at X; stores cannot be renamed
   • DropStore: one Batch removes its catalog entries and its whole range (RemoveStore), at
     every LSN: only data of existing stores time-travels. Everything shares one
     WAL, one LSN sequence and one sequencer

  Writes (index entries only after M5)
   • Put(K, v) at lsn L: insert primary (K, L) → v; for each index i insert (i, attr_i(v), K, L)
   • Delete(K) at lsn L: insert primary (K, L) → tombstone (index entries are filtered on read)

  Visibility
   the version of K visible at X = the first entry for K whose begin_lsn ≤ X;
   a tombstone there means "not found"; end_lsn is never stored (it is the next newer entry)

  GC (runs as a maintenance task)
   gc_horizon = the newest LSN that is at least 10 minutes old, measured with the monotonic
   clock since the start of the process (specs/gc.md, GC4, GC5), never with commit_unix_ms;
   Stage 2: min(that, oldest registered X)
   the primary logs each advance as a SetHorizon op; a replica never computes a horizon of its
   own: it publishes gc_horizon only from applied SetHorizon ops and runs local GC up to it
   invariant: Apply() is the only change driven by the log. GC and backfill are
   not logged, so they may never change a read at any X ≥ the published gc_horizon
   for each key K under the cursor:
     keep every version newer than the horizon, plus the newest version ≤ the horizon;
     drop older versions; if that kept version is a tombstone, drop it too
     for each dropped version v: delete (i, attr_i(v), K, v.begin_lsn) from every index

  Checkpoints
   file = [ header {magic, fmt, gc_horizon, sample count} | clock samples… | sorted entries… |
            end mark | crc32c ]; the LSN is in the name, <lsn>.ckpt (specs/checkpoint.md)
   written every 5 minutes, or when the log has 16 segments (1 GiB), if there are new commits
   written from a frozen Snapshot (in Stage 1, a root): temp file → fsync → rename → fsync dir
   the frozen root is immutable and kept alive by Go's GC, so the writer needs no lease and
   no coordination with GC steps
   keep the 2 newest; WAL retained from the OLDER one's checkpoint_lsn
   startup: load the newest checkpoint whose CRC verifies (else the previous one),
            then replay the WAL from checkpoint_lsn + 1. Before anything else, lock the
            directory with flock: a second node gets an error (specs/node.md, N12)

  Stage 2 (future work): 4 KB slotted pages, copy-on-write, two alternating
  meta pages {root, lsn, freelist, crc}; page cache = one preallocated pointer-free slab +
  map[pageID]frameIdx + clock eviction (the GC never scans the slab).
  Page reuse: a page freed at LSN T returns to the freelist only after every reader and
  checkpoint that started before T has finished (the lease registry decides), because on
  disk, unlike in memory, a freed page is overwritten.

  Future storage backends (stretch; M9 needs only M3, M8 needs M6; each behind an
  interface with a real and a simulated implementation, so the crash tests cover it;
  open points in known issue 32)
   • M9 object storage (archive, never the live WAL): ObjectStore = Put · Get · List ·
     Delete on whole objects; a successful Put is durable, there is no fsync and no partial
     write. Implementations: local directory, S3-compatible (new dependency, ask first),
     simulated (failed Puts, slow listing)
     - archive: every finished, synced WAL segment and every checkpoint is uploaded;
       retention deletes a local segment only after its archive Put succeeded
     - point-in-time recovery: restore the newest archived checkpoint before T, then
       replay archived segments up to the last frame with commit_unix_ms ≤ T
     - a new replica can bootstrap from the archive instead of the primary
     - the live WAL stays on block storage: it needs fsync and appends
   • M8 block device (the Stage 2 page store without a filesystem): BlockDevice =
     ReadAt · WriteAt (4 KiB aligned) · Flush · Size. Implementations: file-backed (the M6
     default), raw device with O_DIRECT (Linux and FreeBSD; macOS has F_NOCACHE),
     simulated (torn pages, failed flushes)
     - gains: no double caching (OS page cache + Klebase's own); Klebase owns the layout
     - costs: aligned buffers, platform-specific code, Klebase orders its own flushes;
       the WAL stays a file
====================================================================================================
[ TIER 5: BELOW ALL LAYERS: DETERMINISTIC SIMULATION (internal/sim) & OBSERVABILITY ]
  Built: FS and Rand, each real and simulated. Time: Go's testing/synctest gives tests a fake
  clock, so there is no Clock interface. Later: Net, the replica link (M5+). Every simulated
  run replays by seed.

  Faults (the link, the replica and the hanging client come with their parts): crash at any write · process restart (unsynced bytes stay readable) · torn frame ·
          unsynced pages persisted out of order ·
          fsync error (log poisoned; the unsaved pages look clean) · bit flip
          in WAL, segment header or checkpoint ·
          full disk · dropped, delayed or reordered link · replica down longer than WAL
          retention · client hangs mid-scan · CAS races inside one group

  Oracle (checked after every run against a plain map-of-versions reference model)
   1. after a crash, recovery restores every acknowledged write, refuses to start with
      ErrCorrupt, or returns an injected I/O error (crash and recover again); it never
      silently drops one (except a bit flip in the last synced
      frame, see WAL); on seeds without bit flips, recovery never returns ErrCorrupt
   2. a Batch is all-or-nothing
   3. Get/RangeScan at X equal the reference model at X
   4. IndexScan at X equals the reference model's filtered rows at X, each row once (after M5)
   5. of two conflicting CAS writes, at most one commits, including inside one group
   6. the replica's history is always a prefix of the primary's history
   7. a read that started at X ≥ gc_horizon returns the same result whatever GC does meanwhile,
      and after every GC step a fresh snapshot equals the reference model for every X in
      [gc_horizon, applied_lsn], also after a checkpoint and recovery
   8. no index entry outlives the primary version it points to (after M5)
   9. a corrupt newest checkpoint still recovers with no acknowledged write lost
  10. no read or scan returns an entry from another store; dropped data is never visible
      again, even after a new store with the same name is created
  11. every RPC except Login, Status and Health fails without a valid session token and
      grant (WatchWAL, AckWAL, FetchCheckpoint: the replica token), on primary and replica (M5+)
  12. an SDK transaction commits only if, for every key it read with Get or wrote, the value
      visible at commit equals the value visible at its read_lsn

  Observability: OpenMetrics via prometheus/client_golang (server only, never the engine):
  commit/read p50/p99, group size, fsync latency, applied_lsn per node, replica lag, WAL bytes,
  live versions, GC horizon; plus a structured log per group.
====================================================================================================
DELIBERATELY NOT BUILT (reasons below the blueprint)
  automatic failover before M7 · sharding · BOUNDED staleness reads · locking (pessimistic)
  transactions · server-side transaction sessions · range (phantom) validation ·
  built-in TLS and client certificates (use a proxy) · login by certificate ·
  disk watermarks · PITR (until M9) · foreign keys / table relations · engine per store ·
  multiple databases · renaming stores · in-process (embedded) client · query language
  and optimizer · buffer manager (until M6)
====================================================================================================
```

## Build order

Weeks are the original plan; the parts of weeks 1 to 3 are built. The state of each milestone is
in [MILESTONES.md](MILESTONES.md).

| Week | Deliverable | Done when |
|---|---|---|
| 1 | WAL framing and recovery (one segment; rotation in week 3), op type tags, plus a `internal/sim` filesystem with torn writes and failed fsyncs (decoder fuzzing: week 2) | A crash-loop test over 10,000 seeds loses no acknowledged frame |
| 2 | Copy-on-write B+tree, key encoding with `db_id ‖ store_id` prefixes, visibility rules, snapshot reads, context cancellation; WAL decoder fuzzing | Oracle check 3 passes against the reference model; a Scan with a cancelled context stops with `ctx.Err()`; fuzzing finds no panic |
| 3 | Sequencer with group commit and OCC, Batch rules, maintenance tasks (GC), checkpoints, WAL rotation, stores | Oracle checks 1, 2, 5, 7, 9 and 10 pass |
| 4 | M4a + M4b: Connect-RPC API, users, grants and session tokens, SDK Conn and Session, limits, config file, graceful shutdown, SDK transactions | Oracle checks 11 and 12 pass |
| 5 | BFF (`bff.v1`, `--demo`), Web IDE, metrics, README and one benchmark, then the demo | A 3-minute demo video |
| M5+ | `WatchWAL`, the replica, re-seeding, promote, AT_LEAST reads; then indexes | Oracle checks 6, 11 and 12 pass with the link faults turned on; then 4 and 8 |

## Design decisions

1. **Why a single writer.** Validation, LSN assignment and applying changes all happen in one
   place, so there are no write–write races to reason about. Group commit spreads the cost of
   each fsync over many batches.
2. **Why a WAL as well as checkpoints.** Each commit needs one sequential fsync instead of
   rewriting the tree, and the same log is the replication stream.
3. **Why copy-on-write.** Readers need no locks, any root is a consistent snapshot, and the
   Stage 2 on-disk format uses the same idea.
4. **Why no `end_lsn`.** A version's end is just the next newer version, which sits next to it
   in key order.
5. **Why asynchronous replication.** It is simple and the trade-off is stated honestly. Raft is
   the next step.
6. **Why snapshot reads need no locks, and when that stops being true.** In memory, a
   copy-on-write root is immutable and Go's GC keeps it alive, so a reader or checkpoint
   walking it needs no coordination. On disk, freed pages are reused, so the lease registry
   must hold back page reuse until older readers finish (as in LMDB and bbolt).
7. **How IndexScan avoids duplicates.** A row is emitted only from the attribute group that
   matches its value at X, so it can come out once at most.
8. **Why stores are key prefixes.** One WAL, one LSN sequence and one sequencer serve every
   store, so commit, replication and recovery do not change; the catalog lives in the same
   tree and gets MVCC and replication for free. Store ids are never reused, so a drop is one
   batch with a catalog write and a range cut, and a re-created name never sees old data. The key
   keeps a `db_id`, so databases can be added later without a format change.
9. **Why users live in the database and the BFF only routes.** Users and grants in db 0 get
   MVCC, replication and recovery for free, and one set of rules covers every client: Go
   programs through `pkg/client`, the browser through the BFF. HMAC session tokens let any
   node verify a token without a session table, so reads can go to the replica. The BFF
   keeps the token on the server, so script injected into the UI cannot steal it.
10. **Why interactive transactions live in the SDK.** Validating optimistically through one
    Batch needs no locks and no server state and keeps the single writer. Locking
    transactions would stall the sequencer behind the slowest client.

## Packages and dependency rules

| Package | Holds | May import |
|---|---|---|
| `internal/sim` | FS, real and simulated, with the directory lock (Net in M5+); re-exports `pkg/simrand`'s Rand | `pkg/simrand` |
| `pkg/simrand` | Rand: the OS source and a seeded one (public, so the BFF can use it) | standard library only |
| `internal/record` | Group, Batch and Op types and their encoding | standard library only |
| `internal/wal` | Segments, frames, recovery | `record`, `internal/sim` |
| `internal/keys` | `enc()`, prefixes, space tag | standard library only |
| `internal/engine` | `engine.Snapshot` interface: ordered bytes, pure Apply | standard library only |
| `internal/btree` | Copy-on-write B+tree over raw ordered bytes; no LSNs | `engine` |
| `internal/mvcc` | Published snapshot, Apply(group), visibility, GC rule, clock samples, checkpoint walk; index maintenance after M5 | `record`, `keys`, `engine` |
| `internal/checkpoint` | Checkpoint files | `engine`, `mvcc`, `internal/sim` |
| `internal/catalog` | Stores and index definitions (db 0) | `record`, `mvcc` |
| `internal/auth` | Users, password hashes, grants, session tokens (db 0) | `keys`, `mvcc`, `internal/sim` (randomness for salts) |
| `internal/sequencer` | Groups, validation, maintenance tasks | `record`, `wal`, `mvcc`, `catalog`, `internal/sim` |
| `internal/node` | One open data directory: lock, recovery, checkpoint timer, retention, CreateStore and DropStore | `record`, `wal`, `engine`, `mvcc`, `checkpoint`, `catalog`, `sequencer`, `internal/sim` |
| `internal/replica` | Apply loop over a `FrameSource` interface, re-seeding (the Connect adapter lives in `server`; tests use `sim.Net`) | `record`, `wal`, `mvcc`, `checkpoint`, `internal/sim` |
| `internal/server` | Connect handlers, interceptors (session and replica token), metrics | everything above, Connect-RPC, `prometheus/client_golang` |
| `gen/klebase/v1` | Go code generated from `proto/klebase/v1` (public) | protobuf, Connect-RPC |
| `pkg/client` | Go SDK: Conn + Session, auth, data, transactions; the only way in | `gen/klebase/v1`, Connect-RPC; never `internal/` |
| `cmd/klebase` | Server binary: klebase.conf, wiring | `server`, `node`, `btree`, `internal/sim` (the real runtime) |

Rules: only `cmd/klebase` imports `server`; `wal` and `btree` never import `catalog` or `mvcc`;
`catalog` sits below the sequencer, which checks store liveness at commit; `catalog` and
`auth` never call the sequencer: `node` submits the Batches of `catalog`, and the server those
of `auth`. `pkg/client`
never imports `internal/`. External dependencies (Connect-RPC, protobuf,
`prometheus/client_golang`) live only in `internal/server`, `gen/` and `pkg/client`; the
storage engine uses the standard library only. The table
lists direct imports (checked by `depguard` in `.golangci.yml` for the packages that are
built; a new package adds its rule). Deployment files
(Dockerfile, compose, Kubernetes manifests) live in `deploy/`, outside the Go packages; see
[DEPLOYMENT.md](DEPLOYMENT.md).

### The BFF module (`bff/`, module path `klebase-bff`)

| Package | Holds | May import |
|---|---|---|
| `bff/gen/bff/v1` | Go code generated from `bff/proto/bff/v1` | protobuf, Connect-RPC |
| `bff/server` | `bff.v1` handlers, sessions and cookies, security headers, `--demo` node control | `github.com/fredcamps/klebase/pkg/client`, `.../gen/klebase/v1`, `bff/gen/bff/v1`, Connect-RPC |
| `bff/cmd/klebase-bff` | BFF binary; embeds the web build with `//go:embed all:dist`: `web/` writes it to `bff/cmd/klebase-bff/dist/`, whose committed `.gitignore` (`*`, `!.gitignore`) keeps the folder in a fresh clone but no build output, because `go:embed` cannot reach outside its package directory and fails on a missing folder | `bff/server` |

The database module is `github.com/fredcamps/klebase`. The BFF's module path `klebase-bff`
does not start with `github.com/fredcamps/klebase/`, so Go refuses any import of its
`internal/...` from the BFF (never give the BFF a path under that prefix, such as
`.../klebase/bff`). The BFF is a binary, so it never needs a fetchable path. A `go.work` file at the root joins both modules for
local development; CI runs `go vet` and `go test` in each module, because `go test ./...`
at the root skips nested modules. The web app (`web/`) is generated from `bff.v1` only.

## Deliberately not built: reasons

| Feature | Reason |
|---|---|
| Automatic failover | Needs consensus; Raft is the M7 stretch goal |
| Sharding | One LSN sequence and one sequencer is the core design |
| Bounded-staleness reads | `AT_LEAST` covers read-your-writes; staleness bounds need lag tracking by time |
| Locking transactions | Would stall the single sequencer behind the slowest client |
| Key-value cache (values with expiry) | Redis does this well; it has no durability or transactions to show, and would share memory with the tree |
| Buffer manager (Stage 1) | The tree lives in memory, so there are no pages to cache; the Stage 2 page store (M6) adds one |
| `mmap` to keep data outside Go's heap | It moves the data but does not make it smaller, and memory must then be freed by hand: freeing a value that an old snapshot still reads crashes the process. Today Go's GC frees old nodes safely. Use `GOGC` and `GOMEMLIMIT` instead: with 1 million keys, `GOGC=25` lowered the highest heap from about 350 to 240 MiB (Apple M5). Data larger than memory needs pages on disk (M6) |
| Query language and optimizer | A key-value API sends requests that are already plans (a point or a range on one store); SQL on top would be a separate layer |
| Server-side transaction sessions | Server state breaks replica reads and promote |
| Range (phantom) validation | Costs only the Batches that ask for it, but needs a range-searchable group overlay; phantoms are documented instead. Today: a guard key. Later option: check the range against the keys of recent commits (specs/conditions.md, C-D4) |
| Built-in TLS, client certificates, login by certificate | A TLS-terminating proxy or sidecar does it better (including certificate reload) and keeps "clone, run one command"; revocation (CRL/OCSP) would have to be built |
| Disk watermarks | A full disk is a simulated fault; graceful degradation is out of scope |
| PITR | Needs WAL archiving beyond retention; planned as the M9 stretch (object-store archive) |
| Foreign keys | Belong in a client layer; restricting deletes needs range validation |
| Engine per store | One engine keeps MVCC, GC and checkpoints the same everywhere |
| Multiple databases | Stores already give namespaces; `db_id` stays in the key format, so databases can come later without a migration |
| Renaming stores | Adds a time-travel naming rule and an oracle check, and teaches nothing about storage |
| In-process (embedded) client | `pkg/client` is a network client only; an in-process API would bypass authentication and the single writer's ordering |
| Shared BFF sessions | One BFF keeps sessions in memory; several BFF instances would need sticky sessions or a shared session store |

## Limits of the current version

What a user of the finished M3 must know: one process, no network. The details and reasons are
in the linked spec; "accepted" means that no change is planned.

| Limit | Solution | When | Details |
|---|---|---|---|
| A changed bit in the last log frame looks like a torn write, so that group is lost | A second copy: replica or archive | M5+, M9 | [wal](specs/wal.md), R10 |
| A disk that says "saved" too early can lose acknowledged writes | Choose and test the disk; a replica only limits the damage | accepted | [deployment](DEPLOYMENT.md#choosing-and-testing-the-disk) |
| Linux and macOS only; it does not compile for Windows | Docker or WSL2 on Windows | accepted | [deployment](DEPLOYMENT.md#operating-systems) |
| A dropped store cannot be restored | Restore from the archive | M9 | [catalog](specs/catalog.md), limits |
| With every kept checkpoint damaged and old segments deleted, it does not start | A second copy: replica or archive | M5+, M9 | [retention](specs/retention.md), T7 |
| After a failed write, a failed Sync or a full disk, writes need a restart | The process exits, so that a supervisor restarts it (issue 37) | M4a | [node](specs/node.md), N9, N10 |
| A disk that hangs holds every write | A deadline of 30 s, then "outcome unknown" | M4a | [api](specs/api.md), W2 |
| The log has no hard maximum; 1 GiB only starts a checkpoint | Watch the free space | accepted | [retention](specs/retention.md), limits |
| All data must fit in memory | Pages on disk | M6 | [node](specs/node.md), limits |
| A long read keeps old versions in memory | 30 s deadline, paged scans | M4a | [gc](specs/gc.md), limits |
| A process that never runs for 10 minutes never removes old versions | Fix the cause of the restarts | accepted | [gc](specs/gc.md), limits |
| A batch is at most 8 MiB, a key at most 65,535 bytes | Lower, fixed limits in the server: key 1 KiB, value 1 MiB, message 4 MiB | M4a | [api](specs/api.md), A2 |
| Each checkpoint writes the whole database, and each start loads it | Pages on disk | M6 | [checkpoint](specs/checkpoint.md), limits |
| Many clients can get about half the possible commits (issue 60) | Measure, then maybe a short wait | M5 | [sequencer](specs/sequencer.md), S3 |
| Write skew and phantoms, if a batch has no condition | Conditions in the client or SDK, guard keys | accepted | [conditions](specs/conditions.md), limits |
| Reading by time can be wrong after the clock jumped | Read by LSN | accepted | [clock](specs/clock.md), limits |

## Known design issues

Open problems, each to be settled when its milestone starts; closed rows keep their number.
Rows 33–59 and the additions to rows 9, 14, 19 and 29 come from the 2026-12-26 reviews;
"(uncertain)" marks a finding not yet verified against the text.

| # | Issue | When | Direction |
|---|---|---|---|
| 1 | Closed: the horizon and the clock samples are in the checkpoint, and the log has `SetHorizon` (specs/gc.md, GC7; specs/clock.md, I8) | — | — |
| 2 | Value format unspecified, yet indexes need `attr_i(v)` and db 0 holds structured values | After M5 | The format of db 0 is done (specs/catalog.md). After M5: typed, order-preserving attribute encoding |
| 3 | Index lifecycle: no CreateIndex, no definitions in the catalog, no backfill | After M5 | Index ids never reused, `created_lsn`, backfill as sequencer steps |
| 4 | Closed: the catalog is always the current one, only data has history, and a drop removes all versions at once (specs/catalog.md, CT9, CT10) | — | — |
| 5 | Closed: db 0 has no name, so no store name resolves to it | — | — |
| 6 | Closed: store 1 of db 0 is the catalog, and store 2 is reserved for users and grants (specs/catalog.md) | — | — |
| 7 | Closed: a checkpoint holds every tree entry, the horizon and the clock samples (specs/checkpoint.md; specs/clock.md, I6) | — | — |
| 8 | Closed: a group is every batch waiting when the previous group ends, with no timer (specs/sequencer.md, S-D1) | — | — |
| 9 | Promote has no timeline: the old primary and old `AT_LEAST` tokens diverge silently; a primary that truncates a bit-flipped last frame the replica already holds diverges too; Batch conditions (`expected_version`, `unmodified_since`) carry bare LSNs, so after a promote a Save can pass against a different history (lost update) | M5+ | Timeline is in the segment header from M1; bump it only on a real promote (the node's previous role was replica); add it to `AT_LEAST` tokens and the WatchWAL handshake; the handshake also carries the replica's last LSN and that frame's wire CRC, crc32c(len ‖ body), recomputed by both sides; a different history, or a replica ahead of the primary → stop, never an automatic re-seed (operator `--reseed`, which acts once: only with role = replica and only when the handshake reports a different history, otherwise it is ignored with a log line); a token whose timeline differs from the node's → FAILED_PRECONDITION carrying the node's {timeline, applied_lsn}; `pkg/client` adopts it as its new `AT_LEAST` floor only when it was `served_by` the primary, and then returns a typed "history changed" error to the caller once; from a replica it retries on the primary instead (an LSN alone never proves a shared history across promotes); FAILED_PRECONDITION's three meanings (write on a replica, read in the future, timeline mismatch) are told apart by an error detail; bootstrap the admin only on a primary with an empty WAL, never on a fresh replica; Batch conditions carry the timeline they were read on (a mismatch → FAILED_PRECONDITION), and `unmodified_since(L)` with L > applied_lsn is rejected, never true |
| 10 | A cut-off replica keeps authorizing revoked users; HMAC key distribution undefined | M5+ | Refuse user authentication past a configurable lag limit (off in `--demo`); LogoutAll = token_epoch bump; `hmac_key_file`, the same on every node |
| 11 | Re-seed can loop while checkpoints rotate, and leaves an LSN gap in the replica's own WAL | M5+ | Pin checkpoint and WAL floor during a re-seed; define replica checkpoints; crash-safe order: persist the checkpoint → delete old segments → new segment at checkpoint_lsn + 1 |
| 12 | Replica "acknowledged LSN" is not defined as received or fsynced | M5+ | Fsynced only, sent with `AckWAL` |
| 13 | Key 4 KiB and value 1 MiB limits do not fit 4 KB pages | M6 | Decided: keys have at most 1 KiB (specs/api.md, A-D4). M6 needs overflow pages for values |
| 14 | A replica that writes many frames per Sync can turn a crash into "valid frame after a bad one"; flow 5 says "append; fsync; mvcc.Apply" per frame, and "a torn tail is always the last frame" holds only for that | M5+ | Replica truncates at its first bad frame and fetches the rest again from the primary (re-seed if gone); choose one Sync policy (per frame or per group of frames) before the replica, since it sets the replica's recovery rule |
| 15 | Closed: `unmodified_since(L)` below the horizon is refused; `expected_version` and `must_not_exist` are not affected (specs/gc.md, GC13) | — | — |
| 16 | Closed: nothing is deleted before a process has written two good checkpoints (specs/retention.md, T1) | — | — |
| 17 | Closed: the horizon follows only client batches, and `SetHorizon` is written only when it moves (specs/gc.md, GC4, GC6) | — | — |
| 18 | Split brain under automatic restarts: an orchestrator (Kubernetes) restarts a crashed old primary as primary after a manual promote, so two nodes accept writes | After M5 | Role per node from one controlled source (a ConfigMap), never the pod number; a `fenced` role that serves nothing; a node that starts as primary but finds a *different* history on its peer (timeline, or the CRC at its last LSN) refuses writes; timeline numbers are never compared as "newer". See DEPLOYMENT.md |
| 19 | Node addresses are not defined for orchestrators: "the primary's address" in FAILED_PRECONDITION could be a pod IP that changes on restart, and a replica may keep a stale resolved IP; DEPLOYMENT.md configures clients with Service names while row 28 redirects only to configured addresses, so a write sent to `klebase-read` cannot follow its redirect | M5+ | `advertise_addr` per node (a stable DNS name such as `klebase-0.klebase:7070`) returned in FAILED_PRECONDITION and Status; the replica resolves `primary_addr` again on every reconnect; clients configure the list of `advertise_addr`s, and a Service name is only an entry point |
| 20 | Upgrade compatibility is undefined: during a rolling upgrade a new replica reads frames from an old primary (or the reverse), and the docs do not say which `fmt` versions a binary accepts | After M5 | Each binary reads `fmt` N and N−1 and writes N only after every node runs it; upgrade replicas first, the primary last; the WatchWAL handshake carries each side's highest `fmt`, and a replica that cannot read the primary's `fmt` refuses to stream |
| 21 | BFF sessions live only in its memory: a BFF restart logs everyone out, and a session outlives a Revoke until its next Klebase call | M5 | Accept for one BFF; every bff.v1 call goes through Klebase, which re-checks grants and token_epoch; shared sessions are not built |
| 22 | Closed: recovery rewrites and Syncs the log before the first append, at every start (specs/wal.md, R8) | — | — |
| 23 | "Same history" cannot be proven when `from` is below the primary's WAL floor (the frame whose CRC would be compared is gone), so a primary restarted on an empty disk can still trigger an automatic re-seed | M5+ | Random `cluster_id`, written to db 0 by a primary only, on its first start with an empty WAL, and carried in the WatchWAL handshake: a mismatch → stop; a match with `from` below the floor → re-seed; a replica with no `cluster_id` and an empty WAL may join |
| 24 | "Bump the timeline only on a real promote" has no durable record of the previous role, and recovery deletes a header-only segment, which may hold the only copy of a new timeline | M5+ | A `node_state` file {last role, timeline}, written temp → fsync → rename → fsync directory, before the new segment |
| 25 | "The last superuser cannot be dropped" races: two concurrent DropUser calls each see two superusers and both commit | M4b | A `superuser_count` key in store 2; every Batch that changes it carries `expected_version` |
| 26 | A lagging replica answers a fresh token with a newer `token_epoch` as UNAUTHENTICATED, so the client loops on "log in again" | M5+ | Login returns an `AT_LEAST` token; a token epoch above the stored one waits as for AT_LEAST (bounded) |
| 27 | Closed: the checkpoint header has the clock samples (specs/clock.md, I6, I8) | — | — |
| 28 | The SDK follows a server-supplied `advertise_addr` with the bearer token: a spoofed node harvests tokens, and the BFF becomes an SSRF relay | M5+ | `Conn` redirects only to addresses it was configured with |
| 29 | The node's per-address Login limit sees every BFF user as one address, so one attacker locks out all BFF logins; a per-user lockout lets anyone lock out `admin`; behind an Ingress the BFF's own per-IP limits see every user as the proxy's address, or trust a spoofable `X-Forwarded-For` | M4b / M5 | On the node: a cap on concurrent PBKDF2 checks and a per-user delay, never a lockout; per-IP limits stay in the BFF, which trusts `X-Forwarded-For` only from a configured proxy |
| 30 | Replica GC has no runner (a drop needs none: it is in the log): maintenance tasks live in `sequencer`, which `replica` may not import, so a replica either grows without bound or breaks the dependency rule | M5+ | Move the task steps into `mvcc`, or let `server` drive one shared task runner on both roles |
| 31 | Closed: `internal/node` opens and closes a database, writes checkpoints and deletes old files (specs/node.md) | — | — |
| 32 | The M9 archive is underspecified: with the object store down, retention can never delete a segment, so the WAL grows without a cap; `internal/sim` is standard library only, so an S3 implementation cannot live there; after a promote the archive holds two histories for the same LSNs | M9 | Cap local WAL at `max_wal_bytes` and stop accepting writes past it (never delete unarchived data); the `ObjectStore` interface and its local and simulated versions in `internal/sim`, the S3 adapter in its own package; object names carry the timeline, and restore follows one timeline history |
| 33 | Replication RPCs (WatchWAL, FetchCheckpoint, AckWAL) share the client port, so an Ingress to the primary exposes them; the replica sends its static token to whatever answers `primary_addr` | M5+ | A second listener for ops RPCs, never behind the Ingress; the primary proves itself (mutual TLS or a challenge) before the replica sends its token |
| 34 | `--reseed` "acts once" has no durable record, and one StatefulSet args list serves both pods: a flag left in place lets a healthy replica wipe itself when a primary returns on an empty disk | M5+ | A one-shot marker file in the data directory naming the history it may discard, deleted after use; the flag alone does nothing |
| 35 | Clients, the replica link and `/health` share one port and one 1,000-connection cap with no per-caller quota: idle unauthenticated connections block WatchWAL and fail liveness | M4a | Reserved capacity for ops RPCs and probes (row 33's listener); read-header and idle timeouts; per-address caps |
| 36 | One Secret puts the admin password, HMAC key and replica token on every pod: a compromised replica holds the HMAC key and can mint superuser tokens, and the bootstrap password stays mounted | M4b (replica: M5+) | One Secret per role; drop the admin file after bootstrap; a minimum key length; a replica that must verify tokens without minting them needs asymmetric signatures (Ed25519, standard library), else document the risk |
| 37 | Health says only "up": poisoned, fenced, re-seeding and stopped-on-mismatch states have no probe meaning, so a poisoned primary stays live and a fenced replica stays in `klebase-read` | M4a (readiness: M5+) | Poisoned → the process exits (fail-stop; the restart runs recovery); readiness is false while fenced, re-seeding or stopped |
| 38 | Decided: the key, value, batch and message limits are constants below the format limits, so no setting can pass them (specs/api.md, A-D4) | M4a | — |
| 39 | The checkpoint header has no timeline, `cluster_id` or CRC of its last frame, so a freshly re-seeded replica cannot prove its history in the handshake; how FetchCheckpoint fits the 4 MiB message limit is unspecified (uncertain) | M5+ | History identity (cluster_id, timeline, last frame's wire CRC) in the checkpoint header; FetchCheckpoint streams chunks |
| 40 | M4a treats loopback as the auth boundary: any local user, or a browser page using DNS rebinding against 127.0.0.1, can call DropStore | M4a / M4b | M4a: a Host header allow-list; M4b: destructive RPCs need a token even on loopback |
| 41 | Closed: the age of history uses the monotonic clock (specs/gc.md, GC5). After a clock jump, commits can share one second for a while (specs/clock.md, limits) | — | — |
| 42 | Closed: the resync scan calculates each CRC from saved partial CRCs, a tail longer than one frame is corruption, and a CRC is called accident detection only (specs/wal.md, R5, R11) | — | — |
| 43 | ChangePassword does not say it needs the old password: a stolen 12 h token changes it, and the epoch bump locks the owner out (uncertain) | M4b | Re-authenticate inside ChangePassword |
| 44 | "first_lsn = last recovered LSN + 1, or 1 if the log is empty" ignores checkpoint_lsn: a truncated last frame already in a checkpoint gets its LSN reused, and a re-seeded replica left with a header-only segment restarts at 1 | M5+ | Done for one node: a log that ends below checkpoint_lsn has lost saved data, so it refuses to start with `ErrCorrupt` (docs/specs/node.md, N4). M5+ decides again for a re-seeded replica |
| 45 | Closed: a checkpoint counts only after every step, both Syncs included, and a failed one starts again with a new file (specs/checkpoint.md, K1, K2, K9) | — | — |
| 46 | Token checks in Connect interceptors may run after the body is read, and the connection cap does not bound h2c streams per connection: unauthenticated 4 MiB bodies can exceed GOMEMLIMIT (uncertain) | M4b | Check the token in HTTP middleware before reading the body; cap in-flight request bytes and streams per connection |
| 47 | The per-user Login attempt limit contradicts "Login time does not reveal them": tracking only real users enumerates them by error code, tracking every name is unbounded memory | M4b | A bounded limiter (fixed-size table) that treats unknown names like real ones |
| 48 | "Empty WAL" is the only first-start marker, and bootstrap writes `cluster_id` and the admin in separate Batches: a crash between them leaves no superuser, ever | M4b (`cluster_id`: M5+) | Bootstrap as one group (one frame), or a bootstrap-complete marker |
| 49 | The BFF's "three possible responses" to Save leave out OUT_OF_RANGE (L < gc_horizon): a form open longer than the retention gets an unmapped outcome (uncertain) | M5 | Map OUT_OF_RANGE to "the data changed, reload" |
| 50 | Decided: only Batch writes data (specs/api.md, A-D3). Open: the BFF importing `gen/klebase/v1` allows raw clients that skip row 28's redirect rule | M5 | The BFF imports only `pkg/client` (checked with `go list`) |
| 51 | Closed: a delete removes a node that becomes empty (specs/btree.md, T-D2) | — | — |
| 52 | Closed: old files go oldest first, then one directory Sync, and recovery accepts a hole that a checkpoint covers (specs/retention.md, T4, T6) | — | — |
| 53 | Session tokens are not bound to a timeline while user_id comes from a counter that a promote can roll back: an unshipped user's token authenticates as the next user given the same id, and an acknowledged LogoutAll lost in a promote revives a stolen token | M5+ | Random user ids, or the timeline in the token; row 9's "history changed" also invalidates tokens |
| 54 | `unmodified_since(L)` passes across DropStore and re-create of the same name: a Batch names the store, not the store_id it read | M4a | The check is done: L below the store's creation LSN aborts (specs/catalog.md, CT8). M4a: the server turns the name into an id once per batch (CT-D4) |
| 55 | The primary re-CRCs frames for WatchWAL without first verifying the stored CRC, so a bit flip at rest ships as a valid frame (uncertain) | M5+ | Verify the stored CRC before re-framing; test a flip during catch-up |
| 56 | Closed: the cursor remembers a key that a step stopped in, and a delete goes after the versions it hides (specs/gc.md, GC2, GC10) | — | — |
| 57 | Only `go.work` links `bff/` to the main module: `go mod tidy`, `GOWORK=off` or a Docker build with `bff/` as context tries to fetch `github.com/fredcamps/klebase` and fails | M5 | `require` plus `replace => ../` in `bff/go.mod`, or always build from the repo root with `go.work` |
| 58 | Constant-time comparison is specified only for the replica token, not for the session token's HMAC or the PBKDF2 output; token field widths are unstated | M4b | `hmac.Equal` / `subtle.ConstantTimeCompare` for both; fixed-width `user_id ‖ token_epoch ‖ expiry` |
| 59 | Compose file secrets keep host uid and mode: a non-root container cannot read a 0400 secret owned by the host user, and 0444 makes Klebase refuse to start (uncertain) | M5 | Fix the container uid, document `user:` or chown, and pre-create `/data` in the image |
| 60 | With many clients and no GC pass, a group starts before the clients of the last one are back: 32 clients get about half the possible commits (Apple M5, real fsync) | M5 | Measure with the demo's load; then maybe wait up to 0.1 ms if the last group had more than one batch (changes S3 in specs/sequencer.md) |
