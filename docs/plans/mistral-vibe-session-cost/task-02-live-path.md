---
id: "02-live-path"
title: "Live composer path, reader-first for eligible Vibe targets"
status: implemented
wave: 2
depends_on: ["01-rust-reader"]
plan: "plan.md"
requirements:
  - REQ-COSTS-MISTRAL-VIBE-001
acceptance_criteria:
  - AC-COSTS-MISTRAL-VIBE-001.1
  - AC-COSTS-MISTRAL-VIBE-001.5
system_design:
  - ../../../../kandev/docs/specs/costs/system-design/mistral-vibe-usage.md
---

# Task 02: Live composer path, reader-first for eligible Vibe targets

## Summary

Wire the embedded reader into the live composer path: in automatic mode an
eligible Vibe target uses the reader first, an explicit operator tokscale
command retains precedence, and other clients keep the existing CLI fallback.
Reader-sourced monetary values carry the existing estimate marker; missing
model or price coverage omits cost rather than emitting zero.

## In scope

- Target eligibility and reader-first dispatch in `server/plugin.go` and
  `server/source_reader.go`.
- Optional presence semantics for `Entry.cost` so unpriced models omit cost.
- Estimate labeling on reader-sourced values.
- Focused Go tests with the shared unified-store fixtures. Delivery note:
  the shared `server/testdata/` fixtures were not added; Go tests use inline
  JSON fixtures and mock runners, and the embedded reader was verified
  behaviorally against synthetic stores on the build host instead.

## Out of scope

- Retained collection wiring (Task 03).
- Changes to other clients' tokscale fallback behavior.
- Core repository changes.

## Acceptance

- When an authorized ACP session maps to a readable Vibe unified session, the
  live cost view shows its token usage and an estimated cost clearly labeled
  as an estimate.
- When pricing is unavailable, cost is unknown rather than a measured zero; an
  unsupported store format is explicitly unavailable; non-Vibe clients retain
  their existing tokscale fallback behavior; an explicit operator tokscale
  command retains precedence over the reader.

## Verification

```bash
go test ./server/...
make test
```

## Files likely touched

- `server/plugin.go`, `server/source_reader.go`, and focused Go tests.
- `server/testdata/` unified-store fixtures (shared with Tasks 01 and 03) —
  not delivered; see the delivery note above.

## Dependencies

- Task 01 (reader).
- Core Task 02 identity checkpoint: the ACP-to-unified-session UUID mapping
  must be proven before live attribution is enabled; a mismatch reports cost
  unavailable.

## TDD sequence

1. RED: test that an eligible Vibe target in automatic mode uses the reader
   and marks the estimate; watch it fail.
2. GREEN: dispatch.
3. RED: explicit tokscale command still wins over the reader; non-Vibe clients
   keep the CLI fallback.
4. GREEN: precedence and fallback.
5. RED: unpriced model omits cost rather than emitting zero.
6. GREEN: optional cost presence. Refactor only with tests green.

## Risks

- Reader-first dispatch must not change other clients' behavior; the fallback
  test guards this.
- Estimate labeling must survive the existing UI projection.

## Implementation

The dispatch is a per-session probe, not a merge inside the shared report
runner: `probeVibeSession` (`server/source_reader.go`) stats
`<vibe-home>/logs/session/unified/<acp-session-id>` first, so sessions
without a store never spawn the reader process and non-Vibe targets keep
their exact existing behavior. Both live entry points (`readLiveToolbarUsage`
and `responsiveSessionUsage`) consult it only in automatic mode; an explicit
operator command retains precedence. The reader resolves `vibeStore` targets
in `read_vibe_stores` (`reader-rs/src/main.rs`): unknown store formats are
unsupported, stores with incomplete records fail closed as read_failed
(partial usage is never presented as complete), and journal records carry no
wall-clock timestamp, so Vibe entries are lifetime-only. `Entry.cost` is now
optional end to end: unpriced or unattributed models omit the key, and the Go
side's existing `costPresent` tracking maps that to unknown rather than zero.

`PARSER_SEMANTICS` and `sourceOwnershipReaderSemantics` are unchanged: they
version the codex claim-stream contract, and Vibe targets fail closed under
claim streams. Task 03 re-evaluates semantics versioning when it wires Vibe
into retained collection.

Verification: 7 new Go tests (reader-first, explicit-command precedence,
non-UUID gate, probe-error fallback, unpriced cost omission, unsupported
store, toolbar path) plus the full `go test ./server/...` suite with only the
two pre-existing environmental failures; 31 Rust tests including 6 new
dispatch tests; end-to-end run of the built reader against the two real
checkpoint stores on the host reproduced the exact token totals kandev-core
recorded for those sessions (16164/33 and 16345/281).
