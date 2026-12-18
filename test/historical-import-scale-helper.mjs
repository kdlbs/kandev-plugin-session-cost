import fs from "node:fs";
import path from "node:path";
import { createHash, randomBytes } from "node:crypto";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { createInterface } from "node:readline";
import { createReadStream } from "node:fs";
import { performance } from "node:perf_hooks";
import { fileURLToPath, pathToFileURL } from "node:url";
import { installSessionCostPackage } from "./host-action-smoke-helper.mjs";

const hostRoot = process.env.KANDEV_HOST_ROOT || fileURLToPath(new URL("../../kandev", import.meta.url));
const pluginId = "kandev-session-cost";
const usageFixturePluginId = "kandev-plugin-e2e";
const usageFixtureTargetPageSize = 200;
const hostUsageTargetPageSize = 50;
const exactReconciliationFailureMessage = "usage reconciliation failed; check collection compatibility and source availability";
const sessionIdPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const sqlite = process.getBuiltinModule("node:sqlite");
if (!sqlite) throw new Error("Scale fixtures require the Node.js SQLite builtin");
const { DatabaseSync } = sqlite;
const importStatusValues = new Set([
  "not_started",
  "preparing",
  "queued",
  "running",
  "completed",
  "incomplete",
  "failed",
  "cancelled",
  "disabled",
  "unsupported",
]);
const statusRequestOutcomes = new Set(["completed", "failed"]);
const statusRequestErrorClasses = new Set(["none", "http_503", "http_other", "request_timeout", "request_failed"]);
const importPhaseValues = new Set(["scanning", "daily", "completed"]);
const reconciliationStatusValues = new Set([
  "idle",
  "queued",
  "running",
  "completed",
  "failed",
  "disabled",
]);
const sourceTargetStatusValues = new Set(["ready", "missing", "unsupported", "read_failed"]);
const ownershipStateValues = new Set(["staging", "sealed", "published", "aborted", "expired"]);
const ownershipStatusValues = new Set([
  "accepted",
  "unchanged",
  "unsupported_version",
  "incomplete",
  "sealed",
  "aborted",
  "not_found",
]);
const grpcStatusCodes = new Set([
  "ABORTED",
  "ALREADY_EXISTS",
  "CANCELLED",
  "DATA_LOSS",
  "DEADLINE_EXCEEDED",
  "FAILED_PRECONDITION",
  "INTERNAL",
  "INVALID_ARGUMENT",
  "NOT_FOUND",
  "OUT_OF_RANGE",
  "PERMISSION_DENIED",
  "RESOURCE_EXHAUSTED",
  "UNAUTHENTICATED",
  "UNAVAILABLE",
  "UNIMPLEMENTED",
  "UNKNOWN",
]);
const reconciliationFailureStages = new Set([
  "checkpoint_load",
  "snapshot_retention",
  "checkpoint_start",
  "workspace_checkpoint_delete",
  "snapshot_release",
  "target_batch",
  "ownership_reader",
  "ownership_snapshot_validate",
  "import_snapshot_authorize",
  "ownership_collect",
  "ownership_apply",
  "checkpoint_publish",
  "checkpoint_page",
  "checkpoint_failure",
  "checkpoint_finish",
]);
const reconciliationFailureClasses = new Set([
  "canceled",
  "current_target_ack_missing",
  "current_target_reply_malformed",
  "deadline",
  "ownership_handle_malformed",
  "ownership_prior_metadata_malformed",
  "snapshot_preparation_reply_malformed",
  "snapshot_retention_ack_missing",
  "snapshot_retention_reply_malformed",
  "snapshot_validation_reply_malformed",
  "target_binding_empty",
  "target_cursor_not_advancing",
  "target_page_limit_exceeded",
  "target_preparation_membership",
  "target_preparing",
  "target_snapshot_changed",
  "unclassified",
  "usage_history_unsupported",
  "usage_scope_changed",
]);
const reconciliationFailureMarker = "session-cost reconciliation failure";
const ownershipStageDiagnosticMarker = "session-cost usage ownership";
const ownershipStageDiagnosticStages = new Set([
  "begin",
  "source_inventory",
  "reader_scratch",
  "reader_metadata",
  "source_order",
  "reader_claims",
  "claim_spool",
  "claim_stage",
  "manifest_stage",
  "snapshot_coverage",
  "seal_publish",
  "receipt_recovery",
  "other",
]);
const ownershipStageDiagnosticOutcomes = new Set(["started", "completed", "failed", "pending", "other"]);
const ownershipStageDiagnosticClasses = new Set([
  "none",
  "deadline",
  "canceled",
  "incomplete",
  "legacy_reconstruction_required",
  "publication_pending",
  "authorization_changed",
  "scope_changed",
  "unsupported",
  "overflow",
  "source_changed",
  "source_order_conflict",
  "source_unreadable",
  "host_rejected",
  "reader_protocol",
  "validation",
  "grpc_ok",
  "grpc_canceled",
  "grpc_invalid_argument",
  "grpc_deadline_exceeded",
  "grpc_not_found",
  "grpc_already_exists",
  "grpc_permission_denied",
  "grpc_resource_exhausted",
  "grpc_failed_precondition",
  "grpc_aborted",
  "grpc_out_of_range",
  "grpc_unimplemented",
  "grpc_internal",
  "grpc_unavailable",
  "grpc_data_loss",
  "grpc_unauthenticated",
  "grpc_unknown",
]);
const ownershipStageDiagnosticGrpcCodes = new Set([
  "OK",
  "Canceled",
  "InvalidArgument",
  "DeadlineExceeded",
  "NotFound",
  "AlreadyExists",
  "PermissionDenied",
  "ResourceExhausted",
  "FailedPrecondition",
  "Aborted",
  "OutOfRange",
  "Unimplemented",
  "Internal",
  "Unavailable",
  "DataLoss",
  "Unauthenticated",
  "Unknown",
]);
const ownershipStageDiagnosticHostResults = new Set([
  "none",
  "accepted",
  "sealed",
  "committed",
  "found",
  "not_found",
  "aborted",
  "unsupported_version",
  "scope_changed",
  "authorization_changed",
  "legacy_reconstruction_required",
  "incomplete",
  "conflict",
  "unknown",
]);
const ownershipStageDiagnosticMetrics = [
  "elapsed_ms",
  "sources",
  "manifests",
  "claims",
  "chunks",
  "generation_bytes",
  "metadata_reader_requests",
  "metadata_reader_ms",
  "claim_reader_requests",
  "claim_reader_ms",
  "claim_spool_ms",
  "claim_stage_calls",
  "claim_stage_ms",
  "manifest_stage_calls",
  "manifest_stage_ms",
];
const lifecycleLogEventClasses = new Set([
  "plugin_action_invocation_failed",
  "supervisor_exit_observed",
  "health_check_failure",
  "restart_attempt_failed",
  "restart_exhausted",
  "go_plugin_process_exit",
]);
const lifecycleSignalClasses = new Set([
  "signal_kill",
  "signal_terminate",
  "signal_interrupt",
  "exit_status",
  "unknown",
]);
const lifecycleOwnershipFields = new Set([
  "stage",
  "outcome",
  "class",
  "grpc",
  "host_result",
  ...ownershipStageDiagnosticMetrics,
]);
const targetPreparationTimeoutMs = 120_000;
const exactStaticImportErrorClasses = new Map([
  ["source reader could not process an authorized transcript", "source_reader_read_failed"],
  ["historical import failed; check collection compatibility and source availability", "historical_import_failure_message"],
  ["source reader returned an invalid target status", "source_reader_invalid_target_status"],
  ["source reader returned an empty target status", "source_reader_empty_target_status"],
  ["source reader runner is unavailable", "source_reader_runner_unavailable"],
  ["pinned source reader returned an incomplete report", "pinned_source_reader_incomplete_report"],
  ["pinned source ownership reader returned an incomplete response", "pinned_ownership_reader_incomplete_response"],
  ["source ownership inventory exceeds its manifest limit", "ownership_inventory_manifest_limit"],
  ["source ownership inventory exceeds its manifest page limit", "ownership_inventory_page_limit"],
  ["source ownership reader response exceeds its size limit", "ownership_reader_response_size_limit"],
  ["source reader batch size must be positive", "source_reader_batch_size_invalid"],
  ["source reader transcript has too many Host targets", "source_reader_target_limit"],
  ["source reader omitted a claim target", "source_reader_claim_target_missing"],
  ["source reader claim handle differs from inventory", "source_reader_claim_handle_mismatch"],
  ["source reader claim spool size does not match its response", "source_reader_claim_spool_size_mismatch"],
  ["source reader returned claims for an unreadable source", "source_reader_claim_for_unreadable_source"],
  ["source ownership chunk count exceeds its manifest field", "ownership_chunk_count_mismatch"],
  ["source ownership manifest page exceeds its size limit", "ownership_manifest_page_size_limit"],
  ["source ownership manifest page limit exceeded", "ownership_manifest_page_limit"],
  ["source ownership claim identity does not match its manifest", "ownership_claim_identity_mismatch"],
  ["source ownership claim spool count does not match its response", "ownership_claim_spool_count_mismatch"],
  ["source reader returned a byte value outside its range", "source_reader_byte_range"],
  ["usage ownership manifest exceeds Host limits", "ownership_host_manifest_limit"],
  ["Host did not acknowledge the usage ownership manifest page", "ownership_manifest_not_acknowledged"],
  ["usage ownership manifest omitted an authorized source binding", "ownership_manifest_source_missing"],
  ["usage source binding changed during import; restart to rebuild the authorized snapshot", "usage_source_binding_changed"],
]);
const safeImportErrorPrefixes = [
  ["creating ownership reader scratch directory:", "ownership_reader_scratch_setup_failed"],
  ["staging source reader:", "source_reader_staging_failed"],
  ["running pinned source reader:", "source_reader_process_failed"],
  ["staging ownership source reader:", "ownership_source_reader_staging_failed"],
  ["staging ownership reader:", "ownership_reader_staging_failed"],
  ["running pinned source ownership reader:", "ownership_reader_process_failed"],
  ["parsing pinned source ownership reader response:", "ownership_reader_response_parse_failed"],
  ["pinned source ownership reader returned", "ownership_reader_response_validation_failed"],
];
let importDiagnosticContext;
let importDiagnosticState;
let scalePreparationStartedAt = 0;
const scalePreparationStages = new Set([
  "source_inventory",
  "jsonl_quality_scan",
  "malformed_reader_safety",
  "oracle_control",
  "oracle_scale_baseline",
  "oracle_scale_repeat",
  "host_restart",
  "plugin_install",
  "fixture_plugin_install",
  "control_workspace_map",
  "control_target_map",
  "control_preimport_gate",
  "scale_target_map",
  "scale_preimport_gate",
  "scale_preimport_publication",
  "scale_diagnostic_import",
  "scale_cancel_staged_wait",
  "scale_cancel_teardown",
]);
const scalePreparationResults = new Set(["started", "completed", "failed"]);
const scaleGateNames = new Set([
  "scale_start",
  "pending_seal_recovery",
  "resume_api_parity",
  "pre_repeat_ui",
  "repeat_import",
  "repeat_api_parity",
  "weekly_reconciliation",
  "changed_api_parity",
  "daily_api_parity",
  "final_ui",
  "evidence",
]);
const scaleGateResults = new Set(["started", "completed", "failed"]);
const scalePreparationMetricNames = new Set([
  "main_files",
  "main_bytes",
  "control_files",
  "control_bytes",
  "invalid_sources",
  "malformed_records",
  "oversized_records",
  "oracle_sessions",
  "oracle_entries",
  "duration_ms",
  "cpu_user_ms",
  "cpu_system_ms",
  "peak_rss_kib",
  "physical_input_bytes",
  "physical_output_bytes",
  "target_count",
  "eligible_target_count",
  "ineligible_target_count",
  "request_count",
  "preparing_response_count",
  "preparation_wait_ms",
  "host_50_crossing_pairs",
  "manifest_100_crossing_pairs",
  "reader_128_crossing_pairs",
  "page_count",
  "source_open_events",
  "source_access_events",
  "timeout_ms",
  "staged_generation_count",
  "staged_claim_count",
  "staged_claim_chunk_count",
  "staged_manifest_page_count",
  "staged_manifest_item_count",
  "remaining_staging_generations",
  "remaining_readers",
  "days_done",
  "days_total",
  "visible_total_tokens",
  "teardown_sample_count",
  "teardown_elapsed_ms",
  "max_visible_total_tokens",
  "max_published_scope_generation",
  "max_days_done",
  "projection_pending",
  "receipt_count",
  "published_count",
]);

function safeStat(file) {
  try {
    return fs.lstatSync(file);
  } catch {
    throw new Error("Scale fixture inventory is unavailable");
  }
}

function compareUtf8Bytes(left, right) {
  return Buffer.compare(Buffer.from(String(left)), Buffer.from(String(right)));
}

function listRolloutFiles(root) {
  const result = [];
  const pending = [root];
  while (pending.length > 0) {
    const directory = pending.pop();
    for (const entry of fs.readdirSync(directory, { withFileTypes: true })) {
      const target = path.join(directory, entry.name);
      if (entry.isSymbolicLink()) throw new Error("Scale fixture contains a symbolic link");
      if (entry.isDirectory()) pending.push(target);
      else if (entry.isFile() && entry.name.endsWith(".jsonl")) result.push(target);
    }
  }
  return result.sort();
}

async function rolloutMetadata(file) {
  const match = file.match(/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$/i);
  if (!match) throw new Error("Scale fixture filename has no session key");
  const transcriptId = match[1].toLowerCase();
  const stat = safeStat(file);
  if (!stat.isFile() || (stat.mode & 0o777) !== 0o400 || stat.nlink !== 1) {
    throw new Error("Scale fixture file is not a private read-only copy");
  }

  let first = true;
  let firstTimestamp;
  let lastTimestamp;
  let embeddedId;
  let forkParentId;
  const lines = createInterface({ input: createReadStream(file), crlfDelay: Infinity });
  for await (const line of lines) {
    if (!line) continue;
    if (first) {
      first = false;
      try {
        const record = JSON.parse(line);
        embeddedId = record?.payload?.id ?? record?.id;
        const payload = record?.payload;
        const source = payload?.source;
        const subagent = source && typeof source === "object" ? source.subagent : undefined;
        const spawn = subagent && typeof subagent === "object" ? subagent.thread_spawn : undefined;
        const parent = payload?.forked_from_id || (spawn && typeof spawn === "object" ? spawn.parent_thread_id : undefined);
        if (typeof parent === "string" && sessionIdPattern.test(parent)) forkParentId = parent.toLowerCase();
      } catch {
        throw new Error("Scale fixture has an invalid first record");
      }
      if (typeof embeddedId !== "string" || embeddedId.toLowerCase() !== transcriptId) {
        throw new Error("Scale fixture session metadata does not match its filename");
      }
    }
    const stamp = line.match(/"timestamp"\s*:\s*"([^"]+)"/);
    if (!stamp) continue;
    const epoch = Date.parse(stamp[1]);
    if (!Number.isFinite(epoch)) continue;
    if (firstTimestamp === undefined || epoch < firstTimestamp) firstTimestamp = epoch;
    if (lastTimestamp === undefined || epoch > lastTimestamp) lastTimestamp = epoch;
  }
  if (first || firstTimestamp === undefined || lastTimestamp === undefined) {
    throw new Error("Scale fixture has no timestamped source records");
  }
  return {
    file,
    transcriptId,
    forkParentId,
    bytes: stat.size,
    firstAt: new Date(firstTimestamp).toISOString(),
    lastAt: new Date(lastTimestamp).toISOString(),
  };
}

const syntheticReplayGroups = [
  {
    parentId: "00000000-0000-7000-8000-00000000f000",
    childIds: ["00000000-0000-7000-8000-00000000f001", "00000000-0000-7000-8000-00000000f002"],
    targetPositions: [49, 50],
    usage: { input_tokens: 1234, cached_input_tokens: 33, output_tokens: 42, reasoning_output_tokens: 11 },
  },
  {
    parentId: "00000000-0000-7000-8000-00000000f100",
    childIds: ["00000000-0000-7000-8000-00000000f101", "00000000-0000-7000-8000-00000000f102"],
    targetPositions: [99, 100],
    usage: { input_tokens: 2001, cached_input_tokens: 17, output_tokens: 35, reasoning_output_tokens: 9 },
  },
  {
    parentId: "00000000-0000-7000-8000-00000000f200",
    childIds: ["00000000-0000-7000-8000-00000000f201", "00000000-0000-7000-8000-00000000f202"],
    targetPositions: [127, 128],
    usage: { input_tokens: 3510, cached_input_tokens: 21, output_tokens: 61, reasoning_output_tokens: 4 },
  },
];

function writeSyntheticReplaySources(codexHome) {
  const replayRoot = path.join(codexHome, "sessions", "scale-replay-fixture");
  ensurePrivateDirectory(replayRoot);
  const replayRows = [];
  for (let groupIndex = 0; groupIndex < syntheticReplayGroups.length; groupIndex += 1) {
    const group = syntheticReplayGroups[groupIndex];
    for (let childIndex = 0; childIndex < group.childIds.length; childIndex += 1) {
      const transcriptId = group.childIds[childIndex];
      const usage = {
        ...group.usage,
        total_tokens: group.usage.input_tokens + group.usage.output_tokens,
      };
      const firstSecond = 10 + groupIndex * 3 + childIndex;
      const timestamp = `2026-12-01T10:00:${String(firstSecond).padStart(2, "0")}.000Z`;
      const records = [
        {
          timestamp,
          type: "session_meta",
          payload: {
            id: transcriptId,
            forked_from_id: group.parentId,
            source: { subagent: { thread_spawn: { parent_thread_id: group.parentId, depth: 1 } } },
            thread_source: "subagent",
            model_provider: "openai",
          },
        },
        { timestamp, type: "turn_context", payload: { model: "gpt-4o" } },
        {
          timestamp,
          type: "event_msg",
          payload: { type: "token_count", info: { total_token_usage: usage, last_token_usage: usage } },
        },
      ];
      const sourceTime = timestamp.slice(0, 19).replaceAll(":", "-");
      const file = path.join(replayRoot, `rollout-${sourceTime}-${transcriptId}.jsonl`);
      if (fs.existsSync(file)) throw new Error("Scale fixture synthetic replay source already exists");
      try {
        fs.writeFileSync(file, `${records.map((record) => JSON.stringify(record)).join("\n")}\n`, { flag: "wx", mode: 0o400 });
        fs.chmodSync(file, 0o400);
      } catch {
        throw new Error("Scale fixture could not write a synthetic replay source");
      }
      replayRows.push({ file, transcriptId, groupIndex, targetPosition: group.targetPositions[childIndex] });
    }
  }
  return replayRows;
}

function writeSyntheticPriceRoundingSource(codexHome) {
  const transcriptId = "00000000-0000-7000-8000-00000000f300";
  const replayRoot = path.join(codexHome, "sessions", "scale-replay-fixture");
  ensurePrivateDirectory(replayRoot);
  const start = Date.parse("2026-12-02T10:00:00.000Z");
  const records = [{
    timestamp: new Date(start).toISOString(),
    type: "session_meta",
    payload: { id: transcriptId, model_provider: "openai" },
  }];
  for (let index = 0; index < 400; index += 1) {
    const timestamp = new Date(start + index * 1000).toISOString();
    const usage = {
      input_tokens: index + 1,
      cached_input_tokens: 0,
      output_tokens: 0,
      reasoning_output_tokens: 0,
      total_tokens: index + 1,
    };
    records.push(
      { timestamp, type: "turn_context", payload: { model: "gpt-4o-mini" } },
      {
        timestamp,
        type: "event_msg",
        payload: {
          type: "token_count",
          info: {
            total_token_usage: usage,
            last_token_usage: {
              input_tokens: 1,
              cached_input_tokens: 0,
              output_tokens: 0,
              reasoning_output_tokens: 0,
              total_tokens: 1,
            },
          },
        },
      },
    );
  }
  const sourceTime = new Date(start).toISOString().slice(0, 19).replaceAll(":", "-");
  const file = path.join(replayRoot, `rollout-${sourceTime}-${transcriptId}.jsonl`);
  if (fs.existsSync(file)) throw new Error("Scale fixture synthetic rounding source already exists");
  try {
    fs.writeFileSync(file, `${records.map((record) => JSON.stringify(record)).join("\n")}\n`, { flag: "wx", mode: 0o400 });
    fs.chmodSync(file, 0o400);
  } catch {
    throw new Error("Scale fixture could not write a synthetic rounding source");
  }
  return { file, transcriptId, groupIndex: -1, targetPosition: 0 };
}

function writePrivateScalePricingFixture(configDir) {
  ensurePrivateDirectory(configDir);
  const file = path.join(configDir, "custom-pricing.json");
  const pricing = {
    models: {
      "gpt-4o-mini": {
        input_cost_per_million_tokens: 10,
        output_cost_per_million_tokens: 20,
        cache_read_input_token_cost_per_million_tokens: 3,
      },
    },
  };
  fs.writeFileSync(file, JSON.stringify(pricing), { flag: "wx", mode: 0o600 });
  fs.chmodSync(file, 0o600);
  return { configured_models: 1, configured_rates: 3 };
}

async function inventory(codexHome) {
  const sessionsRoot = path.join(codexHome, "sessions");
  const files = listRolloutFiles(sessionsRoot);
  const rows = [];
  for (const file of files) rows.push(await rolloutMetadata(file));
  if (new Set(rows.map((row) => row.transcriptId)).size !== rows.length) {
    throw new Error("Scale fixture contains duplicate session keys");
  }
  return rows;
}

async function inspectJsonlRecords(rows) {
  const invalidSessionIds = new Set();
  const malformedSessionIds = new Set();
  const oversizedSessionIds = new Set();
  let malformedJsonlRecords = 0;
  let oversizedJsonlRecords = 0;
  for (const row of rows) {
    let malformed = false;
    let oversized = false;
    const lines = createInterface({ input: createReadStream(row.file), crlfDelay: Infinity });
    for await (const line of lines) {
      if (!line.trim()) continue;
      if (Buffer.byteLength(line) > 16 * 1024 * 1024) {
        oversizedJsonlRecords += 1;
        oversized = true;
        continue;
      }
      try {
        JSON.parse(line);
      } catch {
        malformedJsonlRecords += 1;
        malformed = true;
      }
    }
    if (malformed || oversized) invalidSessionIds.add(row.transcriptId);
    if (malformed) malformedSessionIds.add(row.transcriptId);
    if (oversized) oversizedSessionIds.add(row.transcriptId);
  }
  return {
    invalidSessionIds,
    malformedSessionIds,
    oversizedSessionIds,
    malformedJsonlRecords,
    oversizedJsonlRecords,
  };
}

function ensurePrivateDirectory(directory) {
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  fs.chmodSync(directory, 0o700);
}

function privateRuntimeEnvironment({ home, codexHome, configDir, cacheDir, tmpDir }) {
  return {
    HOME: home,
    USERPROFILE: home,
    CODEX_HOME: codexHome,
    TOKSCALE_CONFIG_DIR: configDir,
    TOKSCALE_CACHE_DIR: cacheDir,
    TOKSCALE_PRICING_CACHE_ONLY: "true",
    XDG_CONFIG_HOME: configDir,
    XDG_CACHE_HOME: cacheDir,
    TMPDIR: tmpDir,
    TZ: "UTC",
  };
}

const ORACLE_DIAGNOSTIC_STAGES = new Set([
  "oracle_control",
  "oracle_scale_baseline",
  "oracle_scale_repeat",
  "oracle_scale_after_first_append",
  "oracle_scale_after_second_append",
  "oracle_daily",
  "oracle_other",
]);
const ORACLE_SPAWN_ERROR_CODES = new Set([
  "EACCES", "EAGAIN", "EBADF", "EBUSY", "EINTR", "EINVAL", "EIO", "EMFILE", "ENFILE",
  "ENOBUFS", "ENOMEM", "ENOSPC", "ENOSYS", "EOVERFLOW", "EPERM", "ETIMEDOUT", "ETXTBSY",
]);
const ORACLE_SIGNAL_CLASSES = new Set(["SIGABRT", "SIGBUS", "SIGINT", "SIGKILL", "SIGPIPE", "SIGSEGV", "SIGTERM", "SIGXCPU", "SIGXFSZ"]);

function safeOracleDiagnosticStage(stage) {
  return ORACLE_DIAGNOSTIC_STAGES.has(stage) ? stage : "oracle_other";
}

