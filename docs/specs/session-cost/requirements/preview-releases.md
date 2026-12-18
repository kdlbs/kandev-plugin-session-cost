---
status: draft
system: session-cost
created: 2026-12-18
owners: [kdlbs]
---

# Session Cost previews for Kandev developers

## Overview

Developers running Kandev from source need a downloadable Session Cost package while a merged Host capability awaits a stable release. A preview is an opt-in GitHub prerelease. Stable remains the default distribution channel.

## Requirements

### REQ-SESSION-COST-PREVIEW-001: Install a preview from a verified build

- **AC-SESSION-COST-PREVIEW-001.1:** A maintainer shall be able to validate and build against an identified merged Kandev revision before its SDK release. A missing, floating, unmerged or inconsistent revision shall fail before publication.
- **AC-SESSION-COST-PREVIEW-001.2:** A developer shall be able to install the verified package by URL on the documented development build and use ownership-aware history import without installing an SDK or running a local package server. Repeating the import shall count shared Codex messages once. A subsequent compatible source build shall reuse the installation.
- **AC-SESSION-COST-PREVIEW-001.3:** Each published preview shall expose a unique version, a direct archive link, a digest, the tested Host and plugin revisions and a compatibility warning. An interrupted or duplicate publication shall never overwrite a released package or expose an incomplete download as ready.

### REQ-SESSION-COST-PREVIEW-002: Preserve stable distribution

- **AC-SESSION-COST-PREVIEW-002.1:** A preview shall leave the latest stable download and marketplace selection unchanged. Current incompatible stable Kandev 0.109.0 shall refuse installation before replacing the installed plugin.
- **AC-SESSION-COST-PREVIEW-002.2:** Stable publication shall require published SDK compatibility and an authoritative minimum Host version. A failed stable check shall never select a preview implicitly. After SDK publication the maintainer shall be able to ship stable using the existing release process.

## Exclusions

No new Host API, runtime version bypass, automatic preview updates, user interface changes or guarantees for incompatible future commits. No core release or stable plugin promotion is part of preview delivery.
