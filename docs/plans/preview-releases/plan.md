---
created: '2026-12-18'
status: planned
requirements:
  - REQ-SESSION-COST-PREVIEW-001
  - REQ-SESSION-COST-PREVIEW-002
system_design:
  - ../../specs/session-cost/system-design/preview-releases.md
legacy_specs: []
---

# Publish Session Cost previews for Kandev main

## Outcome

Ship an opt-in GitHub asset from plugin PR #22 without waiting for core Stable. The merged core #5987 provides the ownership API. The released SDK currently lacks it. See [requirements](../../specs/session-cost/requirements/preview-releases.md) and [design](../../specs/session-cost/system-design/preview-releases.md).

## Delivery order

- [ ] [Validate pinned preview builds](task-01-build.md)
- [ ] [Protect stable and package previews](task-02-package.md)
- [ ] [Verify installation and release](task-03-deliver.md)

## Validation and recovery

Tasks run in order. Prove the archive on disposable instances before merging. Validate PR CI and unresolved reviews, then run the manual workflow on the merged plugin revision. Return the actual verified asset URL. Preserve stable distribution throughout. Failed checks block publication. Never replace a released asset. No new UI or viewport changes. No core or marketplace edits.
