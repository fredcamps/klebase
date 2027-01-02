# Deploying Klebase

How to run Klebase on your machine, in containers, and (as a plan for after
M5) on Kubernetes. Terms are explained in the [glossary](GLOSSARY.md); the
exact behaviour is in [ARCHITECTURE.md](ARCHITECTURE.md).

> **Status:** the storage part is built (M3): a data directory with its lock, log and
> checkpoints. In M4a, `klebase klebase.conf` runs one node, with the keys `data_dir`
> and `listen` only, and only on localhost, because there is no login yet. Docker is an
> M5 deliverable, with one node; the replica and everything with two nodes come in
> M5+. Kubernetes is a stretch goal after that. Config key
> names below are indicative until the feature that needs them is built.

---

## 1. Running locally and in Docker (M5)

### What a node needs

| Thing | Why |
|---|---|
| A data directory | Holds the WAL and checkpoints. Everything Klebase must not lose lives here |
| One TCP port | Serves HTTP/1.1 and h2c for clients and the replica link (M5+) |
| Secret files | `admin_password_file` (used on the first start of a primary), `hmac_key_file` (the same on every node) and `replica_token_file` (M5+), readable only by their owner (`0400` or `0600`), or Klebase refuses to start |
| `klebase.conf` | One `key = value` per line. The only source of settings: there are no flags for them |

A minimal `klebase.conf` for a primary:

```text
role               = primary
data_dir           = /data
listen             = 0.0.0.0:7070
advertise_addr     = klebase-0:7070     # the stable name other nodes and clients use
retention          = 10m
admin_password_file = /run/secrets/admin_password
hmac_key_file      = /run/secrets/hmac_key
replica_token_file = /run/secrets/replica_token   # M5+
```

A replica (M5+) uses `role = replica`, its own `advertise_addr`, and adds
`primary_addr = klebase-0:7070`. It resolves that name again on every
reconnect, so a primary that comes back with a new IP is still found.

### Operating systems

Linux and macOS. On Windows, use Docker or WSL2, and keep the data on the Linux side: in a
named volume or the WSL2 file system, not in a Windows folder. This setup is not tested yet.

Klebase does not compile for Windows, because its directory lock uses `flock`. A port also
needs its own directory sync and a new check of the crash rules. The FreeBSD and OpenBSD
builds compile, but no test ever ran there.

### Choosing and testing the disk

An answered write is safe only if the disk tells the truth about `fsync`. A disk that says
"saved" too early loses data when the power fails; `kill -9` alone does no harm. Klebase
cannot see this while it runs. After the power failure, the last writes are missing, or
Klebase refuses to start because the log has a hole or ends too early.

- **Choose** an SSD with power-loss protection, or block storage from a cloud provider.
- **Check** the settings that can turn flushes off: the cache mode of a virtual machine, and
  the battery of a RAID controller.
- **Test** a disk that you do not know: write with `fsync` and send each confirmed number to
  another machine, cut the real power (of the host, not only the virtual machine), and compare.
  `diskchecker.pl` does this.
- **A very fast fsync** (microseconds) on a cheap disk is a warning sign, not a proof: good
  server disks are fast too.

A replica (M5+) does not replace this. It gets the writes after the client has its answer, so
the last ones can still be lost. If the primary lost writes, do not start it again as primary:
promote the replica. Otherwise two histories use the same LSNs.

### Docker

- **Image:** a static Go binary on a minimal base image. It runs as a
  non-root user and has no shell.
- **Data:** mount a volume at the data directory, e.g. `-v klebase-data:/data`.
  The container's own filesystem disappears with `docker rm`, and so would
  the database.
- **Shutdown:** `docker stop` sends SIGTERM. Klebase finishes the open group,
  syncs and exits well within Docker's 10 s grace period. A SIGKILL is just a
  crash, which recovery handles.
- **Network:** inside a container Klebase must listen on `0.0.0.0`, so the
  "listening on a non-loopback address" warning is expected. Put a
  TLS-terminating proxy in front for anything beyond your laptop.
