---
id: "02-live-path"
title: "Live composer path, reader-first for eligible Vibe targets"
status: pending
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
- Focused Go tests with the shared unified-store fixtures.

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
- `server/testdata/` unified-store fixtures (shared with Tasks 01 and 03).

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
