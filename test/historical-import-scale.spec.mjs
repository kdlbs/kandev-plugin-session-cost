import fs from "node:fs";
import path from "node:path";
import { runHistoricalImportScale } from "./historical-import-scale-helper.mjs";
import { loadSessionCostHostFixtures } from "./host-test-fixtures.mjs";

const { test, expect } = await loadSessionCostHostFixtures();
const scaleGates = new Set([
  "scale_start",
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

function recordFilteredFailure(error) {
  const outputPath = process.env.SESSION_COST_FAILURE_LOCATION_FILE;
  if (!outputPath) return;
  try {
    let gate = "none";
    const progressPath = process.env.SESSION_COST_PROGRESS_FILE;
    if (progressPath && fs.existsSync(progressPath)) {
      const lines = fs.readFileSync(progressPath, "utf8").split("\n").reverse();
      for (const line of lines) {
        if (!line) continue;
        try {
          const record = JSON.parse(line);
          if (record?.stage === "scale_gate" && scaleGates.has(record.gate)) {
            gate = record.gate;
            break;
          }
        } catch {
          continue;
        }
      }
    }
    const allowedErrorClasses = new Set([
      "AssertionError",
      "Error",
      "ExpectError",
      "RangeError",
      "TimeoutError",
      "TypeError",
    ]);
    const errorClass = allowedErrorClasses.has(error?.name) ? error.name : "other";
    const sqliteCodes = new Map([
      ["SQLITE_BUSY", "sqlite_busy"],
      ["SQLITE_BUSY_RECOVERY", "sqlite_busy"],
      ["SQLITE_BUSY_SNAPSHOT", "sqlite_busy"],
      ["SQLITE_LOCKED", "sqlite_locked"],
      ["SQLITE_LOCKED_SHAREDCACHE", "sqlite_locked"],
      ["ERR_SQLITE_ERROR", "sqlite_error"],
    ]);
    const code = typeof error?.code === "string" ? error.code : "";
    const errorCode = sqliteCodes.get(code) ||
      (error?.errcode === 5 ? "sqlite_busy" : error?.errcode === 6 ? "sqlite_locked" : "other");
    const frames = [];
    const stack = typeof error?.stack === "string" ? error.stack : "";
    for (const match of stack.matchAll(/historical-import-scale-helper\.mjs:(\d+):(\d+)/g)) {
      const frame = { line: Number(match[1]), column: Number(match[2]) };
      if (!frames.some((existing) => existing.line === frame.line && existing.column === frame.column)) {
        frames.push(frame);
      }
      if (frames.length === 8) break;
    }
    fs.mkdirSync(path.dirname(outputPath), { recursive: true, mode: 0o700 });
    fs.writeFileSync(outputPath, `${JSON.stringify({
      schema_version: 1,
      error_class: errorClass,
      error_code_class: errorCode,
      gate,
      frames,
    }, null, 2)}\n`, { mode: 0o600 });
    fs.chmodSync(outputPath, 0o600);
  } catch {
    // Failure-location capture must never mask the original test failure.
  }
}

test.describe.serial("Session Cost imported history scale", () => {
  test("imports staged Codex history against an offline oracle", async ({
    testPage,
    apiClient,
    seedData,
    backend,
  }, testInfo) => {
    test.setTimeout(1_800_000);
    try {
      await runHistoricalImportScale({ testPage, apiClient, seedData, backend, expect, testInfo });
    } catch (error) {
      recordFilteredFailure(error);
      throw error;
    }
  });
});
