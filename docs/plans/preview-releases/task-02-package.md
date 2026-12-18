---
id: 02-package
specification_version: 1
title: Protect stable and package previews
status: in_progress
wave: 2
depends_on: ["01-build"]
finishes_after: []
plan: plan.md
requirements: ["REQ-SESSION-COST-PREVIEW-001", "REQ-SESSION-COST-PREVIEW-002"]
acceptance_criteria: ["AC-SESSION-COST-PREVIEW-002.1", "AC-SESSION-COST-PREVIEW-002.2", "AC-SESSION-COST-PREVIEW-001.3"]
system_design: [../../specs/session-cost/system-design/preview-releases.md]
---

# Protect stable and package previews

## Summary

Reuse the platform matrix, implement version and SDK channel checks and stage a verified preview. Keep publication permissions separate.

## Scope and exclusions

Own the files listed under scenario inputs and the evidence below. No production Host edits, live user data, marketplace changes or stable releases.

## Acceptance

- Preview has distinct identity, stable selection ignores the preview and the minimum excludes current stable.
- Only compatible published inputs can prepare stable metadata.
- Only verified assets become public and no released files are overwritten.

## Scenarios

```json
{
  "version": 1,
  "inputs": [
    ".github/workflows/build.yml",
    ".github/workflows/release.yml",
    "Makefile",
    "scripts/verify-release-version.sh",
    "scripts/test-verify-release-version.sh",
    "scripts/verify-package.sh",
    "scripts/preview-release.sh",
    "scripts/test-preview-release.sh",
    "manifest.yaml",
    ".kandev-pack-ref",
    "README.md"
  ],
  "scenarios": [
    {
      "id": "isolate",
      "ac": [
        "AC-SESSION-COST-PREVIEW-002.1"
      ],
      "owner": "02-package",
      "setup": "Stable tag plus a higher preview tag and the five native CI readers",
      "action": "Build preview and calculate the next stable version",
      "expected": "Preview has distinct identity, stable selection ignores the preview and the minimum excludes current stable",
      "check": "Save trigger tests, staged manifest, five binaries, checksums and stable calculation. Task 03 exercises actual refusal",
      "surfaces": []
    },
    {
      "id": "stable",
      "ac": [
        "AC-SESSION-COST-PREVIEW-002.2"
      ],
      "owner": "02-package",
      "setup": "Published SDK fixture, incomplete record and source override",
      "action": "Run stable preflight for each and test a preview tag",
      "expected": "Only compatible published inputs can prepare stable metadata",
      "check": "Record exit codes, tag filters and unchanged refs on failure",
      "surfaces": []
    },
    {
      "id": "retry",
      "ac": [
        "AC-SESSION-COST-PREVIEW-001.3"
      ],
      "owner": "02-package",
      "setup": "Mock GitHub with an existing tag, missing reader, bad checksum and interrupted upload",
      "action": "Exercise publication and retry paths",
      "expected": "Only verified assets become public and no released files are overwritten",
      "check": "Save mock requests, draft state, version checks and refusal logs",
      "surfaces": []
    }
  ]
}
```

## Verification

Run from the plugin root. The full package check requires all five native reader artifacts from CI.

```sh
sh scripts/test-verify-release-version.sh
sh scripts/test-preview-release.sh
make preview-verify-package PREVIEW_VERSION=0.11.0-preview.1
```

## Dependencies and risks

Requires 01-build. A preview tag could invoke stable release or affect version calculation. Test both trigger and latest selection.

## Results

Pending.
