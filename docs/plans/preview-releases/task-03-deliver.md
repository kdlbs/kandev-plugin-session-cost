---
id: 03-deliver
specification_version: 1
title: Verify installation and release
status: in_progress
wave: 3
depends_on: ["02-package"]
finishes_after: []
plan: plan.md
requirements: ["REQ-SESSION-COST-PREVIEW-001", "REQ-SESSION-COST-PREVIEW-002"]
acceptance_criteria: ["AC-SESSION-COST-PREVIEW-001.2", "AC-SESSION-COST-PREVIEW-002.1", "AC-SESSION-COST-PREVIEW-001.3"]
system_design: [../../specs/session-cost/system-design/preview-releases.md]
---

# Verify installation and release

## Summary

Exercise the exact package on disposable Hosts. Finish PR checks, merge the reviewed head, publish from main and verify the download.

## Scope and exclusions

Own the files listed under scenario inputs and the evidence below. No production Host edits, live user data, marketplace changes or stable releases.

## Acceptance

- One shared credit, preserved settings, same installed version and no SDK needed by installer.
- Host refuses upgrade and keeps previous plugin and stable release intact.
- Unique prerelease has verified bytes, correct source pins and working URL.

## Scenarios

```json
{
  "version": 1,
  "inputs": [
    "README.md",
    ".github/workflows/build.yml",
    "test/host-action-smoke-helper.mjs",
    "scripts/test-preview-install.sh",
    "scripts/verify-preview-download.sh",
    "server/plugin.go",
    "server/reconcile.go",
    "server/reconcile_test.go",
    "server/usage_scope.go",
    "server/collector.go",
    "server/usage_test.go"
  ],
  "scenarios": [
    {
      "id": "import",
      "ac": [
        "AC-SESSION-COST-PREVIEW-001.2"
      ],
      "owner": "03-deliver",
      "setup": "Disposable dev Host at the pin, stable plugin settings and two synthetic transcripts sharing a message",
      "action": "Install the CI artifact by URL, import twice, restart and test a compatible descendant when available",
      "expected": "One shared credit, preserved settings, same installed version and no SDK needed by installer",
      "check": "Save archive hash, tested revisions, totals and restart evidence. Disclose unavailable descendant coverage",
      "surfaces": []
    },
    {
      "id": "protect",
      "ac": [
        "AC-SESSION-COST-PREVIEW-002.1"
      ],
      "owner": "03-deliver",
      "setup": "Disposable Kandev 0.109.0 with the previous plugin active",
      "action": "Attempt preview installation and compare stable download before and after publication",
      "expected": "Host refuses upgrade and keeps previous plugin and stable release intact",
      "check": "Capture rejection, installed ID and version, stable asset URL and digest",
      "surfaces": []
    },
    {
      "id": "publish",
      "ac": [
        "AC-SESSION-COST-PREVIEW-001.3"
      ],
      "owner": "03-deliver",
      "setup": "Green reviewed plugin main commit and unused version",
      "action": "Dispatch preview, fetch its public URL and install the downloaded package",
      "expected": "Unique prerelease has verified bytes, correct source pins and working URL",
      "check": "Record release API flags, download SHA-256, direct URL and disposable smoke result",
      "surfaces": []
    }
  ]
}
```

## Verification

Run from the plugin root. The full package check requires all five native reader artifacts from CI.

```sh
sh scripts/test-preview-install.sh 0.11.0-preview.1
gh pr checks 22 --repo kdlbs/kandev-plugin-session-cost
# After reviewed merge and successful preview dispatch
sh scripts/verify-preview-download.sh v0.11.0-preview.1
```

## Dependencies and risks

Requires 02-package. A working local binary may differ from the distributed package. Smoke test the exact CI archive before publication and recheck downloaded bytes.

## Review corrections

Three review probes reproduced stale saves losing confirmed coverage, one inaccessible workspace blocking restoration, and terminal sessions staying queued after unreadable transcripts. The corrections serialize checkpoint updates, preserve concurrent collection revisions, prune denied or missing scopes, and retain separate repair dates after final attempts. The full server suite, race detector, vet, host archive, and five-platform archive passed with the preview SDK.

## Results

Pending release verification.
