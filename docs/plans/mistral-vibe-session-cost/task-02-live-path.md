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

Wire the embedded reader into scoped composer estimates. The authenticated
`session-usage` action selects the Vibe store for an eligible target. Other
targets continue through the existing scoped reader. Reader-sourced monetary
values carry the estimate marker. Missing model or price coverage leaves cost
unknown.

## In scope

- Target eligibility and reader-first dispatch in `server/plugin.go` and
  `server/source_reader.go`.
- Price coverage on `Entry` so unpriced models show an unknown cost.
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
  unsupported store format is explicitly unavailable. An operator's broad
  Tokscale command does not control the scoped reader.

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

## Initial TDD sequence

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

Both live entry points call `readUsageEstimate`. It probes
`<vibe-home>/logs/session/unified/<acp-session-id>` before it uses the usual
scoped reader. An explicit broad Tokscale command has no effect on this read.
The legacy webhook directs callers to the authenticated action.

The reader reports unsupported or invalid stores as unavailable. After normal
journal rotation, it can read committed counts from the Vibe projection.
The response carries the total and cache reads with partial coverage. Cost and
the other token categories stay unknown. Unpriced models set
`priceCoverageComplete: false`, which Go uses to display an unknown cost.

Initial verification: 7 new Go tests (reader-first, explicit-command precedence,
non-UUID gate, probe-error fallback, unpriced cost omission, unsupported
store, toolbar path) plus the full `go test ./server/...` suite with only the
two pre-existing environmental failures; 31 Rust tests including 6 new
dispatch tests; end-to-end run of the built reader against the two real
checkpoint stores on the host reproduced the exact token totals kandev-core
recorded for those sessions (16164/33 and 16345/281).