- **Memory:** set `GOMEMLIMIT` a little below the container's memory limit
  (e.g. 900MiB for a 1 GiB limit). Go reads the CPU limit by itself, but not
  the memory limit, and the Stage 1 tree lives in memory. All data must fit: 111 MiB of
  small records used 210 MiB, and up to 370 MiB while loading. `GOGC=25` lowered that peak
  to about 240 MiB (Apple M5, 1 million keys).

### Docker Compose

`docker compose up` starts `klebase-0` (primary) with its own named volume and the
secret files as Compose secrets, and from M5+ also `klebase-1` (replica), plus
`klebase-bff` serving the UI on `localhost:8080`. Check the secret files'
permissions on the host: Compose keeps them.

### The BFF

The BFF (`klebase-bff`) is a separate binary that serves the web UI and its
`bff.v1` API, and reaches the database only through `pkg/client`.

- It needs the Klebase addresses (`primary_addr`, optional `read_addr`) and
  nothing secret: users log in with their own passwords, and the Klebase
  session token stays in the BFF's memory. Only `--demo` handles secrets: it
  generates the secret files for the nodes it runs.
- It must run behind HTTPS in production: the session cookie is `Secure`.
  Chrome and Firefox allow `Secure` cookies on `http://localhost`, so local
  runs work there; Safari is unverified, so test it before the demo.
- Sessions live in memory: restarting the BFF logs everyone out, and one
  instance is supported (known issue 21).
- `--demo` runs the nodes itself (one in M5, two from M5+) and refuses to listen on anything but
  loopback.

### Caveat: durability on macOS

Docker Desktop on macOS runs containers inside a Linux VM.

- A **bind mount** from your Mac goes through a file-sharing layer. It is not
  certain that `fsync` there reaches the Mac's drive.
- A **named volume** lives on the VM's disk. It behaves more like real Linux,
  but surviving a power cut still depends on how the VM's disk image is
  flushed.

Use Docker on a Mac for demos and development. Make durability claims only
on a Linux host with real disks. The crash tests do not depend on this:
they run against the simulated filesystem (MemFS).

---

## 2. Kubernetes (plan, after the replica in M5+)

### The picture

```text
        browsers                     Go programs
           │ HTTPS                        │ HTTPS
     Ingress / Gateway (TLS ends here) ───┤
           │                              │
     Deployment klebase-bff (bff.v1)      │
           │ pkg/client                   │ pkg/client
           ├──────────────────────────────┤
           │                              │
     Service klebase-primary      Service klebase-read
        (writes, reads)             (reads, both pods)
               │                          │
        ┌──────┴───────┐          ┌───────┴──────┐
        │ klebase-0    │ WatchWAL │ klebase-1    │
        │ primary      │─────────▶│ replica      │
        │ PVC data-0   │          │ PVC data-1   │
        └──────────────┘          └──────────────┘
          StatefulSet "klebase", headless Service "klebase"
```

### Objects

