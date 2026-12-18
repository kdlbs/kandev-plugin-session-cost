import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const paddingRecordBytes = 256 * 1024;
const uuidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function codexTimestamp(value) {
  return value.toISOString().slice(0, 19).replaceAll(":", "-");
}

function codexDay(value) {
  return value.toISOString().slice(0, 10);
}

function createUsageRecord(sample) {
  const timestamp = new Date(sample.at);
  if (!Number.isFinite(timestamp.getTime())) throw new Error("Codex fixture requires a valid usage timestamp");
  return {
    timestamp: timestamp.toISOString(),
    type: "turn.completed",
    model: sample.model || "gpt-4o-mini",
    usage: {
      input_tokens: sample.inputTokens,
      cached_input_tokens: sample.cachedInputTokens || 0,
      output_tokens: sample.outputTokens,
    },
  };
}

export function createCodexRolloutFixture() {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "session-cost-codex-fixture-"));
  fs.chmodSync(directory, 0o700);
  const codexHome = path.join(directory, "codex-home");
  const sessionsRoot = path.join(codexHome, "sessions");
  const configDir = path.join(directory, "config");
  const cacheDir = path.join(directory, "cache");
  for (const target of [sessionsRoot, configDir, cacheDir]) {
    fs.mkdirSync(target, { recursive: true, mode: 0o700 });
    fs.chmodSync(target, 0o700);
  }
  fs.writeFileSync(
    path.join(configDir, "settings.json"),
    JSON.stringify({ scanner: { bucketTimezone: "UTC" } }),
    { mode: 0o600 },
  );
  fs.writeFileSync(
    path.join(configDir, "custom-pricing.json"),
    JSON.stringify({
      models: {
        "gpt-4o-mini": {
          input_cost_per_million_tokens: 10,
          output_cost_per_million_tokens: 20,
          cache_read_input_token_cost_per_million_tokens: 3,
        },
      },
    }),
    { mode: 0o600 },
  );

  return {
    codexHome,
    configDir,
    cacheDir,
    environment(homeDir) {
      return {
        HOME: homeDir,
        USERPROFILE: homeDir,
        CODEX_HOME: codexHome,
        TOKSCALE_CONFIG_DIR: configDir,
        TOKSCALE_CACHE_DIR: cacheDir,
        TOKSCALE_PRICING_CACHE_ONLY: "true",
        XDG_CACHE_HOME: cacheDir,
        TZ: "UTC",
      };
    },
    writeRollout(transcriptId, { usage = [], paddingBytes = 0 } = {}) {
      if (!uuidPattern.test(transcriptId)) throw new Error("Codex fixture requires a UUID transcript ID");
      if (!Number.isSafeInteger(paddingBytes) || paddingBytes < 0) {
        throw new Error("Codex fixture padding must be a non-negative byte count");
      }
      const samples = usage.length > 0
        ? usage
        : [{ at: new Date().toISOString(), inputTokens: 1250, cachedInputTokens: 50, outputTokens: 370 }];
      const firstTimestamp = new Date(samples[0].at);
      if (!Number.isFinite(firstTimestamp.getTime())) throw new Error("Codex fixture requires a valid usage timestamp");
      const day = codexDay(firstTimestamp);
      const [year, month, date] = day.split("-");
      const directoryPath = path.join(sessionsRoot, year, month, date);
      fs.mkdirSync(directoryPath, { recursive: true, mode: 0o700 });
      const filename = `rollout-${codexTimestamp(firstTimestamp)}-${transcriptId.toLowerCase()}.jsonl`;
      const rolloutPath = path.join(directoryPath, filename);
      const records = [
        {
          timestamp: firstTimestamp.toISOString(),
          type: "session_meta",
          payload: {
            id: transcriptId.toLowerCase(),
            source: "exec",
            originator: "codex_exec",
            model_provider: "openai",
          },
        },
        ...samples.map(createUsageRecord),
      ];
      const descriptor = fs.openSync(rolloutPath, "wx", 0o600);
      try {
        for (const record of records) fs.writeSync(descriptor, `${JSON.stringify(record)}\n`);
        if (paddingBytes > 0) {
          const padding = JSON.stringify({
            timestamp: firstTimestamp.toISOString(),
            type: "fixture_padding",
            payload: "x".repeat(paddingRecordBytes),
          }) + "\n";
          const repetitions = Math.ceil(paddingBytes / Buffer.byteLength(padding));
          for (let index = 0; index < repetitions; index += 1) fs.writeSync(descriptor, padding);
        }
      } finally {
        fs.closeSync(descriptor);
      }
      fs.chmodSync(rolloutPath, 0o400);
      return rolloutPath;
    },
    cleanup() {
      fs.rmSync(directory, { recursive: true, force: true, maxRetries: 3 });
    },
  };
}
