---
created: 2026-12-20
status: draft
requirements:
  - REQ-COSTS-MISTRAL-VIBE-001
  - REQ-COSTS-MISTRAL-VIBE-002
system_design:
  - ../../../../kandev/docs/specs/costs/system-design/mistral-vibe-usage.md
legacy_specs: []
---

# Implementation Plan: Mistral Vibe session-cost support

## Overview

Support Mistral Vibe in both live composer cost estimates and retained usage
history through one shared embedded Rust reader. The authoritative contracts
are [REQ-COSTS-MISTRAL-VIBE-001 and REQ-COSTS-MISTRAL-VIBE-002](../../../../kandev/docs/specs/costs/requirements/mistral-vibe-usage.md)
and the [core costs system design](../../../../kandev/docs/specs/costs/system-design/mistral-vibe-usage.md),
owned in the `kandev` repository. The plugin-local approach and reader design
are recorded in the
[plugin design doc](../../superpowers/specs/2026-12-20-mistral-vibe-session-cost-design.md).
This package owns implementation sequence and verification, not a second
product contract.

## Scope

### In scope

- Unified-store (`mistral.vibe.unified-session-store/v1`) scanning and parsing
  in the embedded Rust reader.
- Completion deduplication by shared `action_id` and token normalization
  without double-counting cached, cache-write, or reasoning subsets.
- Reader-first live estimates for eligible Vibe targets in automatic mode,
  with explicit operator tokscale commands retaining precedence.
- Retained collection through the existing collector, ownership,
  canonicalization, and import plumbing, with `PARSER_SEMANTICS` and
  `sourceOwnershipReaderSemantics` updated together.
- Visible coverage gaps for rotated journals and unknown model or price
  attribution; cost omitted rather than measured zero.

### Out of scope

- Core repository changes (built-in agent, ACP identity mapping, login
  precedence) — owned by the
  [core plan](../../../../kandev/docs/plans/mistral-vibe-managed/plan.md).
- Provider-reported per-session charges, which Vibe does not record.
- Reconstructing usage from journal files Vibe has already rotated away.
- An upstream tokscale change; manifest capability, UI, or `go.mod`
  changes unless implementation evidence shows a contract gap.

## Repository and dependency contract

The core plan's Task 02 proves the ACP-to-unified-session UUID mapping and the
read-only login precedence. Its identity checkpoint is blocking for cost
attribution: if the mapping cannot be proven, this plugin reports cost
unavailable rather than guessing. Plugin work can start on the Rust reader
(Task 01) against fixtures before the checkpoint completes, but live and
retained integration (Tasks 02 and 03) require the core contract to be stable.

## Technical approach

Extend `reader-rs/src/main.rs` with unified-store support, then wire the same
reader into the live path (automatic mode, eligible Vibe targets) and the
retained path. Keep the existing tokscale CLI for other clients and fallback
cases. Update the Rust `PARSER_SEMANTICS` and Go
`sourceOwnershipReaderSemantics` constants in the same change whenever the
normalized contract changes.

## Work orders

- [ ] [Task 01: Rust unified-store reader with dedup and token normalization](task-01-rust-reader.md)
- [ ] [Task 02: Live composer path, reader-first for eligible Vibe targets](task-02-live-path.md)
- [ ] [Task 03: Retained collector integration and semantics sync](task-03-retained-path.md)

## Verification

```bash
cargo test --manifest-path reader-rs/Cargo.toml --locked
go test ./server/...
make test
make check-format && make vet
go mod tidy && git diff --exit-code -- go.mod go.sum
make build && make package-host && make verify-package-host
```

End-to-end proof requires the core built-in Vibe agent: one live estimate, one
retained collection replay, one mirrored-action fixture, one unpriced-model
case, and one rotated-journal coverage case.

## Risks

- The ACP session ID to unified UUID mapping is proven only by the core Task 02
  checkpoint; a mismatch must disable attribution, not guess it.
- Mistral model price coverage depends on external pricing datasets; unknown
  prices must remain visible as unknown, never zero.
- Vibe store evolution can invalidate the parser; unknown versions must fail
  closed as unsupported.
- Journal rotation deletes old records; retained history must show the gap
  rather than invent totals.

## Delivery boundary

This change set is the design package only: plugin design doc, this plan, and
its work orders. Production code, commits, pushes, and PR publication require
a separate explicit request.
