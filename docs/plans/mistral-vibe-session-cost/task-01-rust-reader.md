---
id: "01-rust-reader"
title: "Rust unified-store reader with dedup and token normalization"
status: implemented
wave: 1
depends_on: []
plan: "plan.md"
requirements:
  - REQ-COSTS-MISTRAL-VIBE-001
  - REQ-COSTS-MISTRAL-VIBE-002
acceptance_criteria:
  - AC-COSTS-MISTRAL-VIBE-001.2
  - AC-COSTS-MISTRAL-VIBE-001.3
  - AC-COSTS-MISTRAL-VIBE-001.4
system_design:
  - ../../../../kandev/docs/specs/costs/system-design/mistral-vibe-usage.md
---

# Task 01: Rust unified-store reader with dedup and token normalization

## Summary

Extend the embedded Rust reader to parse
`mistral.vibe.unified-session-store/v1` stores: scan
`$VIBE_HOME/logs/session/unified/<uuid>/`, join through the store's
declared `session_id` (`CURRENT`, corroborated by `meta.json`) so a store
whose declared session mismatches its directory name fails closed as
unsupported, deduplicate mirrored completions by shared `action_id`, and
normalize tokens without double-counting subsets. Unknown store versions fail
closed as unsupported.

## In scope

- Store scanning and version gating in `reader-rs/src/main.rs`.
- Deduplication on `payload.action_id` / `payload.input.command.action_id`;
  never on token values. Records without stable action identity remain
  incomplete.
- Token normalization: `uncached_input = input - cached_input - cache_write`,
  `cache_read = cached_input`, `cache_write = cache_write`,
  `non_reasoning_output = output - reasoning`, `reasoning = reasoning`,
  `session_total = input + output`. Invalid or negative subset relationships
  mark coverage invalid.
- Model resolution per generation from `runtime-state.json`
  `session_metadata.active_model`, falling back to `meta.json`
  `config.active_model`; missing or conflicting evidence yields unknown model.
- Rust fixtures: mirrored action records, two distinct actions with identical
  token counts, nonzero cache-write and reasoning values, invalid subsets,
  unknown store version.

## Out of scope

- Live composer dispatch and retained collector wiring (Tasks 02 and 03).
- Pricing service changes; unknown prices stay unknown.
- Core repository changes.

## Acceptance

- Mirrored journal records sharing an `action_id` are counted once; two
  distinct actions with identical token counts are counted twice.
- Cached input, cache-write, and reasoning tokens remain subsets of Vibe's
  input and output totals and are never counted twice; invalid relationships
  mark the affected coverage incomplete.
- Model attribution prefers each generation's runtime state over session
  metadata; missing or conflicting evidence produces unknown model and unknown
  cost for the affected records.

## Verification

```bash
cargo test --manifest-path reader-rs/Cargo.toml --locked
```

## Files likely touched

- `reader-rs/src/main.rs` and Rust test fixtures.
- `server/testdata/` unified-store fixtures and `server/testdata/README.md`
  (shared with Tasks 02 and 03).

## Dependencies

None within this repository. The core Task 02 identity checkpoint is not
required for fixture-based parser work, but live and retained integration
(Tasks 02 and 03) depend on it.

## TDD sequence

1. RED: fixture test for mirrored-action dedup; watch it fail.
2. GREEN: minimal parser and dedup.
3. RED: token normalization test with cache-write and reasoning subsets.
4. GREEN: normalization.
5. RED: unknown store version returns unsupported.
6. GREEN: version gate.
7. RED: invalid subset relationship marks coverage invalid.
8. GREEN: validation. Refactor only with tests green.

## Risks

- Vibe store evolution; unknown versions must fail closed.
- Deduplicating by token values instead of action identity would merge
  distinct completions; the identical-token-count fixture guards this.