| Piece | Object | Notes |
|---|---|---|
| Two nodes with fixed names | `StatefulSet` with 2 replicas + headless `Service` | Pods are always `klebase-0` and `klebase-1`, reachable as `klebase-0.klebase` |
| Node address | `advertise_addr = $(POD_NAME).klebase:7070` | The stable DNS name returned to clients and replicas; never a pod IP (known issue 19) |
| Disk per node | `volumeClaimTemplates` | One PVC per pod that survives pod restarts. Use block storage (EBS, GCE PD, Ceph RBD), not NFS |
| Writes | `Service klebase-primary` | Selects one pod by `statefulset.kubernetes.io/pod-name` (set by Kubernetes, so it survives pod recreation); promote patches this selector |
| Reads | `Service klebase-read` | Selects both pods. Clients send `AT_LEAST(token)` for read-your-writes |
| Config | `ConfigMap` mounted as `klebase.conf` | Flags still override it |
| BFF | `Deployment klebase-bff` (1 replica) + `Service`, behind the Ingress | Sessions are in memory, so one replica (known issue 21); no secrets needed |
| Secrets | `Secret` with `defaultMode: 0400` (admin password, HMAC key, replica token) | The default `0644` makes Klebase refuse to start |
| Memory | `GOMEMLIMIT` from `resourceFieldRef: limits.memory` | Set it to about 90% of the limit |
| Probes | `startupProbe`, `readinessProbe`, `livenessProbe` on `/health` (a plain HTTP alias of the `Health` RPC, like `/metrics`) | The startup probe must allow a long WAL replay, or Kubernetes kills the pod mid-recovery |
| Shutdown | `terminationGracePeriodSeconds: 30` | Time to finish the open group and sync |
| Replica link TLS | Service mesh (Linkerd or Istio) | mTLS between pods without TLS code in Klebase |
| Metrics | `ServiceMonitor` on `/metrics` | Needs the Prometheus operator |
| Placement | Pod anti-affinity + `PodDisruptionBudget` (`maxUnavailable: 1`) | The pods run on different machines, and a node drain never takes both |

Manifests will be plain YAML with kustomize (built into `kubectl`), in
`deploy/k8s/`. No Helm, no operator.

### StatefulSet sketch

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: klebase
spec:
  serviceName: klebase            # headless Service: stable DNS per pod
  replicas: 2
  podManagementPolicy: Parallel   # a dead klebase-0 must not block klebase-1
  updateStrategy: { type: OnDelete }   # you pick the order: replica first
  selector:
    matchLabels: { app: klebase }
  template:
    metadata:
      labels: { app: klebase }
    spec:
      terminationGracePeriodSeconds: 30
      securityContext: { runAsNonRoot: true, fsGroup: 10001 }   # see the secret-mode note
      containers:
        - name: klebase
          image: klebase:dev
          args: ["/etc/klebase/klebase.conf"]   # the name of the pod: see the open points
          env:
            - name: POD_NAME
              valueFrom: { fieldRef: { fieldPath: metadata.name } }
            - name: GOMEMLIMIT
              valueFrom:
                resourceFieldRef: { resource: limits.memory, divisor: "1" }
          ports: [{ name: rpc, containerPort: 7070 }]
          resources:
            requests: { cpu: "500m", memory: 1Gi }
            limits:   { memory: 1Gi }
          startupProbe:                       # allow up to 10 min of WAL replay
            httpGet: { path: /health, port: rpc }
            periodSeconds: 5
            failureThreshold: 120
          readinessProbe:
            httpGet: { path: /health, port: rpc }
            periodSeconds: 5
          livenessProbe:
            httpGet: { path: /health, port: rpc }
            periodSeconds: 10
            failureThreshold: 6
          volumeMounts:
            - { name: data,    mountPath: /data }
            - { name: config,  mountPath: /etc/klebase, readOnly: true }
            - { name: secrets, mountPath: /run/secrets, readOnly: true }
      volumes:
        - name: config
          configMap: { name: klebase-config }
        - name: secrets
          secret: { secretName: klebase-tokens, defaultMode: 0400 }
  volumeClaimTemplates:
    - metadata: { name: data }
      spec:
        accessModes: ["ReadWriteOnce"]
        storageClassName: block-ssd   # any block-storage class with real fsync
        resources: { requests: { storage: 10Gi } }
