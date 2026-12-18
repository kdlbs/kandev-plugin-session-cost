---
id: 02-package
specification_version: 1
title: Protect stable and package previews
status: done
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
    ".gitignore",
    "docs/specs/session-cost/README.md",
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

```json
[
  {
    "id": "isolate",
    "attempt": 1,
    "revision": "aa1f8235dfdea04155d618140ce0436ef84aeaf2 with preview verification changes",
    "digest": "9bbb6440a9ace73f0052e479fb3c5969b83c707621973e7fb5c8b19dc2e88917",
    "observed": "Host and all five platform archives verified after handling quoted and plain YAML scalars. Preview, duplicate tag, interrupted upload and bad digest fixtures passed. Kandev 0.109.0 rejected the preview and retained stable configuration after restart.",
    "commands": [
      "sh scripts/test-verify-release-version.sh",
      "sh scripts/test-preview-release.sh",
      "make preview-verify-package PREVIEW_VERSION=0.11.0-preview.1"
    ],
    "evidence": [
      "~/.cache/kdev-control/runs/preview-3ff2/version-check",
      "~/.cache/kdev-control/runs/preview-3ff2/full",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test"
    ],
    "sha256": {
      "~/.cache/kdev-control/runs/preview-3ff2/version-check": "d8b860b4a1d1b9541783c8db0d7fdc973dade2ed69d561ce0bc179e750058647",
      "~/.cache/kdev-control/runs/preview-3ff2/full": "ef603de311accb1199e9c7678ec4d73a675764c7792052c5d0386cce6d4c1e7f",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test": "bc5721688aac3e348c0b4c3d1f8777f43090031413f0627705f0351db884096a"
    },
    "verdict": "pass"
  },
  {
    "id": "stable",
    "attempt": 1,
    "revision": "aa1f8235dfdea04155d618140ce0436ef84aeaf2 with preview verification changes",
    "digest": "9bbb6440a9ace73f0052e479fb3c5969b83c707621973e7fb5c8b19dc2e88917",
    "observed": "Host and all five platform archives verified after handling quoted and plain YAML scalars. Preview, duplicate tag, interrupted upload and bad digest fixtures passed. Kandev 0.109.0 rejected the preview and retained stable configuration after restart.",
    "commands": [
      "sh scripts/test-verify-release-version.sh",
      "sh scripts/test-preview-release.sh",
      "make preview-verify-package PREVIEW_VERSION=0.11.0-preview.1"
    ],
    "evidence": [
      "~/.cache/kdev-control/runs/preview-3ff2/version-check",
      "~/.cache/kdev-control/runs/preview-3ff2/full",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test"
    ],
    "sha256": {
      "~/.cache/kdev-control/runs/preview-3ff2/version-check": "d8b860b4a1d1b9541783c8db0d7fdc973dade2ed69d561ce0bc179e750058647",
      "~/.cache/kdev-control/runs/preview-3ff2/full": "ef603de311accb1199e9c7678ec4d73a675764c7792052c5d0386cce6d4c1e7f",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test": "bc5721688aac3e348c0b4c3d1f8777f43090031413f0627705f0351db884096a"
    },
    "verdict": "pass"
  },
  {
    "id": "retry",
    "attempt": 1,
    "revision": "aa1f8235dfdea04155d618140ce0436ef84aeaf2 with preview verification changes",
    "digest": "9bbb6440a9ace73f0052e479fb3c5969b83c707621973e7fb5c8b19dc2e88917",
    "observed": "Host and all five platform archives verified after handling quoted and plain YAML scalars. Preview, duplicate tag, interrupted upload and bad digest fixtures passed. Kandev 0.109.0 rejected the preview and retained stable configuration after restart.",
    "commands": [
      "sh scripts/test-verify-release-version.sh",
      "sh scripts/test-preview-release.sh",
      "make preview-verify-package PREVIEW_VERSION=0.11.0-preview.1"
    ],
    "evidence": [
      "~/.cache/kdev-control/runs/preview-3ff2/version-check",
      "~/.cache/kdev-control/runs/preview-3ff2/full",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test"
    ],
    "sha256": {
      "~/.cache/kdev-control/runs/preview-3ff2/version-check": "d8b860b4a1d1b9541783c8db0d7fdc973dade2ed69d561ce0bc179e750058647",
      "~/.cache/kdev-control/runs/preview-3ff2/full": "ef603de311accb1199e9c7678ec4d73a675764c7792052c5d0386cce6d4c1e7f",
      "~/.cache/kdev-control/runs/preview-3ff2/stable-test": "bc5721688aac3e348c0b4c3d1f8777f43090031413f0627705f0351db884096a"
    },
    "verdict": "pass"
  }
]
```
