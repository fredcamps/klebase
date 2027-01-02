# Contributing to Klebase

Klebase is a small database built by hand to show how storage engines work.
Correctness comes first, and every claim must be backed by a test.

Before you start, read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the
design and [docs/MILESTONES.md](docs/MILESTONES.md) for what is being built now.

## Scope

- Changes must fit the design in `docs/ARCHITECTURE.md`. To propose something
  outside it, open an issue first and explain the trade-off.
- Items listed under "Deliberately not built" are out of scope on purpose.
- The storage engine (`internal/` except `internal/server`, and `pkg/simrand`)
  uses only the Go standard library. Do not add dependencies there; anywhere else, ask in an issue first.

## Setup

Requires Go 1.26 or newer, on Linux or macOS (the directory lock uses `flock`).

```bash
git config commit.template .gitmessage   # once per clone
make all                                 # fmt, vet, test
```

## Workflow

1. **Write the test first.** Run it and see it fail before writing the code.
2. Make the smallest change that makes it pass.
3. Run the checks below.
4. Open a pull request and fill in the template.

## Checks

| Command | What it does | Run in CI |
|---|---|---|
| `make deps` | download modules; install golangci-lint v2.16.0 (the CI version) | no |
| `make fmt` | `gofmt` the tree | yes (check only) |
| `make vet` | `go vet ./...` | yes |
| `make test` | `go test ./...` | — |
| `make race` | tests with the race detector | yes |
| `KLEBASE_SEEDS=10000 go test -count=1 ./internal/...` | crash loops and model tests with 10,000 seeds (200 without the variable) | yes |
| `go test -count=20 -run '^TestSmokeKill$' ./cmd/klebase` | starts the real program and stops it with `kill -9`, 100 times (5 times in `make test`) | yes |
| `go test -run '^$' -fuzz '^FuzzReadFrame$' -fuzztime 20s ./internal/wal` | one of the three decoder fuzz tests | yes |
| `make generate` | writes `gen/` from `proto/`; commit the result | yes |
| `make cover` | coverage summary | no |
| `make lint` | `golangci-lint` on the root module (`make deps` installs it; CI also lints `bff/`) | yes |

CI must be green before a pull request is merged.

## Code guidelines

- Follow standard Go conventions (Effective Go, Go Code Review Comments).
- Every exported identifier has a doc comment that starts with its name.
- Handle every error explicitly. Never discard one with `_`, including errors
  from `Close()` and `Sync()`.
- Engine packages (everything below `internal/server`) never use `os`, `math/rand`,
  `crypto/rand` or `net` directly; only `internal/sim` and `pkg/simrand` do. Take a
  `sim.FS` and a `sim.Rand`, so simulation tests stay deterministic.
- `internal/sequencer` and `internal/node` use `time` directly: tests control it with
  `testing/synctest`.
- A change to durability or concurrency needs a simulation test that injects
  the relevant faults (crash, torn write, failed fsync, bit flip, link faults)
  and checks the result against the oracle.
- Keep coverage as high as is practical. New code should not lower it.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
type(scope): short summary
```

- Types: `feat`, `fix`, `refactor`, `docs`, `test`, `chore`
- Scopes: `record`, `wal`, `sim`, `keys`, `engine`, `btree`, `mvcc`, `catalog`,
  `checkpoint`, `sequencer`, `node`, `gc`, `repl`, `auth`, `api`, `client`, `bff`, `web`, `oracle`,
  `specs`, `docs`, `build`, `ci`
- Subject: lowercase, imperative mood, under 72 characters, no period
- Body: optional; a short bullet list explaining *why*, only when it matters

Example: `fix(wal): reject frame when crc covers truncated length`

## Pull requests

- One logical change per pull request.
- Fill in every section of the template, including which fault scenarios and
  oracle checks the change touches.
- Update `docs/` when behaviour or design changes.

## License

By contributing, you agree that your contributions are licensed under the
[MIT License](LICENSE).