```

Open points in this sketch, to settle in M5+ or later:
- `GOMEMLIMIT` from the limit is 100% of it; the real manifest should set
  about 90%.
- How each pod gets its own name and role is not designed yet. Settings come only from the
  config file, so each pod needs its own file, for example from an init container.
- I'm not sure `defaultMode: 0400` survives `fsGroup`: Kubernetes may make
  secret files group-readable, which makes Klebase refuse to start. Check
  the mode inside a running pod before relying on it.
- A mounted ConfigMap updates about a minute late, so a container that
  restarts inside the same pod can read its old role and come back as
  primary. Fencing needs a role read that is current at start (the
  Kubernetes API), or the runbook must delete the pod and wait for the new
  mount. An env var does not help: it is fixed when the pod is created.

### Rolling upgrades

With `updateStrategy: OnDelete`, a new image changes no pod until you delete
it, so you choose the order from the role, never from the pod number (after a
promote, `klebase-1` is the primary). Delete the replica pod first, then the
primary. This needs each binary to read the previous log format (known
issue 20):

1. **Replica first.** The new replica reads `fmt` N−1 frames from the old
   primary and keeps streaming.
2. **Primary last.** Writes pause while the primary restarts (single writer),
   usually a few seconds plus its WAL replay.
3. **Only then the new format.** The new primary keeps writing `fmt` N−1
   until every node runs the new binary; then a new segment starts with
   `fmt` N.

If a replica meets a `fmt` it cannot read, it refuses to stream rather than
guess. Never upgrade the primary before its replica.

### Roles and promote

The role of each node comes from one place you control, never from the pod
number:

```yaml
# ConfigMap klebase-roles
klebase-0: primary
klebase-1: replica
```

**Runbook: promote `klebase-1`** (needs the role ConfigMap and the `fenced`
role from known issue 18):

1. Fence the old primary first. `kubectl delete pod klebase-0` is **not**
   enough, because the StatefulSet recreates it. Set `klebase-0: fenced` in
   `klebase-roles`, so that the recreated pod refuses to serve.
2. Set `klebase-1: primary` and restart `klebase-1`. It starts a new timeline.
3. Patch the `klebase-primary` selector to
   `statefulset.kubernetes.io/pod-name: klebase-1`, so that it points at it.
4. Later, set `klebase-0: replica` and restart it. Its history differs from
   `klebase-1`'s, so it stops and keeps its data. Restart it with `--reseed`
   to throw away its divergent tail and re-seed from `klebase-1`.

Writes that the old primary acknowledged but never shipped are lost at step
2. That is the stated trade-off of asynchronous replication.

### Split brain: the risk Kubernetes adds

Kubernetes restarts crashed pods by itself, while Klebase promotes by hand.
Without care:

1. `klebase-0` (primary) crashes, and you promote `klebase-1`.
2. Kubernetes restarts `klebase-0`, which still believes it is primary.
3. Now there are two primaries, each accepting writes with its own history.

That is **split brain**. The defence is **fencing**: make sure the old
primary cannot accept writes once a new one exists. In Klebase:

- the role comes from the `klebase-roles` ConfigMap, not from the pod;
- a node that starts as primary but finds a *different* history on its peer
  (timeline, or the CRC at its last LSN) refuses to serve writes.

This is known design issue 18 in ARCHITECTURE.md. Automatic failover with
real consensus (Raft) is M7.

---

## 3. Is this storage safe? A checklist

- [ ] The data directory is on a persistent volume, not the container
      filesystem.
- [ ] The volume is block storage on a local or network disk that honours
      `fsync`. Avoid NFS and FUSE-based mounts unless their `fsync` behaviour
      is documented. [Test a disk](#choosing-and-testing-the-disk) that you do not know.
- [ ] The volume has space for at least four full copies of the data (checkpoints), plus the
      log. If it is full, add space and restart. Never delete a `.wal` or `.ckpt` file by
      hand: it can hold the only copy of saved data.
- [ ] Each node has its **own** volume (`ReadWriteOnce`). Two nodes must never
      share one data directory. On one machine, the second node gets an error, because
      Klebase locks the directory; on a network file system the lock may not work.
- [ ] Secret files (admin password, HMAC key, replica token) are mode `0400` or `0600`.
- [ ] The BFF is served over HTTPS (its session cookie is `Secure`).
- [ ] `GOMEMLIMIT` is set below the container's memory limit.
- [ ] The startup probe allows for a long WAL replay.
- [ ] Only one node can be primary at a time (fencing, see above).
- [ ] Every node has an `advertise_addr` that is a stable DNS name, not a pod IP.
- [ ] Upgrades go replica first, primary last.
