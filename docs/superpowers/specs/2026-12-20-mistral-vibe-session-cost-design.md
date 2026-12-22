# Mistral Vibe session-cost design

Date: 2026-12-20
Status: draft for design-package review

## Intent

Support Mistral Vibe in both live composer cost estimates and retained usage
history. The implementation must preserve token semantics, avoid duplicate
completion counting, label estimates, and expose missing data instead of
reporting zero.

The owning contracts are `REQ-COSTS-MISTRAL-VIBE-001` and
`REQ-COSTS-MISTRAL-VIBE-002` in Kandev core's costs system. ACP session identity
and login ownership remain in the agents system.

## Current state

- Live estimates resolve an ACP transcript and invoke the external tokscale CLI.
- Retained history uses the embedded Rust reader, currently Codex-only.
- Pinned tokscale-core has a Vibe parser for an older `stats` layout, not the
  current `mistral.vibe.unified-session-store/v1` layout.
- Vibe journals contain token usage but no provider-reported cost.

## Approaches

### 1. Wait for an upstream tokscale parser

This would reuse the existing live CLI path, but it adds a fourth repository and
leaves retained history blocked. The pinned parser cannot read the current
store. Rejected for this delivery.

### 2. Add a Go-only live parser

This would be smaller for the composer, but retained history would still lack a
parser and the two paths could drift on token and deduplication semantics.
Rejected because the user explicitly required live and retained support.

### 3. Extend the embedded Rust reader and share it (selected)

Add unified-store scanning and parsing to `reader-rs/src/main.rs`. Use the same
reader for retained collection and, in automatic mode, for eligible live Vibe
targets. Keep the existing CLI for other clients and fallback cases. This is the
smallest approach that satisfies both paths with one normalization contract.

## Technical design

### Store and identity

- Scan `$VIBE_HOME/logs/session/unified/<uuid>/` and accept only the declared
  store format. Unknown formats return `unsupported`.
- Join through the Vibe `meta.json` `session_id`; Kandev core owns verification
  of the ACP-to-UUID mapping.
- Resolve model from `generations/<generation>/runtime-state.json`
  `session_metadata.active_model`, falling back to `meta.json`
  `config.active_model`. Missing or conflicting evidence produces unknown model
  attribution.

### Completion deduplication and tokens

Current journals mirror one completion in `action_result` and `core_input`
records. Deduplicate using the shared `payload.action_id` and
`payload.input.command.action_id`; never deduplicate only by token values.
Records without stable action identity remain incomplete.

Normalize without double-counting subsets:

```text
uncached_input       = input_tokens - cached_input_tokens - cache_write_tokens
cache_read           = cached_input_tokens
cache_write          = cache_write_tokens
non_reasoning_output = output_tokens - reasoning_tokens
reasoning            = reasoning_tokens
session_total        = input_tokens + output_tokens
```

Invalid subset relationships mark coverage invalid. Tests must include nonzero
cache-write and reasoning values, mirrored action IDs, and two distinct actions
with identical token counts.

### Live path

An explicit operator tokscale command retains precedence. In automatic mode, an
eligible Vibe target uses the embedded reader first; other clients and
unsupported targets use the existing CLI fallback. Reader-sourced monetary
values carry the existing estimate marker.

### Retained path

Reuse the existing collector, ownership, canonicalization, and import plumbing.
Update `PARSER_SEMANTICS` and `sourceOwnershipReaderSemantics` together whenever
the normalized contract changes. Replays remain idempotent and preserve
estimated-cost basis and currency.

### Pricing and unavailable data

Use the existing tokscale pricing service. Missing model or price coverage omits
cost rather than emitting zero; `Entry.cost` therefore needs optional presence
semantics. Journal rotation is a hard coverage limit: old records that Vibe has
deleted cannot be reconstructed, and retained history must show the gap.

Live responses report coverage as `complete`, `partial`, `missing`, or
`unsupported` (unknown store format). A store that exists but whose records are
incomplete (rotated journal) fails closed with `report_state: failed`,
`report_error: unavailable`, and coverage `incomplete` — a contract addition
recorded here; the UI bundle does not project the coverage field.

## Files likely touched

- `reader-rs/src/main.rs` and Rust fixtures/tests.
- `server/plugin.go`, `server/source_reader.go`, and focused Go tests.
- `server/testdata/` unified-store fixtures and `server/testdata/README.md`.
- `docs/plans/mistral-vibe-session-cost/plan.md` and work orders.

No manifest capability, UI, `go.mod`, or tokscale decomposition change is
expected unless implementation evidence shows a contract gap.

## Verification

```bash
cargo test --manifest-path reader-rs/Cargo.toml --locked
go test ./server/...
make test
make check-format && make vet
go mod tidy && git diff --exit-code -- go.mod go.sum
make build && make package-host && make verify-package-host
```

End-to-end proof requires a Kandev session backed by the built-in Vibe agent:
one live estimate, one retained collection replay, one mirrored-action fixture,
one unpriced-model case, and one rotated-journal coverage case.

## Risks and exclusions

- ACP session ID to unified UUID mapping is not yet proven and is an early core
  checkpoint.
- Mistral model price coverage depends on external pricing datasets and operator
  aliases; unknown prices must remain visible.
- Vibe store evolution can invalidate the parser; unknown versions must fail
  closed as unsupported.
- Deleted journal content and provider-reported per-session charges are out of
  scope.
