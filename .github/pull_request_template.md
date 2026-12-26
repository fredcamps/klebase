## What

<!-- One or two lines. Milestone: M1 / M2 / M3 / M4a / M4b / M5 (docs/MILESTONES.md). -->

## Why

<!-- The problem this solves or the requirement it meets. -->

## Design notes

<!-- Trade-offs made, alternatives rejected, and what is deliberately left out. -->

## Durability / correctness

<!-- Which fault scenarios (crash, torn frame, failed fsync, bit flip, full disk, link faults)
     and which oracle checks (1-12) this change touches or adds. Write "none" if not applicable. -->

## Checklist

- [ ] Test written first and seen failing before the fix
- [ ] `make all` passes (fmt, vet, test)
- [ ] `make race` passes
- [ ] Coverage checked with `make cover`
- [ ] Exported identifiers have doc comments
- [ ] No new dependencies (or approved and justified above)
- [ ] Scope stays within `docs/ARCHITECTURE.md`
