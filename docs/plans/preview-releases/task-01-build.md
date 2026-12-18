---
id: 01-build
specification_version: 1
title: Validate pinned preview builds
status: done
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

```json
[
  {
    "id": "pin",
    "attempt": 1,
    "revision": "aa1f8235dfdea04155d618140ce0436ef84aeaf2 with preview verification changes",
    "digest": "37d857aa3509a15f6001a92408171ec342a26c718b41be1866490be4ea69047a",
    "observed": "Pinned 646780c2ebfc passed Go tests and vet, 12 Rust tests, 87 Node tests and host package verification. Missing and mismatched pins failed.",
    "commands": [
      "sh scripts/test-preview-sdk.sh",
      "make check-format preview-check",
      "make preview-package-host READER_ARTIFACTS=.build/host-readers"
    ],
    "evidence": [
      "~/.cache/kdev-control/runs/preview-3ff2/check",
      "~/.cache/kdev-control/runs/preview-3ff2/host2",
      "~/.cache/kdev-control/runs/preview-3ff2/sdk-red"
    ],
    "sha256": {
      "~/.cache/kdev-control/runs/preview-3ff2/check": "f27a26c56ed044fffd5976dbf4fe639f117e1a6d8b6d2f2c6373637fb4bee986",
      "~/.cache/kdev-control/runs/preview-3ff2/host2": "e16ac1ce4407327b136e4a2b05cb90a0799aab50c7d0216d94c44e53063dd411",
      "~/.cache/kdev-control/runs/preview-3ff2/sdk-red": "bf83974105f1e76034e51cf0ed8e2198c342b9d80df5f79c984b71cd4b064708"
    },
    "verdict": "pass"
  }
]
```
