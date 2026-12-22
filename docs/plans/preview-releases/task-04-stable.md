# Prepare the stable SDK transition

[AC-SESSION-COST-PREVIEW-002.2](../../specs/session-cost/requirements/preview-releases.md)
requires a published SDK and an authoritative host minimum. Run 51013438420
built five readers before vet found the missing ownership type in SDK 0.9.0.

1. Pin published SDK v0.10.0, minimum host 0.110.0 and the matching
   packaging commit. Exercise missing publication, incompatible metadata,
   mismatched commits and stale pins with isolated fixtures.
2. Check committed pins and compatibility before native builds. Use the
   published SDK in PR tests and packages.
3. Check all five binaries and smoke test on the minimum host before
   running the stable release workflow.
