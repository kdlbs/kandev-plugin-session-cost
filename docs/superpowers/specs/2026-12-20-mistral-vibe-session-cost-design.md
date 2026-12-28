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

Add unified-store parsing to the embedded reader. Use that reader for eligible
scoped live estimates and retained collection. Other targets continue through
the existing scoped reader.

## Technical design

### Store and identity

- Scan `$VIBE_HOME/logs/session/unified/<uuid>/` and accept only the declared
  store format. Unknown formats return `unsupported`.
- Check the session ID in `CURRENT` against the requested UUID. Kandev core
  owns the ACP-to-UUID mapping. Open store files relative to the verified
  directory and accept only regular files.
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

Missing or malformed required counts, a total that disagrees with input plus
output, and invalid subset relationships mark coverage incomplete. Only optional
subset counts default to zero.

### Live path

The composer calls the authenticated `session-usage` action. Eligible Vibe
targets use the embedded reader through the existing scoped estimate path, with
or without a configured broad Tokscale command. Reader-sourced monetary values
carry the existing estimate marker. The legacy webhook returns guidance to use
the action.

### Retained path

Reuse the existing collector, ownership, canonicalization, and import plumbing.
The retained reader requires the default command setting. Vibe uses its own
reader semantics in Rust and Go, which preserves the identities of existing
Codex claims across a refresh. Journal claims are undated. Replays use the same
source handle and claim identities.

### Pricing and unavailable data

Use the existing Tokscale pricing service for each completion. The reader marks
missing model or price coverage with `priceCoverageComplete: false`. Go displays
the cost as unknown.

Vibe keeps the two newest recovery journals. After rotation, use the projection
named by the current generation, plus projection updates in its journal. The
projection provides committed lifetime tokens and cache reads. Per-call model
attribution, cost, and the rest of the token breakdown are unknown. Both live
and retained usage mark the result as partial. The collector replaces the source
with one undated snapshot per binding so repeated reads cannot add the same
lifetime total twice. A missing or unreadable projection leaves the prior
retained claims available. The composer shows that some usage details are
unavailable.

## Files likely touched

- `reader-rs/src/main.rs` and Rust fixtures/tests.
- `server/plugin.go`, `server/source_reader.go`, and focused Go tests.
- `server/testdata/` unified-store fixtures and `server/testdata/README.md`.
- `docs/plans/mistral-vibe-session-cost/plan.md` and work orders.

This uses the existing manifest capabilities and Host API. The composer uses
the existing coverage field to show partial results.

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
