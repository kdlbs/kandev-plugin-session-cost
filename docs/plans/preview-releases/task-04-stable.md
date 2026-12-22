# Prepare the stable SDK transition

[AC-SESSION-COST-PREVIEW-002.2](../../specs/session-cost/requirements/preview-releases.md)
requires a published SDK and an authoritative host minimum. Run 51013438420
built five readers before vet found the missing ownership type in SDK 0.9.0.

1. Exercise missing publication, incompatible metadata, mismatched commits,
   stale pins and a successful upgrade using isolated fixtures.
2. Check SDK 0.10.0 and its host before the reader matrix. Prepare the exact
   pins only in a dispatch checkout. Verify tags without rewriting them.
3. Preserve the preview path until the stable commit. Check the dry run,
   compatibility, package and failure paths before allowing publication.

The actual stable release and minimum-host smoke depend on Kandev publishing
the SDK. Keep both outside this PR. No plugin runtime changes are needed.
