---
id: "03-retained-path"
title: "Retained collector integration and semantics sync"
status: implemented
wave: 2
depends_on: ["01-rust-reader"]
plan: "plan.md"
requirements:
  - REQ-COSTS-MISTRAL-VIBE-002
acceptance_criteria:
  - AC-COSTS-MISTRAL-VIBE-002.1
  - AC-COSTS-MISTRAL-VIBE-002.2
  - AC-COSTS-MISTRAL-VIBE-002.3
  - AC-COSTS-MISTRAL-VIBE-002.4
system_design:
  - ../../../../kandev/docs/specs/costs/system-design/mistral-vibe-usage.md
---

# Task 03: Retained collector integration and semantics sync

## Summary

Wire Vibe unified-session reading into retained history through the existing
collector, ownership, canonicalization, and import plumbing. Update the Rust
`PARSER_SEMANTICS` and Go `sourceOwnershipReaderSemantics` constants together
whenever the normalized contract changes. Replays stay idempotent; rotated or
unreadable records produce a visible coverage gap, never invented totals.

## In scope

- Retained collection wiring in `server/plugin.go` and
  `server/source_reader.go`.
- Semantics constant sync between Rust and Go in the same change.
- Idempotent replay preserving estimated-cost basis and currency.
- Coverage gap reporting for rotated journals and read failures.
- Ownership and authorization checks so one workspace cannot read another's
  Vibe usage or existence.

## Out of scope

- Live composer dispatch (Task 02).
- Reconstructing records Vibe has already rotated away.
- Core repository changes.

## Acceptance

- An authorized collection pass imports available Vibe measurements with the
  existing ownership, actor, scope, and source-semantics checks.
- Replaying the same source is idempotent; corrections preserve the estimated
  cost basis and currency and never create a second contribution for the same
  completion.
- Journal rotation or read failure marks coverage incomplete and exposes the
  gap without inventing totals.
- Unauthorized collection or reads reveal nothing about another workspace's
  or organization's Vibe usage or existence.

## Verification

```bash
cargo test --manifest-path reader-rs/Cargo.toml --locked
go test ./server/...
make test
make check-format && make vet
make build && make package-host && make verify-package-host
```

## Files likely touched

- `server/plugin.go`, `server/source_reader.go`, and focused Go tests.
- Rust `PARSER_SEMANTICS` and Go `sourceOwnershipReaderSemantics`.
- `server/testdata/` unified-store fixtures and `server/testdata/README.md`.

## Dependencies

- Task 01 (reader).
- Core Task 02 identity checkpoint for attribution.
- Task 02 is not a dependency; live and retained paths share the reader but
  integrate independently.

## TDD sequence

1. RED: retained collection test over a unified-store fixture; watch it fail.
2. GREEN: wiring.
3. RED: replay idempotency test (collect twice, same result).
4. GREEN: idempotency.
5. RED: rotated-journal fixture shows a coverage gap.
6. GREEN: gap reporting.
7. RED: cross-workspace read reveals nothing.
8. GREEN: ownership checks. Refactor only with tests green.

## Risks

- Semantics drift between the Rust and Go constants; update them in the same
  change and verify both test suites.
- Rotation gaps must stay visible rather than silently zero.

## Implementation

The Host already derives usage-target external IDs from
`task_sessions.metadata.acp.session_id` agent-agnostically, so Vibe ACP
sessions reach the collector with the unified-store UUID as transcript and no
core change was needed. The plugin marks sources whose transcript resolves to
a `<vibe-home>/logs/session/unified/<uuid>` directory (`isVibeStoreDir`) and
carries `vibeStore` on both ownership reader requests; the reader answers
those targets from the store instead of scanning codex roots.

Retained claims: each deduplicated completion becomes one claim per subject
binding, keyed by its `action_id` (the dedup digest HMACs the action id under
the reader semantics, so replays dedup and corrections never double-count).
Journal records carry no wall-clock timestamp, so every Vibe claim is
undated — no day bucket is invented. Stores with incomplete records fail
closed as read_failed with zero claims; rotation surfaces as a fingerprint
change (SHA-256 over the store's file inventory) driving the existing
replace/correction machinery. Cross-workspace reads stay behind the existing
Host binding, handle, and snapshot checks, which the new requests reuse
unchanged.

`PARSER_SEMANTICS` and `sourceOwnershipReaderSemantics` were bumped together
to `codex-rollout-claims-v1+vibe-unified-claims-v1/...` in this change.
Operational note: because the dedup digest HMACs the semantics value, the
first collection after deploying this version re-reads (operation "replace")
every prior source once, including codex sources; subsequent replays are
idempotent. The Rust framing-vector test was updated to the new digests.

Verification: 5 new Rust claim tests (metadata fingerprint/order-key/handle,
undated keyed claims per binding with action-id digests, rank requirement,
foreign-handle rejection, incomplete-records fail-closed) plus the full suite
at 36 passed across repeated runs; 1 new Go test marking vibe targets in both
request shapes with the full Go suite showing only the two pre-existing
environmental failures; end-to-end runs of the built reader against the real
checkpoint store on the host produced a ready target with matching ownership
handle, and a spool claim whose key digest equals an independently computed
HMAC of the completion's action id, with exact normalized tokens and
fail-closed cost offline.
