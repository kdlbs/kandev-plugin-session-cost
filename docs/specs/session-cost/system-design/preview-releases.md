---
status: draft
system: session-cost
requirements:
  - REQ-SESSION-COST-PREVIEW-001
  - REQ-SESSION-COST-PREVIEW-002
---

# Session Cost preview distribution

## Build inputs and validation

For REQ-SESSION-COST-PREVIEW-001, keep one reviewed full Kandev SHA in the plugin repository for preview builds. Start with `646780c2ebfc1aee72c57e29e9b9678f1246d198` from core #5987. Verify membership in kdlbs/kandev main and the exact checkout identity. Resolve the Go SDK from that checkout's pluginsdk directory in an isolated temporary module file and sum file. Apply the same module selection to tidy, vet, tests and every plugin binary. Verify the selected directory and ownership API before building. Disable ambient workspaces and reject any additional replacement. Keep the pack tool revision in .kandev-pack-ref independently verified. Do not pass plugin module flags into plugin-pack.

The declared stable Go dependency alone cannot compile the new ownership calls yet. Give contributors and read-only PR checks one explicit preview entry point that fetches the pin, runs the checks and cleans up. Verify dependencies outside the SDK are tidy and unchanged. Missing pins or failed checks stop the build. Preserve the published SDK checker for stable. Explain both commands in README.md.

## Package and publication

Reuse the five native reader builds and archive verification in build.yml. Run preview packaging for PRs and for a manual preview dispatch on plugin main. Build without write permission. Validate the numeric base and positive preview sequence, starting with 0.11.0-preview.1. Stage the version in the manifest and package filename without modifying stable source versions. Validate the archived manifest, ID, permissions, executable set, embedded readers, internal checksums and version against the intended tag. Compute SHA-256 over the final archive.

Use a separate, narrowly scoped contents-write job after verification. Bind it to the tested main SHA and same-run artifact digest. Never execute downloaded code in this job. Serialize by tag. Create a draft prerelease with a tag targeting that SHA. Attach the archive and checksum, verify both, then publish as prerelease with latest explicitly false. Include the two SHAs, development-build requirement, checksum and versioned download URL in the notes. Reject conflicting tags, existing assets and reruns against a published version. Leave interrupted drafts unpublished and inspect before cleanup or choosing the next number. Do not edit stable metadata. After publication compare downloaded bytes to the tested artifact and verify the latest stable API still points to the original release.

## Compatibility and recovery

For REQ-SESSION-COST-PREVIEW-002, exclude preview tags from the stable v* trigger and stable version calculation. Keep stable tag verification strict. Fail stable preparation before any commit or tag if the published SDK cannot compile the plugin, metadata is incomplete or the checker rejects the manifest. Stable jobs must never consume preview flags, replacement modules or artifacts. Once published, update the SDK, checker and minimum from the verified release record and run stable checks without a source checkout override.

Kandev skips release comparisons on dev and git-describe builds. A version string cannot prove the ownership API exists. Use a preview-only numeric minimum above current stable 0.109.0, derived by incrementing the current stable patch, to reject existing incompatible releases. This is a lower bound for exclusion, not a promise of support for the next release. Recheck the latest stable at publication and stop if the boundary moved. Document the required source ancestry and test an isolated Host at the pin plus a compatible descendant when available. Published Nightly uses a separate version check and is outside this guarantee.

Use synthetic replayed messages across two transcripts. Verify one credit on import, repeat and restart. Test upgrade from the current stable plugin with preserved settings. Check rejection on stable Host before replacement. Record only revision IDs, digests, public URLs and synthetic observations. No data migration or loader changes. A user can reinstall the previous stable archive without uninstalling and deleting plugin state. Verify this recovery in isolation before recommending it.

## Transition to stable SDK 0.10.0

For AC-SESSION-COST-PREVIEW-002.2, a read-only workflow job rehearses the
upgrade before native builds. It requires public stable releases for the SDK
and the host named in the module record, with both tags resolving to one
commit. The record sets the manifest minimum. The commit pins plugin-pack.
The SDK checker and vet must succeed with the published dependency.

Only a dispatch from the previous SDK pin prepares new files. The release
job repeats preparation at the dispatch SHA, stages the pins, and checks
the packaged minimum before the existing atomic push. A direct tag verifies
the committed pins without upgrading them. PRs retain preview verification
until the stable pins land, then verify the stable host and full archive.
