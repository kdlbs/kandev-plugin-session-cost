# Session Cost

A [Kandev](https://github.com/kdlbs/kandev) plugin that shows the current
session's spend, cost per turn, and per-model usage in the chat composer. The
backend reads the local agent transcript through the [tokscale](https://github.com/junhoyeo/tokscale)
CLI.

When Tokscale reports a matching Devin CLI row (`client: "devin-cli"`), Session
Cost labels its USD model pricing as an estimate and prefixes the toolbar amount
with `≈`. Devin's own [`/session-stats` command](https://docs.devin.ai/cli/reference/commands#session-statistics)
reports session credits and ACUs.

## Screenshots

Session cost details on hover or focus, with the total, cost per turn, token
totals, and per-model breakdown:

![Session cost details](https://raw.githubusercontent.com/kdlbs/kandev-plugin-session-cost/f4c484a3f3f5d84e80baa8950732c98c76ed954a/session-cost-popover.png)

The action appears in the chat composer toolbar:

![Session cost action in the chat bar](https://raw.githubusercontent.com/kdlbs/kandev-plugin-session-cost/f4c484a3f3f5d84e80baa8950732c98c76ed954a/session-cost-toolbar.png)

Kandev generates the settings from `manifest.yaml`. This screenshot shows
the flat form in an earlier Kandev version.

![Session Cost settings](https://raw.githubusercontent.com/kdlbs/kandev-plugin-session-cost/f4c484a3f3f5d84e80baa8950732c98c76ed954a/session-cost-settings.png)

## Behavior

- The action registers once in `chat-input-actions`. Hover or keyboard focus
  starts one request for the active session. Click or tap pins the details open.
- The accessible action label stays “Session cost” when the displayed amount
  changes. On hosts with `host.ui.Action`, the host owns the action's size,
  spacing, focus style, and icon box. Hosts without Action use the plugin's
  existing Button fallback.
- Pinned details show the total cost, cost per turn, and token counts for input,
  output, cache reads, cache writes, and reasoning. They also show each model
  and its cost. Click or tap the action again, click outside, or press Escape
  to close the details.
- Optional statistics collection is disabled by default. When enabled, it
  saves measurements every five minutes (minimum one minute). The settings
  card offers an explicit, resumable historical import using dated buckets.
- Historical import freezes the authorized session list, inventories sources,
  and publishes claims for lifetime totals and dated charts. It checkpoints
  progress for restart and skips ineligible sources. Non-Codex history requires
  a Host and plugin SDK that expose `UsageCollectionTargetV1.AgentRegistryID`.
  Older SDK builds retain the legacy Codex import path.
- With Usage History and statistics collection enabled, the toolbar uses the
  Host's authorized canonical usage as the session index. It shows the saved
  amount immediately and queues background collection for a missing entry or
  an active session whose observation is stale or at least 30 seconds old.
  Completed sessions keep their saved amount until an explicit refresh.
  When a session has no saved amount, the tooltip shows a spinner. On
  subsequent checks, Codex, Claude Code, OpenCode and Copilot can show a
  live estimate from the authorized transcript while collection runs.
  For Codex rollouts up to 128 MiB, the live reader can use a temporary
  copy in the private request directory so new events can arrive during
  parsing. The reader removes the copy after parsing and the plugin cleans
  up the directory when the request ends. Larger files use a direct read.
  If saving fails, the estimate stays visible with a Retry action in the
  pinned details. Saved usage takes precedence as soon as it is available.
  Unknown cost remains unavailable rather than appearing as zero.
- A matching refresh already in progress is shared. The plugin remembers only
  completion times and error codes for up to 32 refresh scopes, not another
  copy of the saved amounts. A failed refresh keeps the previous amount and
  backs off for 10 seconds for that session and client. Explicit refresh
  bypasses the cooldown. Disabling collection prevents these background writes.
- Refresh is available while details are pinned. While the previous estimate
  remains visible, both dividers sweep in sync (a static highlight with reduced
  motion) and screen readers announce the refresh. Reports run in the background
  and share one subprocess with collection and import. Details poll every two
  seconds, retain previous values on failure, and stop polling after 130 seconds.
  Closing details cancels the browser request; reopening reads saved usage again.
  Each request has a ten-second timeout. Reports cache successful data for
  thirty seconds. Shutdown cancels and drains the shared subprocess. Sessions
  without a transcript do not start a report.
- The total changes from green to amber at `warn_threshold` and to red at
  `high_threshold`.
- With `show_cost_delta` on, the details show growth since your previous look
  beside the total and each model's cost. Hover over the total's change to see
  when that was. The first look, an unchanged cost and a lower cost show
  nothing. Reopening within a minute continues the same look. The last seen
  costs are stored in Kandev per user and session.
- The backend maps the Kandev session ID to the agent transcript ID. The UI
  sends only Kandev task and session IDs.
- If tokscale is unavailable, the details explain how to configure its command.

The action label and details are registered with Kandev's plugin translation
API. English is the fallback; Portuguese (Portugal) is also included.

## Historical verification (2026-11-01)

`make test` passed with the Go suite and 76 Node tests. Bundle syntax, package
checks, release-version checks, formatting, vet, and `go mod tidy -diff` passed.
The Linux amd64 package passed manifest, file-list, and hash checks. Its SHA-256
is `5081dd2b4cbe6e2bafb2d62c2a3245276f43756f2cdc157590c3c847c064656d`.

The installed-package smoke ran on a clean Host build from core commit
`cc1a2cf7182d47b35d37aacc94982d4d2e9f61aa`. The Host reported
`v0.98.0-274-gcc1a2cf7182`; its binary SHA-256 is
`db1c82ad16453e2b3b613585d3621c894bd771ce1e02bc0018a20eaea693bc43`. Retries
were disabled. Chromium passed four tests. Mobile Chrome passed three tests.
The tests cover historical imports, import queueing and restart recovery,
desktop and mobile actions, retained usage after deletion, and authenticated
usage.

The historical-import smoke used a non-empty synthetic report. It imported
1,620 tokens and 4,200 cost subcents. The report also covered an unsafe-session
skip and a queued workspace. These browser tests do not run tokscale.

## Historical import scale harness

`test/historical-import-smoke.spec.mjs` remains the small synthetic reviewer
harness. It generates disposable Codex rollouts and includes a separate 64 MiB
rollout. It does not read a user's Codex home or run Tokscale.

`test/historical-import-scale.spec.mjs` is an opt-in installed-host measurement
for a private staged corpus. It requires `SESSION_COST_QA_HOME` to contain a
read-only `.codex/sessions` corpus of at least 1 GiB and a separate
`control/.codex/sessions` sample. The test maps the staged IDs to disposable
Host sessions, filters the offline Tokscale oracle to those eligible targets,
and checks one unrelated rollout stays excluded. It also checks one staged
file larger than 16 MiB, cancellation and restart recovery, repeated imports,
daily totals, reconciliation after a source change, and SQLite/WAL sizes.
Malformed or oversized JSONL records are counted separately and their whole
rollout is excluded from Host targets and token totals, matching the reader's
all-or-nothing validation. The source reader instrumentation is separate from
the Tokscale CLI oracle.

Run the scale spec only with disposable paths and offline pricing:

```sh
SESSION_COST_QA_HOME=/private/qa-home \
SESSION_COST_PRIVATE_HOME=/private/qa-runtime \
SESSION_COST_CONFIG_DIR=/private/qa-runtime/config \
SESSION_COST_CACHE_DIR=/private/qa-runtime/cache \
SESSION_COST_TMPDIR=/private/qa-runtime/tmp \
TOKSCALE_BIN=/path/to/tokscale \
SESSION_COST_READER_BIN=/path/to/source-reader-linux-amd64.bin \
SESSION_COST_PACKAGE_PATH=/path/to/kandev-session-cost.tar.gz \
SESSION_COST_PACKAGE_SHA256=<package-sha256> \
SESSION_COST_PLUGIN_SHA256=<embedded-linux-plugin-sha256> \
SESSION_COST_READER_SHA256=<reader-sha256> \
KANDEV_E2E_BINARY_SHA256=<host-binary-sha256> \
SESSION_COST_EVIDENCE_FILE=/private/evidence/scale-summary.json \
PLUGIN_ROOT=/path/to/session-cost/plugin \
KANDEV_HOST_ROOT="$PWD" \
KANDEV_E2E_BIN=/path/to/kandev \
PLAYWRIGHT_BROWSERS_PATH=/path/to/installed/playwright-browsers \
SESSION_COST_EXPECT_ACTION=1 \
KANDEV_LOG_LEVEL=error \
NODE_OPTIONS=--import=tsx \
TSX_TSCONFIG_PATH="$PWD/apps/web/tsconfig.json" \
KANDEV_SERVER_HOST=127.0.0.1 \
TMPDIR=/private/qa-runtime/tmp pnpm --dir apps/web exec playwright test \
  --config "$PLUGIN_ROOT/test/host-action-smoke.playwright.config.mjs" \
  --project=chromium historical-import-scale.spec.mjs --workers=1 --retries=0
```

The evidence file contains only aggregate counts, token totals, timings,
resource measurements, hashes, and pass/fail checks. It does not include source
IDs or transcript content. Remove the private staged corpus with a guarded
cleanup that verifies its exact QA directory before deletion.

See the [E7 evidence](docs/plans/token-usage/evidence/e7-pr-remediation-20261101/log-summary.json)
for test names and package hashes. This validation does not establish a minimum
Host version. The full-scale PostgreSQL and zero-FLAKY gates remain separate.

## Requirements and permissions

The manifest uses plugin API v1 and requests read-only access to Kandev
sessions, tasks, and saved usage (`api_read: ["sessions", "tasks", "session_usage"]`),
usage writes (`api_write: ["session_usage"]`), durable state, and
per-user state (`user_state`) for the last seen costs. It does not
request credentials. The plugin runs tokscale on the machine that hosts its
backend, so tokscale must be installed there or available through the configured
command. Tokscale also needs read access to that host's local agent history.

**Windows time zones.** Daily collection and historical import need the same
time zone as Tokscale. If you use standalone Tokscale without Node.js, set
`TZ` in the environment that starts the Kandev backend. Use an IANA name that
matches the machine's time zone, such as `Europe/Lisbon`, then restart Kandev.
The plugin checks `TZ` first. If it cannot identify the zone, it tries Node.js
on `PATH`. Without a valid zone, the plugin cannot save dated results. Live
estimates still work with standalone Tokscale.

Tokscale 4.30.0 reads both Devin CLI storage layouts. It can read the
`sessions.db` SQLite database or the per-session files at
`sessions/<id>/meta.json` and `sessions/<id>/log.jsonl`, even when no
database is present. Check both layouts before updating the fallback pin.

The package contains server binaries for Linux amd64 and arm64, macOS amd64 and
arm64, and Windows amd64. The UI uses the host's React instance and does not
bundle a second React runtime.

Session Cost v0.8.0 requires Kandev v0.109.0 or later. You can view and
refresh the current session’s estimate with Usage History off when Kandev
can verify its local transcript. These requests leave saved usage intact.

For saved usage, background collection, and historical import, enable
**Usage history** in **Settings → System → Feature Toggles** and restart Kandev.

## Retained usage development

Collection and import use `HostUsageHistory` and its versioned observation API.
The Host supplies durable subject bindings and owns actor attribution and collector identity.
The plugin saves bindings and pending revisions in Host state before report admission.
An uncertain response replays the same revision and digest after restart.
Reports contain at most 200 observations.

Historical import requires a Host with the retained usage-history interface.
Import requires statistics collection to be enabled; disabling it during a run
stops the import with a resumable disabled state. A Host with the
`features.usageHistory` release toggle off reports the retained interface as
unsupported. The card tells users to update Kandev or turn on Usage history in
Settings > System > Feature Toggles.

### Host trust and action scope

Session Cost is privileged installed backend code. Kandev gates its Host RPCs by the declared manifest capabilities. This gate is not an operating-system sandbox.
The generic `HostUsageHistory` RPC uses the installed plugin identity. It does not carry the user who invoked a browser action.
The manifest grants `api_read: ["session_usage"]` for reads and `api_write: ["session_usage"]` for observation writes.

The authenticated `session-usage` action receives workspace, task, and session selectors from Kandev's verified action context.
Kandev checks the action selectors before dispatch. The action body cannot replace those selectors.
With Usage History off, the action can receive a verified live transcript instead of a retained binding.
Live estimates support local Codex, Claude Code, OpenCode, Copilot CLI, Cursor, Antigravity CLI and Grok sessions. Copilot reads the matching `session-state/<uuid>/events.jsonl` through Tokscale's native parser. Each composer estimate and refresh uses one bounded, target-scoped embedded-reader request; it never invokes the configured CLI command or starts an unfiltered CLI report or full history scan. Claude Code estimates include the session's subagent transcripts. OpenCode reads only the session's rows, from both the `message` and `session_message` tables, and prices replies recorded at zero cost from their token counts. The same estimate replaces saved usage that an agent reported at zero cost, such as OpenCode Go subscription usage, so the card shows API prices. It keeps the saved amount if the estimate is unavailable or has no price. When every rate is known but the only listing is not the model maker's, live and saved costs use it; the live tooltip marks the amount approximate. Antigravity reads `antigravity-cli/conversations/<session>.db`, and Grok reads `agent-host/sessions/<session>/usage.json`; other storage layouts for those agents are not read live.
The reader bounds directory discovery with an explicit entry limit, reads only matching rollout payloads, so decoy payloads are excluded, and fails closed with guidance when traversal is incomplete or matches are ambiguous.
Missing or unsupported transcripts return availability guidance and never fall back to a broad CLI scan. The fresh scoped result is cached briefly with its actual observation time, and explicit refresh performs one new bounded read.

For collection and import, the plugin maps the launch-time registry ID to a Tokscale client, not a model provider. For example, `copilot-acp` maps to `copilot`, `kilocode-acp` to `kilo`, and `mistral-vibe-acp` to `vibe`. Codex retains its rollout reader. Background and hover collection read only the sessions they collect for Codex, Claude Code, OpenCode, Copilot CLI, Cursor, Antigravity CLI, Grok and Vibe. Saved usage of every other session stays in place without opening its transcript, so the size of the local history does not change the content read. Historical import, and collection for any other client, use a local, offline Tokscale scan filtered to the clients in the inventory batch. Only exact client and external session ID matches are staged as usage claims in the private temporary directory. A matching client name alone does not establish coverage. Trae and standalone Antigravity ACP are not assumed to use IDE records. Cursor is covered as described in [Cursor sessions](#cursor-sessions).

### Cursor sessions

Cursor keeps no local usage transcript. Session Cost reads the cache that
Tokscale downloads from Cursor's dashboard API, and matches each event's
`conversationId` with the ACP session ID. Log in once on the Kandev machine:

```bash
npx tokscale@4.30.0 cursor login
```

- A hover, focus or click shows the cached cost at once. If the cache is more
  than 60 seconds old, the plugin runs `<tokscale command> cursor sync` in the
  background and the open popover updates when it ends. **Refresh** syncs
  regardless of age.
- The sync is a network request to Cursor with your Tokscale login. One runs at
  a time, and a failed sync is not retried for 60 seconds.
- With statistics collection on, each pass that includes a Cursor session syncs
  first if the cache is stale. With it off, only your interaction starts a sync.
- Amounts are marked `≈`. They are Cursor's metered token cost, which can differ
  from the amount charged to your plan.
- Only the Cursor account logged in to Tokscale is covered. A request appears
  after Cursor records it and a later sync downloads it.

This background path can populate costs for clients such as Pi without a dedicated live adapter. The first amount appears after collection and Host publication. With history off there is no persistent index or client-wide scan: only bounded live adapters are available.
Before a canonical read, Session Cost asks the Host for a current target in the verified workspace.
It matches the task, session, and any saved subject binding.
If neither the live source context nor the retained interface and point-query acknowledgement is available, the action returns compatibility guidance.
Denied or malformed scope fails closed.

### Legacy webhook behavior

The manifest declares the `session-cost` GET webhook as `authenticated`.
The handler returns HTTP 200 with this fixed body for that key:

```json
{"compatibility":"upgrade_required","error":"Use the authenticated session-usage action to view or refresh usage."}
```

The handler returns 404 for a nil request or an unknown webhook key.
It does not read the query, headers, or body. It makes no Host API or tokscale calls.
Use the authenticated `session-usage` action to read or refresh real usage.

### Captured ownership and metric meaning

The Host captures workspace, organization, user, and actor evidence from trusted admission data. The plugin cannot assign or rewrite those values.
Later user, task-owner, or workspace-owner changes do not change captured attribution. A workspace transfer does not grant a new organization access to history captured by the former organization.
Task or session deletion removes the live link and keeps retained usage. Explicit workspace or organization erasure removes the affected history from the live database.

The Host provides a source-neutral metric view. It selects token and cost evidence independently of the collector.
The Host sets `TokenMetricAbsent` and `CostMetricAbsent` separately. An absent metric contributes nothing. An applicable `nil` amount stays unknown, while a measured zero stays zero.
The Host supplies currency and cost basis for applicable cost rows.
The plugin does not convert currencies or add unlike currencies. It calculates cost per turn only when canonical Kandev turn data is available.
Plugin state keeps bounded bindings, revisions, and digests. It does not keep another copy of canonical amounts or transcripts.

The tokscale adapter preserves exact model labels, nullable token categories,
and USD amounts at 10,000 units per dollar. Tokscale costs remain estimates.
Source client labels do not become model providers.
Unknown token subset relationships, work identities, and pricing provenance remain absent.
The retained SDK has no turn-count field. Tokscale message counts do not establish Kandev turns.
Only canonical Kandev turn evidence produces saved cost per turn.
The source version identifies the adapter contract, not an unobserved installed tokscale version.

Explicit source record IDs support model and provider corrections.
Explicit supersession retires an earlier record in the same source.
Tokscale's ordinary grouped export lacks immutable row IDs.
Its fallback group identity excludes provider labels, but a changed model label cannot prove retirement.
Missing rows never become zero or imply a complete replacement.
Ambiguous provider groups without distinct source record IDs fail before admission.

Import checkpoints retain an immutable snapshot, keyset cursor, target page, and pending source dates.
A deleted live session keeps its retained binding and supported transcript context.
Trusted retained session dates and source coverage bounds allow dated import after live session deletion.
Incomplete bounds remain unknown. Targets without trustworthy dates use lifetime coverage outside dated charts.
The checkpoint retains source date ranges and one pending day, including for long intervals.
Missing diagnostics count each target once after its page finishes.
The sample stays bounded at 100 IDs. Legacy diagnostics carry an explicit reliability warning.
A new import replaces legacy mutable cursor progress.

Saved amounts come only from canonical Host reads.
Accepted source receipts do not establish the selected canonical amount.
Canonical token and cost applicability comes from the Host.
Each total includes only rows where that metric applies.
Applicable nil values remain unknown, including on older Hosts that omit applicability flags.
Exact model/provider display groups use the same rule.
Currency and cost basis come only from applicable cost rows.
Cost per turn still requires known canonical Kandev turn evidence.
Projection status, generation, and pending metadata control saved usage and polling.
While canonical preparation is genuinely pending without any saved amount, the toolbar can show an explicitly marked live estimate.
Only an explicit, consistent Host preparing projection permits that estimate; mixed, unknown, invalid, or superseded publications fail instead.
It resolves the exact current target for the verified session and workspace, then reuses a matching in-memory result or runs one bounded embedded-reader request for that single transcript within the action deadline.
It never starts a global toolbar load, broad CLI fallback, ownership refresh, import, submission, or history scan for an estimate, including when a transcript is missing or unsupported.
The response keeps `saved=false`, `canonical_pending=true` and adds `live_estimate=true`; unsupported, ineligible, missing, or ambiguous inputs return specific safe guidance instead of an invented zero.
Unpriced source rows retain their tokens with `cost_known=false`; mixed priced and unpriced rows keep each known model amount while the session total remains unavailable instead of showing a fake zero.
Preparation success entries expire after 30 seconds and the cache is bounded to 32 entries; poll loops reuse the cached observation without another read, while explicit refresh reads once.
Reused snapshots keep their actual observation time instead of minting a new one on every poll.
A saved canonical amount always replaces the estimate, and denial, invalid publication, erasure, or a changed target discards provisional results.
Host unavailability and deadline failures are reported as failures with actionable retry, never as preparation; prior incomplete estimates are discarded, while an authorized completed saved result may remain with refresh feedback.
The panel polls every two seconds while open under one 130-second budget; expiry aborts the request, clears busy state, shows retry feedback, and enables the retry action.
The retry control’s accessible name matches its visible text.
Only a complete authorized page sequence with one publication supplies saved amounts.
Canonical cursors stay opaque and use the same filter on every page.
A changed publication restarts at the first page, at most twice within one three-second Host budget.
Each attempt stops after 100 pages. Partial pages never become the saved selection.
A ready publication can remain visible while projection work is pending, including after plugin restart.
Those rows come from the Host's last completed publication, with the same generation on every page.
A preparing, mixed, or failed read supplies no accounting fallback from another request or owner.
An empty preparing result shows unavailable usage. It does not become a measured zero.
The plugin stores no canonical amount snapshots in memory or generic Host state.
It keeps only 64 request-order stamps to reject older overlapping reads.
A durable completion marker makes already-migrated restarts use point reads only.
Canonical saved reads do not wait for legacy cleanup.
Initial legacy cleanup uses optional Host state-key pages, with no whole-archive fallback.
Each batch processes at most 200 keys within the three-second Host budget.
A durable queue records each remaining page key. The opaque continuation advances only after the whole page finishes.
One cancellable worker continues larger archives and starts collection after cleanup completes.
Cleanup removes legacy canonical snapshots and strips observation payloads from receipt checkpoints.
Unsupported Hosts require an upgrade for cleanup and collection. Authorized canonical reads remain independent.
Receipt state retains binding/item identities, revision, digest, and acceptance status for exact retries.
Generic Host state has no captured-organization erase contract. It must not hold another accounting copy.
Unsupported RPCs or schema versions show upgrade guidance. Saved values require an authorized Host read.
Invalid queries show an explicit error. Authorization denial clears displayed saved values.
Collection remains disabled by default. Manual calculation still works while collection is disabled.
Historical import status exposes only a narrow view after the Host revalidates its captured-scope snapshot.
Revoked snapshots discard former-scope diagnostics and prevent an old run from restoring the checkpoint.
Target and accepted-receipt reuse also require current scope validation.
Observed active days receive bounded rollover stabilization after midnight, including after restart or terminal transition.
The queue retains up to three actually observed days and shares the existing fair date rotation and subprocess budget.
Unobserved history still belongs to explicit import.
Raw calculation and collection require a current Host target with `SourceScopeStatus` set to `eligible`.
Absent, unknown, or mixed source scope stays unavailable, including manual calculation with collection disabled.
Live session IDs and dates cannot bypass that decision. Cached eligibility and accepted receipts do not supply current authority.
When a saved selection exists, disabled-collection refresh keeps its canonical amounts.
Current/raw eligibility uses one exact `CurrentTarget` point lookup within its Host budget.
The response must acknowledge point support, even when empty. Older Hosts cannot substitute archive enumeration.
Known bindings remain exact constraints after restart, deletion, or pruning. Revoked bindings stay quarantined.
Historical target discovery can prepare metadata before freezing import membership.
Each historical discovery request repeats the same initial query at most four times within its Host budget.
Preparation runs no tokscale command and never counts as an empty or completed import.
The UI shows preparation, preserves authorized saved values, and supports polling and import cancellation.
The existing subprocess coordinator owns refresh, collection, import, cancellation, and shutdown.

### Tokscale group identity

Ordinary Tokscale session/model rows use schema 2 and the pinned `tokscale-session-model-v1` decomposition. Member and record identities use the exact producer `sessionId` and normalized model; provider, client, binding, date, and timezone do not distinguish members. Distinct rollout IDs remain separate even when they map to the same canonical transcript. The canonical ACP ID supplies Host context and checkpoint identity, but it never replaces the producer key.

A metadata-only checkpoint reserves up to 1024 member hashes before reporting. Its key is the canonical transcript plus source date and timezone. Different dates have independent membership. Missing members quarantine the snapshot and preserve accepted values. Rejected new names do not enter the baseline. Missing rows do not create zeroes, tombstones, or inferred renames. Explicit stable-record adapters retain their own correction rules.

Merged provider labels stay raw metadata with unavailable provider attribution. The first-contributor `client` is also raw metadata. The source-defined token total is derived only for the recognized pinned invocation when every category is present and exact addition is safe. Partial fields, unknown commands, and overflow keep the total unknown. Message counts do not establish Kandev turns.

## Older Host compatibility

The `0.5.0` archive was accepted by Kandev `v0.97.0` and `v0.86.0`. The
installed UI paths tested on those Hosts returned fixed `upgrade_required`
guidance. These checks confirm archive acceptance and fallback behavior; they
do not establish retained-usage support or a minimum Kandev version. See the
[historical E6 evidence](docs/plans/token-usage/evidence/e6-integration-20261031/verification.json).

## Settings

Open **Settings → Plugins → Session Cost**.

- `command` sets the tokscale command or path. Empty uses `tokscale` from PATH,
  then the pinned `npx -y tokscale@4.30.0` fallback.
- `warn_threshold` is the USD amount at which the displayed total turns amber.
  Its default is 1.
- `high_threshold` is the USD amount at which the displayed total turns red.
  Its default is 10.
- `show_cost_delta` shows how much the total and each model's cost grew since
  you last opened the details, for example `+$0.42`. Its default is false.
- `collect_statistics` enables collection. Its default is false.
- `collection_interval_minutes` sets the interval. Its default is 5 and its
  minimum is 1. Historical import requires collection to be enabled.

## Install

Download the package from a GitHub Release and upload it in **Settings →
Plugins → Install plugin**. You can also install the local package through the
plugin API:

```sh
curl -F package=@kandev-session-cost-0.25.0.tar.gz http://localhost:8080/api/plugins/install
```

## Develop and verify

Use Go 1.26 and Node.js 24. Go downloads the published SDK version from
`go.mod`. A Kandev source checkout is only needed for packaging tools or
the installed browser smoke.

Keep the exact Go SDK pin and upgrade it deliberately. After an upgrade, run
`go mod tidy`, inspect the installed SDK's `sdk-release.json`, update the
manifest floor if needed, and rerun compatibility, tests, packages, and the
minimum-host smoke. If a frontend SDK dependency is introduced, use the matching
exact `@kdlbs/plugin-sdk` version and pass its installed path to the checker.

Packaging still needs backend-owned `plugin-pack`. `.kandev-pack-ref` pins its
source separately from the published SDK. Create a task-owned tooling checkout
(the root `pluginsdk/` directory is required by the backend module):

```sh
git clone --filter=blob:none --sparse https://github.com/kdlbs/kandev.git /tmp/session-cost-pack-tools
git -C /tmp/session-cost-pack-tools sparse-checkout set apps/backend pluginsdk
git -C /tmp/session-cost-pack-tools checkout --detach "$(cat .kandev-pack-ref)"
export KANDEV_PACK_ROOT=/tmp/session-cost-pack-tools
```

`KANDEV_PACK_ROOT` defaults to `../kandev-pack`. It
must point to the tested tooling revision. The packaging checkout is separate from the SDK checkout.

Run the local checks from the plugin root:

```sh
make sdk-check
make check-format
go mod tidy
git diff --exit-code -- go.mod go.sum
make vet
make test
make build
make package-host
make package
make verify-package-host
make verify-package
```

Release builds omit Go symbols and debug information. `make verify-package`
checks the 100 MiB URL download limit and installs the complete five-platform
archive into a temporary directory using the pinned Kandev installer. This
checks the 200 MiB unpacked limit on Kandev 0.111.0 before publication.

The source reader is pinned to Tokscale 4.30.0 and Rust 1.88.0. `make build`
and `make package-host` compile it on the current machine and embed it in the
Go binary. Full packaging needs five native Rust artifacts under
`.build/readers/`, named `source-reader-<platform>.bin`; the build and release
workflows create these on Linux amd64 and arm64, macOS amd64 and arm64, and
Windows amd64 runners. `make package` embeds each artifact in its matching Go
binary and packages the five declared platforms.

`make test` runs the Rust source-reader parity tests, Go suite, UI bundle
behavior tests, JavaScript syntax check, and negative package/release verifier
tests. `make verify-package-host` checks the package for the current machine.
`make verify-package` checks all five declared platforms, the UI bundle,
manifest identity, exact file inventory, and checksums. `make package-host` and
`make package` create the corresponding archives without the additional
verification step.

The UI has no build step or npm dependencies. The UI tests use fake API
responses. They do not run tokscale or read a real agent database.

## Packaged browser smoke test

Build the disposable Kandev host and its E2E fixture package:

```sh
PLUGIN_ROOT=$PWD
HOST_ROOT=$PLUGIN_ROOT/../kandev
(cd "$HOST_ROOT/apps" && pnpm install --frozen-lockfile)
(cd "$HOST_ROOT" && make build-backend build-web-e2e build-e2e-plugin-package build-e2e-delivery-fixture build-e2e-send-now-fixture)
```

Run both projects separately against the rebuilt package.
The tests install the archive through the host UI and use synthetic report or Codex rollout fixtures.
The retained flow uses real Host admission, canonical reads, and lifecycle operations.
The historical import smoke uses non-empty synthetic reports and verifies legacy-session adoption,
visible progress, a queued workspace, recovery after a plugin restart, and the Token Usage result on
desktop and phone. It also checks that a different plugin's source-owned read cannot expose Session
Cost observations.
The live cost cases restart the disposable Host with Usage History off, write synthetic Codex
rollouts in an isolated CODEX_HOME, keep a stand-in configured command that must not run, and check
the composer and action with Collect statistics on. Set `SESSION_COST_EXPECT_LIVE_SOURCE=1` for a Host that provides
verified live source context.
The Host binaries, web build, and E2E fixture package must come from the same core source.

```sh
(cd "$HOST_ROOT/apps/web" && \
  NODE_OPTIONS='--import=tsx' TSX_TSCONFIG_PATH="$PWD/tsconfig.json" \
  GOMAXPROCS=2 GOFLAGS=-p=1 KANDEV_HOST_ROOT="$HOST_ROOT" \
  KANDEV_SERVER_HOST=127.0.0.1 \
  CAPTURE_PR_ASSETS=1 \
  SESSION_COST_PACKAGE_PATH="$PLUGIN_ROOT/kandev-session-cost-0.25.0.tar.gz" \
  SESSION_COST_EXPECT_ACTION=1 SESSION_COST_EXPECT_LIVE_SOURCE=1 E2E_PORT_OFFSET=22 \
  pnpm exec playwright test --config "$PLUGIN_ROOT/test/host-action-smoke.playwright.config.mjs" \
    --project=chromium --workers=1 --retries=0)

(cd "$HOST_ROOT/apps/web" && \
  NODE_OPTIONS='--import=tsx' TSX_TSCONFIG_PATH="$PWD/tsconfig.json" \
  GOMAXPROCS=2 GOFLAGS=-p=1 KANDEV_HOST_ROOT="$HOST_ROOT" \
  KANDEV_SERVER_HOST=127.0.0.1 \
  CAPTURE_PR_ASSETS=1 \
  SESSION_COST_PACKAGE_PATH="$PLUGIN_ROOT/kandev-session-cost-0.25.0.tar.gz" \
  SESSION_COST_EXPECT_ACTION=1 SESSION_COST_EXPECT_LIVE_SOURCE=1 E2E_PORT_OFFSET=23 \
  pnpm exec playwright test --config "$PLUGIN_ROOT/test/host-action-smoke.playwright.config.mjs" \
    --project=mobile-chrome --workers=1 --retries=0)
```

The earlier upgrade-guidance smokes for Kandev v0.86.0 and v0.97.0
used the pre-release plugin packages recorded in the historical evidence.
The stable v0.10.0 package declares v0.109.0 as its minimum Host.

## CI and releases

### Stable

Session Cost requires Kandev 0.111.0 or later. Use the published
Go SDK v0.11.0 and the packaging revision in `.kandev-pack-ref`.
The previous 0.11.0 preview was for development builds. Its publication
guard blocks further previews until the next preview cycle is reviewed.

Run `python3 scripts/stable-sdk.py verify` with GitHub CLI authenticated
to check the SDK, host and packaging pins. The release workflow checks
these before building native readers. It never rewrites dependency pins.
For a future SDK upgrade, update the exact module and checker versions,
the manifest minimum and the packaging commit together in a PR.

For a version already recorded in the manifest and Makefile, push its matching
tag on the merged commit to publish it. For a new version, run the release
workflow from `main`. Select a patch, minor, or major bump, then
use its dry run before a release. The workflow builds and validates the proposed
version before it pushes release metadata or a tag. A pushed tag must match the
manifest, Makefile, and packaged manifest before the workflow publishes a
GitHub Release with the archive and `checksums.txt`.

Session Cost retained history requires the Host APIs in core PR #3660. Hosts
without those APIs return fixed `upgrade_required` guidance.

## License

See [LICENSE](LICENSE).

### Personal plugin estimates

On compatible Kandev hosts the composer also reads your personal plugin estimates.
Enable **Track my voice usage** in Voice Mode's **Usage and costs** section.
Session Cost shows the agent subtotal, your charges by model, and a daily UTC breakdown.
The combined amount is approximate. A plus sign marks incomplete pricing.
Task-only expenses, such as dictation before task creation, are displayed separately
and excluded from individual sessions. The agent's per-turn price, token counts,
transcript measurements and shared Stats stay unchanged.
