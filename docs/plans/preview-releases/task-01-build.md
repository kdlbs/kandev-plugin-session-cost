---
id: 01-build
specification_version: 1
title: Validate pinned preview builds
status: in_progress
wave: 1
depends_on: []
finishes_after: []
plan: plan.md
requirements: ["REQ-SESSION-COST-PREVIEW-001"]
acceptance_criteria: ["AC-SESSION-COST-PREVIEW-001.1"]
system_design: [../../specs/session-cost/system-design/preview-releases.md]
---

# Validate pinned preview builds

## Summary

Implement isolated preview SDK selection for the Go tests and binary builds. Leave stable dependency verification intact.

## Scope and exclusions

Own the files listed under scenario inputs and the evidence below. No production Host edits, live user data, marketplace changes or stable releases.

## Acceptance

- Only the pinned build succeeds and the tracked module files remain clean.

## Scenarios

```json
{
  "version": 1,
  "inputs": [
    "Makefile",
    ".github/workflows/ci.yml",
    "scripts/build-plugin.sh",
    "scripts/preview-sdk.sh",
    "scripts/test-preview-sdk.sh",
    ".kandev-preview-ref",
    "go.mod",
    "go.sum"
  ],
  "scenarios": [
    {
      "id": "pin",
      "ac": [
        "AC-SESSION-COST-PREVIEW-001.1"
      ],
      "owner": "01-build",
      "setup": "Clean checkout and a mismatched SDK checkout",
      "action": "Build with the reviewed pin, then try absent, branch, unmerged and mismatched refs",
      "expected": "Only the pinned build succeeds and the tracked module files remain clean",
      "check": "Save the selected module, HEAD, tidy diff, negative exits, vet, tests and embedded reader binary metadata",
      "surfaces": []
    }
  ]
}
```

## Verification

Run from the plugin root. The full package check requires all five native reader artifacts from CI.

```sh
sh scripts/test-preview-sdk.sh
make check-format preview-check preview-package-host
```

## Dependencies and risks

Start from the plugin PR branch. A floating SDK can silently change binary behavior. Compare the selected directory and checkout SHA before compilation.

## Results

Pending.