function writeOfflineOracleDiagnostic(stage, outcome, result, elapsedMs, extras = {}) {
  const file = process.env.SESSION_COST_ORACLE_DIAGNOSTIC_FILE;
  if (!file) return;
  const spawnErrorCode = result?.error?.code;
  const signal = result?.signal;
  const record = {
    stage: safeOracleDiagnosticStage(stage),
    outcome,
    spawn_error_code: spawnErrorCode ? (ORACLE_SPAWN_ERROR_CODES.has(spawnErrorCode) ? spawnErrorCode : "other") : "none",
    exit_status: Number.isInteger(result?.status) && result.status >= 0 && result.status <= 255 ? result.status : null,
    signal_class: signal ? (ORACLE_SIGNAL_CLASSES.has(signal) ? signal : "other") : "none",
    stdout_bytes: Buffer.byteLength(result?.stdout || "", "utf8"),
    stderr_bytes: Buffer.byteLength(result?.stderr || "", "utf8"),
    elapsed_ms: Number.isFinite(elapsedMs) ? Math.max(0, Math.round(elapsedMs)) : 0,
    ...extras,
  };
  try {
    fs.appendFileSync(file, `${JSON.stringify(record)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Diagnostics never change the oracle result.
  }
}

function runTokscale({ tokScaleBin, homeRoot, codexHome, home, configDir, cacheDir, targetIds, since, until, requireEveryTarget = true, diagnosticStage = "oracle_other" }) {
  ensurePrivateDirectory(path.join(home, "tmp"));
  const env = {
    PATH: process.env.PATH || "/usr/bin:/bin",
    ...privateRuntimeEnvironment({ home, codexHome, configDir, cacheDir, tmpDir: path.join(home, "tmp") }),
  };
  const args = ["--offline", "--no-spinner", "--home", homeRoot, "models", "--json", "--group-by", "session,model", "--client", "codex"];
  if (since) args.push("--since", since);
  if (until) args.push("--until", until);
  const resourceWrapper = [
    "import json, resource, subprocess, sys, time",
    "started = time.perf_counter()",
    "completed = subprocess.run(sys.argv[1:], capture_output=True, text=True)",
    "elapsed = round((time.perf_counter() - started) * 1000)",
    "if completed.returncode != 0: sys.stderr.write('offline oracle failed'); raise SystemExit(completed.returncode)",
    "usage = resource.getrusage(resource.RUSAGE_CHILDREN)",
    "print(json.dumps({'report': json.loads(completed.stdout), 'metrics': {'duration_ms': elapsed, 'cpu_user_ms': round(usage.ru_utime * 1000), 'cpu_system_ms': round(usage.ru_stime * 1000), 'peak_rss_kib': int(usage.ru_maxrss), 'physical_input_bytes': int(usage.ru_inblock * 512), 'physical_output_bytes': int(usage.ru_oublock * 512)}}))",
  ].join("\n");
  const started = performance.now();
  const result = spawnSync("python3", ["-c", resourceWrapper, tokScaleBin, ...args], { env, encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
  const elapsedMs = performance.now() - started;
  if (result.error || result.status !== 0) {
    writeOfflineOracleDiagnostic(diagnosticStage, result.error ? "spawn_error" : result.signal ? "signal" : "nonzero_exit", result, elapsedMs);
    throw new Error("Offline Tokscale oracle failed");
  }
  let report;
  try {
    report = JSON.parse(result.stdout).report;
  } catch {
    writeOfflineOracleDiagnostic(diagnosticStage, "invalid_json", result, elapsedMs);
    throw new Error("Offline Tokscale oracle returned invalid JSON");
  }
  let resourceMetrics;
  try {
    resourceMetrics = JSON.parse(result.stdout).metrics;
  } catch {
    writeOfflineOracleDiagnostic(diagnosticStage, "invalid_resource_json", result, elapsedMs);
    throw new Error("Offline Tokscale resource sample was unavailable");
  }
  const wanted = new Set(targetIds);
  const sessionKey = (entry) => String(entry.sessionId || "").slice(-36).toLowerCase();
  const entries = (report.entries || []).filter((entry) => wanted.has(sessionKey(entry)));
  const sessions = new Set(entries.map(sessionKey));
  const sum = (key) => entries.reduce((total, entry) => total + Number(entry[key] || 0), 0);
  const sessionTotals = new Map();
  for (const entry of entries) {
    const transcriptId = sessionKey(entry);
    const current = sessionTotals.get(transcriptId) ?? {
      input_tokens: 0,
      output_tokens: 0,
      cache_read_tokens: 0,
      cache_write_tokens: 0,
      reasoning_tokens: 0,
      message_count: 0,
      cost_usd: 0,
    };
    current.input_tokens += Number(entry.input || 0);
    current.output_tokens += Number(entry.output || 0);
    current.cache_read_tokens += Number(entry.cacheRead || 0);
    current.cache_write_tokens += Number(entry.cacheWrite || 0);
    current.reasoning_tokens += Number(entry.reasoning || 0);
    current.message_count += Number(entry.messageCount || 0);
    current.cost_usd += Number(entry.cost || 0);
    sessionTotals.set(transcriptId, current);
  }
  const output = {
    oracle_entries: entries.length,
    oracle_sessions: sessions.size,
    input_tokens: sum("input"),
    output_tokens: sum("output"),
    cache_read_tokens: sum("cacheRead"),
    cache_write_tokens: sum("cacheWrite"),
    reasoning_tokens: sum("reasoning"),
    message_count: sum("messageCount"),
    cost_usd: Number(sum("cost").toFixed(8)),
    ...resourceMetrics,
  };
  if (
    (requireEveryTarget && output.oracle_sessions !== wanted.size) ||
    output.oracle_sessions > wanted.size ||
    Object.values(output).some((value) => typeof value === "number" && !Number.isFinite(value))
  ) {
    writeOfflineOracleDiagnostic(diagnosticStage, "coverage_mismatch", result, elapsedMs, {
      target_count: wanted.size,
      observed_sessions: output.oracle_sessions,
      require_every_target: requireEveryTarget,
    });
    throw new Error("Offline Tokscale oracle did not cover the expected target set");
  }
  output.total_tokens = output.input_tokens + output.output_tokens + output.cache_read_tokens + output.cache_write_tokens + output.reasoning_tokens;
  Object.defineProperty(output, "sessionTotalsByTranscript", { value: sessionTotals, enumerable: false });
  return output;
}

function runMeasuredTokscale(stage, options) {
  recordScalePreparation(stage, "started");
  try {
    const result = runTokscale({ ...options, diagnosticStage: stage });
    recordScalePreparation(stage, "completed", {
      oracle_sessions: result.oracle_sessions,
      oracle_entries: result.oracle_entries,
      duration_ms: result.duration_ms,
      cpu_user_ms: result.cpu_user_ms,
      cpu_system_ms: result.cpu_system_ms,
      peak_rss_kib: result.peak_rss_kib,
      physical_input_bytes: result.physical_input_bytes,
      physical_output_bytes: result.physical_output_bytes,
    });
    return result;
  } catch (error) {
    recordScalePreparation(stage, "failed");
    throw error;
  }
}

function verifyMalformedSourceSafeFailure({ readerBinary, row, codexHome, home, configDir, cacheDir, tmpDir }) {
  const requestRoot = path.join(tmpDir, `malformed-reader-${process.pid}`);
  ensurePrivateDirectory(requestRoot);
  const requestPath = path.join(requestRoot, "request.json");
  const spoolPath = path.join(requestRoot, "claims.ndjson");
  const request = {
    claimStreamVersion: 1,
    namespaceKey: [...randomBytes(32)],
    claimOutputPath: spoolPath,
    targets: [{
      key: "malformed-source",
      transcriptId: row.transcriptId,
      subjectBindings: ["malformed-qa-binding"],
      sourceOrderRank: 0,
    }],
  };
  fs.writeFileSync(requestPath, JSON.stringify(request), { mode: 0o600 });
  const result = spawnSync(readerBinary, [requestPath], {
    env: {
      PATH: process.env.PATH || "/usr/bin:/bin",
      ...privateRuntimeEnvironment({ home, codexHome, configDir, cacheDir, tmpDir }),
    },
    encoding: "utf8",
    maxBuffer: 8 * 1024 * 1024,
  });
  fs.rmSync(requestRoot, { recursive: true, force: true });
  if (result.error || result.status !== 0) {
    throw new Error("Malformed source-reader safety check failed without exposing diagnostics");
  }
  let response;
  try {
    response = JSON.parse(result.stdout);
  } catch {
    throw new Error("Malformed source-reader safety check returned invalid data");
  }
  if (response.targets?.["malformed-source"]?.status !== "read_failed") {
    throw new Error("Malformed source was not safely rejected by the source reader");
  }
  return {
    tested_source_files: 1,
    status: "read_failed",
    parser_diagnostics_exposed: false,
  };
}

function usageActionPath(action) {
  return `/api/plugins/${pluginId}/actions/${action}`;
}

function usageFixtureActionPath() {
  return `/api/plugins/${usageFixturePluginId}/actions/usage-history-fixture`;
}

async function action(apiClient, actionKey, workspaceId, requestOptions) {
  const response = await apiClient.rawRequest("POST", usageActionPath(actionKey), {
    workspaceId,
    body: {},
  }, requestOptions);
  if (!response.ok) throw new Error(`Installed Session Cost action failed (action=${actionKey}, http=${response.status})`);
  return { ...(await response.json()), httpStatus: response.status };
}

function statusRequestErrorClass(error, httpStatus = safeHttpStatus(error)) {
  if (httpStatus === 503) return "http_503";
  if (httpStatus >= 400 && httpStatus < 600) return "http_other";
  if (error?.name === "AbortError" || error?.name === "TimeoutError") return "request_timeout";
  return "request_failed";
}

function safeStatusRequestSnapshot(context) {
  const request = context?.lastStatusRequest;
  if (!request || typeof request !== "object") return null;
  const outcome = safeEnum(request.outcome, statusRequestOutcomes);
  const errorClass = safeEnum(request.error_class, statusRequestErrorClasses);
  if (!outcome || !errorClass) return null;
  return {
    outcome,
    http_status: safeCounter(request.http_status),
    error_class: errorClass,
    duration_ms: safeCounter(request.duration_ms),
  };
}

function safeRestartReadinessSnapshot(context) {
  const readiness = context?.restartReadiness;
  if (!readiness) return null;
  return {
    schema_version: 1,
    stage: ["scale_restart_resume", "scale_reconciliation"].includes(context.stage) ? context.stage : "other",
    outcome: safeEnum(readiness.outcome, new Set(["waiting", "ready", "failed", "timed_out"])) || "other",
    error_class: safeEnum(readiness.errorClass, new Set([
      "none", "http_503", "http_other", "request_timeout", "request_failed", "invalid_status", "readiness_timeout",
    ])) || "other",
    probe_attempts: safeCounter(readiness.probeAttempts),
    tolerated_startup_404_count: safeCounter(readiness.toleratedStartup404Count),
    tolerated_startup_503_count: safeCounter(readiness.toleratedStartup503Count),
    post_readiness_404_count: safeCounter(readiness.postReadiness404Count),
    post_readiness_503_count: safeCounter(readiness.postReadiness503Count),
    plugin_process_seen: readiness.pluginProcessSeen === true,
    ready_http_status: safeCounter(readiness.readyHttpStatus),
    ready_status: safeEnum(readiness.readyStatus, importStatusValues) || "",
    restart_call_duration_ms: safeCounter(readiness.restartCallDurationMs),
    availability_after_restart_ms: safeCounter(readiness.availabilityAfterRestartMs),
    probe_elapsed_ms: safeCounter(readiness.probeElapsedMs),
    overall_status_deadline_ms: safeCounter(readiness.overallStatusDeadlineMs),
  };
}

function writeRestartReadinessDiagnostic(context) {
  const reconciliationRestart = context?.stage === "scale_reconciliation";
  const file = reconciliationRestart
    ? process.env.SESSION_COST_RECONCILIATION_READINESS_DIAGNOSTIC_FILE
    : process.env.SESSION_COST_RESTART_READINESS_DIAGNOSTIC_FILE;
  const readiness = safeRestartReadinessSnapshot(context);
  if (!file || !readiness) return;
  try {
    ensurePrivateDirectory(path.dirname(file));
    const serialized = `${JSON.stringify(readiness)}\n`;
    if (reconciliationRestart) fs.appendFileSync(file, serialized, { mode: 0o600 });
    else fs.writeFileSync(file, `${JSON.stringify(readiness, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Readiness evidence must never change the import outcome.
  }
}

async function waitForHistoricalImportStatusReady({
  apiClient,
  backend,
  workspaceId,
  context,
  restartStartedAt,
  restartCallDurationMs,
  overallDeadlineAt,
  maxWaitMs = 60_000,
  startupRetryHttpStatuses = [503],
  recordReadyProgress = true,
}) {
  const startedAt = Date.now();
  const deadlineAt = Math.min(overallDeadlineAt, startedAt + maxWaitMs);
  const readiness = {
    outcome: "waiting",
    errorClass: "none",
    probeAttempts: 0,
    toleratedStartup404Count: 0,
    toleratedStartup503Count: 0,
    postReadiness503Count: 0,
    postReadiness404Count: 0,
    pluginProcessSeen: false,
    readyHttpStatus: 0,
    readyStatus: "",
    restartCallDurationMs,
    availabilityAfterRestartMs: 0,
    probeElapsedMs: 0,
    overallStatusDeadlineMs: 0,
  };
  context.restartReadiness = readiness;
  const failReadiness = (outcome, errorClass) => {
    readiness.outcome = outcome;
    readiness.errorClass = errorClass;
    readiness.probeElapsedMs = Date.now() - startedAt;
    readiness.overallStatusDeadlineMs = Math.max(0, overallDeadlineAt - startedAt);
    writeRestartReadinessDiagnostic(context);
    throw new Error(`historical_import_status_readiness_${errorClass}`);
  };
  while (Date.now() <= deadlineAt) {
    const processAlive = installedPluginProcessRunning(backend);
    readiness.pluginProcessSeen ||= processAlive;
    if (processAlive) {
      readiness.probeAttempts += 1;
      let probe;
      try {
        probe = await action(apiClient, "historical-import-status", workspaceId);
      } catch (error) {
        const httpStatus = safeHttpStatus(error);
        if (!startupRetryHttpStatuses.includes(httpStatus)) {
          failReadiness("failed", statusRequestErrorClass(error, httpStatus));
        }
        if (httpStatus === 404) readiness.toleratedStartup404Count += 1;
        else if (httpStatus === 503) readiness.toleratedStartup503Count += 1;
      }
      if (probe) {
        const statusValue = safeEnum(probe.status, importStatusValues);
        if (probe.httpStatus !== 200 || !statusValue || statusValue === "other") {
          failReadiness("failed", "invalid_status");
        }
        const readyAt = Date.now();
        readiness.outcome = "ready";
        readiness.readyHttpStatus = probe.httpStatus;
        readiness.readyStatus = statusValue;
        readiness.availabilityAfterRestartMs = Math.max(0, readyAt - restartStartedAt);
        readiness.probeElapsedMs = readyAt - startedAt;
        readiness.overallStatusDeadlineMs = Math.max(0, overallDeadlineAt - startedAt);
        context.statusReadyAt = readyAt;
        writeRestartReadinessDiagnostic(context);
        if (recordReadyProgress) recordImportProgress(context, probe, { force: true });
        return readiness;
      }
    }
    await new Promise((resolve) => setTimeout(resolve, Math.min(250, Math.max(1, deadlineAt - Date.now()))));
  }
  failReadiness("timed_out", "readiness_timeout");
}

async function status(apiClient, workspaceId, { timeoutMs = 0 } = {}) {
  const startedAt = performance.now();
  const controller = timeoutMs > 0 ? new AbortController() : undefined;
  const timeout = controller ? setTimeout(() => controller.abort(), timeoutMs) : undefined;
  try {
    const result = await action(
      apiClient,
      "historical-import-status",
      workspaceId,
      controller ? { signal: controller.signal } : undefined,
    );
    if (importDiagnosticContext?.workspaceId === workspaceId) {
      importDiagnosticContext.lastStatusRequest = {
        outcome: "completed",
        http_status: safeCounter(result.httpStatus),
        error_class: "none",
        duration_ms: Math.max(0, Math.round(performance.now() - startedAt)),
      };
      recordImportProgress(importDiagnosticContext, result);
    }
    return result;
  } catch (error) {
    if (importDiagnosticContext?.workspaceId === workspaceId) {
      const httpStatus = safeHttpStatus(error);
      if (importDiagnosticContext.restartReadiness?.outcome === "ready" && httpStatus === 404) {
        importDiagnosticContext.restartReadiness.postReadiness404Count += 1;
        writeRestartReadinessDiagnostic(importDiagnosticContext);
      }
      if (importDiagnosticContext.restartReadiness?.outcome === "ready" && httpStatus === 503) {
        importDiagnosticContext.restartReadiness.postReadiness503Count += 1;
        writeRestartReadinessDiagnostic(importDiagnosticContext);
      }
      importDiagnosticContext.lastStatusRequest = {
        outcome: "failed",
        http_status: httpStatus,
        error_class: statusRequestErrorClass(error, httpStatus),
        duration_ms: Math.max(0, Math.round(performance.now() - startedAt)),
      };
      if (!importDiagnosticContext.firstStatusFailureRequest) {
        importDiagnosticContext.firstStatusFailureRequest = { ...importDiagnosticContext.lastStatusRequest };
      }
      if (httpStatus === 503 || importDiagnosticContext.lastStatusRequest.error_class === "request_timeout") {
        captureLifecycleSample(importDiagnosticContext, "status_request_failure");
      }
    }
    throw error;
  } finally {
    if (timeout) clearTimeout(timeout);
  }
}

function safeEnum(value, allowed) {
  return typeof value === "string" && allowed.has(value) ? value : value ? "other" : "";
}

function safeCounter(value) {
  const number = Number(value ?? 0);
  return Number.isSafeInteger(number) && number >= 0 ? number : 0;
}

function classifyImportError(value) {
  if (typeof value !== "string" || value.length === 0) {
    return { present: false, class: "none", code: "", readerFailureStage: "none", staticMessageClass: "none" };
  }
  const normalized = value.toUpperCase();
  const lower = value.toLowerCase();
  const code = [...grpcStatusCodes].find((candidate) => normalized.includes(candidate)) || "";
  let staticMessageClass = exactStaticImportErrorClasses.get(lower) || "unmatched";
  if (staticMessageClass === "unmatched") {
    staticMessageClass = safeImportErrorPrefixes.find(([prefix]) => lower.startsWith(prefix))?.[1] || "unmatched";
  }
  const readerFailureStage = [
    ["creating ownership reader scratch directory", "reader_scratch_setup"],
    ["staging ownership source reader", "reader_binary_stage"],
    ["running pinned source ownership reader", "reader_process"],
    ["parsing pinned source ownership reader response", "reader_response_parse"],
    ["pinned source ownership reader returned", "reader_response_validation"],
    ["source reader runner is unavailable", "reader_runner_unavailable"],
  ].find(([prefix]) => lower.startsWith(prefix))?.[1] || "pre_reader_or_other";
  let errorClass = "other";
  if (/(UNIMPLEMENTED|UNSUPPORTED[_ ]VERSION|CAPABILITY)/.test(normalized)) errorClass = "capability";
  else if (/(DEADLINE|TIMEOUT|CANCELLED)/.test(normalized)) errorClass = "timeout_or_cancel";
  else if (/(OWNERSHIP|MANIFEST|RECEIPT|GENERATION|SEAL)/.test(normalized)) errorClass = "ownership";
  else if (/(READER|SOURCE|TRANSCRIPT|JSONL|PARSE)/.test(normalized)) errorClass = "reader";
  return {
    present: true,
    class: errorClass,
    code,
    readerFailureStage,
    staticMessageClass,
  };
}

function tableExists(database, tableName) {
  return Boolean(
    database.prepare("SELECT 1 AS found FROM sqlite_master WHERE type = 'table' AND name = ?").get(tableName),
  );
}

function readOwnershipProgress(backend, workspaceId) {
  const database = new DatabaseSync(path.join(backend.tmpDir, "kandev.db"), { readOnly: true });
  try {
    if (!tableExists(database, "usage_ownership_generations")) {
      return { schema_present: false };
    }
    const generations = database.prepare(`SELECT state, schema_version, COUNT(*) AS generation_count,
      COALESCE(SUM(expected_source_count), 0) AS expected_source_count,
      COALESCE(SUM(source_count), 0) AS source_count,
      COALESCE(SUM(expected_manifest_page_count), 0) AS expected_manifest_page_count,
      COALESCE(SUM(chunk_count), 0) AS chunk_count,
      COALESCE(SUM(claim_count), 0) AS claim_count,
      COALESCE(SUM(byte_count), 0) AS byte_count,
      COALESCE(SUM(CASE WHEN receipt_id <> '' THEN 1 ELSE 0 END), 0) AS receipt_count,
      COALESCE(SUM(CASE WHEN published_scope_generation IS NOT NULL THEN 1 ELSE 0 END), 0) AS published_count,
      COALESCE(MAX(published_scope_generation), 0) AS published_scope_generation
      FROM usage_ownership_generations WHERE workspace_id = ? GROUP BY state, schema_version`)
      .all(workspaceId);
    const summary = {
      schema_present: true,
      generation_count: 0,
      source_count: 0,
      expected_source_count: 0,
      manifest_page_count: 0,
      expected_manifest_page_count: 0,
      chunk_count: 0,
      claim_count: 0,
      byte_count: 0,
      receipt_count: 0,
      published_count: 0,
      published_scope_generation: 0,
      schema_versions: [],
      states: [],
      schema_version_counts: {},
      state_counts: {},
      state_progress: {},
    };
    for (const row of generations) {
      summary.generation_count += safeCounter(row.generation_count);
      summary.source_count += safeCounter(row.source_count);
      summary.expected_source_count += safeCounter(row.expected_source_count);
      summary.expected_manifest_page_count += safeCounter(row.expected_manifest_page_count);
      summary.chunk_count += safeCounter(row.chunk_count);
      summary.claim_count += safeCounter(row.claim_count);
      summary.byte_count += safeCounter(row.byte_count);
      summary.receipt_count += safeCounter(row.receipt_count);
      summary.published_count += safeCounter(row.published_count);
      summary.published_scope_generation = Math.max(
        summary.published_scope_generation,
        safeCounter(row.published_scope_generation),
      );
      if (!summary.schema_versions.includes(safeCounter(row.schema_version))) {
        summary.schema_versions.push(safeCounter(row.schema_version));
      }
      const schemaVersion = String(safeCounter(row.schema_version));
      summary.schema_version_counts[schemaVersion] = safeCounter(row.generation_count);
      const state = safeEnum(row.state, ownershipStateValues);
      if (state) {
        summary.state_counts[state] = safeCounter(row.generation_count);
        if (!summary.states.includes(state)) summary.states.push(state);
        const stateProgress = summary.state_progress[state] ?? {
          generation_count: 0,
          expected_source_count: 0,
          source_count: 0,
          expected_manifest_page_count: 0,
          claim_count: 0,
          chunk_count: 0,
          receipt_count: 0,
          published_count: 0,
          manifest_page_count: 0,
          manifest_item_count: 0,
          manifest_byte_count: 0,
        };
        stateProgress.generation_count += safeCounter(row.generation_count);
        stateProgress.expected_source_count += safeCounter(row.expected_source_count);
        stateProgress.source_count += safeCounter(row.source_count);
        stateProgress.expected_manifest_page_count += safeCounter(row.expected_manifest_page_count);
        stateProgress.claim_count += safeCounter(row.claim_count);
        stateProgress.chunk_count += safeCounter(row.chunk_count);
        stateProgress.receipt_count += safeCounter(row.receipt_count);
        stateProgress.published_count += safeCounter(row.published_count);
        summary.state_progress[state] = stateProgress;
      }
    }
    summary.schema_versions.sort((a, b) => a - b);
    summary.states.sort();

    if (!tableExists(database, "usage_ownership_manifest_pages")) {
      return { ...summary, manifest_page_rows: 0, manifest_item_count: 0, manifest_byte_count: 0 };
    }
    const pages = database.prepare(`SELECT g.state, COUNT(*) AS page_rows,
      COALESCE(SUM(p.item_count), 0) AS item_count, COALESCE(SUM(p.byte_count), 0) AS byte_count
      FROM usage_ownership_manifest_pages p JOIN usage_ownership_generations g USING (generation_id)
      WHERE g.workspace_id = ? GROUP BY g.state`).all(workspaceId);
    summary.manifest_page_rows = 0;
    summary.manifest_item_count = 0;
    summary.manifest_byte_count = 0;
    for (const row of pages) {
      const state = safeEnum(row.state, ownershipStateValues);
      const pageRows = safeCounter(row.page_rows);
      const itemCount = safeCounter(row.item_count);
      const byteCount = safeCounter(row.byte_count);
      summary.manifest_page_rows += pageRows;
      summary.manifest_item_count += itemCount;
      summary.manifest_byte_count += byteCount;
      if (state) {
        const stateProgress = summary.state_progress[state] ?? {
          generation_count: 0,
          expected_source_count: 0,
          source_count: 0,
          expected_manifest_page_count: 0,
          claim_count: 0,
          chunk_count: 0,
          receipt_count: 0,
          published_count: 0,
          manifest_page_count: 0,
          manifest_item_count: 0,
          manifest_byte_count: 0,
        };
        stateProgress.manifest_page_count += pageRows;
        stateProgress.manifest_item_count += itemCount;
        stateProgress.manifest_byte_count += byteCount;
        summary.state_progress[state] = stateProgress;
      }
    }
    summary.manifest_page_count = summary.manifest_page_rows;

    if (tableExists(database, "usage_ownership_manifests")) {
      const manifests = database.prepare(`SELECT operation, COUNT(*) AS source_count,
        COALESCE(SUM(expected_claim_count), 0) AS expected_claim_count,
        COALESCE(SUM(received_claim_count), 0) AS received_claim_count,
        COALESCE(SUM(expected_chunk_count), 0) AS expected_chunk_count,
        COALESCE(SUM(received_chunk_count), 0) AS received_chunk_count
        FROM usage_ownership_manifests m JOIN usage_ownership_generations g USING (generation_id)
        WHERE g.workspace_id = ? GROUP BY operation`).all(workspaceId);
      const operations = {};
      for (const row of manifests) {
        const operation = safeEnum(row.operation, new Set(["replace", "preserve", "retire"]));
        operations[operation || "other"] = safeCounter(row.source_count);
        summary.manifest_expected_claim_count =
          safeCounter(summary.manifest_expected_claim_count) + safeCounter(row.expected_claim_count);
        summary.manifest_received_claim_count =
          safeCounter(summary.manifest_received_claim_count) + safeCounter(row.received_claim_count);
        summary.manifest_expected_chunk_count =
          safeCounter(summary.manifest_expected_chunk_count) + safeCounter(row.expected_chunk_count);
        summary.manifest_received_chunk_count =
          safeCounter(summary.manifest_received_chunk_count) + safeCounter(row.received_chunk_count);
      }
      summary.manifest_operations = operations;
    }
    summary.begin_status = summary.generation_count > 0 ? "accepted" : "not_observed";
    summary.manifest_stage_status = summary.manifest_page_rows > 0 ? "accepted" : "not_observed";
    summary.claim_stage_status = summary.chunk_count > 0
      ? "accepted"
      : safeCounter(summary.manifest_expected_chunk_count) === 0 && summary.manifest_page_rows > 0
        ? "not_required"
        : "not_observed";
    summary.seal_status = summary.states.includes("sealed") || summary.states.includes("published")
      ? "sealed"
      : summary.generation_count > 0 ? "not_sealed" : "not_observed";
    summary.receipt_state = summary.receipt_count > 0 ? "present" : "absent";
    summary.capability_observation = summary.generation_count > 0
      ? "observed_through_generation"
      : "no_standalone_handshake";
    return summary;
  } finally {
    database.close();
  }
}

function safeProcessRunning(pid) {
  if (!Number.isSafeInteger(Number(pid)) || Number(pid) <= 0) return false;
  try {
    process.kill(Number(pid), 0);
    return true;
  } catch {
    return false;
  }
}

function safeHttpStatus(error) {
  const match = String(error?.message || "").match(/\bhttp=(\d{3})\b/);
  return match ? Number(match[1]) : 0;
}

function installedPluginProcessRunning(backend) {
  if (process.platform !== "linux") return null;
  const expectedHash = process.env.SESSION_COST_PLUGIN_SHA256;
  if (!expectedHash || !backend?.tmpDir) return null;
  const expectedHome = path.join(backend.tmpDir, ".kandev");
  let procEntries;
  try {
    procEntries = fs.readdirSync("/proc").filter((entry) => /^\d+$/.test(entry));
  } catch {
    return null;
  }
  for (const pid of procEntries) {
    try {
      const environment = fs.readFileSync(`/proc/${pid}/environ`);
      if (
        !environment.includes(Buffer.from(`KANDEV_HOME_DIR=${expectedHome}\0`)) &&
        !environment.includes(Buffer.from(`HOME=${backend.tmpDir}\0`))
      ) {
        continue;
      }
      const binaryHash = createHash("sha256").update(fs.readFileSync(`/proc/${pid}/exe`)).digest("hex");
      if (binaryHash === expectedHash) return true;
    } catch {
      // A process can exit or become inaccessible between enumeration and inspection.
    }
  }
  return false;
}

function procProcessMetrics(pid) {
  try {
    const status = fs.readFileSync(`/proc/${pid}/status`, "utf8");
    const stat = fs.readFileSync(`/proc/${pid}/stat`, "utf8");
    const endOfCommand = stat.lastIndexOf(")");
    if (endOfCommand < 0) return null;
    const statFields = stat.slice(endOfCommand + 1).trim().split(/\s+/);
    const startTicks = safeCounter(statFields[19]);
    const cpuTicks = safeCounter(statFields[11]) + safeCounter(statFields[12]);
    return {
      identity: `${pid}:${startTicks}`,
      rssCurrentKiB: safeCounter(status.match(/^VmRSS:\s+(\d+)/m)?.[1]),
      rssPeakKiB: safeCounter(status.match(/^VmHWM:\s+(\d+)/m)?.[1]),
      cpuTicks,
    };
  } catch {
    return null;
  }
}

function lifecycleCgroupMetrics(pid) {
  if (!pid || process.platform !== "linux") return { available: false };
  try {
    const entry = fs.readFileSync(`/proc/${pid}/cgroup`, "utf8")
      .split(/\r?\n/)
      .find((line) => line.startsWith("0::"));
    if (!entry) return { available: false };
    const root = "/sys/fs/cgroup";
    const cgroupPath = path.resolve(root, entry.slice(3).replace(/^\/+/, ""));
    if (cgroupPath !== root && !cgroupPath.startsWith(`${root}${path.sep}`)) return { available: false };
    const readNumber = (name) => {
      try {
        const value = fs.readFileSync(path.join(cgroupPath, name), "utf8").trim();
        return /^\d+$/.test(value) ? Number(value) : null;
      } catch {
        return null;
      }
    };
    const readMap = (name) => {
      try {
        return Object.fromEntries(fs.readFileSync(path.join(cgroupPath, name), "utf8")
          .trim().split(/\r?\n/).map((line) => line.split(/\s+/))
          .filter((parts) => parts.length === 2 && /^\d+$/.test(parts[1]))
          .map(([key, value]) => [key, Number(value)]));
      } catch {
        return {};
      }
    };
    const events = readMap("memory.events");
    const cpu = readMap("cpu.stat");
    return {
      available: true,
      memory_current_bytes: readNumber("memory.current"),
      memory_peak_bytes: readNumber("memory.peak"),
      memory_oom_events: safeCounter(events.oom),
      memory_oom_kill_events: safeCounter(events.oom_kill),
      pids_current: readNumber("pids.current"),
      cpu_usage_usec: safeCounter(cpu.usage_usec),
    };
  } catch {
    return { available: false };
  }
}

function pluginProcessMetrics(backend) {
  if (process.platform !== "linux") return [];
  const expectedHash = process.env.SESSION_COST_PLUGIN_SHA256;
  if (!expectedHash || !backend?.tmpDir) return [];
  const expectedHome = path.join(backend.tmpDir, ".kandev");
  let procEntries;
  try {
    procEntries = fs.readdirSync("/proc").filter((entry) => /^\d+$/.test(entry));
  } catch {
    return [];
  }
  const result = [];
  for (const entry of procEntries) {
    try {
      const environ = fs.readFileSync(`/proc/${entry}/environ`);
      if (
        !environ.includes(Buffer.from(`KANDEV_HOME_DIR=${expectedHome}\0`)) &&
        !environ.includes(Buffer.from(`HOME=${backend.tmpDir}\0`))
      ) continue;
      const pid = Number(entry);
      const binaryHash = createHash("sha256").update(fs.readFileSync(`/proc/${entry}/exe`)).digest("hex");
      if (binaryHash !== expectedHash) continue;
      const metrics = procProcessMetrics(pid);
      if (metrics) result.push(metrics);
    } catch {
      // The short-lived plugin process may exit while its metrics are read.
    }
  }
  return result;
}

function safeLifecycleMessage(line) {
  try {
    const value = JSON.parse(line);
    const message = value?.message ?? value?.msg;
    return typeof message === "string" ? message : line;
  } catch {
    return line;
  }
}

function parseLifecycleOwnershipMarker(line) {
  const message = safeLifecycleMessage(line);
  const markerIndex = message.indexOf(ownershipStageDiagnosticMarker);
  if (markerIndex < 0) return null;
  const suffix = message.slice(markerIndex + ownershipStageDiagnosticMarker.length).trim().replace(/["']\s*$/, "").trimEnd();
  const fields = {};
  let malformed = false;
  for (const token of suffix.split(/\s+/).filter(Boolean)) {
    const separator = token.indexOf("=");
    if (separator <= 0) {
      malformed = true;
      continue;
    }
    const key = token.slice(0, separator);
    const value = token.slice(separator + 1);
    if (!lifecycleOwnershipFields.has(key) || Object.hasOwn(fields, key)) {
      malformed = true;
      continue;
    }
    fields[key] = value;
  }
  const stage = safeEnum(fields.stage, ownershipStageDiagnosticStages);
  const outcome = safeEnum(fields.outcome, ownershipStageDiagnosticOutcomes);
  const errorClass = safeEnum(fields.class, ownershipStageDiagnosticClasses);
  const grpc = safeEnum(fields.grpc, ownershipStageDiagnosticGrpcCodes);
  const hostResult = safeEnum(fields.host_result, ownershipStageDiagnosticHostResults);
  if (!stage || !outcome || !errorClass || !grpc || !hostResult) return { malformed: true };
  const metrics = {};
  let metricCount = 0;
  for (const key of ownershipStageDiagnosticMetrics) {
    if (fields[key] === undefined || !/^\d+$/.test(fields[key])) continue;
    metrics[key] = safeCounter(fields[key]);
    metricCount += 1;
  }
  return {
    malformed,
    complete_metrics: metricCount === ownershipStageDiagnosticMetrics.length,
    stage,
    outcome,
    class: errorClass,
    grpc,
    host_result: hostResult,
    ...metrics,
  };
}

function lifecycleCgroupSnapshot(pid) {
  return lifecycleCgroupMetrics(pid);
}

function addLifecycleLogLine(telemetry, source, line, elapsedMs) {
  const message = safeLifecycleMessage(line).toLowerCase();
  const allText = line.toLowerCase();
  const eventNames = [
    ["plugin action invocation failed", "plugin_action_invocation_failed"],
    ["plugin process exited unexpectedly", "supervisor_exit_observed"],
    ["plugin health check failed repeatedly", "health_check_failure"],
    ["plugin restart attempt failed", "restart_attempt_failed"],
    ["plugin exhausted restart attempts", "restart_exhausted"],
    ["plugin process exited", "go_plugin_process_exit"],
  ];
  for (const [needle, name] of eventNames) {
    if (message.includes(needle)) telemetry.lifecycle_event_counts[name] = safeCounter(telemetry.lifecycle_event_counts[name]) + 1;
  }
  let signalClass = "";
  if (/signal:\s*killed\b/.test(allText)) signalClass = "signal_kill";
  else if (/signal:\s*terminated\b/.test(allText)) signalClass = "signal_terminate";
  else if (/signal:\s*interrupt(?:ed)?\b/.test(allText)) signalClass = "signal_interrupt";
  else if (/exit status\s+\d+/.test(allText)) signalClass = "exit_status";
  if (signalClass && lifecycleSignalClasses.has(signalClass)) {
    telemetry.signal_class_counts[signalClass] = safeCounter(telemetry.signal_class_counts[signalClass]) + 1;
  }
  const ownership = parseLifecycleOwnershipMarker(line);
  if (!ownership) return;
  if (ownership.malformed) telemetry.malformed_ownership_marker_count += 1;
  if (!ownership.stage) return;
  telemetry.ownership_stage_event_counts[ownership.stage] = safeCounter(telemetry.ownership_stage_event_counts[ownership.stage]) + 1;
  const event = {
    observed_sample_index: telemetry.samples.length,
    observed_elapsed_ms: elapsedMs,
    elapsed_ms: elapsedMs,
    source,
    ...ownership,
  };
  delete event.malformed;
  telemetry.ownership_stage_events.push(event);
  if (ownership.stage === "seal_publish" && telemetry.first_seal_marker_elapsed_ms === null) {
    telemetry.first_seal_marker_elapsed_ms = elapsedMs;
  }
}

function scanLifecycleLog(telemetry, file, source, elapsedMs) {
  try {
    const stat = fs.statSync(file);
    let offset = telemetry.log_offsets[source] ?? 0;
    if (stat.size < offset) offset = 0;
    const available = stat.size - offset;
    const bytes = Math.min(available, 2 * 1024 * 1024);
    if (available > bytes) telemetry.log_truncated_bytes += available - bytes;
    if (bytes <= 0) return;
    const fd = fs.openSync(file, "r");
    const buffer = Buffer.alloc(bytes);
    const read = fs.readSync(fd, buffer, 0, bytes, stat.size - bytes);
    fs.closeSync(fd);
    const text = buffer.subarray(0, read).toString("utf8");
    for (const line of text.split(/\r?\n/)) {
      if (line) addLifecycleLogLine(telemetry, source, line, elapsedMs);
    }
    telemetry.log_offsets[source] = stat.size;
  } catch {
    telemetry.log_read_error_count += 1;
  }
}

function writeLifecycleTelemetry(telemetry) {
  const traceTemplate = process.env.SESSION_COST_LIFECYCLE_TRACE_FILE;
  const file = traceTemplate?.includes("{stage}")
    ? traceTemplate.replaceAll("{stage}", safeEnum(telemetry.stage, new Set([
      "control_import",
      "scale_diagnostic_import",
      "scale_cancel",
      "scale_restart_resume",
      "scale_repeat_import",
      "synthetic_scale_uninterrupted",
    ])) || "other")
    : traceTemplate;
  if (!file) return;
  try {
    ensurePrivateDirectory(path.dirname(file));
    const output = {
      schema_version: 1,
      result: telemetry.result,
      sampling_interval_ms: 1000,
      sample_count: telemetry.samples.length,
      plugin_pid_identity_changed_count: telemetry.pluginIdentityChangeCount,
      plugin_process_replacement_count: telemetry.pluginReplacementCount,
      plugin_spawn_observed_count: telemetry.pluginSpawnObservedCount,
      plugin_exit_observed_count: telemetry.pluginExitObservedCount,
      plugin_process_count_max: telemetry.pluginProcessCountMax,
      plugin_rss_current_kib_max: telemetry.pluginRssCurrentKiBMax,
      plugin_rss_peak_kib_max: telemetry.pluginRssPeakKiBMax,
      plugin_cpu_ticks_total_max: telemetry.pluginCpuTicksMax,
      host_pid_identity_changed_count: telemetry.hostIdentityChangeCount,
      host_rss_current_kib_max: telemetry.hostRssCurrentKiBMax,
      host_rss_peak_kib_max: telemetry.hostRssPeakKiBMax,
      host_cpu_ticks_total_max: telemetry.hostCpuTicksMax,
      lifecycle_event_counts: telemetry.lifecycle_event_counts,
      signal_class_counts: telemetry.signal_class_counts,
      ownership_stage_event_counts: telemetry.ownership_stage_event_counts,
      first_seal_marker_elapsed_ms: telemetry.first_seal_marker_elapsed_ms,
      seal_observation: telemetry.sealObservation,
      malformed_ownership_marker_count: telemetry.malformed_ownership_marker_count,
      log_truncated_bytes: telemetry.log_truncated_bytes,
      log_read_error_count: telemetry.log_read_error_count,
      database_read_busy_count: telemetry.database_read_busy_count,
      database_read_error_count: telemetry.database_read_error_count,
      database_read_max_ms: telemetry.databaseReadMaxMs,
      cgroup_last: telemetry.cgroupLast,
      samples: telemetry.samples,
      ownership_stage_events: telemetry.ownership_stage_events,
      installed_build: readInstalledBuildIdentity(),
    };
    fs.writeFileSync(file, `${JSON.stringify(output, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Telemetry must not change the import result.
  }
}

function captureLifecycleSample(context, reason = "interval") {
  const telemetry = context?.lifecycleTelemetry;
  if (!telemetry || telemetry.stopped) return;
  const elapsedMs = Math.max(0, Date.now() - context.startedAt);
  scanLifecycleLog(telemetry, context.backend.logPath, "backend_log", elapsedMs);
  scanLifecycleLog(telemetry, path.join(context.backend.tmpDir, "backend-process.log"), "process_log", elapsedMs);
  const hostPid = Number(context.backend.pid?.() || 0);
  const hostMetrics = hostPid ? procProcessMetrics(hostPid) : null;
  const pluginMetrics = pluginProcessMetrics(context.backend);
  const pluginIdentities = pluginMetrics.map((item) => item.identity).sort();
  const hostIdentity = hostMetrics?.identity || "";
  const pluginIdentityChanged = telemetry.lastPluginIdentities !== null &&
    JSON.stringify(telemetry.lastPluginIdentities) !== JSON.stringify(pluginIdentities);
  const hostIdentityChanged = telemetry.lastHostIdentity !== null && telemetry.lastHostIdentity !== hostIdentity;
  const pluginProcessCount = pluginMetrics.length;
  if (telemetry.lastPluginProcessCount === 0 && pluginProcessCount > 0) telemetry.pluginSpawnObservedCount += 1;
  if (telemetry.lastPluginProcessCount > 0 && pluginProcessCount === 0) telemetry.pluginExitObservedCount += 1;
  if (pluginIdentityChanged) telemetry.pluginIdentityChangeCount += 1;
  if (pluginIdentityChanged && pluginProcessCount > 0) telemetry.pluginReplacementCount += 1;
  if (hostIdentityChanged) telemetry.hostIdentityChangeCount += 1;
  telemetry.pluginProcessCountMax = Math.max(telemetry.pluginProcessCountMax, pluginProcessCount);
  const pluginRssCurrentKiB = pluginMetrics.reduce((sum, item) => sum + item.rssCurrentKiB, 0);
  const pluginRssPeakKiB = pluginMetrics.reduce((sum, item) => sum + item.rssPeakKiB, 0);
  const pluginCpuTicks = pluginMetrics.reduce((sum, item) => sum + item.cpuTicks, 0);
  telemetry.pluginRssCurrentKiBMax = Math.max(telemetry.pluginRssCurrentKiBMax, pluginRssCurrentKiB);
  telemetry.pluginRssPeakKiBMax = Math.max(telemetry.pluginRssPeakKiBMax, pluginRssPeakKiB);
  telemetry.pluginCpuTicksMax = Math.max(telemetry.pluginCpuTicksMax, pluginCpuTicks);
  telemetry.hostRssCurrentKiBMax = Math.max(telemetry.hostRssCurrentKiBMax, hostMetrics?.rssCurrentKiB || 0);
  telemetry.hostRssPeakKiBMax = Math.max(telemetry.hostRssPeakKiBMax, hostMetrics?.rssPeakKiB || 0);
  telemetry.hostCpuTicksMax = Math.max(telemetry.hostCpuTicksMax, hostMetrics?.cpuTicks || 0);
  const databaseStarted = performance.now();
  let ownership = { available: false, state: "unavailable", receipt_present: false };
  try {
    const database = new DatabaseSync(path.join(context.backend.tmpDir, "kandev.db"), { readOnly: true });
    try {
      database.exec("PRAGMA busy_timeout = 100");
      const rows = database.prepare(`SELECT state, COUNT(*) AS generation_count,
        COALESCE(SUM(source_count), 0) AS source_count,
        COALESCE(SUM(claim_count), 0) AS claim_count,
        COALESCE(SUM(chunk_count), 0) AS chunk_count,
        COALESCE(SUM(CASE WHEN receipt_id <> '' THEN 1 ELSE 0 END), 0) AS receipt_count,
        COALESCE(SUM(CASE WHEN published_scope_generation IS NOT NULL THEN 1 ELSE 0 END), 0) AS published_count,
        COALESCE(MAX(published_scope_generation), 0) AS published_scope_generation
        FROM usage_ownership_generations WHERE workspace_id = ? GROUP BY state`).all(context.workspaceId);
      ownership = {
        available: true,
        generation_count: rows.reduce((sum, row) => sum + safeCounter(row.generation_count), 0),
        source_count: rows.reduce((sum, row) => sum + safeCounter(row.source_count), 0),
        claim_count: rows.reduce((sum, row) => sum + safeCounter(row.claim_count), 0),
        chunk_count: rows.reduce((sum, row) => sum + safeCounter(row.chunk_count), 0),
        receipt_count: rows.reduce((sum, row) => sum + safeCounter(row.receipt_count), 0),
        published_count: rows.reduce((sum, row) => sum + safeCounter(row.published_count), 0),
        published_scope_generation: rows.reduce((value, row) => Math.max(value, safeCounter(row.published_scope_generation)), 0),
        states: rows.map((row) => safeEnum(row.state, ownershipStateValues)).filter(Boolean).sort(),
      };
    } finally {
      database.close();
    }
  } catch (error) {
    const errorText = String(error?.message || "").toLowerCase();
    if (errorText.includes("locked") || errorText.includes("busy")) telemetry.database_read_busy_count += 1;
    else telemetry.database_read_error_count += 1;
  }
  const databaseReadMs = Math.max(0, Math.round(performance.now() - databaseStarted));
  telemetry.databaseReadMaxMs = Math.max(telemetry.databaseReadMaxMs, databaseReadMs);
  const sample = {
    elapsed_ms: elapsedMs,
    reason: safeEnum(reason, new Set(["interval", "status_request_failure", "seal_marker"])),
    host_process_alive: safeProcessRunning(hostPid),
    host_pid_identity_changed: hostIdentityChanged,
    host_rss_current_kib: hostMetrics?.rssCurrentKiB || 0,
    host_rss_peak_kib: hostMetrics?.rssPeakKiB || 0,
    host_cpu_ticks: hostMetrics?.cpuTicks || 0,
    plugin_process_count: pluginProcessCount,
    plugin_pid_identity_changed: pluginIdentityChanged,
    plugin_rss_current_kib: pluginRssCurrentKiB,
    plugin_rss_peak_kib: pluginRssPeakKiB,
    plugin_cpu_ticks: pluginCpuTicks,
    ownership,
    database_read_ms: databaseReadMs,
    cgroup: lifecycleCgroupSnapshot(pluginMetrics[0] ? Number(pluginMetrics[0].identity.split(":")[0]) : hostPid),
  };
  if (
    !telemetry.sealObservation &&
    sample.ownership.available &&
    sample.ownership.states.some((state) => state === "sealed" || state === "published")
  ) {
    const previous = telemetry.samples.at(-1);
    const sealCounters = (item) => item ? ({
      elapsed_ms: item.elapsed_ms,
      host_process_alive: item.host_process_alive,
      plugin_process_count: item.plugin_process_count,
      plugin_pid_identity_changed: item.plugin_pid_identity_changed,
      plugin_rss_current_kib: item.plugin_rss_current_kib,
      plugin_rss_peak_kib: item.plugin_rss_peak_kib,
      plugin_cpu_ticks: item.plugin_cpu_ticks,
      ownership: item.ownership,
      database_read_ms: item.database_read_ms,
      cgroup: item.cgroup,
    }) : null;
    telemetry.sealObservation = {
      before_sample_index: previous ? telemetry.samples.length - 1 : null,
      observed_sample_index: telemetry.samples.length,
      observed_elapsed_ms: elapsedMs,
      before: sealCounters(previous),
      after: sealCounters(sample),
    };
  }
  telemetry.cgroupLast = sample.cgroup;
  telemetry.samples.push(sample);
  telemetry.lastPluginIdentities = pluginIdentities;
  telemetry.lastPluginProcessCount = pluginProcessCount;
  telemetry.lastHostIdentity = hostIdentity;
  if (telemetry.ownership_stage_events.at(-1)?.stage === "seal_publish" && reason === "interval") {
    telemetry.samples.at(-1).reason = "seal_marker";
  }
  writeLifecycleTelemetry(telemetry);
}

function startLifecycleTelemetry(context) {
  if (process.env.SESSION_COST_LIFECYCLE_TELEMETRY !== "true" || process.platform !== "linux") return;
  const telemetry = {
    stage: context.stage,
    stopped: false,
    samples: [],
    ownership_stage_events: [],
    lifecycle_event_counts: Object.fromEntries([...lifecycleLogEventClasses].map((name) => [name, 0])),
    signal_class_counts: Object.fromEntries([...lifecycleSignalClasses].map((name) => [name, 0])),
    ownership_stage_event_counts: {},
    log_offsets: {},
    log_truncated_bytes: 0,
    log_read_error_count: 0,
    malformed_ownership_marker_count: 0,
    pluginIdentityChangeCount: 0,
    pluginReplacementCount: 0,
    pluginSpawnObservedCount: 0,
    pluginExitObservedCount: 0,
    pluginProcessCountMax: 0,
    pluginRssCurrentKiBMax: 0,
    pluginRssPeakKiBMax: 0,
    pluginCpuTicksMax: 0,
    hostIdentityChangeCount: 0,
    hostRssCurrentKiBMax: 0,
    hostRssPeakKiBMax: 0,
    hostCpuTicksMax: 0,
    database_read_busy_count: 0,
    database_read_error_count: 0,
    databaseReadMaxMs: 0,
    cgroupLast: { available: false },
    lastPluginIdentities: null,
    lastPluginProcessCount: null,
    lastHostIdentity: null,
    first_seal_marker_elapsed_ms: null,
    result: "running",
  };
  for (const [source, file] of [
    ["backend_log", context.backend.logPath],
    ["process_log", path.join(context.backend.tmpDir, "backend-process.log")],
  ]) {
    try {
      telemetry.log_offsets[source] = fs.statSync(file).size;
    } catch {
      telemetry.log_offsets[source] = 0;
    }
  }
  context.lifecycleTelemetry = telemetry;
  captureLifecycleSample(context, "interval");
  const sample = () => {
    if (telemetry.stopped) return;
    captureLifecycleSample(context, "interval");
    telemetry.timer = setTimeout(sample, 1000);
    telemetry.timer.unref?.();
  };
  telemetry.timer = setTimeout(sample, 1000);
  telemetry.timer.unref?.();
}

function stopLifecycleTelemetry(context, result = "finished") {
  const telemetry = context?.lifecycleTelemetry;
  if (!telemetry) return;
  telemetry.result = safeEnum(result, new Set(["completed", "failed", "cancelled", "finished"])) || "other";
  if (telemetry.timer) clearTimeout(telemetry.timer);
  captureLifecycleSample(context, "interval");
  telemetry.stopped = true;
  writeLifecycleTelemetry(telemetry);
}

function safeOwnershipReceiptSnapshot(backend, workspaceId) {
  let ownership;
  try {
    ownership = readOwnershipProgress(backend, workspaceId);
  } catch {
    return { available: false };
  }
  const states = Array.isArray(ownership.states)
    ? ownership.states.map((state) => safeEnum(state, ownershipStateValues)).filter(Boolean)
    : [];
  const state = states.length === 1
    ? states[0]
    : states.length > 1
      ? "mixed"
      : safeCounter(ownership.generation_count) > 0 ? "other" : "none";
  const staging = ownership.state_progress?.staging ?? {};
  return {
    available: ownership.schema_present === true,
    generation_state: state,
    generation_count: safeCounter(ownership.generation_count),
    source_count: safeCounter(ownership.source_count),
    manifest_count: safeCounter(ownership.manifest_item_count),
    claim_count: safeCounter(ownership.claim_count),
    claim_chunk_count: safeCounter(ownership.chunk_count),
    receipt_count: safeCounter(ownership.receipt_count),
    receipt_state: ownership.receipt_state === "present" ? "present" : "absent",
    seal_status: safeEnum(ownership.seal_status, new Set(["sealed", "not_sealed", "not_observed"])),
    published_count: safeCounter(ownership.published_count),
    published_scope_generation: safeCounter(ownership.published_scope_generation),
    staging: {
      generation_count: safeCounter(staging.generation_count),
      expected_source_count: safeCounter(staging.expected_source_count),
      source_count: safeCounter(staging.source_count),
      claim_count: safeCounter(staging.claim_count),
      claim_chunk_count: safeCounter(staging.chunk_count),
      manifest_page_count: safeCounter(staging.manifest_page_count),
      manifest_item_count: safeCounter(staging.manifest_item_count),
      receipt_count: safeCounter(staging.receipt_count),
      published_count: safeCounter(staging.published_count),
    },
  };
}

function writeStagedImportFailureDiagnostic({ backend, workspaceId, codexHome, statusState, stage, startedAt }) {
  const progressFile = process.env.SESSION_COST_PROGRESS_FILE;
  if (!progressFile) return;
  try {
    const state = statusState || {};
    const hostPid = typeof backend.pid === "function" ? backend.pid() : 0;
    const diagnostic = {
      schema_version: 1,
      stage,
      result: "staging_wait_failed",
      elapsed_ms: Math.max(0, Date.now() - startedAt),
      status: safeEnum(state.status, importStatusValues) || "other",
      phase: safeEnum(state.phase, importPhaseValues) || "other",
      days_done: safeCounter(state.days_done),
      days_total: safeCounter(state.days_total),
      sessions_found: safeCounter(state.sessions_found),
      sessions_imported: safeCounter(state.sessions_imported),
      last_error_class: classifyImportError(state.last_error).class,
      last_error_code: classifyImportError(state.last_error).code,
      reader_failure_stage: classifyImportError(state.last_error).readerFailureStage,
      last_error_static_class: classifyImportError(state.last_error).staticMessageClass,
      host_process_alive: safeProcessRunning(hostPid),
      installed_plugin_process_alive: installedPluginProcessRunning(backend),
      reader_process_count: sourceReaderPids(
        backend.pid(),
        codexHome,
        process.env.SESSION_COST_TMPDIR,
      ).length,
      ownership: safeOwnershipReceiptSnapshot(backend, workspaceId),
      ownership_rpc_log: readOwnershipRpcLogSummary(backend.logPath),
    };
    const file = path.join(path.dirname(progressFile), "staged-import-diagnostic.json");
    fs.writeFileSync(file, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Failure diagnostics contain aggregates only and cannot replace the import result.
  }
}

function writePostFailureStatusRechecks(backend, workspaceId, rows) {
  const file = process.env.SESSION_COST_DIAGNOSTIC_RECHECK_FILE;
  if (!file) return;
  try {
    fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
    fs.writeFileSync(file, `${JSON.stringify({ endpoint: "historical-import-status", method: "POST", rows })}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Diagnostic evidence must not change the import outcome.
  }
}

async function recheckAfterStatusFailure(apiClient, backend, workspaceId, attempts = 10) {
  const rows = [];
  const startedAt = Date.now();
  const hostPid = typeof backend.pid === "function" ? backend.pid() : 0;
  for (let index = 0; index < attempts; index += 1) {
    const requestStartedAt = performance.now();
    let statusCode = 0;
    let importStatus = "request_failed";
    let phase = "";
    let sessionsFound = 0;
    let sessionsImported = 0;
    let publishFailureClass = "none_observed";
    let requestErrorClass = "none";
    try {
      const result = await status(apiClient, workspaceId, { timeoutMs: 2_000 });
      statusCode = safeCounter(result.httpStatus);
      importStatus = safeEnum(result.status, importStatusValues) || "other";
      phase = safeEnum(result.phase, importPhaseValues);
      sessionsFound = safeCounter(result.sessions_found);
      sessionsImported = safeCounter(result.sessions_imported);
      const lastError = classifyImportError(result.last_error);
      if (lastError.present) publishFailureClass = lastError.staticMessageClass || lastError.class;
    } catch (error) {
      statusCode = safeHttpStatus(error);
      requestErrorClass = statusRequestErrorClass(error, statusCode);
    }
    const receipt = safeOwnershipReceiptSnapshot(backend, workspaceId);
    let ownershipProgress;
    try {
      ownershipProgress = readOwnershipProgress(backend, workspaceId);
    } catch {
      ownershipProgress = { schema_present: false };
    }
    const pluginProcessAlive = installedPluginProcessRunning(backend);
    const ownershipRpcLog = readOwnershipRpcLogSummary(backend.logPath);
    const row = {
      attempt: index + 1,
      captured_at: new Date().toISOString(),
      elapsed_ms: Date.now() - startedAt,
      http_status: statusCode,
      request_duration_ms: Math.max(0, Math.round(performance.now() - requestStartedAt)),
      request_error_class: requestErrorClass,
      import_status: importStatus,
      phase,
      sessions_found: sessionsFound,
      sessions_imported: sessionsImported,
      host_process_alive: safeProcessRunning(hostPid),
      installed_plugin_process_alive: pluginProcessAlive,
      status_503_origin_class: statusCode === 503 ? safeAction503Origin(pluginProcessAlive, ownershipRpcLog) : "none",
      publish_failure_class: publishFailureClass,
      receipt,
      ownership_progress: ownershipProgress,
      ownership_rpc_log: ownershipRpcLog,
    };
    rows.push(row);
    writePostFailureStatusRechecks(backend, workspaceId, rows);
    if (["completed", "incomplete", "failed", "cancelled", "disabled"].includes(importStatus)) break;
    if (index + 1 < attempts) await new Promise((resolve) => setTimeout(resolve, 1_000));
  }
  return rows;
}

function parseOwnershipStageDiagnostics(log) {
  const expectedKeys = new Set([
    "stage",
    "outcome",
    "class",
    "grpc",
    "host_result",
    ...ownershipStageDiagnosticMetrics,
  ]);
  const summary = {
    parsed_record_count: 0,
    discarded_marker_line_count: 0,
    stage_counts: {},
    outcome_counts: {},
    class_counts: {},
    grpc_status_counts: {},
    host_result_counts: {},
    latest_by_stage: {},
    first_failed: null,
    discarded_marker_reason_counts: {},
    discarded_stage_counts: {},
    discarded_outcome_counts: {},
    discarded_class_counts: {},
    discarded_grpc_status_counts: {},
    discarded_host_result_counts: {},
  };
  const increment = (counts, key) => {
    counts[key] = safeCounter(counts[key]) + 1;
  };
  const allowedFields = {
    stage: ownershipStageDiagnosticStages,
    outcome: ownershipStageDiagnosticOutcomes,
    class: ownershipStageDiagnosticClasses,
    grpc: ownershipStageDiagnosticGrpcCodes,
    host_result: ownershipStageDiagnosticHostResults,
  };
  const discard = (reason) => {
    summary.discarded_marker_line_count += 1;
    increment(summary.discarded_marker_reason_counts, reason);
  };
  for (const line of log.split(/\r?\n/)) {
    let markerLine = line;
    try {
      const structured = JSON.parse(line);
      const message = structured?.message ?? structured?.msg;
      if (typeof message === "string" && message.includes(ownershipStageDiagnosticMarker)) {
        markerLine = message;
      }
    } catch {
      // The Host may also write the plugin message as plain text.
    }
    const markerIndex = markerLine.indexOf(ownershipStageDiagnosticMarker);
    if (markerIndex < 0) continue;
    let suffix = markerLine.slice(markerIndex + ownershipStageDiagnosticMarker.length).trim();
    suffix = suffix.replace(/["']\s*$/, "").trimEnd();
    const fields = {};
    const tokens = suffix.split(/\s+/).filter(Boolean);
    let valid = true;
    let discardReason = "token_count";
    if (tokens.length !== expectedKeys.size) valid = false;
    if (valid) discardReason = "token_format";
    for (const token of tokens) {
      const match = token.match(/^([a-z_]+)=([A-Za-z0-9_]+)$/);
      if (!match) {
        valid = false;
        discardReason = "token_format";
        break;
      }
      if (!expectedKeys.has(match[1])) {
        valid = false;
        discardReason = "unknown_field";
        break;
      }
      if (Object.hasOwn(fields, match[1])) {
        valid = false;
        discardReason = "duplicate_field";
        break;
      }
      fields[match[1]] = match[2];
    }
    if (valid && Object.keys(fields).length !== expectedKeys.size) {
      valid = false;
      discardReason = "missing_field";
    }
    for (const [key, values] of Object.entries(allowedFields)) {
      if (valid && !values.has(fields[key])) {
        valid = false;
        discardReason = "enum_value";
      }
    }
    const numeric = {};
    for (const key of ownershipStageDiagnosticMetrics) {
      const value = Number(fields[key]);
      if (!/^\d+$/.test(fields[key] || "") || !Number.isSafeInteger(value) || value < 0) {
        if (valid) discardReason = "numeric_value";
        valid = false;
      } else {
        numeric[key] = value;
      }
    }
    if (!valid) {
      discard(discardReason);
      for (const [field, values, counts] of [
        ["stage", ownershipStageDiagnosticStages, summary.discarded_stage_counts],
        ["outcome", ownershipStageDiagnosticOutcomes, summary.discarded_outcome_counts],
        ["class", ownershipStageDiagnosticClasses, summary.discarded_class_counts],
        ["grpc", ownershipStageDiagnosticGrpcCodes, summary.discarded_grpc_status_counts],
        ["host_result", ownershipStageDiagnosticHostResults, summary.discarded_host_result_counts],
      ]) {
        if (values.has(fields[field])) increment(counts, fields[field]);
      }
      continue;
    }
    const record = {
      stage: fields.stage,
      outcome: fields.outcome,
      class: fields.class,
      grpc: fields.grpc,
      host_result: fields.host_result,
      ...numeric,
    };
    summary.parsed_record_count += 1;
    increment(summary.stage_counts, record.stage);
    increment(summary.outcome_counts, record.outcome);
    increment(summary.class_counts, record.class);
    increment(summary.grpc_status_counts, record.grpc);
    increment(summary.host_result_counts, record.host_result);
    summary.latest_by_stage[record.stage] = {
      outcome: record.outcome,
      class: record.class,
      grpc: record.grpc,
      host_result: record.host_result,
      ...numeric,
    };
    if (!summary.first_failed && record.outcome === "failed") summary.first_failed = record;
  }
  return summary;
}

function verifyOwnershipStageDiagnosticsParser() {
  const metricValues = Object.fromEntries(ownershipStageDiagnosticMetrics.map((key) => [key, "1"]));
  const validFields = {
    stage: "reader_claims",
    outcome: "failed",
    class: "grpc_unknown",
    grpc: "Unknown",
    host_result: "unknown",
    ...metricValues,
  };
  const validLine = `${ownershipStageDiagnosticMarker} ${Object.entries(validFields)
    .map(([key, value]) => `${key}=${value}`)
    .join(" ")}`;
  const accepted = parseOwnershipStageDiagnostics(validLine);
  const acceptedOrderConflict = parseOwnershipStageDiagnostics(
    validLine.replace("class=grpc_unknown", "class=source_order_conflict"),
  );
  const acceptedWrapped = parseOwnershipStageDiagnostics(`${validLine}"`);
  const acceptedStructured = parseOwnershipStageDiagnostics(JSON.stringify({ msg: validLine }));
  const rejected = parseOwnershipStageDiagnostics(validLine.replace("class=grpc_unknown", "class=unlisted"));
  if (
    accepted.parsed_record_count !== 1 ||
    accepted.first_failed?.stage !== "reader_claims" ||
    accepted.first_failed?.claims !== 1 ||
    acceptedOrderConflict.parsed_record_count !== 1 ||
    acceptedOrderConflict.first_failed?.class !== "source_order_conflict" ||
    acceptedWrapped.parsed_record_count !== 1 ||
    acceptedWrapped.first_failed?.stage !== "reader_claims" ||
    acceptedStructured.parsed_record_count !== 1 ||
    acceptedStructured.first_failed?.stage !== "reader_claims" ||
    rejected.parsed_record_count !== 0 ||
    rejected.discarded_marker_line_count !== 1 ||
    rejected.discarded_marker_reason_counts.enum_value !== 1 ||
    rejected.discarded_stage_counts.reader_claims !== 1 ||
    rejected.discarded_outcome_counts.failed !== 1 ||
    rejected.discarded_grpc_status_counts.Unknown !== 1
  ) {
    throw new Error("Ownership diagnostic parser self-check failed");
  }
}

function summarizePendingSealRecovery(telemetry) {
  const samples = Array.isArray(telemetry?.samples) ? telemetry.samples : [];
  const events = Array.isArray(telemetry?.ownership_stage_events)
    ? telemetry.ownership_stage_events
    : [];
  const pendingSealSampleIndex = samples.findIndex((sample) => {
    const ownership = sample?.ownership;
    return ownership?.available === true &&
      safeCounter(ownership.receipt_count) > 0 &&
      safeCounter(ownership.published_count) === 0 &&
      Array.isArray(ownership.states) && ownership.states.includes("sealed");
  });
  const pendingSealSample = pendingSealSampleIndex >= 0 ? samples[pendingSealSampleIndex] : null;
  const claimEvents = events.filter((event) => event?.stage === "reader_claims");
  const completedClaimEvents = claimEvents.filter((event) => event.outcome === "completed");
  const eventsMissingSampleIndex = claimEvents.filter((event) =>
    !Number.isSafeInteger(event.observed_sample_index) ||
    event.observed_sample_index < 0 ||
    !Number.isSafeInteger(event.observed_elapsed_ms) ||
    event.observed_elapsed_ms < 0 ||
    !Number.isSafeInteger(event.elapsed_ms) ||
    event.elapsed_ms < 0,
  ).length;
  const claimEventsAfterSealSample = pendingSealSampleIndex < 0
    ? []
    : claimEvents.filter((event) => event.observed_sample_index > pendingSealSampleIndex);
  const sealObservedElapsedMs = Number.isSafeInteger(pendingSealSample?.elapsed_ms)
    ? pendingSealSample.elapsed_ms
    : 0;
  const claimEventsAfterPendingSeal = claimEventsAfterSealSample.filter((event) =>
    event.observed_elapsed_ms - event.elapsed_ms > sealObservedElapsedMs + 1_000,
  ).length;
  const claimEventsWithAmbiguousTiming = claimEventsAfterSealSample.length - claimEventsAfterPendingSeal;
  const available = eventsMissingSampleIndex === 0 && completedClaimEvents.length > 0;
  const passed = available && completedClaimEvents.length === 1 && claimEventsAfterPendingSeal === 0;
  return {
    status: passed ? "passed" : available ? "failed" : "unavailable",
    pending_seal_observed: pendingSealSampleIndex >= 0,
    pending_seal_sample_index: pendingSealSampleIndex >= 0 ? pendingSealSampleIndex : null,
    completed_reader_claim_passes: completedClaimEvents.length,
    reader_claim_events_after_pending_seal: claimEventsAfterPendingSeal,
    reader_claim_events_with_ambiguous_timing: claimEventsWithAmbiguousTiming,
    reader_claim_event_count: claimEvents.length,
    reader_claim_events_missing_sample_index: eventsMissingSampleIndex,
  };
}

function verifyPendingSealRecoverySummary() {
  const makeReaderEvent = (observedSampleIndex) => ({
    stage: "reader_claims",
    outcome: "completed",
    observed_sample_index: observedSampleIndex,
  });
  const pendingSeal = {
    available: true,
    receipt_count: 1,
    published_count: 0,
    states: ["sealed"],
  };
  const beforeSeal = summarizePendingSealRecovery({
    samples: [{ elapsed_ms: 10_000, ownership: pendingSeal }],
    ownership_stage_events: [{ ...makeReaderEvent(0), elapsed_ms: 8_000, observed_elapsed_ms: 9_000 }],
  });
  const repeatedAfterSeal = summarizePendingSealRecovery({
    samples: [{ elapsed_ms: 10_000, ownership: pendingSeal }],
    ownership_stage_events: [
      { ...makeReaderEvent(0), elapsed_ms: 8_000, observed_elapsed_ms: 9_000 },
      { ...makeReaderEvent(1), elapsed_ms: 90_000, observed_elapsed_ms: 200_000 },
    ],
  });
  const lateLogIngestion = summarizePendingSealRecovery({
    samples: [{ elapsed_ms: 10_000, ownership: pendingSeal }],
    ownership_stage_events: [
      { ...makeReaderEvent(0), elapsed_ms: 8_000, observed_elapsed_ms: 9_000 },
      { ...makeReaderEvent(2), outcome: "failed", elapsed_ms: 2_000, observed_elapsed_ms: 11_000 },
    ],
  });
  if (
    beforeSeal.status !== "passed" ||
    beforeSeal.pending_seal_observed !== true ||
    beforeSeal.reader_claim_events_after_pending_seal !== 0 ||
    repeatedAfterSeal.status !== "failed" ||
    repeatedAfterSeal.completed_reader_claim_passes !== 2 ||
    repeatedAfterSeal.reader_claim_events_after_pending_seal !== 1 ||
    lateLogIngestion.status !== "passed" ||
    lateLogIngestion.reader_claim_events_after_pending_seal !== 0 ||
    lateLogIngestion.reader_claim_events_with_ambiguous_timing !== 1
  ) {
    throw new Error("Pending seal recovery acceptance check failed");
  }
}

function writePendingSealRecoveryDiagnostic() {
  const traceTemplate = process.env.SESSION_COST_LIFECYCLE_TRACE_FILE;
  const tracePath = traceTemplate?.includes("{stage}")
    ? traceTemplate.replaceAll("{stage}", "scale_restart_resume")
    : traceTemplate;
  const outputPath = process.env.SESSION_COST_PENDING_SEAL_DIAGNOSTIC_FILE;
  let summary = {
    status: "unavailable",
    pending_seal_observed: false,
    pending_seal_sample_index: null,
    completed_reader_claim_passes: 0,
    reader_claim_events_after_pending_seal: 0,
    reader_claim_events_with_ambiguous_timing: 0,
    reader_claim_event_count: 0,
    reader_claim_events_missing_sample_index: 0,
  };
  let traceResult = "unavailable";
  try {
    const stat = fs.lstatSync(tracePath);
    if (!stat.isFile() || stat.nlink !== 1 || (stat.mode & 0o777) !== 0o600 || stat.size > 8 * 1024 * 1024) {
      throw new Error("lifecycle trace unavailable");
    }
    const telemetry = JSON.parse(fs.readFileSync(tracePath, "utf8"));
    traceResult = safeEnum(telemetry.result, new Set(["completed", "failed", "cancelled", "finished"])) || "other";
    if (telemetry.schema_version !== 1 || traceResult === "other") {
      throw new Error("lifecycle trace incomplete");
    }
    summary = summarizePendingSealRecovery(telemetry);
    if (traceResult !== "completed" && summary.status === "passed") summary.status = "failed";
  } catch {
    // Missing lifecycle telemetry fails the scale acceptance gate without retaining raw details.
  }
  const artifact = {
    schema_version: 1,
    ...summary,
    lifecycle_result: traceResult,
    installed_build: readInstalledBuildIdentity(),
  };
  if (outputPath) {
    ensurePrivateDirectory(path.dirname(outputPath));
    fs.writeFileSync(outputPath, `${JSON.stringify(artifact, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(outputPath, 0o600);
  }
  return summary;
}

function readOwnershipRpcLogSummary(logPath) {
  if (!logPath) return { available: false };
  try {
    const stat = fs.statSync(logPath);
    const bytes = Math.min(stat.size, 4 * 1024 * 1024);
    const fd = fs.openSync(logPath, "r");
    const buffer = Buffer.alloc(bytes);
    fs.readSync(fd, buffer, 0, bytes, Math.max(0, stat.size - bytes));
    fs.closeSync(fd);
    const log = buffer.toString("utf8");
    const count = (needle) => log.split(needle).length - 1;
    const codes = {};
    const actionFailures = log.split(/\r?\n/).filter((line) => line.toLowerCase().includes("plugin action invocation failed"));
    const classifyActionFailure = (line) => {
      const lower = line.toLowerCase();
      if (/(deadline exceeded|deadline_exceeded|timed out|timeout)/.test(lower)) return "host_rpc_timeout";
      if (/(unavailable|connection refused|process exited|transport is closing|broken pipe)/.test(lower)) {
        return "plugin_process_unavailable";
      }
      if (/(internal|panic|handler)/.test(lower)) return "plugin_handler_error";
      return "plugin_invocation_error_other";
    };
    for (const code of grpcStatusCodes) {
      const matches = log.match(new RegExp(`\\b${code}\\b`, "gi"))?.length || 0;
      if (matches > 0) codes[code] = matches;
    }
    const ownershipStageDiagnostics = parseOwnershipStageDiagnostics(log);
    return {
      available: true,
      inspected_bytes: bytes,
      begin_events: count("BeginUsageOwnershipGeneration"),
      manifest_events: count("StageUsageOwnershipManifestPage"),
      claim_chunk_events: count("StageUsageOwnershipClaimChunk"),
      seal_events: count("SealUsageOwnershipGeneration"),
      receipt_events: count("GetUsageOwnershipGenerationReceipt"),
      grpc_code_counts: codes,
      plugin_action_invocation_failure_count: actionFailures.length,
      plugin_action_failure_class: actionFailures.length > 0 ? classifyActionFailure(actionFailures.at(-1)) : "none_observed",
      ownership_stage_diagnostics: ownershipStageDiagnostics,
    };
  } catch {
    return { available: false };
  }
}

function safeAction503Origin(pluginProcessAlive, rpcSummary) {
  const loggedClass = safeEnum(rpcSummary?.plugin_action_failure_class, new Set([
    "host_rpc_timeout",
    "plugin_process_unavailable",
    "plugin_handler_error",
    "plugin_invocation_error_other",
    "none_observed",
  ]));
  if (loggedClass && loggedClass !== "none_observed") return loggedClass;
  if (pluginProcessAlive === false) return "plugin_process_unavailable";
  if (pluginProcessAlive === true) return "host_handler_or_dependency_unavailable";
  return "unclassified_503_origin";
}

function safeProgressSnapshot(state) {
  const error = classifyImportError(state.last_error);
  return {
    status: safeEnum(state.status, importStatusValues),
    phase: safeEnum(state.phase, importPhaseValues),
    schema_version: safeCounter(state.schema_version),
    days_done: safeCounter(state.days_done),
    days_total: safeCounter(state.days_total),
    day_attempts: safeCounter(state.day_attempts),
    read_attempts: safeCounter(state.read_attempts),
    sessions_found: safeCounter(state.sessions_found),
    sessions_imported: safeCounter(state.sessions_imported),
    sessions_missing: safeCounter(state.sessions_missing),
    sessions_skipped: safeCounter(state.sessions_skipped),
    sessions_changed: safeCounter(state.sessions_changed),
    sessions_unverified: safeCounter(state.sessions_unverified),
    lifetime_accepted: state.lifetime_accepted === true,
    last_error_present: error.present,
    last_error_class: error.class,
    last_error_code: error.code,
    reader_failure_stage: error.readerFailureStage,
    last_error_static_class: error.staticMessageClass || "unmatched",
  };
}

let cachedInstalledBuildIdentity;

function safeFileSha256(file) {
  if (!file) return "";
  try {
    return createHash("sha256").update(fs.readFileSync(file)).digest("hex");
  } catch {
    return "";
  }
}

function safeGitRevision(root) {
  if (!root) return "";
  const result = spawnSync("git", ["rev-parse", "HEAD"], {
    cwd: root,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "ignore"],
  });
  const revision = result.status === 0 ? result.stdout.trim() : "";
  return /^[0-9a-f]{40}$/i.test(revision) ? revision : "";
}

function readInstalledBuildIdentity() {
  if (cachedInstalledBuildIdentity) return cachedInstalledBuildIdentity;
  const pluginRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
  const hostBinary = process.env.KANDEV_E2E_BIN || path.join(hostRoot, "apps/backend/bin/kandev");
  const readerBinary = process.env.SESSION_COST_READER_BIN || "";
  let pluginVersion = "";
  try {
    const manifest = fs.readFileSync(path.join(pluginRoot, "manifest.yaml"), "utf8");
    pluginVersion = manifest.match(/^version:\s*[\"']?([0-9]+\.[0-9]+\.[0-9]+)/m)?.[1] || "";
  } catch {
    // The version is optional in failure evidence; revision and binary hashes remain authoritative.
  }
  const packagePath = process.env.SESSION_COST_PACKAGE_PATH || "";
  const pluginBinary = path.join(pluginRoot, "server", "plugin-linux-amd64");
  cachedInstalledBuildIdentity = {
    host_revision: safeGitRevision(hostRoot),
    plugin_revision: safeGitRevision(pluginRoot),
    plugin_version: pluginVersion,
    host_binary_sha256: safeFileSha256(hostBinary),
    plugin_package_sha256: safeFileSha256(packagePath),
    plugin_binary_sha256: process.env.SESSION_COST_PLUGIN_SHA256 || safeFileSha256(pluginBinary),
    reader_binary_sha256: safeFileSha256(readerBinary),
    scale_helper_sha256: safeFileSha256(fileURLToPath(import.meta.url)),
    host_usage_ownership_capability_observation: "no_standalone_handshake",
  };
  return cachedInstalledBuildIdentity;
}

function recordScalePreparation(stage, result, metrics = {}) {
  const progressFile = process.env.SESSION_COST_PROGRESS_FILE;
  if (
    !progressFile ||
    !scalePreparationStages.has(stage) ||
    !scalePreparationResults.has(result)
  ) {
    return;
  }
  const safeMetrics = {};
  for (const [name, value] of Object.entries(metrics)) {
    if (scalePreparationMetricNames.has(name)) safeMetrics[name] = safeCounter(value);
  }
  const now = Date.now();
  const row = {
    captured_at: new Date(now).toISOString(),
    stage: "fixture_setup",
    preparation_stage: stage,
    preparation_result: result,
    elapsed_ms: scalePreparationStartedAt ? now - scalePreparationStartedAt : 0,
    metrics: safeMetrics,
    installed_build: readInstalledBuildIdentity(),
  };
  try {
    ensurePrivateDirectory(path.dirname(progressFile));
    fs.appendFileSync(progressFile, `${JSON.stringify(row)}\n`, { mode: 0o600 });
    fs.chmodSync(progressFile, 0o600);
  } catch {
    // Preparation progress must never mask the import outcome.
  }
}

function recordScaleGate(gate, result, index = undefined) {
  const progressFile = process.env.SESSION_COST_PROGRESS_FILE;
  if (!progressFile || !scaleGateNames.has(gate) || !scaleGateResults.has(result)) return;
  const now = Date.now();
  const row = {
    captured_at: new Date(now).toISOString(),
    stage: "scale_gate",
    gate,
    result,
    elapsed_ms: scalePreparationStartedAt ? now - scalePreparationStartedAt : 0,
    ...(Number.isSafeInteger(index) && index >= 0 ? { index } : {}),
  };
  try {
    ensurePrivateDirectory(path.dirname(progressFile));
    fs.appendFileSync(progressFile, `${JSON.stringify(row)}\n`, { mode: 0o600 });
    fs.chmodSync(progressFile, 0o600);
  } catch {
    // Scale gate progress must not mask the import outcome.
  }
}

function recordImportProgress(context, state, { force = false, failureClass = "" } = {}) {
  const progressFile = process.env.SESSION_COST_PROGRESS_FILE;
  if (!progressFile || !context?.stage || !context?.backend) return;
  const now = Date.now();
  const snapshot = safeProgressSnapshot(state);
  const signature = JSON.stringify(snapshot);
  const previous = importDiagnosticState;
  if (!force && previous?.stage === context.stage && previous.signature === signature && now - previous.at < 15_000) {
    return;
  }
  const activeReaders = context.codexHome
    ? sourceReaderPids(context.backend.pid(), context.codexHome, process.env.SESSION_COST_TMPDIR)
    : [];
  context.readerPidSet ??= new Set();
  for (const pid of activeReaders) context.readerPidSet.add(pid);
  context.readerPeak = Math.max(context.readerPeak || 0, activeReaders.length);
  snapshot.reader_current_count = activeReaders.length;
  snapshot.reader_peak_count = context.readerPeak;
  snapshot.reader_unique_process_count = context.readerPidSet.size;
  let ownership;
  try {
    ownership = readOwnershipProgress(context.backend, context.workspaceId);
  } catch {
    ownership = { available: false };
  }
  const row = {
    captured_at: new Date(now).toISOString(),
    elapsed_ms: now - context.startedAt,
    stage: context.stage,
    ...snapshot,
    ownership,
    installed_build: readInstalledBuildIdentity(),
    ...(failureClass ? { failure_class: failureClass } : {}),
  };
  try {
    ensurePrivateDirectory(path.dirname(progressFile));
    fs.appendFileSync(progressFile, `${JSON.stringify(row)}\n`, { mode: 0o600 });
    fs.chmodSync(progressFile, 0o600);
    importDiagnosticState = { stage: context.stage, signature, at: now };
  } catch {
    // Progress capture must never mask the import outcome.
  }
}

function beginImportDiagnostic(stage, backend, workspaceId, codexHome) {
  importDiagnosticContext = {
    stage,
    backend,
    workspaceId,
    codexHome,
    startedAt: Date.now(),
    readerPidSet: new Set(),
    readerPeak: 0,
  };
  importDiagnosticState = undefined;
  startLifecycleTelemetry(importDiagnosticContext);
}

function endImportDiagnostic(workspaceId) {
  if (importDiagnosticContext?.workspaceId !== workspaceId) return;
  stopLifecycleTelemetry(importDiagnosticContext, importDiagnosticContext.lifecycleTelemetry?.result || "finished");
  importDiagnosticContext = undefined;
}

function classifyWaitFailure(error) {
  const text = String(error?.message || "").toLowerCase();
  if (text.includes("terminal import state")) return "terminal_import_failure";
  if (text.includes("timeout") || text.includes("timed out")) return "poll_timeout";
  if (text.includes("http=")) return "status_request_failure";
  return "status_wait_failure";
}

async function waitStatus(apiClient, workspaceId, statusName, timeout = 1_200_000) {
  const expectedStatuses = new Set(Array.isArray(statusName) ? statusName : [statusName]);
  let current;
  const deadline = Date.now() + timeout;
  const intervals = [100, 250, 500, 1000, 2500];
  let intervalIndex = 0;
  try {
    while (Date.now() <= deadline) {
      current = await status(apiClient, workspaceId);
      if (expectedStatuses.has(current.status)) {
        if (importDiagnosticContext?.workspaceId === workspaceId) {
          if (importDiagnosticContext.lifecycleTelemetry) {
            importDiagnosticContext.lifecycleTelemetry.result = current.status === "completed" ? "completed" : "finished";
          }
          recordImportProgress(importDiagnosticContext, current, { force: true });
        }
        return current;
      }
      if (["completed", "incomplete", "failed", "cancelled", "disabled"].includes(current.status)) {
        if (importDiagnosticContext?.workspaceId === workspaceId) {
          if (importDiagnosticContext.lifecycleTelemetry) {
            importDiagnosticContext.lifecycleTelemetry.result = current.status === "cancelled" ? "cancelled" : "failed";
          }
          recordImportProgress(importDiagnosticContext, current, { force: true });
        }
        throw new Error(
          `Installed importer reached terminal import state ${safeEnum(current.status, importStatusValues) || "other"}`,
        );
      }
      const interval = intervals[Math.min(intervalIndex, intervals.length - 1)];
      intervalIndex += 1;
      await new Promise((resolve) => setTimeout(resolve, interval));
    }
    throw new Error(`Installed importer status wait timed out after ${timeout} ms`);
  } catch (error) {
    if (importDiagnosticContext?.workspaceId === workspaceId) {
      if (importDiagnosticContext.lifecycleTelemetry) importDiagnosticContext.lifecycleTelemetry.result = "failed";
      const failureClass = classifyWaitFailure(error);
      const firstFailedStatusRequest = safeStatusRequestSnapshot(importDiagnosticContext);
      if (!current && failureClass !== "status_request_failure") {
        try {
          current = await status(apiClient, workspaceId);
        } catch {
          current = {};
        }
      }
      if (!current) current = {};
      recordImportProgress(importDiagnosticContext, current, {
        force: true,
        failureClass,
      });
      const failureHttpStatus = safeHttpStatus(error);
      const hostPid = importDiagnosticContext.backend.pid();
      const hostProcessAlive = safeProcessRunning(hostPid);
      const pluginProcessAlive = installedPluginProcessRunning(importDiagnosticContext.backend);
      const ownershipRpcLog = readOwnershipRpcLogSummary(importDiagnosticContext.backend.logPath);
      const progressFile = process.env.SESSION_COST_PROGRESS_FILE;
      if (progressFile) {
        try {
          const failurePath = path.join(path.dirname(progressFile), "installed-stage-failure.json");
          let ownership;
          try {
            ownership = readOwnershipProgress(importDiagnosticContext.backend, workspaceId);
          } catch {
            ownership = { available: false };
          }
          const failure = {
            stage: importDiagnosticContext.stage,
            failure_class: failureClass,
            failure_http_status: failureHttpStatus,
            failure_endpoint: failureClass === "status_request_failure" ? "historical-import-status" : "",
            wait_timeout_ms: timeout,
            final_state: safeProgressSnapshot(current),
            status_request: firstFailedStatusRequest ?? safeStatusRequestSnapshot(importDiagnosticContext),
            status_readiness: safeRestartReadinessSnapshot(importDiagnosticContext),
            ownership,
            receipt_snapshot: safeOwnershipReceiptSnapshot(importDiagnosticContext.backend, workspaceId),
            host_process_alive: hostProcessAlive,
            installed_plugin_process_alive: pluginProcessAlive,
            failure_origin_class: failureHttpStatus === 503 ? safeAction503Origin(pluginProcessAlive, ownershipRpcLog) : "none",
            publish_failure_class: classifyImportError(current.last_error).staticMessageClass,
            ownership_rpc_log: ownershipRpcLog,
            installed_build: readInstalledBuildIdentity(),
          };
          fs.writeFileSync(failurePath, `${JSON.stringify(failure, null, 2)}\n`, { mode: 0o600 });
          fs.chmodSync(failurePath, 0o600);
        } catch {
          // Failure diagnostics are best effort and contain no source identifiers.
        }
      }
      if (failureClass === "status_request_failure" && failureHttpStatus === 503) {
        await recheckAfterStatusFailure(apiClient, importDiagnosticContext.backend, workspaceId, 10);
      }
    }
    throw error;
  }
}

async function configure(apiClient, collect, expect) {
  const response = await apiClient.rawRequest("PATCH", `/api/plugins/${pluginId}`, {
    config: { command: "", collect_statistics: collect, collection_interval_minutes: 60 },
  });
  expect(response.status).toBe(200);
}

async function runLifecycleSetupOperation(progress, step, operation) {
  if (!progress) return operation();
  const startedAt = performance.now();
  progress({ step, status: "started" });
  try {
    const result = await operation();
    progress({ step, status: "completed", elapsed_ms: Math.max(0, Math.round(performance.now() - startedAt)) });
    return result;
  } catch (error) {
    progress({
      step,
      status: "failed",
      elapsed_ms: Math.max(0, Math.round(performance.now() - startedAt)),
      failure_class: safeLifecycleFailureClass(error),
    });
    throw error;
  }
}

async function createWorkspaceFixture(apiClient, backend, seedData, label, progress) {
  const workspace = await runLifecycleSetupOperation(progress, "workspace_create", () =>
    apiClient.createWorkspace(`Usage scale ${label}`));
  const workflow = await runLifecycleSetupOperation(progress, "workflow_create", () =>
    apiClient.createWorkflow(workspace.id, `Usage scale ${label} workflow`, "simple"));
  const steps = await runLifecycleSetupOperation(progress, "workflow_steps_read", () =>
    apiClient.listWorkflowSteps(workflow.id));
  const startStep = steps.steps.find((step) => step.is_start_step) ?? steps.steps[0];
  const repositoryPath = path.join(backend.tmpDir, "repos", `usage-scale-${label}`);
  fs.mkdirSync(repositoryPath, { recursive: true });
  const gitEnv = {
    ...process.env,
    HOME: backend.tmpDir,
    GIT_CONFIG_GLOBAL: path.join(backend.tmpDir, ".gitconfig"),
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_TERMINAL_PROMPT: "0",
  };
  await runLifecycleSetupOperation(progress, "repository_git_setup", async () => {
    execFileSync("git", ["init", "-b", "main"], { cwd: repositoryPath, env: gitEnv, stdio: "ignore" });
    execFileSync("git", ["commit", "--allow-empty", "-m", "Usage scale fixture"], {
      cwd: repositoryPath,
      env: gitEnv,
      stdio: "ignore",
    });
  });
  const repository = await runLifecycleSetupOperation(progress, "repository_create", () =>
    apiClient.createRepository(workspace.id, repositoryPath, "main", { pull_before_worktree: false }));
  const task = await runLifecycleSetupOperation(progress, "task_create", () =>
    apiClient.createTaskWithAgent(workspace.id, `Usage scale ${label} source`, seedData.agentProfileId, {
      workflow_id: workflow.id,
      workflow_step_id: startStep.id,
      repository_ids: [repository.id],
      executor_profile_id: seedData.worktreeExecutorProfileId,
      start_agent: false,
      prepare_session: true,
    }));
  const sessions = await runLifecycleSetupOperation(progress, "task_session_list", () =>
    apiClient.listTaskSessions(task.id));
  const primary = sessions.sessions.find((session) => session.is_primary);
  if (!primary) throw new Error("Scale fixture did not prepare a task session");
  return { workspace, workflow, repository, task, primarySessionId: primary.id };
}

async function createMappedSessions(apiClient, backend, fixture, rows, progress) {
  const sessionIds = [fixture.primarySessionId];
  for (let index = 1; index < rows.length; index += 1) {
    if (index === 1) progress?.({ step: "task_session_mapping", status: "started" });
    progress?.({ step: "task_session_mapping", status: "progress", session_create_attempt_count: index });
    const response = await apiClient.rawRequest("POST", "/api/v1/e2e/task-sessions", {
      task_id: fixture.task.id,
      state: "COMPLETED",
      is_primary: false,
    });
    if (response.status !== 201) throw new Error("Scale fixture could not create a completed task session");
    const created = await response.json();
    if (typeof created.id !== "string" || created.id.length === 0) throw new Error("Scale fixture task session has no key");
    sessionIds.push(created.id);
    if (index % 25 === 0 || index === rows.length - 1) {
      progress?.({
        step: "task_session_mapping",
        status: "progress",
        session_create_attempt_count: index,
        session_create_success_count: sessionIds.length - 1,
      });
    }
  }

  const orderedSessionIds = await runLifecycleSetupOperation(progress, "session_metadata_bind", async () => {
    const database = new DatabaseSync(path.join(backend.tmpDir, "kandev.db"));
    const ordered = [...sessionIds].sort((left, right) => Buffer.compare(Buffer.from(left), Buffer.from(right)));
    try {
      database.exec("PRAGMA busy_timeout = 5000");
      const update = database.prepare(`UPDATE task_sessions SET metadata = ?, state = 'COMPLETED', started_at = ?, completed_at = ?, updated_at = ? WHERE id = ?`);
      database.exec("BEGIN IMMEDIATE");
      try {
        for (let index = 0; index < rows.length; index += 1) {
          const metadata = { acp: { session_id: rows[index].transcriptId } };
          const result = update.run(JSON.stringify(metadata), rows[index].firstAt, rows[index].lastAt, rows[index].lastAt, ordered[index]);
          if (Number(result.changes) !== 1) throw new Error("Scale fixture did not bind every session");
        }
        database.exec("COMMIT");
      } catch (error) {
        database.exec("ROLLBACK");
        throw error;
      }
    } finally {
      database.close();
    }
    return ordered;
  });
  progress?.({ step: "task_session_mapping", status: "completed" });
  return orderedSessionIds;
}

function appendSyntheticUsageRecord(file, timestamp, inputTokens, outputTokens) {
  const stat = safeStat(file);
  if (!stat.isFile() || stat.nlink !== 1 || (stat.mode & 0o777) !== 0o400) {
    throw new Error("Scale fixture source is not an owned read-only copy");
  }
  const record = {
    timestamp,
    type: "turn.completed",
    qa_tag: "session-cost-scale-fixture",
    model: "gpt-4o-mini",
    usage: { input_tokens: inputTokens, cached_input_tokens: 0, output_tokens: outputTokens },
  };
  try {
    fs.chmodSync(file, 0o600);
    const descriptor = fs.openSync(file, "a");
    try {
      fs.writeSync(descriptor, `${JSON.stringify(record)}\n`);
      fs.fsyncSync(descriptor);
    } finally {
      fs.closeSync(descriptor);
    }
  } catch {
    throw new Error("Scale fixture could not append synthetic usage");
  } finally {
    fs.chmodSync(file, 0o400);
  }
}

function procChildren(parentPid) {
  try {
    const taskRoot = `/proc/${parentPid}/task`;
    const taskIds = fs.readdirSync(taskRoot).filter((entry) => /^\d+$/.test(entry));
    const children = new Set();
    for (const taskId of taskIds) {
      const entries = fs.readFileSync(path.join(taskRoot, taskId, "children"), "utf8")
        .trim().split(/\s+/).filter(Boolean).map(Number);
      for (const child of entries) children.add(child);
    }
    return [...children];
  } catch {
    return [];
  }
}

function sampleReaderProcess(pid, samples) {
  try {
    const io = fs.readFileSync(`/proc/${pid}/io`, "utf8");
    const readBytes = Number(io.match(/^read_bytes:\s+(\d+)/m)?.[1] || 0);
    samples.readBytes.set(pid, Math.max(samples.readBytes.get(pid) || 0, readBytes));
    const status = fs.readFileSync(`/proc/${pid}/status`, "utf8");
    const peak = Number(status.match(/^VmHWM:\s+(\d+)/m)?.[1] || status.match(/^VmRSS:\s+(\d+)/m)?.[1] || 0);
    samples.peakRssKiB = Math.max(samples.peakRssKiB, peak);
  } catch {
    // The short-lived reader may exit between the process and status reads.
  }
}

function parseStraceInteger(value) {
  if (typeof value !== "string" || !/^-?(?:0[xX][0-9a-fA-F]+|\d+)$/.test(value)) return null;
  const negative = value.startsWith("-");
  const unsigned = negative ? value.slice(1) : value;
  const parsed = Number.parseInt(unsigned, unsigned.toLowerCase().startsWith("0x") ? 16 : 10);
  if (!Number.isSafeInteger(parsed)) return null;
  return negative ? -parsed : parsed;
}

function safeReaderMetricsSnapshot(metrics) {
  const counters = [
    "metadata_subprocesses", "claim_subprocesses", "subprocesses", "target_open_calls",
    "strace_jsonl_open_lines", "nonabsolute_source_open_calls", "strace_read_events",
    "strace_source_read_events", "unique_source_files_opened", "parsed_targets_ready",
    "source_fingerprint_match_count", "source_fingerprint_unmatched_count", "first_nonready_rank",
    "synthetic_replay_ready_count", "logical_source_bytes", "physical_read_bytes", "peak_reader_rss_kib",
    "reader_claim_count", "reader_claim_bytes", "duration_ms", "metadata_batch_size", "claim_batch_size",
    "cross_file_claim_groups", "synthetic_replay_claim_groups", "synthetic_groups_crossing_host_50_targets",
    "synthetic_groups_crossing_manifest_100_targets", "synthetic_groups_crossing_reader_128_targets",
    "missing_expected_source_files", "unrelated_opened_source_files",
  ];
  const statuses = new Set(["ready", "missing", "unsupported", "read_failed", "other"]);
  const snapshot = { schema_version: 1, available: metrics?.available === true };
  for (const key of counters) {
    const value = metrics?.[key];
    if (Number.isSafeInteger(value) && value >= 0) snapshot[key] = value;
    else if (key === "first_nonready_rank" && value === null) snapshot[key] = null;
  }
  for (const key of ["first_nonready_is_synthetic"]) {
    if (typeof metrics?.[key] === "boolean") snapshot[key] = metrics[key];
  }
  for (const key of ["metadata_status_counts", "claim_status_counts"]) {
    const value = metrics?.[key];
    if (!value || typeof value !== "object") continue;
    snapshot[key] = Object.fromEntries(Object.entries(value)
      .filter(([status, count]) => statuses.has(status) && Number.isSafeInteger(count) && count >= 0));
  }
  return snapshot;
}

function writeReaderMetricsDiagnostic(metrics) {
  const file = process.env.SESSION_COST_READER_METRICS_FILE;
  if (!file) return;
  try {
    ensurePrivateDirectory(path.dirname(file));
    fs.writeFileSync(file, `${JSON.stringify(safeReaderMetricsSnapshot(metrics), null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // The safe reader summary must not mask a scale assertion.
  }
}

async function measureSourceReader({ readerBinary, rows, replayPlacement, codexHome, home, configDir, cacheDir, tmpDir, reportStage }) {
  if (process.platform !== "linux" || !readerBinary || !fs.existsSync(readerBinary)) {
    return { available: false };
  }
  const setStage = (stage) => {
    reportStage?.(stage);
  };
  const strace = spawnSync("strace", ["-V"], { encoding: "utf8" });
  if (strace.status !== 0) return { available: false };
  const requestRoot = path.join(tmpDir, `reader-requests-${process.pid}`);
  setStage("request_directory_setup");
  fs.mkdirSync(requestRoot, { recursive: false, mode: 0o700 });
  fs.chmodSync(requestRoot, 0o700);
  const privateEnv = {
    PATH: process.env.PATH || "/usr/bin:/bin",
    ...privateRuntimeEnvironment({ home, codexHome, configDir, cacheDir, tmpDir }),
  };
  const total = {
    metadataSubprocesses: 0,
    claimSubprocesses: 0,
    metadataStatusCounts: {},
    claimStatusCounts: {},
    targetOpens: 0,
    jsonlOpenLines: 0,
    nonabsoluteSourceOpens: 0,
    readEvents: 0,
    sourceReadEvents: 0,
    uniqueFiles: new Set(),
    logicalBytes: 0,
    parsedTargets: 0,
    physicalBytes: 0,
    peakRssKiB: 0,
    claimCount: 0,
    claimBytes: 0,
    sourceFingerprintMatchCount: 0,
    sourceFingerprintUnmatchedCount: 0,
    firstNonreadyRank: null,
    firstNonreadyIsSynthetic: null,
    syntheticReplayReadyCount: 0,
    omittedRankCount: 0,
  };
  const namespaceKey = [...randomBytes(32)];
  const started = performance.now();
  const readerRows = [];
  const metadataBatchSize = 128;
  for (let offset = 0; offset < rows.length; offset += metadataBatchSize) {
    const batch = rows.slice(offset, offset + metadataBatchSize);
    const requestPath = path.join(requestRoot, `metadata-${String(offset).padStart(5, "0")}.json`);
    setStage("metadata_request_write");
    fs.writeFileSync(requestPath, JSON.stringify({
      metadataOnly: true,
      claimStreamVersion: 1,
      namespaceKey,
      targets: batch.map((row, index) => ({ key: `metadata-${offset + index}`, transcriptId: row.transcriptId })),
    }), { mode: 0o600 });
    setStage("metadata_reader_process");
    const result = spawnSync(readerBinary, [requestPath], { env: privateEnv, encoding: "utf8", maxBuffer: 8 * 1024 * 1024 });
    fs.unlinkSync(requestPath);
    total.metadataSubprocesses += 1;
    if (result.error || result.status !== 0) {
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader metadata measurement failed");
    }
    let response;
    try {
      response = JSON.parse(result.stdout);
    } catch {
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader metadata measurement returned invalid data");
    }
    for (let index = 0; index < batch.length; index += 1) {
      const target = response.targets?.[`metadata-${offset + index}`];
      const metadataStatus = safeEnum(target?.status, sourceTargetStatusValues) || "other";
      total.metadataStatusCounts[metadataStatus] = safeCounter(total.metadataStatusCounts[metadataStatus]) + 1;
      if (target?.status !== "ready" || !target.ownershipSourceHandle || !target.sourceOrderKey) {
        fs.rmSync(requestRoot, { recursive: true, force: true });
        throw new Error("Pinned source-reader metadata measurement missed a selected source");
      }
      readerRows.push({
        ...batch[index],
        ownershipSourceHandle: target.ownershipSourceHandle,
        sourceOrderKey: target.sourceOrderKey,
        sourceFingerprint: target.fingerprint,
      });
    }
  }
  readerRows.sort((left, right) =>
    Number(left.sourceOrderKey.rootOrder || 0) - Number(right.sourceOrderKey.rootOrder || 0) ||
    compareUtf8Bytes(left.sourceOrderKey.pathOrderKey || "", right.sourceOrderKey.pathOrderKey || "") ||
    compareUtf8Bytes(left.transcriptId, right.transcriptId),
  );
  const claimSourcesByDigest = new Map();
  const targetPositionByTranscript = new Map(rows.map((row, index) => [row.transcriptId, index]));
  const syntheticReplayIds = new Set(replayPlacement?.positions.keys() ?? []);
  for (let rank = 0; rank < readerRows.length; rank += 1) {
    const row = readerRows[rank];
    const requestPath = path.join(requestRoot, `claim-${String(rank).padStart(5, "0")}.json`);
    const spoolPath = path.join(requestRoot, `claim-${String(rank).padStart(5, "0")}.ndjson`);
    setStage("claim_request_write");
    fs.writeFileSync(requestPath, JSON.stringify({
      claimStreamVersion: 1,
      namespaceKey,
      claimOutputPath: spoolPath,
      targets: [{
        key: "selected-source",
        transcriptId: row.transcriptId,
        subjectBindings: ["scale-qa-binding"],
        ownershipSourceHandle: row.ownershipSourceHandle,
      sourceOrderRank: rank - total.omittedRankCount,
      }],
    }), { mode: 0o600 });
    const sample = { readBytes: new Map(), peakRssKiB: 0 };
    const process = spawn("strace", [
      "-f", "-qq", "-e", "trace=openat,openat2,read,pread64,close", "-e", "raw=read,pread64", "-s", "512", readerBinary, requestPath,
    ], { env: privateEnv, stdio: ["ignore", "pipe", "pipe"] });
    setStage("claim_reader_process");
    let output = "";
    let parseError = false;
    const trace = createInterface({ input: process.stderr, crlfDelay: Infinity });
    const openFds = new Map();
    trace.on("line", (line) => {
      if (line.includes("openat") && line.includes(".jsonl")) total.jsonlOpenLines += 1;
      const open = line.match(/\bopenat2?\([^\n]*?"([^"\n]+\.jsonl)"[^\n]*\)\s+=\s+(-?(?:0x[0-9a-fA-F]+|\d+))/);
      const openedFd = open ? parseStraceInteger(open[2]) : null;
      const openedFile = open?.[1];
      if (openedFile?.includes("/sessions/") && openedFile.endsWith(".jsonl") && openedFd !== null && openedFd >= 0) {
        if (!path.isAbsolute(openedFile)) {
          total.nonabsoluteSourceOpens += 1;
        } else {
          openFds.set(openedFd, openedFile);
          total.targetOpens += 1;
          total.uniqueFiles.add(openedFile);
        }
      }
      const read = line.match(/\b(?:read|pread64)\(((?:0x[0-9a-fA-F]+|\d+)), [^,]*, ((?:0x[0-9a-fA-F]+|\d+))(?:, [^)]*)?\)\s+=\s+(-?(?:0x[0-9a-fA-F]+|\d+))/);
      if (read) {
        total.readEvents += 1;
        const fd = parseStraceInteger(read[1]);
        const bytes = parseStraceInteger(read[3]);
        if (fd !== null && openFds.has(fd)) {
          total.sourceReadEvents += 1;
          if (bytes !== null && bytes > 0) total.logicalBytes += bytes;
        }
      }
      const close = line.match(/\bclose\(((?:0x[0-9a-fA-F]+|\d+))\)\s+=/);
      const closedFd = close ? parseStraceInteger(close[1]) : null;
      if (closedFd !== null) openFds.delete(closedFd);
      if (line.includes("source reader failed:")) parseError = true;
    });
    process.stdout.on("data", (chunk) => {
      if (output.length + chunk.length > 32 * 1024 * 1024) parseError = true;
      else output += chunk.toString();
    });
    let stopped = false;
    const sampleLoop = async () => {
      while (!stopped) {
        for (const pid of procChildren(process.pid)) sampleReaderProcess(pid, sample);
        await new Promise((resolve) => setTimeout(resolve, 2));
      }
    };
    const sampling = sampleLoop();
    const exitCode = await new Promise((resolve) => {
      process.once("error", () => resolve(-1));
      process.once("close", resolve);
    });
    stopped = true;
    await sampling;
    fs.rmSync(requestPath, { force: true });
    if (exitCode !== 0 || parseError) {
      trace.close();
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader measurement failed");
    }
    let report;
    try {
      report = JSON.parse(output);
    } catch {
      trace.close();
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader measurement returned invalid data");
    }
    const targetResults = Object.values(report.targets || {});
    total.parsedTargets += targetResults.filter((item) => item.status === "ready").length;
    const claimTarget = report.targets?.["selected-source"];
    const claimStatus = safeEnum(claimTarget?.status, sourceTargetStatusValues) || "other";
    total.claimStatusCounts[claimStatus] = safeCounter(total.claimStatusCounts[claimStatus]) + 1;
    const fingerprintMatches = Boolean(
      row.sourceFingerprint && claimTarget?.fingerprint && row.sourceFingerprint === claimTarget.fingerprint,
    );
    if (fingerprintMatches) total.sourceFingerprintMatchCount += 1;
    else if (row.sourceFingerprint || claimTarget?.fingerprint) total.sourceFingerprintUnmatchedCount += 1;
    if (claimStatus === "ready" && syntheticReplayIds.has(row.transcriptId)) total.syntheticReplayReadyCount += 1;
    if (claimStatus !== "ready") {
      if (total.firstNonreadyRank === null) {
        total.firstNonreadyRank = rank;
        total.firstNonreadyIsSynthetic = syntheticReplayIds.has(row.transcriptId);
      }
      total.omittedRankCount += 1;
    }
    total.physicalBytes += [...sample.readBytes.values()].reduce((sum, value) => sum + value, 0);
    total.peakRssKiB = Math.max(total.peakRssKiB, sample.peakRssKiB);
    total.claimSubprocesses += 1;
    total.claimCount += Number(report.claimCount || 0);
    total.claimBytes += Number(report.claimBytes || 0);
    if (!fs.existsSync(spoolPath)) {
      trace.close();
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader claim spool was not produced");
    }
    try {
      setStage("claim_spool_read");
      const spool = fs.readFileSync(spoolPath, "utf8");
      for (const line of spool.split("\n")) {
        if (!line) continue;
        const claim = JSON.parse(line);
        if (!claim.keyPresent || !Array.isArray(claim.keyDigest)) continue;
        const digest = Buffer.from(claim.keyDigest).toString("hex");
        const sources = claimSourcesByDigest.get(digest) ?? new Set();
        sources.add(row.transcriptId);
        claimSourcesByDigest.set(digest, sources);
      }
    } catch {
      trace.close();
      fs.rmSync(requestRoot, { recursive: true, force: true });
      throw new Error("Pinned source-reader claim spool was invalid");
    }
    fs.unlinkSync(spoolPath);
    trace.close();
  }
  setStage("reader_measurement_complete");
  fs.rmSync(requestRoot, { recursive: true, force: true });
  const replayGroups = [...claimSourcesByDigest.values()].filter((sources) => sources.size > 1);
  const syntheticReplayGroups = replayGroups.filter((sources) => [...sources].every((transcriptId) => syntheticReplayIds.has(transcriptId)));
  const expectedSourceFiles = new Set(rows.map((row) => path.resolve(row.file)));
  const openedSourceFiles = new Set([...total.uniqueFiles].map((file) => path.resolve(file)));
  const missingExpectedSourceFiles = [...expectedSourceFiles].filter((file) => !openedSourceFiles.has(file)).length;
  const unrelatedOpenedSourceFiles = [...openedSourceFiles].filter((file) => !expectedSourceFiles.has(file)).length;
  const crossesTargetBoundary = (sources, boundary) => {
    const targetPages = new Set([...sources].map((transcriptId) => Math.floor(targetPositionByTranscript.get(transcriptId) / boundary)));
    return targetPages.size > 1;
  };
  return {
    available: true,
    metadata_subprocesses: total.metadataSubprocesses,
    claim_subprocesses: total.claimSubprocesses,
    subprocesses: total.metadataSubprocesses + total.claimSubprocesses,
    target_open_calls: total.targetOpens,
    strace_jsonl_open_lines: total.jsonlOpenLines,
    nonabsolute_source_open_calls: total.nonabsoluteSourceOpens,
    strace_read_events: total.readEvents,
    strace_source_read_events: total.sourceReadEvents,
    unique_source_files_opened: total.uniqueFiles.size,
    parsed_targets_ready: total.parsedTargets,
    metadata_status_counts: total.metadataStatusCounts,
    claim_status_counts: total.claimStatusCounts,
    source_fingerprint_match_count: total.sourceFingerprintMatchCount,
    source_fingerprint_unmatched_count: total.sourceFingerprintUnmatchedCount,
    first_nonready_rank: total.firstNonreadyRank,
    first_nonready_is_synthetic: total.firstNonreadyIsSynthetic,
    synthetic_replay_ready_count: total.syntheticReplayReadyCount,
    logical_source_bytes: total.logicalBytes,
    physical_read_bytes: total.physicalBytes,
    peak_reader_rss_kib: total.peakRssKiB,
    reader_claim_count: total.claimCount,
    reader_claim_bytes: total.claimBytes,
    duration_ms: Math.round(performance.now() - started),
    metadata_batch_size: metadataBatchSize,
    claim_batch_size: 1,
    cross_file_claim_groups: replayGroups.length,
    synthetic_replay_claim_groups: syntheticReplayGroups.length,
    synthetic_groups_crossing_host_50_targets: syntheticReplayGroups.filter((sources) => crossesTargetBoundary(sources, 50)).length,
    synthetic_groups_crossing_manifest_100_targets: syntheticReplayGroups.filter((sources) => crossesTargetBoundary(sources, 100)).length,
    synthetic_groups_crossing_reader_128_targets: syntheticReplayGroups.filter((sources) => crossesTargetBoundary(sources, 128)).length,
    missing_expected_source_files: missingExpectedSourceFiles,
    unrelated_opened_source_files: unrelatedOpenedSourceFiles,
    includes_unrelated_session: unrelatedOpenedSourceFiles > 0,
  };
}

function sourceReaderPids(backendPid, codexHome, tmpDir) {
  if (!backendPid || process.platform !== "linux") return [];
  const pending = [backendPid];
  const visited = new Set();
  const found = [];
  while (pending.length > 0) {
    const parent = pending.pop();
    if (!parent || visited.has(parent)) continue;
    visited.add(parent);
    let children = [];
    try {
      children = fs.readFileSync(`/proc/${parent}/task/${parent}/children`, "utf8")
        .trim().split(/\s+/).filter(Boolean).map(Number);
    } catch {
      continue;
    }
    for (const child of children) {
      try {
        const executable = path.basename(fs.readlinkSync(`/proc/${child}/exe`)).replace(/ \(deleted\)$/, "");
        if (executable === "session-cost-source-reader") found.push(child);
      } catch {
        // A child can exit while the process tree is inspected.
      }
      pending.push(child);
    }
  }
  if (found.length > 0) return found;
  try {
    for (const entry of fs.readdirSync("/proc")) {
      if (!/^\d+$/.test(entry) || visited.has(Number(entry))) continue;
      try {
        const executable = path.basename(fs.readlinkSync(`/proc/${entry}/exe`)).replace(/ \(deleted\)$/, "");
        if (executable !== "session-cost-source-reader") continue;
        const environment = fs.readFileSync(`/proc/${entry}/environ`, "utf8").split("\0");
        const privateCodexHome = environment.includes(`CODEX_HOME=${codexHome}`);
        const privateReaderPath = executable.startsWith(path.join(tmpDir, "session-cost-source-"));
        if (privateCodexHome || privateReaderPath) found.push(Number(entry));
      } catch {
        // The helper may exit while its process entry is inspected.
      }
    }
  } catch {
    // Keep the process-tree scan as the fallback when procfs is unavailable.
  }
  return found;
}

async function startTranscriptAccessMonitor(sessionsRoot, expectedFile) {
  if (process.platform !== "linux") throw new Error("Scale pre-import access check requires Linux inotify");
  const script = [
    "import ctypes, json, os, select, signal, struct, sys",
    "libc = ctypes.CDLL(None, use_errno=True)",
    "libc.inotify_init1.argtypes = [ctypes.c_int]",
    "libc.inotify_init1.restype = ctypes.c_int",
    "libc.inotify_add_watch.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_uint32]",
    "libc.inotify_add_watch.restype = ctypes.c_int",
    "fd = libc.inotify_init1(os.O_CLOEXEC | os.O_NONBLOCK)",
    "if fd < 0: raise SystemExit(2)",
    "mask = 0x00000001 | 0x00000020",
    "watched = 0",
    "paths = {}",
    "for directory, _, names in os.walk(sys.argv[1]):",
    " for name in names:",
    "  if not name.endswith('.jsonl'): continue",
    "  watched_path = os.path.abspath(os.path.join(directory, name))",
    "  watch = libc.inotify_add_watch(fd, os.fsencode(watched_path), mask)",
    "  if watch < 0: raise SystemExit(3)",
    "  paths[watch] = watched_path",
    "  watched += 1",
    "expected = os.path.abspath(sys.argv[2]) if len(sys.argv) > 2 and sys.argv[2] else ''",
    "opens = 0",
    "accesses = 0",
    "overflows = 0",
    "touched = set()",
    "unexpected = False",
    "def finish(signum, frame):",
    " print(json.dumps({'watched_files': watched, 'open_events': opens, 'access_events': accesses, 'overflow_events': overflows, 'unique_accessed_files': len(touched), 'only_expected_file_accessed': bool(expected and touched and not unexpected)}), flush=True)",
    " raise SystemExit(0)",
    "signal.signal(signal.SIGTERM, finish)",
    "print('READY', flush=True)",
    "header = struct.Struct('iIII')",
    "while True:",
    " select.select([fd], [], [], 0.25)",
    " try: data = os.read(fd, 65536)",
    " except BlockingIOError: continue",
    " offset = 0",
    " while offset + header.size <= len(data):",
    "  watch, event_mask, _, name_length = header.unpack_from(data, offset)",
    "  offset += header.size + name_length",
    "  if event_mask & 0x00000020:",
    "   opens += 1",
    "   touched.add(watch)",
    "   if expected and paths.get(watch) != expected: unexpected = True",
    "  if event_mask & 0x00000001:",
    "   accesses += 1",
    "   touched.add(watch)",
    "   if expected and paths.get(watch) != expected: unexpected = True",
    "  if event_mask & 0x00004000: overflows += 1",
  ].join("\n");
  const child = spawn("python3", ["-u", "-c", script, sessionsRoot, expectedFile || ""], {
    stdio: ["ignore", "pipe", "ignore"],
  });
  let summary;
  let resolveReady;
  let rejectReady;
  const ready = new Promise((resolve, reject) => {
    resolveReady = resolve;
    rejectReady = reject;
  });
  const closed = new Promise((resolve) => child.once("close", resolve));
  const lines = createInterface({ input: child.stdout, crlfDelay: Infinity });
  lines.on("line", (line) => {
    if (line === "READY") resolveReady();
    else {
      try {
        summary = JSON.parse(line);
      } catch {
        // The watcher emits only its aggregate stop summary.
      }
    }
  });
  child.once("error", () => rejectReady(new Error("Scale transcript access monitor could not start")));
  child.once("close", () => rejectReady(new Error("Scale transcript access monitor exited before readiness")));
  let timer;
  try {
    await Promise.race([
      ready,
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error("Scale transcript access monitor did not become ready")), 5_000); }),
    ]);
  } catch (error) {
    child.kill("SIGTERM");
    throw error;
  } finally {
    clearTimeout(timer);
  }
  return {
    async stop() {
      if (child.exitCode === null && child.signalCode === null) child.kill("SIGTERM");
      await closed;
      lines.close();
      if (!summary) throw new Error("Scale transcript access monitor returned no aggregate summary");
      return summary;
    },
  };
}

async function measureTranscriptAccess(sessionsRoot, operation, expectedFile) {
  const monitor = await startTranscriptAccessMonitor(sessionsRoot, expectedFile);
  let result;
  let summary;
  try {
    result = await operation();
  } finally {
    summary = await monitor.stop();
  }
  return { result, summary };
}

function assertNoTranscriptAccess(summary, stage) {
  if (summary.open_events !== 0 || summary.access_events !== 0 || summary.overflow_events !== 0) {
    throw new Error(`Unchanged reconciliation read transcript sources (${stage})`);
  }
}

function targetMapPreparationMetrics(result) {
  return {
    target_count: result.target_count,
    eligible_target_count: result.eligible_target_count,
    ineligible_target_count: result.ineligible_target_count,
    page_count: result.page_count,
    fixture_page_size: result.fixture_page_size,
    fixture_page_count: result.fixture_page_count,
    host_usage_target_page_size: result.host_usage_target_page_size,
    host_usage_target_page_count: result.host_usage_target_page_count,
    request_count: result.request_count,
    preparing_response_count: result.preparing_response_count,
    preparation_wait_ms: result.preparation_wait_ms,
    host_50_crossing_pairs: result.replay_boundary_crossing_pairs.host_50,
    manifest_100_crossing_pairs: result.replay_boundary_crossing_pairs.manifest_100,
    reader_128_crossing_pairs: result.replay_boundary_crossing_pairs.reader_128,
  };
}

function assertOnlyExpectedTranscriptAccess(summary, stage) {
  if (
    summary.unique_accessed_files !== 1 ||
    !summary.only_expected_file_accessed ||
    summary.overflow_events !== 0
  ) {
    throw new Error(`Changed reconciliation read an unexpected source set (${stage})`);
  }
}

function writeReaderWaitFailureDiagnostic({ backend, workspaceId, codexHome, statusState, startedAt }) {
  const file = process.env.SESSION_COST_READER_WAIT_DIAGNOSTIC_FILE;
  if (!file) return;
  try {
    const state = statusState || {};
    const readerCount = sourceReaderPids(backend.pid(), codexHome, process.env.SESSION_COST_TMPDIR).length;
    const diagnostic = {
      schema_version: 1,
      stage: "scale_reader_wait",
      failure_class: "no_suspendable_reader",
      elapsed_ms: Math.max(0, Date.now() - startedAt),
      http_status: safeCounter(state.httpStatus),
      ...safeProgressSnapshot(state),
      host_process_alive: safeProcessRunning(backend.pid()),
      installed_plugin_process_alive: installedPluginProcessRunning(backend),
      reader_process_count: readerCount,
      ownership: safeOwnershipReceiptSnapshot(backend, workspaceId),
      ownership_rpc_log: readOwnershipRpcLogSummary(backend.logPath),
    };
    fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
    fs.writeFileSync(file, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Failure diagnostics must not replace the import result.
  }
}

async function suspendReader(backend, apiClient, workspaceId, codexHome, expect) {
  let pid;
  let latestStatus;
  let pollsSinceStatus = 0;
  const startedAt = Date.now();
  try {
    await expect.poll(async () => {
      const candidate = sourceReaderPids(backend.pid(), codexHome, process.env.SESSION_COST_TMPDIR)[0];
      if (candidate) {
        try {
          process.kill(candidate, "SIGSTOP");
          pid = candidate;
          return true;
        } catch {
          return false;
        }
      }
      pollsSinceStatus += 1;
      if (pollsSinceStatus < 20) return false;
      pollsSinceStatus = 0;
      latestStatus = await status(apiClient, workspaceId);
      return ["completed", "failed", "cancelled"].includes(latestStatus.status);
    }, { timeout: 60_000, intervals: [1, 2, 5, 10], message: "Wait for an installed source reader" }).toBe(true);
  } catch {
    const state = latestStatus;
    writeReaderWaitFailureDiagnostic({ backend, workspaceId, codexHome, statusState: state, startedAt });
    throw new Error(`Scale import exposed no suspendable reader (status=${state?.status || "unknown"}, phase=${state?.phase || "unknown"}, days_done=${state?.days_done ?? "unknown"})`);
  }
  if (!pid) {
    throw new Error(`Scale import reached ${latestStatus?.status || "unknown"} before an installed source reader could be suspended`);
  }
  return {
    resume() {
      if (!pid) return;
      try {
        const executable = path.basename(fs.readlinkSync(`/proc/${pid}/exe`)).replace(/ \(deleted\)$/, "");
        if (executable === "session-cost-source-reader") process.kill(pid, "SIGCONT");
      } catch {
        // A cancellation or restart may already have stopped the reader.
      }
      pid = undefined;
    },
  };
}

function readDatabaseMetrics(backend, workspaceId) {
  const databasePath = path.join(backend.tmpDir, "kandev.db");
  const database = new DatabaseSync(databasePath, { readOnly: true });
  try {
    const page = database.prepare("PRAGMA page_count").get().page_count;
    const pageSize = database.prepare("PRAGMA page_size").get().page_size;
    const free = database.prepare("PRAGMA freelist_count").get().freelist_count;
    const indexes = database.prepare(`SELECT COUNT(*) AS pages, COALESCE(SUM(page.pgsize), 0) AS bytes
      FROM dbstat AS page JOIN sqlite_master AS schema ON schema.name = page.name
      WHERE schema.type = 'index'`).get();
    const pluginState = database.prepare(`SELECT COALESCE(SUM(length(value_json)), 0) AS bytes, COUNT(*) AS rows FROM plugin_state WHERE plugin_id = ? AND scope = 'workspace' AND scope_id = ?`).get(pluginId, workspaceId);
    const projection = database.prepare(`SELECT COALESCE(SUM(g.fact_count), 0) AS facts, COALESCE(MAX(g.revision), 0) AS max_revision
      FROM usage_projection_generations g JOIN usage_scopes s ON s.scope_id = g.scope_id
      WHERE s.workspace_id = ? AND g.state = 'ready'`).get(workspaceId);
    const walPath = `${databasePath}-wal`;
    return {
      sqlite_page_bytes: Number(page) * Number(pageSize),
      sqlite_page_count: Number(page),
      sqlite_freelist_pages: Number(free),
      sqlite_index_page_count: Number(indexes?.pages || 0),
      sqlite_index_bytes: Number(indexes?.bytes || 0),
      database_file_bytes: fs.statSync(databasePath).size,
      wal_bytes: fs.existsSync(walPath) ? fs.statSync(walPath).size : 0,
      plugin_state_bytes: Number(pluginState?.bytes || 0),
      plugin_state_rows: Number(pluginState?.rows || 0),
      canonical_fact_count: Number(projection?.facts || 0),
      maximum_projection_revision: Number(projection?.max_revision || 0),
      transcript_cache_bytes: 0,
    };
  } finally {
    database.close();
  }
}

function assertStableProjectionRevision(baseline, snapshots, stage) {
  if (snapshots.some((snapshot) =>
    snapshot.canonical_fact_count !== baseline.canonical_fact_count ||
    snapshot.maximum_projection_revision !== baseline.maximum_projection_revision,
  )) {
    throw new Error(`Unchanged reconciliation changed the retained projection (${stage})`);
  }
  return {
    snapshots_checked: snapshots.length,
    canonical_fact_count_stable: true,
    projection_revision_stable: true,
  };
}

function readPreImportState(backend, scaleWorkspaceId, controlWorkspaceId) {
  const database = new DatabaseSync(path.join(backend.tmpDir, "kandev.db"), { readOnly: true });
  try {
    const workspaceCheckpoint = (workspaceId) => {
      const row = database.prepare(`SELECT value_json FROM plugin_state
        WHERE plugin_id = ? AND scope = 'workspace' AND scope_id = ? AND state_key = 'usage-reconciliation'`)
        .get(pluginId, workspaceId);
      if (!row) return { present: false, status: "", mode: "", daily_due: false, weekly_due: false };
      let value = {};
      try { value = JSON.parse(row.value_json); } catch {}
      return {
        present: true,
        status: typeof value.status === "string" ? value.status : "",
        mode: typeof value.mode === "string" ? value.mode : "",
        daily_due: Date.parse(value.next_daily_at || "") <= Date.now(),
        weekly_due: Date.parse(value.next_weekly_at || "") <= Date.now(),
      };
    };
    const indexRow = database.prepare(`SELECT value_json FROM plugin_state
      WHERE plugin_id = ? AND scope = 'plugin' AND scope_id = 'usage-reconcile-workspaces' AND state_key = 'workspace-ids'`)
      .get(pluginId);
    let indexedWorkspaces = [];
    if (indexRow) {
      try { indexedWorkspaces = JSON.parse(indexRow.value_json).workspaces ?? []; } catch {}
    }
    const collectorRow = database.prepare(`SELECT value_json FROM plugin_state
      WHERE plugin_id = ? AND scope = 'plugin' AND scope_id = 'collector' AND state_key = 'checkpoint'`)
      .get(pluginId);
    let collectorCheckpoint = {};
    if (collectorRow) {
      try { collectorCheckpoint = JSON.parse(collectorRow.value_json); } catch {}
    }
    const scale = workspaceCheckpoint(scaleWorkspaceId);
    const control = workspaceCheckpoint(controlWorkspaceId);
    return {
      scale_checkpoint_present: scale.present,
      scale_checkpoint_status: scale.status,
      scale_checkpoint_mode: scale.mode,
      scale_workspace_index_member: indexedWorkspaces.includes(scaleWorkspaceId),
      reconciliation_index_workspace_count: indexedWorkspaces.length,
      control_checkpoint_present: control.present,
      control_checkpoint_status: control.status,
      control_checkpoint_mode: control.mode,
      control_daily_due: control.daily_due,
      control_weekly_due: control.weekly_due,
      collector_checkpoint_present: Boolean(collectorRow),
      collector_checkpoint_initialized: collectorCheckpoint.initialized === true,
    };
  } finally {
    database.close();
  }
}

function forceReconciliationClock(backend, workspaceId, mode) {
  const database = new DatabaseSync(path.join(backend.tmpDir, "kandev.db"));
  try {
    database.exec("PRAGMA busy_timeout = 5000");
    const row = database.prepare(`SELECT value_json FROM plugin_state WHERE plugin_id = ? AND scope = 'workspace' AND scope_id = ? AND state_key = 'usage-reconciliation'`).get(pluginId, workspaceId);
    if (!row) throw new Error("Scale fixture has no reconciliation checkpoint to advance");
    const checkpoint = JSON.parse(row.value_json);
    checkpoint.mode = "";
    checkpoint.status = "completed";
    checkpoint.snapshot_id = "";
    checkpoint.snapshot_upper_bound = "0";
    checkpoint.cursor = "";
    const due = "2000-01-01T00:00:00.000Z";
    const notDue = "2999-01-01T00:00:00.000Z";
    checkpoint.next_daily_at = mode === "daily" ? due : notDue;
    checkpoint.next_weekly_at = mode === "weekly" ? due : notDue;
    const updated = database.prepare(`UPDATE plugin_state SET value_json = ?, updated_at = CURRENT_TIMESTAMP
      WHERE plugin_id = ? AND scope = 'workspace' AND scope_id = ? AND state_key = 'usage-reconciliation'`)
      .run(JSON.stringify(checkpoint), pluginId, workspaceId);
    if (Number(updated.changes) !== 1) throw new Error("Scale fixture could not advance its reconciliation clock");
    return checkpoint.last_attempt_at || "";
  } finally {
    database.close();
  }
}

function reconciliationTimeState(value, now = Date.now()) {
  if (typeof value !== "string" || value.length === 0) return "missing";
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return "invalid";
  return parsed > now ? "future" : "due";
}

function writeReconciliationDiagnostic({ backend, workspaceId, mode, previousAttempt, latest, httpStatus, startedAt }) {
  const file = process.env.SESSION_COST_RECONCILIATION_DIAGNOSTIC_FILE;
  if (!file) return;
  const reconciliation = latest?.reconciliation ?? {};
  const hostPid = typeof backend.pid === "function" ? backend.pid() : 0;
  const lastError = reconciliation.last_error;
  const diagnostic = {
    schema_version: 1,
    stage: `${mode}_reconciliation`,
    result: "poll_timeout",
    elapsed_ms: Math.max(0, Date.now() - startedAt),
    status_http_status: safeCounter(httpStatus),
    import_status: safeEnum(latest?.status, importStatusValues) || "other",
    reconciliation_status: safeEnum(reconciliation.status, reconciliationStatusValues) || "other",
    attempt_changed: Boolean(reconciliation.last_attempt_at && reconciliation.last_attempt_at !== previousAttempt),
    next_daily_state: reconciliationTimeState(reconciliation.next_daily_at),
    next_weekly_state: reconciliationTimeState(reconciliation.next_weekly_at),
    sessions_found: safeCounter(latest?.sessions_found),
    sessions_imported: safeCounter(latest?.sessions_imported),
    reconciliation_error_class:
      !lastError ? "none" : lastError === exactReconciliationFailureMessage ? "known_static_failure" : "other",
    reconciliation_failure: readReconciliationFailureTag(backend.logPath),
    host_process_alive: safeProcessRunning(hostPid),
    installed_plugin_process_alive: installedPluginProcessRunning(backend),
    ownership: safeOwnershipReceiptSnapshot(backend, workspaceId),
    ownership_rpc_log: readOwnershipRpcLogSummary(backend.logPath),
    database: readDatabaseMetrics(backend, workspaceId),
  };
  try {
    ensurePrivateDirectory(path.dirname(file));
    fs.writeFileSync(file, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // A diagnostic write must not replace the reconciliation result.
  }
}

function readReconciliationFailureTag(logPath) {
  if (!logPath) return { available: false, marker_count: 0, stage: "unavailable", grpc_status: "unavailable", class: "unavailable" };
  try {
    const stat = fs.statSync(logPath);
    const bytes = Math.min(stat.size, 4 * 1024 * 1024);
    const fd = fs.openSync(logPath, "r");
    const buffer = Buffer.alloc(bytes);
    fs.readSync(fd, buffer, 0, bytes, Math.max(0, stat.size - bytes));
    fs.closeSync(fd);
    const matches = buffer.toString("utf8").split(/\r?\n/).filter((line) => line.includes(reconciliationFailureMarker));
    const records = new Map();
    let stage = "none_observed";
    let grpcStatus = "none_observed";
    let failureClass = "none_observed";
    for (const line of matches) {
      const stageMatch = line.match(/\bstage=([a-z_]+)\b/);
      const grpcMatch = line.match(/\bgrpc=([a-z_]+)\b/i);
      const classMatch = line.match(/\bclass=([a-z_]+)\b/i);
      const parsedStage = stageMatch && reconciliationFailureStages.has(stageMatch[1]) ? stageMatch[1] : "unrecognized";
      const grpcValue = grpcMatch?.[1]?.toUpperCase() || "";
      const parsedGrpcStatus = grpcStatusCodes.has(grpcValue) ? grpcValue : "unrecognized";
      const classValue = classMatch?.[1]?.toLowerCase() || "";
      const parsedFailureClass = reconciliationFailureClasses.has(classValue) ? classValue : "unrecognized";
      stage = parsedStage;
      grpcStatus = parsedGrpcStatus;
      failureClass = parsedFailureClass;
      const key = `${parsedStage}:${parsedGrpcStatus}:${parsedFailureClass}`;
      records.set(key, (records.get(key) || 0) + 1);
    }
    const markers = [...records.entries()].map(([key, count]) => {
      const [markerStage, markerGrpcStatus, markerClass] = key.split(":");
      return { stage: markerStage, grpc_status: markerGrpcStatus, class: markerClass, count };
    });
    return {
      available: true,
      inspected_bytes: bytes,
      truncated: stat.size > bytes,
      marker_count: matches.length,
      stage,
      grpc_status: grpcStatus,
      class: failureClass,
      markers,
    };
  } catch {
    return { available: false, marker_count: 0, stage: "unavailable", grpc_status: "unavailable", class: "unavailable" };
  }
}

async function runDueReconciliation({ backend, apiClient, workspaceId, mode, environment, expect, timeoutMs = 180_000 }) {
  const before = await status(apiClient, workspaceId);
  const previousAttempt = before.reconciliation?.last_attempt_at || "";
  forceReconciliationClock(backend, workspaceId, mode);
  const restartStartedAt = Date.now();
  const overallDeadlineAt = restartStartedAt + timeoutMs;
  const restartCallStartedAt = performance.now();
  let latest;
  let httpStatus = 0;
  const readinessContext = {
    stage: "scale_reconciliation",
    backend,
    workspaceId,
    startedAt: restartStartedAt,
    readerPidSet: new Set(),
    readerPeak: 0,
  };
  const previousDiagnosticContext = importDiagnosticContext;
  const previousDiagnosticState = importDiagnosticState;
  importDiagnosticContext = readinessContext;
  importDiagnosticState = undefined;
  try {
    await backend.restart(environment);
    const restartCallDurationMs = Math.max(0, Math.round(performance.now() - restartCallStartedAt));
    await waitForHistoricalImportStatusReady({
      apiClient,
      backend,
      workspaceId,
      context: readinessContext,
      restartStartedAt,
      restartCallDurationMs,
      overallDeadlineAt,
      maxWaitMs: Math.min(60_000, Math.max(1, overallDeadlineAt - Date.now())),
      startupRetryHttpStatuses: [404, 503],
      recordReadyProgress: false,
    });
    const pollTimeoutMs = Math.max(1, overallDeadlineAt - Date.now());
    let postReadinessStatusError = false;
    await expect.poll(async () => {
      try {
        latest = await status(apiClient, workspaceId);
        httpStatus = safeCounter(latest.httpStatus);
      } catch (error) {
        httpStatus = safeHttpStatus(error);
        postReadinessStatusError = true;
        return true;
      }
      const nextAt = mode === "daily" ? latest.reconciliation?.next_daily_at : latest.reconciliation?.next_weekly_at;
      return latest.reconciliation?.status === "completed" &&
        latest.reconciliation?.last_attempt_at !== previousAttempt &&
        Date.parse(nextAt || "") > Date.now();
    }, {
      timeout: pollTimeoutMs,
      intervals: [25, 50, 100, 250, 500, 1000],
      message: `Wait for the due ${mode} reconciliation`,
    }).toBe(true);
    if (postReadinessStatusError) throw new Error("post_readiness_status_request_failed");
  } catch {
    writeReconciliationDiagnostic({ backend, workspaceId, mode, previousAttempt, latest, httpStatus, startedAt: restartStartedAt });
    throw new Error(`due_${mode}_reconciliation_not_completed`);
  } finally {
    importDiagnosticContext = previousDiagnosticContext;
    importDiagnosticState = previousDiagnosticState;
  }
  return latest;
}

async function readUsage(testPage, workspaceId, query = {}, timeoutMs = 0) {
  const params = new URLSearchParams({ range: "all", group: "session", limit: "1000", timezone: "UTC", ...query });
  const response = await testPage.request.get(`/api/v1/workspaces/${workspaceId}/stats/token-usage?${params}`, {
    ...(timeoutMs > 0 ? { timeout: timeoutMs } : {}),
  });
  if (!response.ok) throw new Error("Scale fixture could not read canonical usage");
  const report = await response.json();
  Object.defineProperty(report, "qaHttpStatus", { value: response.status(), enumerable: false });
  return report;
}

async function stableUsage(testPage, workspaceId, expect, query = {}) {
  let latest;
  await expect.poll(async () => {
    latest = await readUsage(testPage, workspaceId, query);
    return latest.projection_pending === false;
  }, {
    timeout: 120_000,
    intervals: [25, 50, 100, 250, 500, 1000],
    message: "Wait for the retained usage publication",
  }).toBe(true);
  return latest;
}

function amount(report, key) {
  const value = report?.totals?.amounts_decimal?.[key];
  if (value === null || value === undefined) return null;
  const parsed = Number(value);
  return Number.isSafeInteger(parsed) ? parsed : null;
}

async function capturePartialCostUi({ testPage, workspaceId, totalTokens, costSubcents, expect, stage }) {
  const screenshotPaths = stage === "pre_repeat"
    ? {
      summary: process.env.SESSION_COST_PRE_REPEAT_SUMMARY_SCREENSHOT_FILE,
      desktop: process.env.SESSION_COST_PRE_REPEAT_TOTAL_ROW_SCREENSHOT_FILE,
      mobile: process.env.SESSION_COST_PRE_REPEAT_MOBILE_TOTALS_SCREENSHOT_FILE,
    }
    : {
      summary: process.env.SESSION_COST_SCREENSHOT_FILE,
      desktop: process.env.SESSION_COST_TOTAL_ROW_SCREENSHOT_FILE,
      mobile: process.env.SESSION_COST_MOBILE_TOTALS_SCREENSHOT_FILE,
    };
  if (!Number.isSafeInteger(totalTokens) || !Number.isSafeInteger(costSubcents) || costSubcents <= 0) {
    throw new Error("Scale UI requires a positive partial cost aggregate");
  }
  await testPage.setViewportSize({ width: 1280, height: 720 });
  await testPage.goto(`/stats/token-usage?workspaceId=${workspaceId}&range=all`, { waitUntil: "domcontentloaded" });
  const summary = testPage.getByTestId("token-usage-summary");
  const visibleTotal = new Intl.NumberFormat("en-US").format(totalTokens);
  const visibleCost = new Intl.NumberFormat("en-US", {
    style: "currency",
    currency: "USD",
    minimumFractionDigits: 2,
    maximumFractionDigits: 4,
  }).format(costSubcents / 10_000);
  await expect(summary).toBeVisible({ timeout: 60_000 });
  await expect(summary).toContainText(visibleTotal, { timeout: 60_000 });
  await expect(summary).toContainText(visibleCost);
  await expect(summary).toContainText("Mixed cost basis · Partial");
  await expect(summary).toContainText("Effective cost / 1M tokens: Unavailable");
  const totalRow = testPage.getByTestId("token-usage-total-row");
  await expect(totalRow).toContainText(visibleCost);
  await expect(totalRow).toContainText("Mixed cost basis · Partial");
  for (const [locator, screenshotPath] of [[summary, screenshotPaths.summary], [totalRow, screenshotPaths.desktop]]) {
    if (!screenshotPath) continue;
    ensurePrivateDirectory(path.dirname(screenshotPath));
    await locator.screenshot({ path: screenshotPath });
    fs.chmodSync(screenshotPath, 0o600);
  }
  await testPage.setViewportSize({ width: 390, height: 844 });
  const mobileTotals = testPage.getByTestId("token-usage-mobile-totals");
  await expect(mobileTotals).toBeVisible();
  await expect(mobileTotals).toContainText(visibleCost);
  await expect(mobileTotals).toContainText("Mixed cost basis · Partial");
  await expect(summary).toContainText("Effective cost / 1M tokens: Unavailable");
  if (screenshotPaths.mobile) {
    ensurePrivateDirectory(path.dirname(screenshotPaths.mobile));
    await mobileTotals.screenshot({ path: screenshotPaths.mobile });
    fs.chmodSync(screenshotPaths.mobile, 0o600);
  }
  const diagnosticPath = process.env.SESSION_COST_PARTIAL_UI_DIAGNOSTIC_FILE;
  if (diagnosticPath) {
    const diagnostic = {
      schema_version: 1,
      stage,
      total_tokens: totalTokens,
      cost_subcents: costSubcents,
      cost_currency: "USD",
      cost_basis: "mixed",
      cost_coverage: "partial",
      effective_rate: "unavailable",
      summary_visible: true,
      desktop_total_visible: true,
      mobile_total_visible: true,
    };
    ensurePrivateDirectory(path.dirname(diagnosticPath));
    fs.writeFileSync(diagnosticPath, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(diagnosticPath, 0o600);
  }
  await testPage.setViewportSize({ width: 1280, height: 720 });
}

async function assertUnknownCostUiState(testPage, backend, workspaceId, expect, stage) {
  const uiPage = await testPage.context().newPage();
  const summary = uiPage.getByTestId("token-usage-summary");
  let assertionStage = "navigation";
  let usageApiStatus = null;
  const captureUiState = async () => {
    let routeState = "other";
    try {
      const pathname = new URL(uiPage.url()).pathname;
      if (pathname === "/stats/token-usage") routeState = "token_usage";
      else if (pathname === "/stats") routeState = "stats_overview";
    } catch {
      routeState = "unavailable";
    }
    const summaryVisible = await summary.isVisible().catch(() => false);
    const costValues = summaryVisible
      ? await summary.getByTestId("token-usage-card-value").allTextContents().catch(() => [])
      : [];
    const costText = costValues[0]?.trim();
    const costValueState =
      costText === "Unavailable"
        ? "unavailable"
        : costText === "$0.00"
          ? "zero"
          : costText
            ? "other"
            : "absent";
    const unknownBasisVisible = summaryVisible
      ? await summary.getByText("Cost unavailable", { exact: true }).isVisible().catch(() => false)
      : false;
    const diagnostic = {
      schema_version: 1,
      stage,
      assertion_stage: assertionStage,
      route_state: routeState,
      usage_api_status: usageApiStatus,
      summary_visible: summaryVisible,
      cost_value_state: costValueState,
      unknown_basis_visible: unknownBasisVisible,
    };
    const diagnosticPath = process.env.SESSION_COST_UI_DIAGNOSTIC_FILE;
    if (diagnosticPath) {
      ensurePrivateDirectory(path.dirname(diagnosticPath));
      fs.writeFileSync(diagnosticPath, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
      fs.chmodSync(diagnosticPath, 0o600);
    }
    return diagnostic;
  };
  try {
    const url = new URL("/stats/token-usage", backend.frontendUrl);
    url.searchParams.set("workspaceId", workspaceId);
    url.searchParams.set("range", "all");
    const usageResponsePromise = uiPage.waitForResponse((response) => {
      if (response.request().method() !== "GET") return false;
      const requestUrl = new URL(response.url());
      return (
        requestUrl.pathname.endsWith("/stats/token-usage") &&
        requestUrl.searchParams.get("group") === "model"
      );
    }, { timeout: 30_000 });
    await uiPage.goto(url.toString(), { waitUntil: "domcontentloaded" });
    assertionStage = "usage_api_response";
    usageApiStatus = (await usageResponsePromise).status();
    expect(usageApiStatus).toBe(200);
    assertionStage = "summary_visible";
    await expect(summary).toBeVisible({ timeout: 30_000 });
    assertionStage = "unavailable_cost_value";
    await expect(summary.getByTestId("token-usage-card-value").first()).toHaveText("Unavailable", {
      timeout: 30_000,
    });
    assertionStage = "unknown_basis_label";
    await expect(summary).toContainText("Cost unavailable");
    const screenshotPath = process.env.SESSION_COST_UNKNOWN_COST_SCREENSHOT_FILE;
    if (screenshotPath) {
      ensurePrivateDirectory(path.dirname(screenshotPath));
      await summary.screenshot({ path: screenshotPath });
      fs.chmodSync(screenshotPath, 0o600);
    }
    const diagnostic = await captureUiState();
    return {
      ...diagnostic,
      basis_state: "unknown",
      coverage_state: "missing",
    };
  } catch {
    await captureUiState();
    throw new Error(`Unknown-cost UI state was not preserved at ${assertionStage}`);
  } finally {
    await uiPage.close().catch(() => {});
  }
}

function assertTokenTotals(report, oracle, expect, stage) {
  const fields = [
    ["input_tokens", "input_tokens"],
    ["output_tokens", "output_tokens"],
    ["cache_read_tokens", "cache_read_tokens"],
    ["cache_write_tokens", "cache_write_tokens"],
    ["reasoning_tokens", "reasoning_tokens"],
    ["total_tokens", "total_tokens"],
  ];
  const comparison = {
    stage,
    actual: Object.fromEntries(fields.map(([field, key]) => [key, amount(report, field)])),
    oracle: Object.fromEntries(fields.map(([, key]) => [key, oracle[key]])),
    actual_cost_subcents: report?.totals?.amounts_decimal?.cost_subcents ?? null,
    oracle_cost_usd: oracle.cost_usd,
    actual_cost_coverage: report?.totals?.cost_coverage ?? "unknown",
    actual_cost_basis: report?.totals?.cost_basis ?? "unknown",
  };
  const tmpDir = process.env.SESSION_COST_TMPDIR;
  if (tmpDir) {
    const diagnosticPath = path.join(tmpDir, `token-total-${stage}.json`);
    fs.writeFileSync(diagnosticPath, `${JSON.stringify(comparison)}\n`, { mode: 0o600 });
    fs.chmodSync(diagnosticPath, 0o600);
  }
  expect(amount(report, "input_tokens")).toBe(oracle.input_tokens);
  expect(amount(report, "output_tokens")).toBe(oracle.output_tokens);
  expect(amount(report, "cache_read_tokens")).toBe(oracle.cache_read_tokens);
  expect(amount(report, "cache_write_tokens")).toBe(oracle.cache_write_tokens);
  expect(amount(report, "reasoning_tokens")).toBe(oracle.reasoning_tokens);
  expect(amount(report, "total_tokens")).toBe(oracle.total_tokens);
  const actualCostSubcents = amount(report, "cost_subcents");
  const oracleCostSubcents = Math.round(oracle.cost_usd * 10_000);
  if (oracleCostSubcents > 0) {
    expect(actualCostSubcents).not.toBeNull();
    expect(actualCostSubcents).toBeGreaterThan(0);
    expect(["complete", "partial"]).toContain(report?.totals?.cost_coverage);
    expect(Math.abs(actualCostSubcents - oracleCostSubcents)).toBeLessThanOrEqual(1);
  } else {
    expect(actualCostSubcents).toBeNull();
    expect(report?.totals?.cost_coverage).toBe("missing");
    expect(report?.totals?.cost_basis).toBe("unknown");
  }
}

function canonicalTokenSummary(report) {
  const hasProjection = report?.totals !== undefined;
  const projectedCostSubcents = hasProjection ? amount(report, "cost_subcents") : null;
  const tokenAmount = (key) =>
    hasProjection
      ? amount(report, key)
      : Number.isSafeInteger(report?.[key])
        ? report[key]
        : null;
  return {
    input_tokens: tokenAmount("input_tokens"),
    output_tokens: tokenAmount("output_tokens"),
    cache_read_tokens: tokenAmount("cache_read_tokens"),
    cache_write_tokens: tokenAmount("cache_write_tokens"),
    reasoning_tokens: tokenAmount("reasoning_tokens"),
    total_tokens: tokenAmount("total_tokens"),
    cost_subcents: projectedCostSubcents,
    cost_usd: hasProjection
      ? projectedCostSubcents === null
        ? null
        : projectedCostSubcents / 10_000
      : Number.isFinite(report?.cost_usd)
        ? report.cost_usd
        : null,
    cost_basis: hasProjection ? report?.totals?.cost_basis ?? "unknown" : "unknown",
    cost_coverage: hasProjection ? report?.totals?.cost_coverage ?? "unknown" : "unknown",
    estimated: hasProjection ? report?.totals?.estimated ?? false : false,
    partial: hasProjection ? report?.totals?.partial ?? false : false,
  };
}

function assertNoPublishedTokenTotals(report, baseline, expect, stage) {
  const summary = canonicalTokenSummary(report);
  for (const field of [
    "input_tokens",
    "output_tokens",
    "cache_read_tokens",
    "cache_write_tokens",
    "reasoning_tokens",
    "total_tokens",
  ]) {
    expect(summary[field]).toBe(0);
  }
  expect(summary).toEqual(baseline);
  return summary;
}

async function waitForStagedOwnership({
  apiClient,
  backend,
  page,
  workspaceId,
  codexHome,
  expectedTargetCount,
  baselineUsage,
  expect,
  timeoutMs = 180_000,
}) {
  const startedAt = Date.now();
  const deadline = startedAt + timeoutMs;
  let latestStatus;
  while (Date.now() <= deadline) {
    latestStatus = await status(apiClient, workspaceId);
    if (["completed", "failed", "cancelled", "disabled"].includes(latestStatus.status)) {
      recordImportProgress(importDiagnosticContext, latestStatus, { force: true, failureClass: "terminal_import_failure" });
      writeStagedImportFailureDiagnostic({
        backend,
        workspaceId,
        codexHome,
        statusState: latestStatus,
        stage: "scale_cancel_staged_wait",
        startedAt,
      });
      throw new Error(
        `Scale import reached terminal import state ${safeEnum(latestStatus.status, importStatusValues) || "other"} before staged cancellation`,
      );
    }
    const ownership = safeOwnershipReceiptSnapshot(backend, workspaceId);
    const staging = ownership.staging ?? {};
    const hasPendingUnpublishedGeneration =
      staging.generation_count > 0 &&
      staging.claim_count > 0 &&
      staging.claim_chunk_count > 0 &&
      staging.manifest_page_count > 0 &&
      staging.manifest_item_count > 0 &&
      staging.receipt_count === 0 &&
      staging.published_count === 0 &&
      ownership.published_count === 0 &&
      ownership.receipt_state === "absent" &&
      ownership.seal_status === "not_sealed";
    if (latestStatus.status === "running" && hasPendingUnpublishedGeneration) {
      expect(latestStatus.sessions_found).toBe(expectedTargetCount);
      expect(latestStatus.sessions_imported).toBe(0);
      const visibleUsage = await readUsage(page, workspaceId);
      const visibleUsageSummary = assertNoPublishedTokenTotals(
        visibleUsage,
        baselineUsage,
        expect,
        "scale-cancel-in-flight",
      );
      return {
        elapsed_ms: Date.now() - startedAt,
        status: safeProgressSnapshot(latestStatus),
        ownership,
        visible_usage_summary: visibleUsageSummary,
        projection_pending: visibleUsage.projection_pending === true,
      };
    }
    await new Promise((resolve) => setTimeout(resolve, 500));
  }
  writeStagedImportFailureDiagnostic({
    backend,
    workspaceId,
    codexHome,
    statusState: latestStatus,
    stage: "scale_cancel_staged_wait",
    startedAt,
  });
  throw new Error(`Scale import did not stage claims and manifest within ${timeoutMs} ms`);
}

function writeCancellationTeardownTrace(result, samples) {
  const file = process.env.SESSION_COST_CANCELLATION_TRACE_FILE;
  if (!file) return;
  try {
    ensurePrivateDirectory(path.dirname(file));
    fs.writeFileSync(file, `${JSON.stringify({
      schema_version: 1,
      stage: "scale_cancel_teardown",
      result,
      samples,
    }, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
  } catch {
    // Teardown evidence must not change the import result.
  }
}

async function waitForCancellationTeardown({
  apiClient,
  backend,
  page,
  workspaceId,
  codexHome,
  tmpDir,
  baselineUsage,
  expectedTargetCount,
  expect,
  timeoutMs = 10_000,
}) {
  const startedAt = Date.now();
  const deadline = startedAt + timeoutMs;
  const samples = [];
  let latestStatus;
  let latestOwnership;
  let latestUsage;
  let latestUsageSummary;
  let latestReaderCount = 0;
  let maxVisibleTokens = 0;
  let maxPublishedCount = 0;
  let maxPublishedScopeGeneration = 0;
  let maxDaysDone = 0;

  while (Date.now() <= deadline) {
    try {
      latestStatus = await status(apiClient, workspaceId, { timeoutMs: 2_000 });
    } catch {
      writeCancellationTeardownTrace("status_request_failed", samples);
      writeStagedImportFailureDiagnostic({
        backend,
        workspaceId,
        codexHome,
        statusState: latestStatus,
        stage: "scale_cancel_teardown",
        startedAt,
      });
      throw new Error("Cancelled import status became unavailable during teardown");
    }

    latestOwnership = safeOwnershipReceiptSnapshot(backend, workspaceId);
    try {
      latestUsage = await readUsage(page, workspaceId, {}, 2_000);
    } catch {
      writeCancellationTeardownTrace("usage_request_failed", samples);
      writeStagedImportFailureDiagnostic({
        backend,
        workspaceId,
        codexHome,
        statusState: latestStatus,
        stage: "scale_cancel_teardown",
        startedAt,
      });
      throw new Error("Cancelled import usage became unavailable during teardown");
    }
    latestUsageSummary = canonicalTokenSummary(latestUsage);
    latestReaderCount = sourceReaderPids(backend.pid(), codexHome, tmpDir).length;
    const elapsedMs = Math.max(0, Date.now() - startedAt);
    const sample = {
      captured_at: new Date().toISOString(),
      elapsed_ms: elapsedMs,
      status: safeEnum(latestStatus.status, importStatusValues) || "other",
      http_status: safeCounter(latestStatus.httpStatus),
      days_done: safeCounter(latestStatus.days_done),
      days_total: safeCounter(latestStatus.days_total),
      sessions_found: safeCounter(latestStatus.sessions_found),
      sessions_imported: safeCounter(latestStatus.sessions_imported),
      last_error_present: Boolean(latestStatus.last_error),
      reader_process_count: latestReaderCount,
      staging_generation_count: latestOwnership.staging?.generation_count ?? 0,
      staged_claim_count: latestOwnership.staging?.claim_count ?? 0,
      staged_claim_chunk_count: latestOwnership.staging?.claim_chunk_count ?? 0,
      staged_manifest_page_count: latestOwnership.staging?.manifest_page_count ?? 0,
      staged_manifest_item_count: latestOwnership.staging?.manifest_item_count ?? 0,
      receipt_count: latestOwnership.receipt_count,
      receipt_state: latestOwnership.receipt_state,
      seal_status: latestOwnership.seal_status,
      published_count: latestOwnership.published_count,
      published_scope_generation: latestOwnership.published_scope_generation,
      visible_total_tokens: latestUsageSummary.total_tokens,
      projection_pending: latestUsage.projection_pending === true,
    };
    samples.push(sample);
    writeCancellationTeardownTrace("pending", samples);

    expect(latestStatus.status).toBe("cancelled");
    expect(latestStatus.httpStatus).toBe(200);
    expect(latestStatus.sessions_found).toBe(expectedTargetCount);
    expect(latestStatus.sessions_imported).toBe(0);
    expect(latestStatus.days_done).toBe(0);
    expect(Boolean(latestStatus.last_error)).toBe(false);
    expect(latestOwnership.available).toBe(true);
    expect(latestOwnership.published_count).toBe(0);
    expect(latestOwnership.published_scope_generation).toBe(0);
    expect(latestOwnership.receipt_count).toBe(0);
    expect(latestOwnership.receipt_state).toBe("absent");
    expect(latestOwnership.staging?.receipt_count ?? 0).toBe(0);
    expect(latestOwnership.staging?.published_count ?? 0).toBe(0);
    latestUsageSummary = assertNoPublishedTokenTotals(
      latestUsage,
      baselineUsage,
      expect,
      "scale-cancelled-teardown",
    );

    maxVisibleTokens = Math.max(maxVisibleTokens, latestUsageSummary.total_tokens);
    maxPublishedCount = Math.max(maxPublishedCount, latestOwnership.published_count);
    maxPublishedScopeGeneration = Math.max(maxPublishedScopeGeneration, latestOwnership.published_scope_generation);
    maxDaysDone = Math.max(maxDaysDone, safeCounter(latestStatus.days_done));

    if (latestOwnership.staging.generation_count === 0 && latestReaderCount === 0) {
      writeCancellationTeardownTrace("completed", samples);
      return {
        elapsed_ms: elapsedMs,
        sample_count: samples.length,
        max_visible_total_tokens: maxVisibleTokens,
        max_published_count: maxPublishedCount,
        max_published_scope_generation: maxPublishedScopeGeneration,
        max_days_done: maxDaysDone,
        status: latestStatus,
        ownership: latestOwnership,
        reader_count: latestReaderCount,
        usage: latestUsage,
        visible_usage_summary: latestUsageSummary,
      };
    }

    if (Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 250));
  }

  writeCancellationTeardownTrace("timeout", samples);
  writeStagedImportFailureDiagnostic({
    backend,
    workspaceId,
    codexHome,
    statusState: latestStatus,
    stage: "scale_cancel_teardown",
    startedAt,
  });
  throw new Error(`Cancelled import teardown exceeded ${timeoutMs} ms`);
}

function assertOracleAssignmentStable(actual, expected, stage) {
  const aggregateFields = [
    "input_tokens",
    "output_tokens",
    "cache_read_tokens",
    "cache_write_tokens",
    "reasoning_tokens",
    "total_tokens",
    "cost_usd",
  ];
  if (aggregateFields.some((field) => actual[field] !== expected[field])) {
    throw new Error(`Offline Tokscale aggregate changed across a repeat (${stage})`);
  }
  if (actual.sessionTotalsByTranscript.size !== expected.sessionTotalsByTranscript.size) {
    throw new Error(`Offline Tokscale source assignment changed across a repeat (${stage})`);
  }
  for (const [transcriptId, totals] of expected.sessionTotalsByTranscript) {
    const current = actual.sessionTotalsByTranscript.get(transcriptId);
    if (!current || Object.keys(totals).some((field) => current[field] !== totals[field])) {
      throw new Error(`Offline Tokscale source assignment changed across a repeat (${stage})`);
    }
  }
}

const tokenCategoryFields = [
  "input_tokens",
  "output_tokens",
  "cache_read_tokens",
  "cache_write_tokens",
  "reasoning_tokens",
  "total_tokens",
];

function emptySessionTotals() {
  return Object.fromEntries(tokenCategoryFields.map((field) => [field, 0]));
}

function exactMetric(row, field) {
  const value = row?.amounts_decimal && Object.prototype.hasOwnProperty.call(row.amounts_decimal, field)
    ? row.amounts_decimal[field]
    : Object.prototype.hasOwnProperty.call(row ?? {}, field)
      ? row[field]
      : 0;
  if (value === null || value === undefined) return null;
  const parsed = Number(value);
  return Number.isSafeInteger(parsed) ? parsed : null;
}

function assertPerSessionTotals(report, oracle, rows, hostSessionIds, stage) {
  if (!Array.isArray(report.rows) || report.has_more || hostSessionIds.length !== rows.length) {
    throw new Error(`Per-session usage page was incomplete (${stage})`);
  }
  const hostSessionByTranscript = new Map(rows.map((row, index) => [row.transcriptId, hostSessionIds[index]]));
  const expectedByHostSession = new Map();
  for (const row of rows) {
    const expected = oracle.sessionTotalsByTranscript.get(row.transcriptId) ?? emptySessionTotals();
    expected.total_tokens = tokenCategoryFields.slice(0, -1).reduce((total, field) => total + expected[field], 0);
    expectedByHostSession.set(hostSessionByTranscript.get(row.transcriptId), expected);
  }
  const actualByHostSession = new Map();
  for (const row of report.rows) {
    const hostSessionId = row.session_id;
    if (typeof hostSessionId !== "string" || !expectedByHostSession.has(hostSessionId)) {
      throw new Error(`Per-session usage included an unselected source (${stage})`);
    }
    const actual = actualByHostSession.get(hostSessionId) ?? emptySessionTotals();
    for (const field of tokenCategoryFields) {
      const value = exactMetric(row, field);
      if (value === null) throw new Error(`Per-session usage amount was not exact (${stage})`);
      actual[field] += value;
    }
    actualByHostSession.set(hostSessionId, actual);
  }
  for (const [hostSessionId, expected] of expectedByHostSession) {
    const actual = actualByHostSession.get(hostSessionId) ?? emptySessionTotals();
    if (tokenCategoryFields.some((field) => actual[field] !== expected[field])) {
      throw new Error(`Per-session Tokscale assignment mismatch (${stage})`);
    }
  }
  return {
    selected_sessions: rows.length,
    oracle_sessions_with_usage: oracle.sessionTotalsByTranscript.size,
    api_sessions_with_usage: actualByHostSession.size,
    exact_assignments: true,
  };
}

function assertReplaySiblingZeroAmounts(report, oracle, replayRows, targetRows, hostSessionIds, expect, stage) {
  if (!Array.isArray(report.rows) || report.has_more || hostSessionIds.length !== targetRows.length) {
    throw new Error(`Replay sibling usage page was incomplete (${stage})`);
  }
  const hostSessionByTranscript = new Map(targetRows.map((row, index) => [row.transcriptId, hostSessionIds[index]]));
  const siblings = replayRows.filter((row) => row.groupIndex >= 0);
  let zeroAmountSiblings = 0;
  let zeroOutputRows = 0;
  for (const sibling of siblings) {
    const expected = oracle.sessionTotalsByTranscript.get(sibling.transcriptId) ?? emptySessionTotals();
    const expectedTotal = tokenCategoryFields.slice(0, -1).reduce((total, field) => total + expected[field], 0);
    if (expectedTotal !== 0) continue;
    zeroAmountSiblings += 1;
    const hostSessionId = hostSessionByTranscript.get(sibling.transcriptId);
    if (!hostSessionId) throw new Error(`Replay sibling session was not mapped (${stage})`);
    const rowsForSession = report.rows.filter((row) => row.session_id === hostSessionId);
    const actual = rowsForSession.reduce((total, row) =>
      total + tokenCategoryFields.slice(0, -1).reduce((rowTotal, field) => {
        const value = exactMetric(row, field);
        if (value === null) throw new Error(`Replay sibling amount was not exact (${stage})`);
        return rowTotal + value;
      }, 0), 0);
    expect(actual).toBe(0);
    zeroOutputRows += rowsForSession.length;
  }
  expect(siblings.length).toBe(6);
  expect(zeroAmountSiblings).toBe(3);
  expect(zeroOutputRows).toBe(0);
  return {
    sibling_source_count: siblings.length,
    zero_amount_sibling_count: zeroAmountSiblings,
    zero_output_row_count: zeroOutputRows,
    zero_amount_assignments_verified: true,
  };
}

function exactCostSubcents(row) {
  const value = row?.amounts_decimal && Object.prototype.hasOwnProperty.call(row.amounts_decimal, "cost_subcents")
    ? row.amounts_decimal.cost_subcents
    : Object.prototype.hasOwnProperty.call(row ?? {}, "cost_subcents")
      ? row.cost_subcents
      : null;
  if (value === null || value === undefined) return null;
  const parsed = Number(value);
  return Number.isSafeInteger(parsed) ? parsed : null;
}

function assertPricedReplaySources(report, oracle, replayRows, targetRows, hostSessionIds, expect, stage) {
  if (!Array.isArray(report.rows) || report.has_more || hostSessionIds.length !== targetRows.length) {
    throw new Error(`Priced replay usage page was incomplete (${stage})`);
  }
  const hostSessionByTranscript = new Map(targetRows.map((row, index) => [row.transcriptId, hostSessionIds[index]]));
  let expectedPricedSources = 0;
  let verifiedPricedSources = 0;
  let expectedCostSubcents = 0;
  let publishedCostSubcents = 0;
  for (const replay of replayRows) {
    const expected = oracle.sessionTotalsByTranscript.get(replay.transcriptId);
    if (!expected || expected.cost_usd <= 0) continue;
    const hostSessionId = hostSessionByTranscript.get(replay.transcriptId);
    if (!hostSessionId) throw new Error(`Priced replay session was not mapped (${stage})`);
    expectedPricedSources += 1;
    const expectedSubcents = Math.round(expected.cost_usd * 10_000);
    const rowsForSession = report.rows.filter((row) => row.session_id === hostSessionId);
    const knownCosts = rowsForSession.map(exactCostSubcents).filter((value) => value !== null);
    if (knownCosts.length === 0) throw new Error(`Priced replay source has no API cost (${stage})`);
    const actualSubcents = knownCosts.reduce((total, value) => total + value, 0);
    if (!rowsForSession.some((row) => ["complete", "partial"].includes(row.cost_coverage))) {
      throw new Error(`Priced replay source has missing API cost coverage (${stage})`);
    }
    expect(Math.abs(actualSubcents - expectedSubcents)).toBeLessThanOrEqual(1);
    if (actualSubcents > 0) verifiedPricedSources += 1;
    expectedCostSubcents += expectedSubcents;
    publishedCostSubcents += actualSubcents;
  }
  expect(expectedPricedSources).toBeGreaterThan(0);
  expect(verifiedPricedSources).toBeGreaterThan(0);
  return {
    expected_priced_sources: expectedPricedSources,
    verified_priced_sources: verifiedPricedSources,
    expected_cost_subcents: expectedCostSubcents,
    published_cost_subcents: publishedCostSubcents,
    per_source_rounding_tolerance_subcents: 1,
  };
}

function assertOneRoundCostAggregation(report, oracle, roundingSource, targetRows, hostSessionIds, expect, stage) {
  const expected = oracle.sessionTotalsByTranscript.get(roundingSource.transcriptId);
  if (!expected || expected.cost_usd <= 0) throw new Error(`Synthetic rounding source was not priced (${stage})`);
  const hostSessionId = targetRows
    .map((row, index) => row.transcriptId === roundingSource.transcriptId ? hostSessionIds[index] : undefined)
    .find(Boolean);
  if (!hostSessionId) throw new Error(`Synthetic rounding source was not mapped (${stage})`);
  const rowsForSession = report.rows.filter((row) => row.session_id === hostSessionId);
  const knownCosts = rowsForSession.map(exactCostSubcents).filter((value) => value !== null);
  if (knownCosts.length === 0) throw new Error(`Synthetic rounding source has no API cost (${stage})`);
  const publishedSubcents = knownCosts.reduce((total, value) => total + value, 0);
  const oracleSubcents = Math.round(expected.cost_usd * 10_000);
  const perMessageSubcents = expected.cost_usd * 10_000 / expected.message_count;
  const perMessageRoundedSum = expected.message_count * Math.round(perMessageSubcents);
  expect(expected.message_count).toBe(400);
  expect(expected.input_tokens).toBe(400);
  expect(perMessageSubcents).toBeLessThan(1);
  expect(perMessageRoundedSum).toBe(0);
  expect(oracleSubcents).toBeGreaterThan(0);
  expect(publishedSubcents).toBe(oracleSubcents);
  expect(rowsForSession.some((row) => row.cost_coverage === "complete")).toBe(true);
  return {
    message_count: expected.message_count,
    input_tokens: expected.input_tokens,
    per_message_subcents: Number(perMessageSubcents.toFixed(6)),
    separately_rounded_subcents: perMessageRoundedSum,
    once_rounded_oracle_subcents: oracleSubcents,
    published_subcents: publishedSubcents,
  };
}

function collectScaleParityDiagnostics({ status, report, oracle, replayRows, targetRows, hostSessionIds, roundingSource }) {
  const tokenFields = [
    "input_tokens",
    "output_tokens",
    "cache_read_tokens",
    "cache_write_tokens",
    "reasoning_tokens",
    "total_tokens",
  ];
  const observedTokens = Object.fromEntries(tokenFields.map((field) => [field, amount(report, field)]));
  const expectedTokens = Object.fromEntries(tokenFields.map((field) => [field, oracle[field]]));
  const tokenMismatchFields = tokenFields.filter((field) => observedTokens[field] !== expectedTokens[field]);
  const expectedCostSubcents = Math.round(oracle.cost_usd * 10_000);
  const observedCostSubcents = amount(report, "cost_subcents");
  const costCoverage = report?.totals?.cost_coverage ?? "unknown";
  const costBasis = report?.totals?.cost_basis ?? "unknown";
  const costCurrencyValues = new Set(["USD", "EUR", "GBP", "JPY", "CAD", "AUD", "CHF", "NZD", "CNY", "INR", "KRW"]);
  const costCurrencyBucket = (value) => {
    if (typeof value !== "string" || value.trim() === "") return "missing";
    const normalized = value.trim().toUpperCase();
    return costCurrencyValues.has(normalized) ? normalized : "other";
  };
  const countSafeEnums = (rows, field, allowed) => {
    const counts = {};
    for (const row of rows) {
      const value = safeEnum(row?.[field], allowed) || "unknown";
      counts[value] = (counts[value] ?? 0) + 1;
    }
    return counts;
  };
  const apiRows = Array.isArray(report?.rows) ? report.rows : [];
  const costRowsByCurrency = {};
  const costRowsByCurrencyWithAmount = {};
  const costRowsByCurrencyWithoutAmount = {};
  let costAmountPresentRows = 0;
  let costAmountMissingRows = 0;
  let explicitZeroCostRows = 0;
  let positiveCostRows = 0;
  let totalPresentCostSubcents = 0;
  let rowsWithEffectiveRate = 0;
  for (const row of apiRows) {
    const currency = costCurrencyBucket(row?.currency);
    costRowsByCurrency[currency] = (costRowsByCurrency[currency] ?? 0) + 1;
    const rowCost = exactCostSubcents(row);
    if (rowCost === null) {
      costAmountMissingRows += 1;
      costRowsByCurrencyWithoutAmount[currency] = (costRowsByCurrencyWithoutAmount[currency] ?? 0) + 1;
    } else {
      costAmountPresentRows += 1;
      totalPresentCostSubcents += rowCost;
      costRowsByCurrencyWithAmount[currency] = (costRowsByCurrencyWithAmount[currency] ?? 0) + 1;
      if (rowCost === 0) explicitZeroCostRows += 1;
      if (rowCost > 0) positiveCostRows += 1;
    }
    if (Number.isFinite(row?.effective_cost_per_million)) rowsWithEffectiveRate += 1;
  }
  let oraclePricedSessionCount = 0;
  let oraclePositiveCostSubcents = 0;
  for (const session of oracle.sessionTotalsByTranscript.values()) {
    if (session.cost_usd > 0) {
      oraclePricedSessionCount += 1;
      oraclePositiveCostSubcents += Math.round(session.cost_usd * 10_000);
    }
  }
  const costRows = {
    api_row_count: apiRows.length,
    amount_present_rows: costAmountPresentRows,
    amount_missing_rows: costAmountMissingRows,
    explicit_zero_amount_rows: explicitZeroCostRows,
    positive_amount_rows: positiveCostRows,
    present_amount_subcents: totalPresentCostSubcents,
    effective_rate_present_rows: rowsWithEffectiveRate,
    currency_counts: costRowsByCurrency,
    amount_present_currency_counts: costRowsByCurrencyWithAmount,
    amount_missing_currency_counts: costRowsByCurrencyWithoutAmount,
    coverage_counts: countSafeEnums(apiRows, "cost_coverage", new Set(["missing", "complete", "partial", "unknown"])),
    basis_counts: countSafeEnums(apiRows, "cost_basis", new Set(["unknown", "estimated", "reported", "mixed"])),
    totals_currency: costCurrencyBucket(report?.totals?.currency),
    totals_amount_subcents: observedCostSubcents,
    totals_coverage: safeEnum(costCoverage, new Set(["missing", "complete", "partial", "unknown"])) || "unknown",
    totals_basis: safeEnum(costBasis, new Set(["unknown", "estimated", "reported", "mixed"])) || "unknown",
    oracle_priced_session_count: oraclePricedSessionCount,
    oracle_positive_cost_subcents: oraclePositiveCostSubcents,
    cost_source_available_in_api: apiRows.some((row) => Object.hasOwn(row ?? {}, "cost_source")),
  };
  const costMatches = expectedCostSubcents > 0
    ? observedCostSubcents !== null && observedCostSubcents > 0 &&
      ["complete", "partial"].includes(costCoverage) &&
      Math.abs(observedCostSubcents - expectedCostSubcents) <= 1
    : observedCostSubcents === null && costCoverage === "missing" && costBasis === "unknown";

  const hostSessionByTranscript = new Map(
    targetRows.map((row, index) => [row.transcriptId, hostSessionIds[index]]),
  );
  const expectedByHostSession = new Map();
  let unmappedSelectedSources = 0;
  for (const row of targetRows) {
    const hostSessionId = hostSessionByTranscript.get(row.transcriptId);
    if (!hostSessionId) {
      unmappedSelectedSources += 1;
      continue;
    }
    const expected = { ...(oracle.sessionTotalsByTranscript.get(row.transcriptId) ?? emptySessionTotals()) };
    expected.total_tokens = tokenCategoryFields.slice(0, -1).reduce((total, field) => total + expected[field], 0);
    expectedByHostSession.set(hostSessionId, expected);
  }
  const actualByHostSession = new Map();
  let unmappedApiRows = 0;
  let invalidApiAmounts = 0;
  for (const row of Array.isArray(report?.rows) ? report.rows : []) {
    const hostSessionId = row?.session_id;
    if (typeof hostSessionId !== "string" || !expectedByHostSession.has(hostSessionId)) {
      unmappedApiRows += 1;
      continue;
    }
    const actual = actualByHostSession.get(hostSessionId) ?? emptySessionTotals();
    for (const field of tokenCategoryFields) {
      const value = exactMetric(row, field);
      if (value === null) {
        invalidApiAmounts += 1;
      } else {
        actual[field] += value;
      }
    }
    actualByHostSession.set(hostSessionId, actual);
  }
  let mismatchedSources = 0;
  for (const [hostSessionId, expected] of expectedByHostSession) {
    const actual = actualByHostSession.get(hostSessionId) ?? emptySessionTotals();
    if (tokenCategoryFields.some((field) => actual[field] !== expected[field])) mismatchedSources += 1;
  }
  const perSessionMatches = Array.isArray(report?.rows) && report.has_more === false &&
    hostSessionIds.length === targetRows.length && unmappedSelectedSources === 0 &&
    unmappedApiRows === 0 && invalidApiAmounts === 0 && mismatchedSources === 0;

  const siblings = replayRows.filter((row) => row.groupIndex >= 0);
  let zeroAmountSiblings = 0;
  let nonzeroReplaySiblings = 0;
  let replayApiRows = 0;
  let unmappedReplaySiblings = 0;
  for (const sibling of siblings) {
    const expected = oracle.sessionTotalsByTranscript.get(sibling.transcriptId) ?? emptySessionTotals();
    const expectedTotal = tokenCategoryFields.slice(0, -1).reduce((total, field) => total + expected[field], 0);
    if (expectedTotal !== 0) continue;
    zeroAmountSiblings += 1;
    const hostSessionId = hostSessionByTranscript.get(sibling.transcriptId);
    if (!hostSessionId) {
      unmappedReplaySiblings += 1;
      continue;
    }
    const rowsForSession = (Array.isArray(report?.rows) ? report.rows : []).filter((row) => row?.session_id === hostSessionId);
    replayApiRows += rowsForSession.length;
    const actual = rowsForSession.reduce((total, row) => {
      const rowTotal = tokenCategoryFields.slice(0, -1).reduce((sum, field) => {
        const value = exactMetric(row, field);
        return value === null ? sum : sum + value;
      }, 0);
      return total + rowTotal;
    }, 0);
    if (actual !== 0 || rowsForSession.some((row) => tokenCategoryFields.some((field) => exactMetric(row, field) === null))) {
      nonzeroReplaySiblings += 1;
    }
  }
  const replayMatches = siblings.length === 6 && zeroAmountSiblings === 3 && replayApiRows === 0 &&
    unmappedReplaySiblings === 0 && nonzeroReplaySiblings === 0;

  let expectedPricedSources = 0;
  let coveredPricedSources = 0;
  let missingPricedAmounts = 0;
  let uncoveredPricedSources = 0;
  let pricedDeltaFailures = 0;
  let expectedPricedSubcents = 0;
  let publishedPricedSubcents = 0;
  for (const replay of replayRows) {
    const expected = oracle.sessionTotalsByTranscript.get(replay.transcriptId);
    if (!expected || expected.cost_usd <= 0) continue;
    expectedPricedSources += 1;
    const hostSessionId = hostSessionByTranscript.get(replay.transcriptId);
    const rowsForSession = hostSessionId
      ? (Array.isArray(report?.rows) ? report.rows : []).filter((row) => row?.session_id === hostSessionId)
      : [];
    if (!hostSessionId) {
      missingPricedAmounts += 1;
      continue;
    }
    const knownCosts = rowsForSession.map(exactCostSubcents).filter((value) => value !== null);
    if (knownCosts.length === 0) {
      missingPricedAmounts += 1;
      continue;
    }
    if (!rowsForSession.some((row) => ["complete", "partial"].includes(row?.cost_coverage))) {
      uncoveredPricedSources += 1;
    } else {
      coveredPricedSources += 1;
    }
    const expectedSubcents = Math.round(expected.cost_usd * 10_000);
    const actualSubcents = knownCosts.reduce((total, value) => total + value, 0);
    expectedPricedSubcents += expectedSubcents;
    publishedPricedSubcents += actualSubcents;
    if (Math.abs(actualSubcents - expectedSubcents) > 1) pricedDeltaFailures += 1;
  }
  const pricedReplayMatches = expectedPricedSources > 0 && missingPricedAmounts === 0 &&
    uncoveredPricedSources === 0 && pricedDeltaFailures === 0 && publishedPricedSubcents > 0;

  const expectedRoundingSource = oracle.sessionTotalsByTranscript.get(roundingSource.transcriptId);
  const roundingHostSessionId = hostSessionByTranscript.get(roundingSource.transcriptId);
  const roundingRows = roundingHostSessionId && Array.isArray(report?.rows)
    ? report.rows.filter((row) => row?.session_id === roundingHostSessionId)
    : [];
  const roundingKnownCosts = roundingRows.map(exactCostSubcents).filter((value) => value !== null);
  const roundingPublishedSubcents = roundingKnownCosts.reduce((total, value) => total + value, 0);
  const roundingOracleSubcents = expectedRoundingSource ? Math.round(expectedRoundingSource.cost_usd * 10_000) : 0;
  const roundingPerMessageSubcents = expectedRoundingSource
    ? expectedRoundingSource.cost_usd * 10_000 / expectedRoundingSource.message_count
    : null;
  const roundingSeparateSum = expectedRoundingSource
    ? expectedRoundingSource.message_count * Math.round(roundingPerMessageSubcents)
    : null;
  const roundingCoverageComplete = roundingRows.some((row) => row?.cost_coverage === "complete");
  const roundingMatches = Boolean(expectedRoundingSource) && expectedRoundingSource.message_count === 400 &&
    expectedRoundingSource.input_tokens === 400 && roundingPerMessageSubcents < 1 &&
    roundingSeparateSum === 0 && roundingOracleSubcents > 0 && roundingKnownCosts.length > 0 &&
    roundingPublishedSubcents === roundingOracleSubcents && roundingCoverageComplete;

  const expectedCounts = {
    sessions_found: targetRows.length,
    sessions_imported: targetRows.length - 1,
    sessions_missing: 0,
    sessions_skipped: 0,
    sessions_unverified: 1,
  };
  const actualCounts = Object.fromEntries(Object.keys(expectedCounts).map((field) => [field, safeCounter(status?.[field])]));
  const countMismatchFields = Object.keys(expectedCounts).filter((field) => actualCounts[field] !== expectedCounts[field]);
  return {
    schema_version: 1,
    stage: "scale_restart_resume",
    api: {
      http_status: safeCounter(report?.qaHttpStatus),
      projection_pending: report?.projection_pending === true,
      rows: Array.isArray(report?.rows) ? report.rows.length : 0,
      has_more: report?.has_more === true,
    },
    import_counts: {
      expected: expectedCounts,
      observed: actualCounts,
      mismatch_fields: countMismatchFields,
    },
    token_totals: {
      expected: expectedTokens,
      observed: observedTokens,
      mismatch_fields: tokenMismatchFields,
      matched: tokenMismatchFields.length === 0,
    },
    cost: {
      expected_subcents: expectedCostSubcents,
      observed_subcents: observedCostSubcents,
      coverage: safeEnum(costCoverage, new Set(["missing", "complete", "partial", "unknown"])) || "unknown",
      basis: safeEnum(costBasis, new Set(["unknown", "estimated", "reported", "mixed"])) || "unknown",
      matched: costMatches,
    },
    cost_rows: costRows,
    per_session: {
      selected_sessions: targetRows.length,
      expected_usage_sessions: oracle.sessionTotalsByTranscript.size,
      observed_usage_sessions: actualByHostSession.size,
      unmapped_selected_sources: unmappedSelectedSources,
      unmapped_api_rows: unmappedApiRows,
      invalid_amounts: invalidApiAmounts,
      mismatched_sources: mismatchedSources,
      matched: perSessionMatches,
    },
    replay_siblings: {
      sibling_sources: siblings.length,
      expected_zero_amount_sources: zeroAmountSiblings,
      unmapped_sources: unmappedReplaySiblings,
      nonzero_or_invalid_sources: nonzeroReplaySiblings,
      output_rows: replayApiRows,
      matched: replayMatches,
    },
    priced_replay: {
      expected_sources: expectedPricedSources,
      covered_sources: coveredPricedSources,
      missing_amounts: missingPricedAmounts,
      uncovered_sources: uncoveredPricedSources,
      delta_failures: pricedDeltaFailures,
      expected_subcents: expectedPricedSubcents,
      observed_subcents: publishedPricedSubcents,
      matched: pricedReplayMatches,
    },
    one_round_cost: {
      message_count: safeCounter(expectedRoundingSource?.message_count),
      input_tokens: safeCounter(expectedRoundingSource?.input_tokens),
      per_message_subcents: Number.isFinite(roundingPerMessageSubcents) ? Number(roundingPerMessageSubcents.toFixed(6)) : null,
      individually_rounded_subcents: roundingSeparateSum,
      oracle_subcents: roundingOracleSubcents,
      observed_subcents: roundingPublishedSubcents,
      complete_coverage: roundingCoverageComplete,
      matched: roundingMatches,
    },
  };
}

async function createMappedWorkspace({ apiClient, backend, seedData, rows, label, progress }) {
  const fixture = await createWorkspaceFixture(apiClient, backend, seedData, label, progress);
  const sessionIds = await createMappedSessions(apiClient, backend, fixture, rows, progress);
  return { ...fixture, sessionIds };
}

function syntheticLifecycleTranscriptId(index) {
  return `00000000-0000-7000-8000-${index.toString(16).padStart(12, "0")}`;
}

function writeSyntheticLifecycleSources(codexHome) {
  const sessionRoot = path.join(codexHome, "sessions", "lifecycle-diagnostic");
  ensurePrivateDirectory(sessionRoot);
  const expectedClaims = 104_877;
  const rows = [];
  for (let sourceIndex = 0; sourceIndex < 324; sourceIndex += 1) {
    const transcriptId = syntheticLifecycleTranscriptId(sourceIndex + 1);
    const claimCount = sourceIndex === 323 ? 225 : 324;
    const start = Date.UTC(2026, 11, 1 + (sourceIndex % 7), 10, 0, 0);
    const firstAt = new Date(start).toISOString();
    const sourceTime = firstAt.slice(0, 19).replaceAll(":", "-");
    const file = path.join(sessionRoot, `rollout-${sourceTime}-${transcriptId}.jsonl`);
    const records = [{
      timestamp: firstAt,
      type: "session_meta",
      payload: { id: transcriptId, model_provider: "openai" },
    }];
    let cumulativeTokens = 0;
    for (let claimIndex = 0; claimIndex < claimCount; claimIndex += 1) {
      const timestamp = new Date(start + claimIndex * 1_000).toISOString();
      const turnId = `turn-${claimIndex}`;
      cumulativeTokens += 1;
      records.push(
        { timestamp, type: "event_msg", payload: { type: "task_started", turn_id: turnId } },
        { timestamp, type: "turn_context", payload: { turn_id: turnId, model: "gpt-4o" } },
        {
          timestamp: new Date(start + claimIndex * 1_000 + 5).toISOString(),
          type: "event_msg",
          payload: {
            type: "token_count",
            info: {
              total_token_usage: {
                input_tokens: cumulativeTokens,
                cached_input_tokens: 0,
                output_tokens: 0,
                reasoning_output_tokens: 0,
                total_tokens: cumulativeTokens,
              },
              last_token_usage: {
                input_tokens: 1,
                cached_input_tokens: 0,
                output_tokens: 0,
                reasoning_output_tokens: 0,
                total_tokens: 1,
              },
            },
          },
        },
      );
    }
    fs.writeFileSync(file, `${records.map((record) => JSON.stringify(record)).join("\n")}\n`, { flag: "wx", mode: 0o400 });
    fs.chmodSync(file, 0o400);
    rows.push({ file, transcriptId, expectedClaimCount: claimCount });
  }

  const malformedId = syntheticLifecycleTranscriptId(325);
  const malformedAt = new Date(Date.UTC(2026, 11, 8, 10, 0, 0)).toISOString();
  const malformedTime = malformedAt.slice(0, 19).replaceAll(":", "-");
  const malformedFile = path.join(sessionRoot, `rollout-${malformedTime}-${malformedId}.jsonl`);
  fs.writeFileSync(malformedFile, `${JSON.stringify({
    timestamp: malformedAt,
    type: "session_meta",
    payload: { id: malformedId, model_provider: "openai" },
  })}\n{malformed-json\n`, { flag: "wx", mode: 0o400 });
  fs.chmodSync(malformedFile, 0o400);
  rows.push({ file: malformedFile, transcriptId: malformedId, expectedClaimCount: 0, malformed: true });
  return { rows, expected_claim_count: expectedClaims, source_count: rows.length, malformed_source_count: 1 };
}

async function readReadyUsageTargetPage({ apiClient, workspaceId, snapshotId, cursor, expect, deadline }) {
  let requestCount = 0;
  let preparingResponseCount = 0;
  let page;
  const readPage = async () => {
    requestCount += 1;
    const response = await apiClient.rawRequest("POST", usageFixtureActionPath(), {
      workspaceId,
      body: { operation: "targets", snapshot_id: snapshotId, cursor },
    });
    if (response.status !== 200) throw new Error("Scale fixture could not read eligible target bindings");
    page = await response.json();
    if (page.Preparing) preparingResponseCount += 1;
    return page;
  };
  await readPage();
  if (page.Preparing) {
    await expect.poll(async () => {
      await readPage();
      return page.Preparing === false;
    }, {
      timeout: Math.max(1, deadline - Date.now()),
      intervals: [50, 100, 250, 500, 1000],
      message: "Wait for usage target snapshot preparation",
    }).toBe(true);
  }
  expect(page.Preparing).toBe(false);
  return { page, requestCount, preparingResponseCount };
}

async function assertEligibleTargetMap({ apiClient, workspaceId, expectedIds, expect, replayPlacement }) {
  const expected = new Set(expectedIds);
  const discovered = new Set();
  const replayPositions = new Map();
  let snapshotId = "";
  let cursor = "";
  let targetOrdinal = 0;
  let eligibleOrdinal = 0;
  let ineligibleTargetCount = 0;
  let pageCount = 0;
  let requestCount = 0;
  let preparingResponseCount = 0;
  const boundaryCrossingCounts = { host_50: 0, manifest_100: 0, reader_128: 0 };
  const startedAt = Date.now();
  const deadline = startedAt + targetPreparationTimeoutMs;
  for (let pageIndex = 0; pageIndex < 20; pageIndex += 1) {
    const read = await readReadyUsageTargetPage({ apiClient, workspaceId, snapshotId, cursor, expect, deadline });
    const page = read.page;
    pageCount += 1;
    requestCount += read.requestCount;
    preparingResponseCount += read.preparingResponseCount;
    for (const target of page.Targets ?? []) {
      const hostPosition = targetOrdinal;
      targetOrdinal += 1;
      if (target.SourceScopeStatus === "eligible" && target.ExternalSessionID) {
        expect(expected.has(target.ExternalSessionID)).toBe(true);
        if (discovered.has(target.ExternalSessionID)) {
          throw new Error("Scale fixture target map contains duplicate eligible source IDs");
        }
        discovered.add(target.ExternalSessionID);
        if (replayPlacement?.positions.has(target.ExternalSessionID)) {
          replayPositions.set(target.ExternalSessionID, { hostPosition, eligiblePosition: eligibleOrdinal });
        }
        eligibleOrdinal += 1;
      } else {
        ineligibleTargetCount += 1;
      }
    }
    if (!page.HasMore) {
      expect(discovered.size).toBe(expected.size);
      if (replayPlacement) {
        for (const [transcriptId, expectedPosition] of replayPlacement.positions) {
          if (replayPositions.get(transcriptId)?.eligiblePosition !== expectedPosition) {
            throw new Error("Scale fixture synthetic replay targets did not retain their page positions");
          }
        }
        for (const group of replayPlacement.groups) {
          const positions = group.transcriptIds.map((transcriptId) => replayPositions.get(transcriptId));
          const positionKey = group.boundary === 128 ? "eligiblePosition" : "hostPosition";
          const orderedPositions = positions.map((position) => position?.[positionKey]);
          if (
            orderedPositions.some((position) => position === undefined) ||
            Math.floor(orderedPositions[0] / group.boundary) === Math.floor(orderedPositions[1] / group.boundary)
          ) {
            throw new Error("Scale fixture synthetic replay siblings did not cross the intended boundary");
          }
          if (group.boundary === 50) boundaryCrossingCounts.host_50 += 1;
          if (group.boundary === 100) boundaryCrossingCounts.manifest_100 += 1;
          if (group.boundary === 128) boundaryCrossingCounts.reader_128 += 1;
        }
      }
      return {
        status: "ready",
        page_count: pageCount,
        fixture_page_size: usageFixtureTargetPageSize,
        fixture_page_count: pageCount,
        host_usage_target_page_size: hostUsageTargetPageSize,
        host_usage_target_page_count: Math.ceil(targetOrdinal / hostUsageTargetPageSize),
        target_count: targetOrdinal,
        eligible_target_count: eligibleOrdinal,
        ineligible_target_count: ineligibleTargetCount,
        request_count: requestCount,
        preparing_response_count: preparingResponseCount,
        preparation_wait_ms: Math.max(0, Date.now() - startedAt),
        replay_boundary_crossing_pairs: boundaryCrossingCounts,
      };
    }
    expect(page.NextCursor).not.toBe("");
    snapshotId = page.SnapshotID;
    cursor = page.NextCursor;
  }
  throw new Error("Scale fixture target snapshot did not terminate");
}

function placeSyntheticReplayRows(targetRows, replayRows) {
  const replayIds = new Set(replayRows.map((row) => row.transcriptId));
  const replayByPosition = new Map(replayRows.map((row) => [row.targetPosition, row]));
  const ordinaryRows = targetRows.filter((row) => !replayIds.has(row.transcriptId));
  if (replayIds.size !== replayRows.length || replayRows.some((row) => !targetRows.some((target) => target.transcriptId === row.transcriptId))) {
    throw new Error("Scale fixture is missing a synthetic replay source");
  }
  const ordered = [];
  let ordinaryIndex = 0;
  const total = ordinaryRows.length + replayRows.length;
  for (let position = 0; position < total; position += 1) {
    const replay = replayByPosition.get(position);
    if (replay) ordered.push(targetRows.find((row) => row.transcriptId === replay.transcriptId));
    else ordered.push(ordinaryRows[ordinaryIndex++]);
  }
  if (ordinaryIndex !== ordinaryRows.length || replayByPosition.size !== replayRows.length) {
    throw new Error("Scale fixture could not place synthetic replay siblings across target boundaries");
  }
  return {
    rows: ordered,
    placement: {
      positions: new Map(replayRows.map((row) => [row.transcriptId, row.targetPosition])),
      groups: syntheticReplayGroups.map((group, index) => ({
        transcriptIds: group.childIds,
        boundary: [50, 100, 128][index],
      })),
    },
  };
}

function ensureRolloutSet(rows, minBytes, requireLarge = true) {
  const bytes = rows.reduce((total, row) => total + row.bytes, 0);
  const large = rows.filter((row) => row.bytes > 16 * 1024 * 1024);
  if (rows.length < 1 || bytes < minBytes || (requireLarge && large.length < 1)) {
    throw new Error("Scale fixture does not meet the minimum private corpus size");
  }
  return { bytes, largeFileCount: large.length, largestFileBytes: Math.max(...rows.map((row) => row.bytes)) };
}

export async function runHistoricalImportControlDiagnostic({ testPage, apiClient, seedData, backend, expect }) {
  const qaHome = process.env.SESSION_COST_QA_HOME;
  const packagePath = process.env.SESSION_COST_PACKAGE_PATH;
  const tokScaleBin = process.env.TOKSCALE_BIN;
  const privateHome = process.env.SESSION_COST_PRIVATE_HOME;
  const configDir = process.env.SESSION_COST_CONFIG_DIR;
  const cacheDir = process.env.SESSION_COST_CACHE_DIR;
  const tmpDir = process.env.SESSION_COST_TMPDIR;
  const diagnosticPath = process.env.SESSION_COST_DIAGNOSTIC_RESULT_FILE;
  if (!qaHome || !packagePath || !tokScaleBin || !privateHome || !configDir || !cacheDir || !tmpDir || !diagnosticPath) {
    throw new Error("Control diagnostic requires the guarded private QA_HOME environment");
  }
  for (const directory of [privateHome, configDir, cacheDir, tmpDir]) ensurePrivateDirectory(directory);
  scalePreparationStartedAt = Date.now();
  recordScaleGate("scale_start", "started");
  recordScalePreparation("source_inventory", "started");
  const controlCodexHome = path.join(qaHome, "control", ".codex");
  const controlSourceRows = await inventory(controlCodexHome);
  const controlQuality = await inspectJsonlRecords(controlSourceRows);
  const controlRows = controlSourceRows.filter((row) => !controlQuality.invalidSessionIds.has(row.transcriptId));
  expect(controlRows.length).toBe(8);
  ensureRolloutSet(controlRows, 1, false);
  recordScalePreparation("source_inventory", "completed", {
    control_files: controlRows.length,
    control_bytes: controlRows.reduce((total, row) => total + row.bytes, 0),
    invalid_sources: controlQuality.invalidSessionIds.size,
    malformed_records: controlQuality.malformedJsonlRecords,
    oversized_records: controlQuality.oversizedJsonlRecords,
  });
  const controlIds = controlRows.map((row) => row.transcriptId);
  const controlOracle = runMeasuredTokscale("oracle_control", {
    tokScaleBin,
    homeRoot: path.dirname(controlCodexHome),
    codexHome: controlCodexHome,
    home: privateHome,
    configDir,
    cacheDir,
    targetIds: controlIds,
    requireEveryTarget: false,
  });
  const environment = privateRuntimeEnvironment({ home: privateHome, codexHome: controlCodexHome, configDir, cacheDir, tmpDir });
  await backend.restart(environment);
  await installSessionCostPackage(testPage, packagePath, expect);
  const fixturePlugin = await import(pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/plugin-fixture.ts")).href);
  await fixturePlugin.installFixturePlugin(testPage);
  await configure(apiClient, false, expect);
  const control = await createMappedWorkspace({ apiClient, backend, seedData, rows: controlRows, label: "control" });
  await assertEligibleTargetMap({ apiClient, workspaceId: control.workspace.id, expectedIds: controlIds, expect });
  expect(sourceReaderPids(backend.pid(), controlCodexHome, tmpDir).length).toBe(0);
  const monitor = await startTranscriptAccessMonitor(path.join(controlCodexHome, "sessions"));
  let preImportAccess;
  try {
    await configure(apiClient, true, expect);
    const preImportStatus = await status(apiClient, control.workspace.id);
    expect(preImportStatus.status).toBe("not_started");
    await assertEligibleTargetMap({ apiClient, workspaceId: control.workspace.id, expectedIds: controlIds, expect });
  } finally {
    preImportAccess = await monitor.stop();
  }
  expect(preImportAccess.access_events).toBe(0);
  expect(preImportAccess.overflow_events).toBe(0);
  beginImportDiagnostic("control_import", backend, control.workspace.id, controlCodexHome);
  const controlStart = await action(apiClient, "historical-import-start", control.workspace.id);
  recordImportProgress(importDiagnosticContext, controlStart, { force: true });
  expect(controlStart.httpStatus).toBe(202);
  expect(controlStart.status).toMatch(/^(queued|running|preparing)$/);
  let diagnosticResult;
  let diagnosticFailureStage = "status_wait";
  let controlUsage;
  try {
    const requestedTimeout = Number(process.env.SESSION_COST_CONTROL_DIAGNOSTIC_TIMEOUT_MS) || 60_000;
    const completed = await waitStatus(apiClient, control.workspace.id, "completed", Math.min(requestedTimeout, 60_000));
    diagnosticFailureStage = "import_count_assertions";
    expect(completed.sessions_found).toBe(controlRows.length);
    expect(completed.sessions_imported).toBe(controlRows.length);
    diagnosticFailureStage = "usage_read";
    controlUsage = await stableUsage(testPage, control.workspace.id, expect);
    diagnosticFailureStage = "unknown_cost_ui";
    const unknownCostUiState = await assertUnknownCostUiState(
      testPage,
      backend,
      control.workspace.id,
      expect,
      "control diagnostic",
    );
    diagnosticFailureStage = "token_and_price_parity";
    assertTokenTotals(controlUsage, controlOracle, expect, "control diagnostic");
    diagnosticFailureStage = "per_source_parity";
    const assignments = assertPerSessionTotals(controlUsage, controlOracle, controlRows, control.sessionIds, "control diagnostic");
    let dailyReconciliation = null;
    if (process.env.SESSION_COST_CONTROL_RECONCILIATION_DIAGNOSTIC === "1") {
      diagnosticFailureStage = "control_daily_reconciliation";
      const requestedTimeout = Number(process.env.SESSION_COST_RECONCILIATION_DIAGNOSTIC_TIMEOUT_MS);
      const dailyStatus = await runDueReconciliation({
        backend,
        apiClient,
        workspaceId: control.workspace.id,
        mode: "daily",
        environment,
        expect,
        timeoutMs: Number.isSafeInteger(requestedTimeout) && requestedTimeout > 0
          ? Math.min(requestedTimeout, 60_000)
          : 30_000,
      });
      dailyReconciliation = {
        http_status: safeCounter(dailyStatus.httpStatus),
        status: safeEnum(dailyStatus.reconciliation?.status, reconciliationStatusValues) || "other",
        next_daily_state: reconciliationTimeState(dailyStatus.reconciliation?.next_daily_at),
      };
    }
    diagnosticResult = {
      diagnostic_status: "completed",
      diagnostic_failure_stage: "none",
      status_http_code: 200,
      source_count: controlRows.length,
      pre_import_source_access_events: preImportAccess.access_events,
      oracle: canonicalTokenSummary(controlOracle),
      usage: canonicalTokenSummary(controlUsage),
      unknown_cost_ui_state: unknownCostUiState,
      daily_reconciliation: dailyReconciliation,
      per_session: assignments,
    };
  } catch (error) {
    const rechecks = await recheckAfterStatusFailure(apiClient, backend, control.workspace.id, 10);
    diagnosticResult = {
      diagnostic_status: diagnosticFailureStage === "status_wait" ? classifyWaitFailure(error) : "assertion_failure",
      diagnostic_failure_stage: diagnosticFailureStage,
      initial_http_status: safeHttpStatus(error),
      source_count: controlRows.length,
      pre_import_source_access_events: preImportAccess.access_events,
      oracle_cost_usd: controlOracle.cost_usd,
      actual_cost_subcents: controlUsage ? amount(controlUsage, "cost_subcents") : null,
      actual_cost_coverage: controlUsage?.totals?.cost_coverage ?? "unknown",
      actual_cost_basis: controlUsage?.totals?.cost_basis ?? "unknown",
      status_recheck_count: rechecks.length,
      last_recheck: rechecks.at(-1),
    };
  } finally {
    endImportDiagnostic(control.workspace.id);
  }
  fs.mkdirSync(path.dirname(diagnosticPath), { recursive: true, mode: 0o700 });
  fs.writeFileSync(diagnosticPath, `${JSON.stringify(diagnosticResult, null, 2)}\n`, { mode: 0o600 });
  fs.chmodSync(diagnosticPath, 0o600);
  if (diagnosticResult.diagnostic_status !== "completed") {
    throw new Error(`control_diagnostic_failed_at_${diagnosticResult.diagnostic_failure_stage}`);
  }
  return diagnosticResult;
}

export async function runHistoricalImportScale({ testPage, apiClient, seedData, backend, expect, testInfo }) {
  verifyOwnershipStageDiagnosticsParser();
  verifyPendingSealRecoverySummary();
  const qaHome = process.env.SESSION_COST_QA_HOME;
  const packagePath = process.env.SESSION_COST_PACKAGE_PATH;
  const tokScaleBin = process.env.TOKSCALE_BIN;
  const readerBinary = process.env.SESSION_COST_READER_BIN;
  const privateHome = process.env.SESSION_COST_PRIVATE_HOME;
  const configDir = process.env.SESSION_COST_CONFIG_DIR;
  const cacheDir = process.env.SESSION_COST_CACHE_DIR;
  const tmpDir = process.env.SESSION_COST_TMPDIR;
  const minimumBytes = 1024 * 1024 * 1024;
  if (!qaHome || !packagePath || !tokScaleBin || !readerBinary || !privateHome || !configDir || !cacheDir || !tmpDir) {
    throw new Error("Scale verification requires the guarded private QA_HOME environment");
  }
  for (const directory of [privateHome, configDir, cacheDir, tmpDir]) ensurePrivateDirectory(directory);
  scalePreparationStartedAt = Date.now();
  recordScalePreparation("source_inventory", "started");

  const mainCodexHome = path.join(qaHome, ".codex");
  const controlCodexHome = path.join(qaHome, "control", ".codex");
  const roundingReplay = writeSyntheticPriceRoundingSource(mainCodexHome);
  const replayRows = [...writeSyntheticReplaySources(mainCodexHome), roundingReplay];
  const mainRows = await inventory(mainCodexHome);
  const controlSourceRows = await inventory(controlCodexHome);
  recordScalePreparation("source_inventory", "completed", {
    main_files: mainRows.length,
    main_bytes: mainRows.reduce((total, row) => total + row.bytes, 0),
    control_files: controlSourceRows.length,
    control_bytes: controlSourceRows.reduce((total, row) => total + row.bytes, 0),
  });
  recordScalePreparation("jsonl_quality_scan", "started");
  const mainQuality = await inspectJsonlRecords(mainRows);
  const controlQuality = await inspectJsonlRecords(controlSourceRows);
  recordScalePreparation("jsonl_quality_scan", "completed", {
    invalid_sources: mainQuality.invalidSessionIds.size + controlQuality.invalidSessionIds.size,
    malformed_records: mainQuality.malformedJsonlRecords + controlQuality.malformedJsonlRecords,
    oversized_records: mainQuality.oversizedJsonlRecords + controlQuality.oversizedJsonlRecords,
  });
  const controlRows = controlSourceRows.filter((row) => !controlQuality.invalidSessionIds.has(row.transcriptId));
  const syntheticParentIds = new Set(syntheticReplayGroups.map((group) => group.parentId));
  if (mainRows.some((row) => syntheticParentIds.has(row.transcriptId))) {
    throw new Error("Scale fixture synthetic replay parent unexpectedly has a source file");
  }
  ensureRolloutSet(mainRows, minimumBytes);
  ensureRolloutSet(controlRows, 1, false);
  const replayIds = new Set(replayRows.map((row) => row.transcriptId));
  const referencedParents = new Set(mainRows.map((row) => row.forkParentId).filter(Boolean));
  const unrelatedCandidates = mainRows
    .filter((row) =>
      !replayIds.has(row.transcriptId) &&
      !mainQuality.invalidSessionIds.has(row.transcriptId) &&
      !row.forkParentId &&
      !referencedParents.has(row.transcriptId),
    )
    .sort((a, b) => a.firstAt.localeCompare(b.firstAt) || a.transcriptId.localeCompare(b.transcriptId));
  const unrelated = unrelatedCandidates[0];
  if (!unrelated) throw new Error("Scale fixture has no independent old rollout to exclude");
  const allTargetRows = mainRows.filter((row) => row.transcriptId !== unrelated.transcriptId);
  const invalidTargetRows = allTargetRows.filter((row) => mainQuality.invalidSessionIds.has(row.transcriptId));
  const unplacedTargetRows = allTargetRows.filter((row) => !mainQuality.invalidSessionIds.has(row.transcriptId));
  const replayLayout = placeSyntheticReplayRows(unplacedTargetRows, replayRows);
  const targetRows = replayLayout.rows;
  const replayPlacement = replayLayout.placement;
  const realTargetRows = targetRows.filter((row) => !replayIds.has(row.transcriptId));
  const realTargetSet = ensureRolloutSet(realTargetRows, minimumBytes);
  if (realTargetRows.length <= 128) throw new Error("Scale fixture does not contain enough real rollout targets");
  const targetSet = ensureRolloutSet(targetRows, minimumBytes);
  if (targetRows.length <= 128) throw new Error("Scale fixture does not cross the reader target boundary");
  const oversizedTarget = targetRows.some((row) => row.bytes > 16 * 1024 * 1024);
  if (!oversizedTarget) throw new Error("The copied large rollout is absent from the eligible target map");
  const malformedSource = allTargetRows.find((row) => mainQuality.malformedSessionIds.has(row.transcriptId));
  if (!malformedSource || mainQuality.malformedJsonlRecords === 0) {
    throw new Error("Scale fixture lacks a malformed copied source for the isolated safety check");
  }
  recordScalePreparation("malformed_reader_safety", "started");
  const malformedSafety = verifyMalformedSourceSafeFailure({
    readerBinary,
    row: malformedSource,
    codexHome: mainCodexHome,
    home: privateHome,
    configDir,
    cacheDir,
    tmpDir,
  });
  recordScalePreparation("malformed_reader_safety", "completed");
  const controlIds = controlRows.map((row) => row.transcriptId);
  const targetIds = targetRows.map((row) => row.transcriptId);

  const controlOracle = runMeasuredTokscale("oracle_control", {
    tokScaleBin, homeRoot: path.dirname(controlCodexHome), codexHome: controlCodexHome,
    home: privateHome, configDir, cacheDir, targetIds: controlIds, requireEveryTarget: false,
  });

  const environment = privateRuntimeEnvironment({ home: privateHome, codexHome: controlCodexHome, configDir, cacheDir, tmpDir });
  recordScalePreparation("host_restart", "started");
  await backend.restart(environment);
  recordScalePreparation("host_restart", "completed");
  recordScalePreparation("plugin_install", "started");
  await installSessionCostPackage(testPage, packagePath, expect);
  recordScalePreparation("plugin_install", "completed");
  recordScalePreparation("fixture_plugin_install", "started");
  const fixturePlugin = await import(pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/plugin-fixture.ts")).href);
  await fixturePlugin.installFixturePlugin(testPage);
  recordScalePreparation("fixture_plugin_install", "completed");
  await configure(apiClient, false, expect);

  recordScalePreparation("control_workspace_map", "started", { target_count: controlRows.length });
  const control = await createMappedWorkspace({ apiClient, backend, seedData, rows: controlRows, label: "control" });
  recordScalePreparation("control_workspace_map", "completed", { target_count: controlRows.length });
  recordScalePreparation("control_target_map", "started", { target_count: controlRows.length });
  const controlInitialTargetMap = await assertEligibleTargetMap({ apiClient, workspaceId: control.workspace.id, expectedIds: controlIds, expect });
  recordScalePreparation("control_target_map", "completed", targetMapPreparationMetrics(controlInitialTargetMap));
  const zeroPreImportReaders = sourceReaderPids(backend.pid(), controlCodexHome, tmpDir).length === 0;
  expect(zeroPreImportReaders).toBe(true);
  const controlTranscriptMonitor = await startTranscriptAccessMonitor(path.join(controlCodexHome, "sessions"));
  let controlPreImportAccess;
  let controlPreImportTargetMap;
  try {
    recordScalePreparation("control_preimport_gate", "started");
    await configure(apiClient, true, expect);
    const preImportStatus = await status(apiClient, control.workspace.id);
    expect(preImportStatus.status).toBe("not_started");
    controlPreImportTargetMap = await assertEligibleTargetMap({ apiClient, workspaceId: control.workspace.id, expectedIds: controlIds, expect });
  } finally {
    controlPreImportAccess = await controlTranscriptMonitor.stop();
  }
  expect(controlPreImportAccess.watched_files).toBe(controlRows.length);
  expect(controlPreImportAccess.access_events).toBe(0);
  expect(controlPreImportAccess.overflow_events).toBe(0);
  recordScalePreparation("control_preimport_gate", "completed", {
    source_open_events: controlPreImportAccess.open_events,
    source_access_events: controlPreImportAccess.access_events,
    ...targetMapPreparationMetrics(controlPreImportTargetMap),
  });

  const controlStartAt = performance.now();
  beginImportDiagnostic("control_import", backend, control.workspace.id, controlCodexHome);
  const controlStart = await action(apiClient, "historical-import-start", control.workspace.id);
  recordImportProgress(importDiagnosticContext, controlStart, { force: true });
  expect(controlStart.httpStatus).toBe(202);
  expect(controlStart.status).toMatch(/^(queued|running|preparing)$/);
  const requestedControlTimeout = Number(process.env.SESSION_COST_CONTROL_DIAGNOSTIC_TIMEOUT_MS);
  const controlTimeout = Number.isSafeInteger(requestedControlTimeout) && requestedControlTimeout > 0
    ? Math.min(requestedControlTimeout, 1_200_000)
    : 1_200_000;
  const controlComplete = await waitStatus(apiClient, control.workspace.id, "completed", controlTimeout);
  endImportDiagnostic(control.workspace.id);
  const controlImportMs = Math.round(performance.now() - controlStartAt);
  expect(controlComplete.sessions_found).toBe(controlRows.length);
  expect(controlComplete.sessions_imported).toBe(controlRows.length);
  expect(controlComplete.sessions_skipped).toBe(0);
  const controlUsage = await stableUsage(testPage, control.workspace.id, expect);
  assertTokenTotals(controlUsage, controlOracle, expect, "control");
  const controlUnknownCostUiState = await assertUnknownCostUiState(
    testPage,
    backend,
    control.workspace.id,
    expect,
    "scale control",
  );
  const controlPerSession = assertPerSessionTotals(controlUsage, controlOracle, controlRows, control.sessionIds, "control");
  const controlMetrics = readDatabaseMetrics(backend, control.workspace.id);
  const controlSessionsRoot = path.join(controlCodexHome, "sessions");
  const controlDailyMeasurement = await measureTranscriptAccess(controlSessionsRoot, () => runDueReconciliation({
    backend, apiClient, workspaceId: control.workspace.id, mode: "daily", environment, expect,
  }));
  const controlDaily = controlDailyMeasurement.result;
  assertNoTranscriptAccess(controlDailyMeasurement.summary, "control daily");
  const controlWeeklyMeasurement = await measureTranscriptAccess(controlSessionsRoot, () => runDueReconciliation({
    backend, apiClient, workspaceId: control.workspace.id, mode: "weekly", environment, expect,
  }));
  const controlWeekly = controlWeeklyMeasurement.result;
  assertNoTranscriptAccess(controlWeeklyMeasurement.summary, "control weekly");

  const scaleConfigDir = path.join(configDir, "scale-pricing");
  const scaleCacheDir = path.join(cacheDir, "scale-pricing");
  for (const directory of [scaleConfigDir, scaleCacheDir]) ensurePrivateDirectory(directory);
  const pricingFixture = writePrivateScalePricingFixture(scaleConfigDir);
  recordScalePreparation("scale_pricing_fixture", "completed", pricingFixture);
  const baselineOracle = runMeasuredTokscale("oracle_scale_baseline", {
    tokScaleBin, homeRoot: qaHome, codexHome: mainCodexHome,
    home: privateHome, configDir: scaleConfigDir, cacheDir: scaleCacheDir, targetIds, requireEveryTarget: false,
  });
  const repeatOracle = runMeasuredTokscale("oracle_scale_repeat", {
    tokScaleBin, homeRoot: qaHome, codexHome: mainCodexHome,
    home: privateHome, configDir: scaleConfigDir, cacheDir: scaleCacheDir, targetIds, requireEveryTarget: false,
  });
  assertOracleAssignmentStable(repeatOracle, baselineOracle, "scale pre-import");
  await configure(apiClient, false, expect);
  const scaleEnvironment = privateRuntimeEnvironment({
    home: privateHome,
    codexHome: mainCodexHome,
    configDir: scaleConfigDir,
    cacheDir: scaleCacheDir,
    tmpDir,
  });
  await backend.restart(scaleEnvironment);
  const scale = await createMappedWorkspace({ apiClient, backend, seedData, rows: targetRows, label: "scale" });
  recordScalePreparation("scale_target_map", "started", { target_count: targetRows.length });
  const scaleInitialTargetMap = await assertEligibleTargetMap({ apiClient, workspaceId: scale.workspace.id, expectedIds: targetIds, expect, replayPlacement });
  recordScalePreparation("scale_target_map", "completed", targetMapPreparationMetrics(scaleInitialTargetMap));

  const appendedSource = targetRows.find((row) => row.bytes === targetSet.largestFileBytes);
  if (!appendedSource || !appendedSource.transcriptId) throw new Error("The copied large rollout is not mapped to an eligible session");
  appendSyntheticUsageRecord(appendedSource.file, appendedSource.lastAt, 17, 3);
  const afterInitialAppendOracle = runTokscale({
    tokScaleBin, homeRoot: qaHome, codexHome: mainCodexHome,
    home: privateHome, configDir: scaleConfigDir, cacheDir: scaleCacheDir, targetIds, requireEveryTarget: false,
    diagnosticStage: "oracle_scale_after_first_append",
  });
  expect(afterInitialAppendOracle.total_tokens - baselineOracle.total_tokens).toBe(20);

  const preImportState = readPreImportState(backend, scale.workspace.id, control.workspace.id);
  const mainSessionsRoot = path.join(mainCodexHome, "sessions");
  const transcriptMonitor = await startTranscriptAccessMonitor(mainSessionsRoot);
  let preImportTranscriptAccess;
  let configureAccess;
  let statusAccess;
  let targetMapAccess;
  let scalePreImportTargetMap;
  try {
    recordScalePreparation("scale_preimport_gate", "started");
    const configMeasurement = await measureTranscriptAccess(mainSessionsRoot, () => configure(apiClient, true, expect));
    configureAccess = configMeasurement.summary;
    const statusMeasurement = await measureTranscriptAccess(mainSessionsRoot, () => status(apiClient, scale.workspace.id));
    const preImportStatus = statusMeasurement.result;
    statusAccess = statusMeasurement.summary;
    expect(preImportStatus.status).toBe("not_started");
    const targetMeasurement = await measureTranscriptAccess(mainSessionsRoot, () =>
      assertEligibleTargetMap({ apiClient, workspaceId: scale.workspace.id, expectedIds: targetIds, expect, replayPlacement }),
    );
    targetMapAccess = targetMeasurement.summary;
    scalePreImportTargetMap = targetMeasurement.result;
  } finally {
    preImportTranscriptAccess = await transcriptMonitor.stop();
  }
  const preImportDiagnostic = {
    total_access_events: preImportTranscriptAccess.access_events,
    configure_access_events: configureAccess.access_events,
    status_access_events: statusAccess.access_events,
    target_map_access_events: targetMapAccess.access_events,
    total_open_events: preImportTranscriptAccess.open_events,
    configure_open_events: configureAccess.open_events,
    status_open_events: statusAccess.open_events,
    target_map_open_events: targetMapAccess.open_events,
    state: preImportState,
  };
  const diagnosticPath = path.join(tmpDir, "pre-import-diagnostic.json");
  fs.writeFileSync(diagnosticPath, `${JSON.stringify(preImportDiagnostic)}\n`, { mode: 0o600 });
  fs.chmodSync(diagnosticPath, 0o600);
  expect(preImportTranscriptAccess.watched_files).toBe(mainRows.length);
  if (
    preImportTranscriptAccess.access_events !== 0 ||
    configureAccess.access_events !== 0 ||
    statusAccess.access_events !== 0 ||
    targetMapAccess.access_events !== 0
  ) {
    throw new Error(`Pre-import source reads observed (total=${preImportTranscriptAccess.access_events}, configure=${configureAccess.access_events}, status=${statusAccess.access_events}, targets=${targetMapAccess.access_events}, scale_checkpoint=${Number(preImportState.scale_checkpoint_present)}, scale_indexed=${Number(preImportState.scale_workspace_index_member)}, control_checkpoint=${Number(preImportState.control_checkpoint_present)}, control_daily_due=${Number(preImportState.control_daily_due)}, control_weekly_due=${Number(preImportState.control_weekly_due)}, collector_checkpoint=${Number(preImportState.collector_checkpoint_present)}, collector_initialized=${Number(preImportState.collector_checkpoint_initialized)}, index_workspaces=${preImportState.reconciliation_index_workspace_count})`);
  }
  expect(preImportTranscriptAccess.overflow_events).toBe(0);
  recordScalePreparation("scale_preimport_gate", "completed", {
    source_open_events: preImportTranscriptAccess.open_events,
    source_access_events: preImportTranscriptAccess.access_events,
    ...targetMapPreparationMetrics(scalePreImportTargetMap),
  });

  const scalePreImportUsage = await stableUsage(testPage, scale.workspace.id, expect);
  const scalePreImportUsageSummary = canonicalTokenSummary(scalePreImportUsage);
  assertNoPublishedTokenTotals(scalePreImportUsage, scalePreImportUsageSummary, expect, "scale-preimport");
  recordScalePreparation("scale_preimport_publication", "completed", {
    projection_pending: scalePreImportUsage.projection_pending === true,
    visible_total_tokens: scalePreImportUsageSummary.total_tokens,
  });

  if (process.env.SESSION_COST_SCALE_DIAGNOSTIC_ONLY === "true") {
    beginImportDiagnostic("scale_diagnostic_import", backend, scale.workspace.id, mainCodexHome);
    const diagnosticStartAt = performance.now();
    recordScalePreparation("scale_diagnostic_import", "started", { target_count: targetRows.length });
    try {
      const diagnosticStart = await action(apiClient, "historical-import-start", scale.workspace.id);
      recordImportProgress(importDiagnosticContext, diagnosticStart, { force: true });
      expect(diagnosticStart.httpStatus).toBe(202);
      expect(diagnosticStart.status).toMatch(/^(queued|running|preparing)$/);
      const diagnosticComplete = await waitStatus(apiClient, scale.workspace.id, ["completed", "incomplete"]);
      const diagnosticDurationMs = Math.round(performance.now() - diagnosticStartAt);
      expect(diagnosticComplete.sessions_found).toBe(targetRows.length);
      expect(diagnosticComplete.sessions_imported).toBe(targetRows.length - 1);
      expect(diagnosticComplete.sessions_unverified).toBe(1);
      expect(diagnosticComplete.sessions_missing).toBe(0);
      expect(diagnosticComplete.sessions_skipped).toBe(0);
      const diagnosticUsage = await stableUsage(testPage, scale.workspace.id, expect);
      assertTokenTotals(diagnosticUsage, afterInitialAppendOracle, expect, "scale-diagnostic");
      const diagnosticPerSession = assertPerSessionTotals(
        diagnosticUsage,
        afterInitialAppendOracle,
        targetRows,
        scale.sessionIds,
        "scale-diagnostic",
      );
      const diagnosticReplayZeroAmounts = assertReplaySiblingZeroAmounts(
        diagnosticUsage,
        afterInitialAppendOracle,
        replayRows,
        targetRows,
        scale.sessionIds,
        expect,
        "scale-diagnostic",
      );
      const diagnosticOwnership = safeOwnershipReceiptSnapshot(backend, scale.workspace.id);
      expect(diagnosticOwnership.available).toBe(true);
      expect(["sealed", "published"]).toContain(diagnosticOwnership.generation_state);
      expect(diagnosticOwnership.receipt_state).toBe("present");
      expect(diagnosticOwnership.seal_status).toBe("sealed");
      expect(diagnosticOwnership.source_count).toBe(targetRows.length - 1);
      expect(diagnosticOwnership.manifest_count).toBe(targetRows.length - 1);
      expect(diagnosticOwnership.receipt_count).toBeGreaterThan(0);
      expect(diagnosticOwnership.published_scope_generation).toBeGreaterThan(0);
      expect(diagnosticOwnership.staging.generation_count).toBe(0);
      const diagnosticReaderCount = sourceReaderPids(backend.pid(), mainCodexHome, tmpDir).length;
      expect(diagnosticReaderCount).toBe(0);
      const diagnostic = {
        schema_version: 1,
        stage: "scale_diagnostic_import",
        result: "completed",
        duration_ms: diagnosticDurationMs,
        status: safeEnum(diagnosticComplete.status, importStatusValues) || "other",
        days_done: safeCounter(diagnosticComplete.days_done),
        days_total: safeCounter(diagnosticComplete.days_total),
        sessions_found: safeCounter(diagnosticComplete.sessions_found),
        sessions_imported: safeCounter(diagnosticComplete.sessions_imported),
        sessions_unverified: safeCounter(diagnosticComplete.sessions_unverified),
        sessions_missing: safeCounter(diagnosticComplete.sessions_missing),
        sessions_skipped: safeCounter(diagnosticComplete.sessions_skipped),
        per_session_checks: diagnosticPerSession,
        ownership: diagnosticOwnership,
        reader_process_count: diagnosticReaderCount,
        usage_summary: canonicalTokenSummary(diagnosticUsage),
        ownership_rpc_log: readOwnershipRpcLogSummary(backend.logPath),
        installed_build: readInstalledBuildIdentity(),
        per_session_checks: diagnosticPerSession,
        replay_zero_amount_checks: diagnosticReplayZeroAmounts,
      };
      const diagnosticFile = process.env.SESSION_COST_SCALE_DIAGNOSTIC_FILE;
      if (diagnosticFile) {
        ensurePrivateDirectory(path.dirname(diagnosticFile));
        fs.writeFileSync(diagnosticFile, `${JSON.stringify(diagnostic, null, 2)}\n`, { mode: 0o600 });
        fs.chmodSync(diagnosticFile, 0o600);
      }
      recordScalePreparation("scale_diagnostic_import", "completed", {
        duration_ms: diagnosticDurationMs,
        target_count: targetRows.length,
        visible_total_tokens: diagnostic.usage_summary.total_tokens,
      });
      return;
    } catch (error) {
      recordScalePreparation("scale_diagnostic_import", "failed", {
        duration_ms: Math.round(performance.now() - diagnosticStartAt),
        target_count: targetRows.length,
      });
      throw error;
    } finally {
      endImportDiagnostic(scale.workspace.id);
    }
  }

  beginImportDiagnostic("scale_cancel", backend, scale.workspace.id, mainCodexHome);
  const cancelStart = await action(apiClient, "historical-import-start", scale.workspace.id);
  recordImportProgress(importDiagnosticContext, cancelStart, { force: true });
  expect(cancelStart.httpStatus).toBe(202);
  expect(cancelStart.status).toMatch(/^(queued|running|preparing)$/);
  const stagedWaitTimeoutMs = 180_000;
  recordScalePreparation("scale_cancel_staged_wait", "started", { timeout_ms: stagedWaitTimeoutMs });
  const cancelGate = await suspendReader(backend, apiClient, scale.workspace.id, mainCodexHome, expect);
  let firstReaderStatus;
  try {
    firstReaderStatus = await status(apiClient, scale.workspace.id);
    expect(firstReaderStatus.status).toBe("running");
    expect(firstReaderStatus.sessions_found).toBe(targetRows.length);
    expect(firstReaderStatus.sessions_imported).toBe(0);
    cancelGate.resume();
    const stagedProgress = await waitForStagedOwnership({
      apiClient,
      backend,
      page: testPage,
      workspaceId: scale.workspace.id,
      codexHome: mainCodexHome,
      expectedTargetCount: targetRows.length,
      baselineUsage: scalePreImportUsageSummary,
      expect,
      timeoutMs: stagedWaitTimeoutMs,
    });
    recordScalePreparation("scale_cancel_staged_wait", "completed", {
      elapsed_ms: stagedProgress.elapsed_ms,
      staged_generation_count: stagedProgress.ownership.staging.generation_count,
      staged_claim_count: stagedProgress.ownership.staging.claim_count,
      staged_claim_chunk_count: stagedProgress.ownership.staging.claim_chunk_count,
      staged_manifest_page_count: stagedProgress.ownership.staging.manifest_page_count,
      staged_manifest_item_count: stagedProgress.ownership.staging.manifest_item_count,
      receipt_count: stagedProgress.ownership.staging.receipt_count,
      published_count: stagedProgress.ownership.staging.published_count,
      projection_pending: stagedProgress.projection_pending,
      visible_total_tokens: stagedProgress.visible_usage_summary.total_tokens,
    });
    const cancelResponse = await action(apiClient, "historical-import-cancel", scale.workspace.id);
    expect(cancelResponse.status).toBe("cancelled");
  } finally {
    cancelGate.resume();
  }
  let cancelledState = await waitStatus(apiClient, scale.workspace.id, "cancelled");
  const teardownTimeoutMs = 10_000;
  recordScalePreparation("scale_cancel_teardown", "started", { timeout_ms: teardownTimeoutMs });
  let cancellationTeardown;
  try {
    cancellationTeardown = await waitForCancellationTeardown({
      apiClient,
      backend,
      page: testPage,
      workspaceId: scale.workspace.id,
      codexHome: mainCodexHome,
      tmpDir,
      baselineUsage: scalePreImportUsageSummary,
      expectedTargetCount: targetRows.length,
      expect,
      timeoutMs: teardownTimeoutMs,
    });
  } catch (error) {
    recordScalePreparation("scale_cancel_teardown", "failed", { timeout_ms: teardownTimeoutMs });
    throw error;
  }
  cancelledState = cancellationTeardown.status;
  const ownershipAfterCancel = cancellationTeardown.ownership;
  const readersAfterCancel = cancellationTeardown.reader_count;
  const usageAfterCancel = cancellationTeardown.usage;
  const usageAfterCancelSummary = cancellationTeardown.visible_usage_summary;
  expect(ownershipAfterCancel.staging.generation_count).toBe(0);
  expect(readersAfterCancel).toBe(0);
  expect(ownershipAfterCancel.published_count).toBe(0);
  recordScalePreparation("scale_cancel_teardown", "completed", {
    teardown_sample_count: cancellationTeardown.sample_count,
    teardown_elapsed_ms: cancellationTeardown.elapsed_ms,
    max_visible_total_tokens: cancellationTeardown.max_visible_total_tokens,
    max_published_scope_generation: cancellationTeardown.max_published_scope_generation,
    max_days_done: cancellationTeardown.max_days_done,
    days_done: safeCounter(cancelledState.days_done),
    days_total: safeCounter(cancelledState.days_total),
    remaining_staging_generations: ownershipAfterCancel.staging.generation_count,
    remaining_readers: readersAfterCancel,
    published_count: ownershipAfterCancel.published_count,
    receipt_count: ownershipAfterCancel.receipt_count,
    projection_pending: usageAfterCancel.projection_pending === true,
    visible_total_tokens: usageAfterCancelSummary.total_tokens,
  });
  endImportDiagnostic(scale.workspace.id);

  const resumedStartAt = performance.now();
  beginImportDiagnostic("scale_restart_resume", backend, scale.workspace.id, mainCodexHome);
  const resumedStart = await action(apiClient, "historical-import-start", scale.workspace.id);
  recordImportProgress(importDiagnosticContext, resumedStart, { force: true });
  expect(resumedStart.httpStatus).toBe(202);
  expect(resumedStart.status).toMatch(/^(queued|running|preparing)$/);
  const restartGate = await suspendReader(backend, apiClient, scale.workspace.id, mainCodexHome, expect);
  const restartStartedAt = Date.now();
  let restartCallDurationMs = 0;
  try {
    const restartCallStartedAt = Date.now();
    await backend.restart(scaleEnvironment);
    restartCallDurationMs = Date.now() - restartCallStartedAt;
  } finally {
    restartGate.resume();
  }
  const resumeStatusDeadlineAt = Date.now() + 1_200_000;
  await waitForHistoricalImportStatusReady({
    apiClient,
    backend,
    workspaceId: scale.workspace.id,
    context: importDiagnosticContext,
    restartStartedAt,
    restartCallDurationMs,
    overallDeadlineAt: resumeStatusDeadlineAt,
  });
  let resumed;
  let resumeWaitError;
  try {
    resumed = await waitStatus(
      apiClient,
      scale.workspace.id,
      ["completed", "incomplete"],
      Math.max(1, resumeStatusDeadlineAt - Date.now()),
    );
  } catch (error) {
    resumeWaitError = error;
  }
  writeRestartReadinessDiagnostic(importDiagnosticContext);
  endImportDiagnostic(scale.workspace.id);
  const pendingSealRecovery = writePendingSealRecoveryDiagnostic();
  recordScaleGate(
    "pending_seal_recovery",
    pendingSealRecovery.status === "passed" ? "completed" : "failed",
  );
  if (resumeWaitError) throw resumeWaitError;
  expect(pendingSealRecovery.status).toBe("passed");
  const scaleImportMs = Math.round(performance.now() - resumedStartAt);
  const scaleUsage = await stableUsage(testPage, scale.workspace.id, expect);
  const scaleParityDiagnostic = collectScaleParityDiagnostics({
    status: resumed,
    report: scaleUsage,
    oracle: afterInitialAppendOracle,
    replayRows,
    targetRows,
    hostSessionIds: scale.sessionIds,
    roundingSource: roundingReplay,
  });
  const parityDiagnosticPath = process.env.SESSION_COST_SCALE_PARITY_DIAGNOSTIC_FILE;
  if (parityDiagnosticPath) {
    ensurePrivateDirectory(path.dirname(parityDiagnosticPath));
    fs.writeFileSync(parityDiagnosticPath, `${JSON.stringify(scaleParityDiagnostic, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(parityDiagnosticPath, 0o600);
  }
  recordScaleGate("resume_api_parity", "started");
  expect(resumed.sessions_found).toBe(targetRows.length);
  expect(resumed.sessions_imported).toBe(targetRows.length - 1);
  expect(resumed.sessions_missing).toBe(0);
  expect(resumed.sessions_skipped).toBe(0);
  expect(resumed.sessions_unverified).toBe(1);
  expect(resumed.imported_ranges?.length).toBeGreaterThan(0);
  expect(resumed.coverage_gaps ?? []).toEqual([]);

  assertTokenTotals(scaleUsage, afterInitialAppendOracle, expect, "scale-initial");
  const scaleInitialPerSession = assertPerSessionTotals(scaleUsage, afterInitialAppendOracle, targetRows, scale.sessionIds, "scale-initial");
  const scaleInitialReplayZeroAmounts = assertReplaySiblingZeroAmounts(
    scaleUsage, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-initial",
  );
  const scaleInitialPricedSources = assertPricedReplaySources(
    scaleUsage, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-initial",
  );
  const scaleInitialRounding = assertOneRoundCostAggregation(
    scaleUsage, afterInitialAppendOracle, roundingReplay, targetRows, scale.sessionIds, expect, "scale-initial",
  );
  const scaleMetricsAfterImport = readDatabaseMetrics(backend, scale.workspace.id);
  recordScaleGate("resume_api_parity", "completed");
  recordScaleGate("pre_repeat_ui", "started");
  await capturePartialCostUi({
    testPage,
    workspaceId: scale.workspace.id,
    totalTokens: afterInitialAppendOracle.total_tokens,
    costSubcents: amount(scaleUsage, "cost_subcents"),
    expect,
    stage: "pre_repeat",
  });
  recordScaleGate("pre_repeat_ui", "completed");
  const rowsBeforeRepeat = await apiClient.rawRequest("POST", usageFixtureActionPath(), {
    workspaceId: scale.workspace.id,
    body: { operation: "canonical", page: { Limit: 200 } },
  });
  expect(rowsBeforeRepeat.status).toBe(200);
  const canonicalBeforeRepeat = await rowsBeforeRepeat.json();
  const canonicalStableBefore = (canonicalBeforeRepeat.rows ?? []).map((row) => ({
    revision: row.Revision,
    totalTokens: row.TotalTokens,
    costSubcents: row.CostSubcents,
    model: row.Model,
    coverageStart: row.CoverageStart,
    coverageEnd: row.CoverageEnd,
  }));

  const repeatStartAt = performance.now();
  recordScaleGate("repeat_import", "started");
  beginImportDiagnostic("scale_repeat_import", backend, scale.workspace.id, mainCodexHome);
  const repeatedStart = await action(apiClient, "historical-import-start", scale.workspace.id);
  recordImportProgress(importDiagnosticContext, repeatedStart, { force: true });
  expect(repeatedStart.httpStatus).toBe(202);
  expect(repeatedStart.status).toMatch(/^(queued|running|preparing)$/);
  const repeated = await waitStatus(apiClient, scale.workspace.id, ["completed", "incomplete"]);
  endImportDiagnostic(scale.workspace.id);
  const repeatImportMs = Math.round(performance.now() - repeatStartAt);
  expect(repeated.sessions_found).toBe(targetRows.length);
  recordScaleGate("repeat_import", "completed");
  recordScaleGate("repeat_api_parity", "started");
  const repeatedRows = await apiClient.rawRequest("POST", usageFixtureActionPath(), {
    workspaceId: scale.workspace.id,
    body: { operation: "canonical", page: { Limit: 200 } },
  });
  expect(repeatedRows.status).toBe(200);
  const canonicalAfterRepeat = await repeatedRows.json();
  expect((canonicalAfterRepeat.rows ?? []).map((row) => ({
    revision: row.Revision,
    totalTokens: row.TotalTokens,
    costSubcents: row.CostSubcents,
    model: row.Model,
    coverageStart: row.CoverageStart,
    coverageEnd: row.CoverageEnd,
  }))).toEqual(canonicalStableBefore);
  const repeatUsage = await stableUsage(testPage, scale.workspace.id, expect);
  assertTokenTotals(repeatUsage, afterInitialAppendOracle, expect, "scale-repeat");
  const scaleRepeatPerSession = assertPerSessionTotals(repeatUsage, afterInitialAppendOracle, targetRows, scale.sessionIds, "scale-repeat");
  const scaleRepeatReplayZeroAmounts = assertReplaySiblingZeroAmounts(
    repeatUsage, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-repeat",
  );
  const scaleRepeatPricedSources = assertPricedReplaySources(
    repeatUsage, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-repeat",
  );
  const scaleRepeatRounding = assertOneRoundCostAggregation(
    repeatUsage, afterInitialAppendOracle, roundingReplay, targetRows, scale.sessionIds, expect, "scale-repeat",
  );
  const scaleMetricsAfterRepeat = readDatabaseMetrics(backend, scale.workspace.id);
  recordScaleGate("repeat_api_parity", "completed");

  recordScaleGate("weekly_reconciliation", "started");
  const unchangedSnapshots = [];
  const unchangedReadSnapshots = [];
  for (let index = 0; index < 5; index += 1) {
    recordScaleGate("weekly_reconciliation", "started", index);
    const tickMeasurement = await measureTranscriptAccess(mainSessionsRoot, () => runDueReconciliation({
      backend, apiClient, workspaceId: scale.workspace.id, mode: "daily", environment: scaleEnvironment, expect,
    }));
    assertNoTranscriptAccess(tickMeasurement.summary, `scale daily ${index + 1}`);
    if (tickMeasurement.summary.watched_files !== mainRows.length) {
      throw new Error("Scale unchanged reconciliation monitor missed a private source");
    }
    const currentUsage = await stableUsage(testPage, scale.workspace.id, expect);
    assertTokenTotals(currentUsage, afterInitialAppendOracle, expect, `scale-unchanged-${index + 1}`);
    assertPerSessionTotals(currentUsage, afterInitialAppendOracle, targetRows, scale.sessionIds, `scale-unchanged-${index + 1}`);
    unchangedSnapshots.push(readDatabaseMetrics(backend, scale.workspace.id));
    unchangedReadSnapshots.push({
      open_events: tickMeasurement.summary.open_events,
      access_events: tickMeasurement.summary.access_events,
      unique_accessed_files: tickMeasurement.summary.unique_accessed_files,
      overflow_events: tickMeasurement.summary.overflow_events,
    });
    recordScaleGate("weekly_reconciliation", "completed", index);
  }
  const weeklyMeasurement = await measureTranscriptAccess(mainSessionsRoot, () => runDueReconciliation({
    backend, apiClient, workspaceId: scale.workspace.id, mode: "weekly", environment: scaleEnvironment, expect,
  }));
  assertNoTranscriptAccess(weeklyMeasurement.summary, "scale weekly");
  const afterWeekly = await stableUsage(testPage, scale.workspace.id, expect);
  assertTokenTotals(afterWeekly, afterInitialAppendOracle, expect, "scale-weekly");
  const scaleWeeklyPerSession = assertPerSessionTotals(afterWeekly, afterInitialAppendOracle, targetRows, scale.sessionIds, "scale-weekly");
  const scaleWeeklyReplayZeroAmounts = assertReplaySiblingZeroAmounts(
    afterWeekly, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-weekly",
  );
  const scaleWeeklyPricedSources = assertPricedReplaySources(
    afterWeekly, afterInitialAppendOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-weekly",
  );
  const scaleWeeklyRounding = assertOneRoundCostAggregation(
    afterWeekly, afterInitialAppendOracle, roundingReplay, targetRows, scale.sessionIds, expect, "scale-weekly",
  );
  const weeklySnapshot = readDatabaseMetrics(backend, scale.workspace.id);
  const unchangedProjectionCheck = assertStableProjectionRevision(
    scaleMetricsAfterRepeat,
    [...unchangedSnapshots, weeklySnapshot],
    "scale daily and weekly",
  );
  recordScaleGate("weekly_reconciliation", "completed");

  appendSyntheticUsageRecord(appendedSource.file, appendedSource.lastAt, 29, 5);
  recordScaleGate("changed_api_parity", "started");
  const finalOracle = runTokscale({
    tokScaleBin, homeRoot: qaHome, codexHome: mainCodexHome,
    home: privateHome, configDir: scaleConfigDir, cacheDir: scaleCacheDir, targetIds, requireEveryTarget: false,
    diagnosticStage: "oracle_scale_after_second_append",
  });
  expect(finalOracle.total_tokens - afterInitialAppendOracle.total_tokens).toBe(34);
  const readerMetrics = await measureSourceReader({
    readerBinary,
    rows: targetRows,
    replayPlacement,
    codexHome: mainCodexHome,
    home: privateHome,
    configDir: scaleConfigDir,
    cacheDir: scaleCacheDir,
    tmpDir,
  });
  writeReaderMetricsDiagnostic(readerMetrics);
  if (process.platform === "linux") expect(readerMetrics.available).toBe(true);
  if (readerMetrics.available) {
    expect(readerMetrics.metadata_subprocesses).toBe(Math.ceil(targetRows.length / 128));
    expect(readerMetrics.claim_subprocesses).toBe(targetRows.length);
    expect(readerMetrics.subprocesses).toBe(Math.ceil(targetRows.length / 128) + targetRows.length);
    expect(readerMetrics.target_open_calls).toBe(targetRows.length * 2);
    expect(readerMetrics.strace_jsonl_open_lines).toBe(readerMetrics.target_open_calls);
    expect(readerMetrics.nonabsolute_source_open_calls).toBe(0);
    expect(readerMetrics.strace_source_read_events).toBeGreaterThan(0);
    expect(readerMetrics.logical_source_bytes).toBeGreaterThan(0);
    expect(readerMetrics.peak_reader_rss_kib).toBeGreaterThan(0);
    expect(readerMetrics.reader_claim_count).toBeGreaterThan(0);
    expect(readerMetrics.cross_file_claim_groups).toBeGreaterThanOrEqual(syntheticReplayGroups.length);
    expect(readerMetrics.unique_source_files_opened).toBe(targetRows.length);
    expect(readerMetrics.missing_expected_source_files).toBe(0);
    expect(readerMetrics.unrelated_opened_source_files).toBe(0);
    expect(readerMetrics.metadata_status_counts.ready).toBe(targetRows.length);
    expect(readerMetrics.claim_status_counts.ready).toBe(targetRows.length - 1);
    expect(readerMetrics.claim_status_counts.read_failed).toBe(1);
    expect(readerMetrics.parsed_targets_ready).toBe(targetRows.length - 1);
    expect(readerMetrics.first_nonready_rank).toBeGreaterThanOrEqual(0);
    expect(readerMetrics.first_nonready_rank).toBeLessThan(targetRows.length);
    expect(readerMetrics.first_nonready_is_synthetic).toBe(false);
    expect(readerMetrics.synthetic_replay_ready_count).toBe(replayRows.length);
    expect(readerMetrics.source_fingerprint_match_count).toBe(targetRows.length - 1);
    expect(readerMetrics.source_fingerprint_unmatched_count).toBe(1);
    expect(readerMetrics.includes_unrelated_session).toBe(false);
    expect(readerMetrics.synthetic_replay_claim_groups).toBe(syntheticReplayGroups.length);
    expect(readerMetrics.synthetic_groups_crossing_host_50_targets).toBe(2);
    expect(readerMetrics.synthetic_groups_crossing_manifest_100_targets).toBe(1);
    expect(readerMetrics.synthetic_groups_crossing_reader_128_targets).toBe(1);
  }
  const beforeChangedUsage = await readUsage(testPage, scale.workspace.id);
  assertPerSessionTotals(beforeChangedUsage, afterInitialAppendOracle, targetRows, scale.sessionIds, "scale-before-change");
  const changedMeasurement = await measureTranscriptAccess(mainSessionsRoot, async () => {
    const changedStart = await action(apiClient, "usage-reconcile-now", scale.workspace.id);
    expect(changedStart.httpStatus).toBe(202);
    await expect.poll(async () => (await status(apiClient, scale.workspace.id)).reconciliation?.status, {
      timeout: 120_000,
      intervals: [50, 100, 250, 500, 1000],
      message: "Wait for changed-source reconciliation",
    }).toBe("completed");
    return stableUsage(testPage, scale.workspace.id, expect);
  }, appendedSource.file);
  const afterChangedUsage = changedMeasurement.result;
  assertOnlyExpectedTranscriptAccess(changedMeasurement.summary, "scale changed source");
  assertTokenTotals(afterChangedUsage, finalOracle, expect, "scale-changed");
  const scaleChangedPerSession = assertPerSessionTotals(afterChangedUsage, finalOracle, targetRows, scale.sessionIds, "scale-changed");
  const scaleChangedReplayZeroAmounts = assertReplaySiblingZeroAmounts(
    afterChangedUsage, finalOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-changed",
  );
  const scaleChangedPricedSources = assertPricedReplaySources(
    afterChangedUsage, finalOracle, replayRows, targetRows, scale.sessionIds, expect, "scale-changed",
  );
  const scaleChangedRounding = assertOneRoundCostAggregation(
    afterChangedUsage, finalOracle, roundingReplay, targetRows, scale.sessionIds, expect, "scale-changed",
  );
  expect(amount(afterChangedUsage, "total_tokens") - amount(beforeChangedUsage, "total_tokens")).toBe(34);
  recordScaleGate("changed_api_parity", "completed");

  recordScaleGate("daily_api_parity", "started");
  const dailyOracleDates = new Set();
  const realOracleDates = new Set();
  for (const row of targetRows) {
    const day = new Date(`${row.firstAt.slice(0, 10)}T00:00:00.000Z`);
    const last = new Date(`${row.lastAt.slice(0, 10)}T00:00:00.000Z`);
    for (let cursor = day; cursor <= last; cursor.setUTCDate(cursor.getUTCDate() + 1)) {
      const currentDay = cursor.toISOString().slice(0, 10);
      dailyOracleDates.add(currentDay);
      if (!replayIds.has(row.transcriptId)) realOracleDates.add(currentDay);
    }
  }
  expect(dailyOracleDates.size).toBeGreaterThanOrEqual(3);
  expect(realOracleDates.size).toBeGreaterThanOrEqual(3);
  let dailyChecked = 0;
  let dailyExactComparisons = 0;
  let dailyIndex = 0;
  for (const day of [...dailyOracleDates].sort()) {
    recordScaleGate("daily_api_parity", "started", dailyIndex);
    const next = new Date(`${day}T00:00:00.000Z`);
    next.setUTCDate(next.getUTCDate() + 1);
    const query = {
      start: `${day}T00:00:00.000Z`,
      end: next.toISOString(),
    };
    const dailyOracle = runTokscale({
      tokScaleBin, homeRoot: qaHome, codexHome: mainCodexHome,
      home: privateHome, configDir: scaleConfigDir, cacheDir: scaleCacheDir, targetIds, since: day, until: day, requireEveryTarget: false,
      diagnosticStage: "oracle_daily",
    });
    const daily = await stableUsage(testPage, scale.workspace.id, expect, query);
    if (dailyOracle.oracle_entries > 0) {
      expect(amount(daily, "input_tokens")).toBe(dailyOracle.input_tokens);
      expect(amount(daily, "output_tokens")).toBe(dailyOracle.output_tokens);
      expect(amount(daily, "cache_read_tokens")).toBe(dailyOracle.cache_read_tokens);
      expect(amount(daily, "cache_write_tokens")).toBe(dailyOracle.cache_write_tokens);
      expect(amount(daily, "reasoning_tokens")).toBe(dailyOracle.reasoning_tokens);
      expect(amount(daily, "total_tokens")).toBe(dailyOracle.total_tokens);
      dailyExactComparisons += 1;
    } else {
      expect(daily.has_range_data).toBe(false);
    }
    if (daily.has_range_data) dailyChecked += 1;
    recordScaleGate("daily_api_parity", "completed", dailyIndex);
    dailyIndex += 1;
  }
  expect(dailyChecked).toBeGreaterThan(0);
  recordScaleGate("daily_api_parity", "completed");

  recordScaleGate("final_ui", "started");
  await capturePartialCostUi({
    testPage,
    workspaceId: scale.workspace.id,
    totalTokens: finalOracle.total_tokens,
    costSubcents: amount(afterChangedUsage, "cost_subcents"),
    expect,
    stage: "final",
  });
  recordScaleGate("final_ui", "completed");

  recordScaleGate("evidence", "started");
  const scaleMetrics = readDatabaseMetrics(backend, scale.workspace.id);
  const evidence = {
    environment: {
      host_revision: spawnSync("git", ["rev-parse", "HEAD"], { cwd: hostRoot, encoding: "utf8" }).stdout.trim(),
      plugin_revision: spawnSync("git", ["rev-parse", "HEAD"], { cwd: fileURLToPath(new URL("..", import.meta.url)), encoding: "utf8" }).stdout.trim(),
      host_binary_sha256: process.env.KANDEV_E2E_BINARY_SHA256 || "not-recorded",
      plugin_package_sha256: process.env.SESSION_COST_PACKAGE_SHA256 || "not-recorded",
      plugin_binary_sha256: process.env.SESSION_COST_PLUGIN_SHA256 || "not-recorded",
      reader_binary_sha256: process.env.SESSION_COST_READER_SHA256 || "not-recorded",
      scale_helper_sha256: createHash("sha256").update(fs.readFileSync(fileURLToPath(import.meta.url))).digest("hex"),
      linux_installed_reader: process.platform === "linux",
      isolated_home: true,
      network_pricing: "offline-cache-only",
    },
    corpus: {
      scale_files: targetRows.length,
      scale_bytes: targetSet.bytes,
      real_scale_files: realTargetRows.length,
      real_scale_bytes: realTargetSet.bytes,
      total_private_files: mainRows.length,
      unrelated_files_excluded: 1,
      invalid_source_files_excluded_from_targets: invalidTargetRows.length,
      malformed_jsonl_records_excluded_from_targets: mainQuality.malformedJsonlRecords,
      oversized_jsonl_records_excluded_from_targets: mainQuality.oversizedJsonlRecords,
      invalid_source_files_in_private_corpus: mainQuality.invalidSessionIds.size,
      malformed_jsonl_records_in_private_corpus: mainQuality.malformedJsonlRecords,
      oversized_jsonl_records_in_private_corpus: mainQuality.oversizedJsonlRecords,
      synthetic_replay_files: replayRows.length,
      malformed_source_safety_check: malformedSafety,
      large_file_count: targetSet.largeFileCount,
      largest_file_bytes: targetSet.largestFileBytes,
      date_count: dailyOracleDates.size,
      real_date_count: realOracleDates.size,
      control_files: controlRows.length,
      control_private_files: controlSourceRows.length,
      control_bytes: controlRows.reduce((total, row) => total + row.bytes, 0),
      control_invalid_source_files_excluded: controlQuality.invalidSessionIds.size,
      control_malformed_jsonl_records_excluded: controlQuality.malformedJsonlRecords,
      control_oversized_jsonl_records_excluded: controlQuality.oversizedJsonlRecords,
      included_large_copy_in_targets: oversizedTarget,
      no_pre_import_reader_process_when_collection_disabled: zeroPreImportReaders,
      control_collection_enabled_before_import: true,
      control_pre_import_watched_source_files: controlPreImportAccess.watched_files,
      control_pre_import_source_open_events: controlPreImportAccess.open_events,
      control_pre_import_source_access_events: controlPreImportAccess.access_events,
      collection_enabled_before_scale_import: true,
      pre_import_watched_source_files: preImportTranscriptAccess.watched_files,
      pre_import_source_open_events: preImportTranscriptAccess.open_events,
      pre_import_source_access_events: preImportTranscriptAccess.access_events,
      pre_import_source_event_overflows: preImportTranscriptAccess.overflow_events,
      pre_import_config_source_open_events: configureAccess.open_events,
      pre_import_config_source_access_events: configureAccess.access_events,
      pre_import_status_source_open_events: statusAccess.open_events,
      pre_import_status_source_access_events: statusAccess.access_events,
      pre_import_target_map_source_open_events: targetMapAccess.open_events,
      pre_import_target_map_source_access_events: targetMapAccess.access_events,
      pre_import_reconciliation_state: preImportState,
    },
    target_map_preparation: {
      timeout_ms: targetPreparationTimeoutMs,
      control_initial: controlInitialTargetMap,
      control_pre_import: controlPreImportTargetMap,
      scale_initial: scaleInitialTargetMap,
      scale_pre_import: scalePreImportTargetMap,
    },
    oracle: {
      control: controlOracle,
      scale_before_append: baselineOracle,
      scale_repeat_before_append: repeatOracle,
      scale_after_initial_append: afterInitialAppendOracle,
      scale_after_changed_append: finalOracle,
      pinned_reader: readerMetrics,
      source_reader_io: {
        opens_per_selected_source: 2,
        logical_source_bytes: readerMetrics.logical_source_bytes,
        physical_read_bytes: readerMetrics.physical_read_bytes,
        unique_source_files_opened: readerMetrics.unique_source_files_opened,
        all_opened_source_paths_absolute: readerMetrics.nonabsolute_source_open_calls === 0,
        logical_passes: ["bounded_jsonl_validation", "tokscale_parse"],
      },
      daily_dates_checked: dailyChecked,
      daily_exact_comparisons: dailyExactComparisons,
    },
    canonical_usage: {
      control: canonicalTokenSummary(controlUsage),
      scale_after_initial_import: canonicalTokenSummary(scaleUsage),
      scale_after_source_change: canonicalTokenSummary(afterChangedUsage),
    },
    unknown_cost_ui_state: controlUnknownCostUiState,
    imports: {
      control_duration_ms: controlImportMs,
      scale_duration_ms: scaleImportMs,
      repeat_duration_ms: repeatImportMs,
      cancelled_then_resumed: true,
      restart_resumed: true,
      cancelled_after_days_done: cancelledState.days_done ?? 0,
      cancelled_days_total: cancelledState.days_total ?? 0,
      first_reader_sessions_found: firstReaderStatus.sessions_found,
      target_files_imported: resumed.sessions_imported,
      missed_targets: resumed.sessions_missing,
      skipped_targets: resumed.sessions_skipped,
      unverified_targets: resumed.sessions_unverified,
      final_status: safeEnum(resumed.status, importStatusValues) || "other",
      imported_range_count: resumed.imported_ranges?.length ?? 0,
      coverage_gap_count: resumed.coverage_gaps?.length ?? 0,
      changed_source_token_delta: amount(afterChangedUsage, "total_tokens") - amount(beforeChangedUsage, "total_tokens"),
      daily_tick_count: unchangedSnapshots.length,
      daily_tick_completed: true,
      weekly_tick_completed: true,
      unchanged_daily_source_reads: unchangedReadSnapshots,
      unchanged_weekly_source_reads: {
        open_events: weeklyMeasurement.summary.open_events,
        access_events: weeklyMeasurement.summary.access_events,
        unique_accessed_files: weeklyMeasurement.summary.unique_accessed_files,
        overflow_events: weeklyMeasurement.summary.overflow_events,
      },
      changed_tick_source_reads: {
        open_events: changedMeasurement.summary.open_events,
        access_events: changedMeasurement.summary.access_events,
        unique_accessed_files: changedMeasurement.summary.unique_accessed_files,
        only_expected_file_accessed: changedMeasurement.summary.only_expected_file_accessed,
        overflow_events: changedMeasurement.summary.overflow_events,
      },
    },
    per_session_checks: {
      control: controlPerSession,
      scale_after_initial_import: scaleInitialPerSession,
      scale_after_repeat_import: scaleRepeatPerSession,
      scale_after_weekly_tick: scaleWeeklyPerSession,
      scale_after_changed_source: scaleChangedPerSession,
    },
    priced_source_checks: {
      scale_after_initial_import: scaleInitialPricedSources,
      scale_after_repeat_import: scaleRepeatPricedSources,
      scale_after_weekly_tick: scaleWeeklyPricedSources,
      scale_after_changed_source: scaleChangedPricedSources,
    },
    subcent_rounding_checks: {
      scale_after_initial_import: scaleInitialRounding,
      scale_after_repeat_import: scaleRepeatRounding,
      scale_after_weekly_tick: scaleWeeklyRounding,
      scale_after_changed_source: scaleChangedRounding,
    },
    synthetic_replay: {
      source_count: replayRows.length,
      sibling_pair_count: syntheticReplayGroups.length,
      subcent_rounding_source_count: 1,
      host_target_50_boundary_pairs: readerMetrics.synthetic_groups_crossing_host_50_targets,
      manifest_100_boundary_pairs: readerMetrics.synthetic_groups_crossing_manifest_100_targets,
      reader_128_boundary_pairs: readerMetrics.synthetic_groups_crossing_reader_128_targets,
      unselected_parent_files_staged: 0,
      target_snapshot_positions_verified: true,
      included_in_offline_oracle_and_installed_import: true,
      zero_amount_checks: {
        scale_after_initial_import: scaleInitialReplayZeroAmounts,
        scale_after_repeat_import: scaleRepeatReplayZeroAmounts,
        scale_after_weekly_tick: scaleWeeklyReplayZeroAmounts,
        scale_after_changed_tick: scaleChangedReplayZeroAmounts,
      },
      source_identifiers_in_evidence: false,
    },
    sqlite: {
      control: controlMetrics,
      control_after_daily_tick: readDatabaseMetrics(backend, control.workspace.id),
      control_daily_attempted: Boolean(controlDaily.reconciliation?.last_attempt_at),
      control_weekly_attempted: Boolean(controlWeekly.reconciliation?.last_attempt_at),
      control_daily_source_reads: {
        open_events: controlDailyMeasurement.summary.open_events,
        access_events: controlDailyMeasurement.summary.access_events,
        unique_accessed_files: controlDailyMeasurement.summary.unique_accessed_files,
        overflow_events: controlDailyMeasurement.summary.overflow_events,
      },
      control_weekly_source_reads: {
        open_events: controlWeeklyMeasurement.summary.open_events,
        access_events: controlWeeklyMeasurement.summary.access_events,
        unique_accessed_files: controlWeeklyMeasurement.summary.unique_accessed_files,
        overflow_events: controlWeeklyMeasurement.summary.overflow_events,
      },
      after_import: scaleMetricsAfterImport,
      after_repeat: scaleMetricsAfterRepeat,
      unchanged_ticks: unchangedSnapshots,
      unchanged_projection_check: unchangedProjectionCheck,
      after_weekly_tick: weeklySnapshot,
      after_changed_tick: scaleMetrics,
    },
  };
  const serializedEvidence = JSON.stringify(evidence, null, 2);
  await testInfo.attach("historical-import-scale-summary.json", {
    body: serializedEvidence,
    contentType: "application/json",
  });
  if (process.env.SESSION_COST_EVIDENCE_FILE) {
    fs.mkdirSync(path.dirname(process.env.SESSION_COST_EVIDENCE_FILE), { recursive: true });
    fs.writeFileSync(process.env.SESSION_COST_EVIDENCE_FILE, `${serializedEvidence}\n`, { mode: 0o600 });
    fs.chmodSync(process.env.SESSION_COST_EVIDENCE_FILE, 0o600);
  }
  recordScaleGate("evidence", "completed");

  return { control, scale, evidence };
}

function safeLifecycleFailureClass(error) {
  const exactStaticClasses = new Map([
    ["Scale fixture inventory is unavailable", "source_inventory_unavailable"],
    ["Scale fixture filename has no session key", "source_filename_invalid"],
    ["Scale fixture file is not a private read-only copy", "source_file_privacy_check_failed"],
    ["Scale fixture session metadata does not match its filename", "source_metadata_identity_mismatch"],
    ["Scale fixture has an invalid first record", "source_metadata_parse_failed"],
    ["Scale fixture has no timestamped source records", "source_timestamp_missing"],
    ["Pinned source-reader metadata measurement failed", "reader_metadata_process_failure"],
    ["Pinned source-reader metadata measurement returned invalid data", "reader_metadata_response_invalid"],
    ["Pinned source-reader metadata measurement missed a selected source", "reader_metadata_target_not_ready"],
    ["Pinned source-reader measurement failed", "reader_claim_process_failure"],
    ["Pinned source-reader measurement returned invalid data", "reader_claim_response_invalid"],
    ["Pinned source-reader claim spool was not produced", "reader_claim_spool_missing"],
    ["Pinned source-reader claim spool was invalid", "reader_claim_spool_invalid"],
    ["Pinned source-reader measurement failed", "reader_claim_process_failure"],
    ["Scale fixture target map contains duplicate eligible source IDs", "target_map_duplicate_source"],
    ["Scale fixture synthetic replay targets did not retain their page positions", "target_map_order_mismatch"],
    ["Scale fixture synthetic replay siblings did not cross the intended boundary", "target_map_boundary_mismatch"],
  ]);
  const staticMessage = typeof error?.message === "string" ? error.message : "";
  if (exactStaticClasses.has(staticMessage)) return exactStaticClasses.get(staticMessage);
  const errorCodes = new Map([
    ["ENOENT", "filesystem_enoent"],
    ["EACCES", "filesystem_eacces"],
    ["EPERM", "filesystem_eperm"],
    ["EMFILE", "filesystem_emfile"],
    ["ENFILE", "filesystem_enfile"],
    ["EIO", "filesystem_eio"],
    ["ENOSPC", "filesystem_enospc"],
    ["ERR_INVALID_ARG_TYPE", "node_invalid_argument_type"],
    ["ERR_OUT_OF_RANGE", "node_out_of_range"],
    ["ERR_STREAM_PREMATURE_CLOSE", "node_stream_premature_close"],
    ["ERR_INVALID_STATE", "node_invalid_state"],
    ["SQLITE_BUSY", "sqlite_busy"],
    ["SQLITE_LOCKED", "sqlite_locked"],
  ]);
  const errorCode = typeof error?.code === "string" ? error.code : "";
  if (errorCodes.has(errorCode)) return errorCodes.get(errorCode);
  const errorNames = new Map([
    ["AssertionError", "assertion_error"],
    ["TypeError", "type_error"],
    ["RangeError", "range_error"],
    ["SyntaxError", "syntax_error"],
    ["SystemError", "system_error"],
  ]);
  if (errorNames.has(error?.name)) return errorNames.get(error.name);
  const httpStatus = safeHttpStatus(error);
  if (httpStatus === 503) return "http_503";
  if (httpStatus >= 400 && httpStatus < 600) return "http_other";
  const text = String(error?.message || "").toLowerCase();
  if (text.includes("timed out") || text.includes("timeout")) return "timeout";
  if (text.includes("no suspendable reader")) return "reader_not_observed";
  if (text.includes("did not stage")) return "staging_not_observed";
  if (text.includes("identity mismatch")) return "candidate_identity_mismatch";
  if (text.includes("historical importer reached terminal")) return "terminal_import_state";
  return "diagnostic_setup_or_assertion_failure";
}

function writeLifecycleDiagnosticSummary(summary) {
  const file = process.env.SESSION_COST_LIFECYCLE_SUMMARY_FILE;
  if (!file) return false;
  try {
    ensurePrivateDirectory(path.dirname(file));
    fs.writeFileSync(file, `${JSON.stringify(summary, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(file, 0o600);
    return true;
  } catch {
    return false;
  }
}

function lifecycleReaderSummary(metrics) {
  if (!metrics?.available) return { available: false };
  return {
    available: true,
    metadata_subprocesses: safeCounter(metrics.metadata_subprocesses),
    claim_subprocesses: safeCounter(metrics.claim_subprocesses),
    parsed_targets_ready: safeCounter(metrics.parsed_targets_ready),
    metadata_status_counts: metrics.metadata_status_counts,
    claim_status_counts: metrics.claim_status_counts,
    reader_claim_count: safeCounter(metrics.reader_claim_count),
    reader_claim_bytes: safeCounter(metrics.reader_claim_bytes),
    source_fingerprint_match_count: safeCounter(metrics.source_fingerprint_match_count),
    source_fingerprint_unmatched_count: safeCounter(metrics.source_fingerprint_unmatched_count),
    cross_file_claim_groups: safeCounter(metrics.cross_file_claim_groups),
    synthetic_replay_claim_groups: safeCounter(metrics.synthetic_replay_claim_groups),
    logical_source_bytes: safeCounter(metrics.logical_source_bytes),
    physical_read_bytes: safeCounter(metrics.physical_read_bytes),
    peak_reader_rss_kib: safeCounter(metrics.peak_reader_rss_kib),
    duration_ms: safeCounter(metrics.duration_ms),
  };
}

function lifecycleImportSummary(statusState) {
  return {
    status: safeEnum(statusState?.status, importStatusValues) || "other",
    phase: safeEnum(statusState?.phase, importPhaseValues) || "",
    days_done: safeCounter(statusState?.days_done),
    days_total: safeCounter(statusState?.days_total),
    sessions_found: safeCounter(statusState?.sessions_found),
    sessions_imported: safeCounter(statusState?.sessions_imported),
    sessions_unverified: safeCounter(statusState?.sessions_unverified),
    sessions_missing: safeCounter(statusState?.sessions_missing),
    sessions_skipped: safeCounter(statusState?.sessions_skipped),
    last_error_class: classifyImportError(statusState?.last_error).staticMessageClass ||
      classifyImportError(statusState?.last_error).class,
  };
}

const lifecycleHostSetupSteps = new Set([
  "backend_restart",
  "package_install",
  "fixture_plugin_install",
  "configuration",
  "workspace_create",
  "workflow_create",
  "workflow_steps_read",
  "repository_git_setup",
  "repository_create",
  "task_create",
  "task_session_list",
  "task_session_mapping",
  "session_metadata_bind",
  "other",
]);

function lifecycleHostSetupProgress(summary, backend) {
  const startedAt = Date.now();
  const stepStartedAt = new Map();
  summary.host_setup = {
    status: "running",
    current_step: "none",
    current_step_status: "not_started",
    current_step_elapsed_ms: 0,
    completed_steps: [],
    session_create_attempt_count: 0,
    session_create_success_count: 0,
    host_process_alive: safeProcessRunning(backend.pid()),
    plugin_process_alive: installedPluginProcessRunning(backend),
  };
  return ({ step: rawStep, status, elapsed_ms, failure_class, session_create_attempt_count, session_create_success_count }) => {
    const step = lifecycleHostSetupSteps.has(rawStep) ? rawStep : "other";
    const hostSetup = summary.host_setup;
    const now = Date.now();
    if (status === "started") {
      stepStartedAt.set(step, now);
      hostSetup.current_step = step;
      hostSetup.current_step_status = "started";
      hostSetup.current_step_elapsed_ms = 0;
    } else if (status === "progress") {
      hostSetup.current_step = step;
      hostSetup.current_step_status = "running";
      hostSetup.current_step_elapsed_ms = Math.max(0, now - (stepStartedAt.get(step) || startedAt));
    } else if (status === "completed" || status === "failed") {
      const duration = Number.isSafeInteger(elapsed_ms)
        ? elapsed_ms
        : Math.max(0, now - (stepStartedAt.get(step) || startedAt));
      hostSetup.completed_steps.push({
        step,
        status,
        elapsed_ms: duration,
        failure_class: status === "failed" ? safeEnum(failure_class, lifecycleFailureClasses) || "other" : "none",
      });
      hostSetup.current_step = step;
      hostSetup.current_step_status = status;
      hostSetup.current_step_elapsed_ms = duration;
      if (status === "failed") hostSetup.status = "failed";
    }
    if (Number.isSafeInteger(session_create_attempt_count)) {
      hostSetup.session_create_attempt_count = session_create_attempt_count;
    }
    if (Number.isSafeInteger(session_create_success_count)) {
      hostSetup.session_create_success_count = session_create_success_count;
    }
    hostSetup.elapsed_ms = Math.max(0, now - startedAt);
    hostSetup.host_process_alive = safeProcessRunning(backend.pid());
    hostSetup.plugin_process_alive = installedPluginProcessRunning(backend);
  };
}

const lifecycleFailureClasses = new Set([
  "assertion_error",
  "candidate_identity_mismatch",
  "diagnostic_setup_or_assertion_failure",
  "filesystem_eacces",
  "filesystem_enoent",
  "filesystem_eperm",
  "filesystem_eio",
  "filesystem_emfile",
  "filesystem_enfile",
  "filesystem_enospc",
  "http_503",
  "http_other",
  "node_invalid_argument_type",
  "node_invalid_state",
  "node_out_of_range",
  "reader_not_observed",
  "source_file_privacy_check_failed",
  "sqlite_busy",
  "sqlite_locked",
  "system_error",
  "timeout",
  "type_error",
  "other",
]);

function readMatchedLifecycleReaderPreflight(pathname, identity, sourceCount, expectedClaims) {
  if (!pathname) return null;
  try {
    const stat = fs.lstatSync(pathname);
    if (!stat.isFile() || stat.nlink !== 1 || (stat.mode & 0o777) !== 0o600 || stat.size > 64 * 1024) return null;
    const digest = createHash("sha256").update(fs.readFileSync(pathname)).digest("hex");
    const artifact = JSON.parse(fs.readFileSync(pathname, "utf8"));
    const priorIdentity = artifact.installed_build;
    const identityKeys = ["host_binary_sha256", "plugin_package_sha256", "plugin_binary_sha256", "reader_binary_sha256"];
    if (!identityKeys.every((key) => priorIdentity?.[key] === identity[key])) return null;
    if (artifact.candidate_identity_verified !== true || artifact.synthetic_source_count !== sourceCount) return null;
    const reusableFailure = artifact.failure_stage === "host_package_setup" ||
      (artifact.failure_stage === "target_map" && artifact.failure_class === "synthetic_target_map_mismatch");
    if (artifact.expected_claim_records !== expectedClaims || !reusableFailure) return null;
    const metrics = artifact.reader_preflight;
    if (
      metrics?.available !== true ||
      metrics.reader_claim_count !== expectedClaims ||
      metrics.metadata_status_counts?.ready !== sourceCount ||
      metrics.claim_status_counts?.ready !== sourceCount - 1 ||
      metrics.claim_status_counts?.read_failed !== 1 ||
      metrics.source_fingerprint_match_count !== sourceCount - 1 ||
      metrics.source_fingerprint_unmatched_count !== 1
    ) return null;
    return { metrics, artifact_sha256: digest };
  } catch {
    return null;
  }
}

export async function runHistoricalImportLifecycleDiagnostic({ testPage, apiClient, seedData, backend, expect }) {
  const identity = readInstalledBuildIdentity();
  const expectedIdentity = {
    host_binary_sha256: process.env.SESSION_COST_EXPECTED_HOST_SHA256,
    plugin_package_sha256: process.env.SESSION_COST_EXPECTED_PACKAGE_SHA256,
    plugin_binary_sha256: process.env.SESSION_COST_EXPECTED_PLUGIN_SHA256,
    reader_binary_sha256: process.env.SESSION_COST_EXPECTED_READER_SHA256,
  };
  const missingIdentity = Object.values(expectedIdentity).some((value) => !value);
  const identityMismatch = Object.entries(expectedIdentity).some(([key, value]) => value && identity[key] !== value);
  const summary = {
    schema_version: 1,
    diagnostic_result: "not_started",
    diagnostic_mode: "uninterrupted_publication",
    failure_class: "none",
    failure_stage: "identity_preflight",
    installed_build: identity,
    candidate_identity_verified: !missingIdentity && !identityMismatch,
    expected_claim_records: 104_877,
    synthetic_source_count: 325,
    synthetic_valid_source_count: 324,
    malformed_source_count: 1,
    reader_preflight_reused: false,
    reader_preflight_artifact_sha256: "",
    reader_preflight: { available: false },
    reader_preflight_stage: "not_started",
    target_map: { status: "not_run" },
    cancellation: { status: "not_run" },
    resumed_import: { status: "not_run" },
    ownership_at_end: { available: false },
    host_process_alive: false,
    plugin_process_alive: false,
    status_request: null,
    ownership_rpc_log: { available: false },
    lifecycle_trace_written: false,
  };
  let importStarted = false;
  let lifecycleContext;
  let diagnosticSourceRows = [];
  let priorSessionCostTmpDir;
  let sessionCostTmpDirChanged = false;
  try {
    if (!process.env.SESSION_COST_LIFECYCLE_TRACE_FILE || !process.env.SESSION_COST_LIFECYCLE_SUMMARY_FILE) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = "diagnostic_artifact_path_missing";
      return summary;
    }
    if (missingIdentity || identityMismatch) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = missingIdentity ? "candidate_identity_expectation_missing" : "candidate_identity_mismatch";
      return summary;
    }
    const packagePath = process.env.SESSION_COST_PACKAGE_PATH;
    const readerBinary = process.env.SESSION_COST_READER_BIN;
    if (!packagePath || !readerBinary || !fs.existsSync(packagePath) || !fs.existsSync(readerBinary)) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = "installed_inputs_missing";
      return summary;
    }

    const root = path.join(backend.tmpDir, "synthetic-lifecycle-qa");
    summary.failure_stage = "synthetic_source_setup";
    const codexHome = path.join(root, ".codex");
    const privateHome = path.join(root, "runtime-home");
    const configDir = path.join(root, "config");
    const cacheDir = path.join(root, "cache");
    const tmpDir = path.join(root, "tmp");
    for (const directory of [root, codexHome, privateHome, configDir, cacheDir, tmpDir]) ensurePrivateDirectory(directory);
    const sourceSet = writeSyntheticLifecycleSources(codexHome);
    summary.failure_stage = "source_inventory";
    const rows = await inventory(codexHome);
    diagnosticSourceRows = rows;
    summary.synthetic_source_count = rows.length;
    summary.malformed_record_count = 1;
    if (rows.length !== sourceSet.source_count) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = "synthetic_source_shape_mismatch";
      return summary;
    }
    summary.failure_stage = "reader_preflight";
    const cachedPreflight = readMatchedLifecycleReaderPreflight(
      process.env.SESSION_COST_REUSE_READER_PREFLIGHT_FILE,
      identity,
      rows.length,
      sourceSet.expected_claim_count,
    );
    const readerMetrics = cachedPreflight?.metrics ?? await measureSourceReader({
      readerBinary,
      rows,
      codexHome,
      home: privateHome,
      configDir,
      cacheDir,
      tmpDir,
      reportStage: (stage) => { summary.reader_preflight_stage = stage; },
    });
    summary.reader_preflight = lifecycleReaderSummary(readerMetrics);
    summary.reader_preflight_reused = Boolean(cachedPreflight);
    summary.reader_preflight_artifact_sha256 = cachedPreflight?.artifact_sha256 || "";
    if (cachedPreflight) summary.reader_preflight_stage = "matched_prior_sanitized_artifact";
    if (
      readerMetrics.reader_claim_count < 100_000 ||
      readerMetrics.reader_claim_count !== sourceSet.expected_claim_count ||
      safeCounter(readerMetrics.metadata_status_counts.ready) !== 325 ||
      safeCounter(readerMetrics.claim_status_counts.ready) !== 324 ||
      safeCounter(readerMetrics.claim_status_counts.read_failed) !== 1
    ) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = "synthetic_reader_claim_count_mismatch";
      summary.reader_preflight.expected_claim_count = sourceSet.expected_claim_count;
      return summary;
    }

    priorSessionCostTmpDir = process.env.SESSION_COST_TMPDIR;
    process.env.SESSION_COST_TMPDIR = tmpDir;
    sessionCostTmpDirChanged = true;
    const environment = {
      ...privateRuntimeEnvironment({ home: privateHome, codexHome, configDir, cacheDir, tmpDir }),
      SESSION_COST_TMPDIR: tmpDir,
    };
    const hostSetupProgress = lifecycleHostSetupProgress(summary, backend);
    summary.failure_stage = "host_package_setup";
    await runLifecycleSetupOperation(hostSetupProgress, "backend_restart", () => backend.restart(environment));
    await runLifecycleSetupOperation(hostSetupProgress, "package_install", () => installSessionCostPackage(testPage, packagePath, expect));
    const fixturePlugin = await import(pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/plugin-fixture.ts")).href);
    await runLifecycleSetupOperation(hostSetupProgress, "fixture_plugin_install", () => fixturePlugin.installFixturePlugin(testPage));
    await runLifecycleSetupOperation(hostSetupProgress, "configuration", () => configure(apiClient, false, expect));
    summary.failure_stage = "workspace_setup";
    const workspace = await createMappedWorkspace({
      apiClient,
      backend,
      seedData,
      rows,
      label: "lifecycle",
      progress: hostSetupProgress,
    });
    summary.failure_stage = "target_map";
    const targetMap = await assertEligibleTargetMap({
      apiClient,
      workspaceId: workspace.workspace.id,
      expectedIds: rows.map((row) => row.transcriptId),
      expect,
    });
    summary.target_map = targetMap;
    if (
      targetMap.eligible_target_count !== rows.length ||
      targetMap.page_count !== Math.ceil(rows.length / usageFixtureTargetPageSize)
    ) {
      summary.diagnostic_result = "preflight_failed";
      summary.failure_class = "synthetic_target_map_mismatch";
      return summary;
    }
    summary.host_setup.status = "completed";
    summary.host_setup.host_process_alive = safeProcessRunning(backend.pid());
    summary.host_setup.plugin_process_alive = installedPluginProcessRunning(backend);
    const baselineUsage = await readUsage(testPage, workspace.workspace.id);
    const baselineSummary = canonicalTokenSummary(baselineUsage);
    summary.baseline_usage = {
      total_tokens: baselineSummary.total_tokens,
      cost_subcents: baselineSummary.cost_subcents,
      cost_basis: baselineSummary.cost_basis,
      cost_coverage: baselineSummary.cost_coverage,
    };
    expect(baselineSummary.total_tokens).toBe(0);
    await configure(apiClient, true, expect);

    summary.cancellation = { status: "not_run_uninterrupted_diagnostic" };
    summary.failure_stage = "uninterrupted_import_publication";
    beginImportDiagnostic("synthetic_scale_uninterrupted", backend, workspace.workspace.id, codexHome);
    lifecycleContext = importDiagnosticContext;
    importStarted = true;
    let resumed;
    try {
      const start = await action(apiClient, "historical-import-start", workspace.workspace.id);
      expect(start.httpStatus).toBe(202);
      resumed = await waitStatus(apiClient, workspace.workspace.id, ["completed", "incomplete"], 300_000);
      summary.resumed_import = lifecycleImportSummary(resumed);
      summary.resumed_import.mode = "uninterrupted_diagnostic";
      summary.resumed_import.result = "terminal_status_received";
      summary.resumed_import.duration_ms = Math.max(0, Date.now() - lifecycleContext.startedAt);
      summary.resumed_import.target_count_match = safeCounter(resumed.sessions_found) === rows.length;
      summary.resumed_import.complete_source_count_match = safeCounter(resumed.sessions_imported) === 324;
      summary.resumed_import.unverified_source_count_match = safeCounter(resumed.sessions_unverified) === 1;
      expect(safeCounter(resumed.sessions_found)).toBe(rows.length);
      expect(safeCounter(resumed.sessions_imported)).toBe(324);
      expect(safeCounter(resumed.sessions_unverified)).toBe(1);
      summary.diagnostic_result = "completed";
      summary.failure_stage = "completed";
    } catch (error) {
      summary.diagnostic_result = "status_failure_observed";
      summary.failure_class = safeLifecycleFailureClass(error);
      summary.failure_stage = "resumed_status_wait";
      summary.resumed_import = {
        status: "nonterminal_or_unavailable",
        failure_class: safeLifecycleFailureClass(error),
        duration_ms: Math.max(0, Date.now() - lifecycleContext.startedAt),
      };
    } finally {
      summary.status_request = lifecycleContext.firstStatusFailureRequest || safeStatusRequestSnapshot(lifecycleContext);
      summary.ownership_at_end = safeOwnershipReceiptSnapshot(backend, workspace.workspace.id);
      summary.host_process_alive = safeProcessRunning(backend.pid());
      summary.plugin_process_alive = installedPluginProcessRunning(backend);
      summary.ownership_rpc_log = readOwnershipRpcLogSummary(backend.logPath);
      if (summary.status_request?.http_status === 503 && summary.diagnostic_result !== "status_failure_observed") {
        summary.diagnostic_result = "status_failure_observed";
      }
      if (importStarted) {
        endImportDiagnostic(workspace.workspace.id);
        lifecycleContext = undefined;
      }
    }
    summary.lifecycle_trace_written = fs.existsSync(process.env.SESSION_COST_LIFECYCLE_TRACE_FILE);
    return summary;
  } catch (error) {
    summary.diagnostic_result = "diagnostic_failed";
    const presentSourceCount = diagnosticSourceRows.filter((row) => fs.existsSync(row.file)).length;
    summary.source_file_count_after_failure = diagnosticSourceRows.length;
    summary.source_file_present_count_after_failure = presentSourceCount;
    summary.source_file_missing_count_after_failure = diagnosticSourceRows.length - presentSourceCount;
    summary.failure_class = summary.source_file_missing_count_after_failure > 0
      ? "synthetic_source_disappeared"
      : safeLifecycleFailureClass(error);
    summary.diagnostic_error_name_class = new Map([
      ["AssertionError", "assertion_error"],
      ["TypeError", "type_error"],
      ["RangeError", "range_error"],
      ["SyntaxError", "syntax_error"],
      ["SystemError", "system_error"],
    ]).get(error?.name) || "other";
    summary.diagnostic_error_code_class = new Map([
      ["ENOENT", "filesystem_enoent"],
      ["EACCES", "filesystem_eacces"],
      ["EPERM", "filesystem_eperm"],
      ["EMFILE", "filesystem_emfile"],
      ["ENFILE", "filesystem_enfile"],
      ["EIO", "filesystem_eio"],
      ["ENOSPC", "filesystem_enospc"],
      ["ERR_INVALID_ARG_TYPE", "node_invalid_argument_type"],
      ["ERR_OUT_OF_RANGE", "node_out_of_range"],
      ["ERR_STREAM_PREMATURE_CLOSE", "node_stream_premature_close"],
      ["ERR_INVALID_STATE", "node_invalid_state"],
      ["SQLITE_BUSY", "sqlite_busy"],
      ["SQLITE_LOCKED", "sqlite_locked"],
    ]).get(error?.code) || "other";
    summary.diagnostic_system_call_class = new Set([
      "open", "stat", "access", "mkdir", "unlink", "read", "write", "rename", "scandir", "realpath",
    ]).has(error?.syscall) ? error.syscall : "other";
    summary.host_process_alive = safeProcessRunning(backend.pid());
    summary.plugin_process_alive = installedPluginProcessRunning(backend);
    summary.ownership_rpc_log = readOwnershipRpcLogSummary(backend.logPath);
    if (summary.host_setup) {
      summary.host_setup.status = summary.host_setup.current_step_status === "failed" ? "failed" : "blocked";
      summary.host_setup.host_process_alive = summary.host_process_alive;
      summary.host_setup.plugin_process_alive = summary.plugin_process_alive;
    }
    if (lifecycleContext) {
      summary.status_request = lifecycleContext.firstStatusFailureRequest || safeStatusRequestSnapshot(lifecycleContext);
      summary.ownership_rpc_log = readOwnershipRpcLogSummary(backend.logPath);
      summary.host_process_alive = safeProcessRunning(backend.pid());
      summary.plugin_process_alive = installedPluginProcessRunning(backend);
    }
    return summary;
  } finally {
    if (importStarted && lifecycleContext) endImportDiagnostic(lifecycleContext.workspaceId);
    if (sessionCostTmpDirChanged) {
      if (priorSessionCostTmpDir === undefined) delete process.env.SESSION_COST_TMPDIR;
      else process.env.SESSION_COST_TMPDIR = priorSessionCostTmpDir;
    }
  }
}

export async function runAndWriteHistoricalImportLifecycleDiagnostic(args) {
  const summary = await runHistoricalImportLifecycleDiagnostic(args);
  if (!writeLifecycleDiagnosticSummary(summary)) return summary;
  return summary;
}
