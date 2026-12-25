//! Mistral Vibe unified-session-store reader (task 01 of
//! docs/plans/mistral-vibe-session-cost).
//!
//! Parses `$VIBE_HOME/logs/session/unified/<uuid>/` stores:
//! version-gated on the `CURRENT` file's `store_format`, deduplicates
//! mirrored completions by `action_id` (never by token values), normalizes
//! Vibe's token subsets into [`TokenBreakdown`] without double-counting, and
//! resolves the model per generation from `runtime-state.json`
//! `session_metadata.active_model` with `meta.json` `config.active_model` as
//! fallback. Unknown store versions fail closed as unsupported; records
//! without stable action identity or with invalid subset relationships are
//! reported as incomplete coverage rather than guessed.

use std::collections::HashSet;
use std::fs;
use std::path::Path;

use serde_json::Value;
use tokscale_core::TokenBreakdown;

use crate::{read_bounded_jsonl_record, BoundedRecordRead, MAX_JSONL_RECORD_BYTES};

/// The only unified-store format this reader understands. Anything else
/// fails closed.
pub const VIBE_STORE_FORMAT: &str = "mistral.vibe.unified-session-store/v1";

/// Highest `store_format_minor` this reader understands. Minor 11 means
/// gzip-compressed pooled chunks only, which this reader never reads (usage
/// comes from journal records and generations manifests), so it remains
/// readable. Minor 12 introduces the append-only log layout this reader
/// cannot parse, and Vibe itself rejects stores above its own readable
/// ceiling: anything higher fails closed as unsupported so a future minor
/// bump that carries usage in a new layout is never silently misread.
const MAX_READABLE_STORE_FORMAT_MINOR: u64 = 11;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum VibeStoreStatus {
    Ready,
    Unsupported,
    Missing,
}

impl Default for VibeStoreStatus {
    fn default() -> Self {
        VibeStoreStatus::Missing
    }
}

/// Raw token counts as Vibe records them. `input_tokens` already includes
/// cached and cache-write subsets; `output_tokens` already includes
/// reasoning.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct VibeUsage {
    pub input_tokens: i64,
    pub cached_input_tokens: i64,
    pub cache_write_tokens: i64,
    pub output_tokens: i64,
    pub reasoning_tokens: i64,
}

/// One deduplicated completion with its resolved model attribution.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VibeCompletion {
    pub action_id: String,
    pub usage: VibeUsage,
    pub model: Option<String>,
    pub model_conflicted: bool,
    pub sequence: u64,
}

#[derive(Debug, Default)]
pub struct VibeParseOutcome {
    pub status: VibeStoreStatus,
    pub completions: Vec<VibeCompletion>,
    /// Records that carried usage but no stable action identity, or whose
    /// subset relationships were invalid. Coverage is incomplete by this
    /// count; totals must not be invented for these records.
    pub incomplete_records: u64,
}

/// Marker for invalid subset relationships (cached + cache-write exceeding
/// input, or reasoning exceeding output).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct VibeSubsetError;

/// Reads the store format gate from the `CURRENT` file. A missing or
/// unparseable `CURRENT` means this is not a Vibe store; a present file with
/// an unknown `store_format`, or a `store_format_minor` above this reader's
/// ceiling, fails closed as unsupported. The store must
/// also declare the session its directory name claims — a missing or
/// mismatched `session_id` fails closed so usage is never attributed to the
/// wrong session.
pub fn vibe_store_status(dir: &Path) -> VibeStoreStatus {
    let Ok(raw) = fs::read(dir.join("CURRENT")) else {
        return VibeStoreStatus::Missing;
    };
    let Ok(current) = serde_json::from_slice::<Value>(&raw) else {
        // The file exists but cannot be parsed: an unknown format, which
        // fails closed as unsupported rather than reading as no store.
        return VibeStoreStatus::Unsupported;
    };
    match current.get("store_format").and_then(Value::as_str) {
        Some(VIBE_STORE_FORMAT) => {}
        _ => return VibeStoreStatus::Unsupported,
    }
    // A minor above this reader's ceiling fails closed; a non-integer or
    // absent minor leaves behavior unchanged.
    if current
        .get("store_format_minor")
        .and_then(Value::as_u64)
        .is_some_and(|minor| minor > MAX_READABLE_STORE_FORMAT_MINOR)
    {
        return VibeStoreStatus::Unsupported;
    }
    let declared = current.get("session_id").and_then(Value::as_str);
    let claimed = dir.file_name().and_then(|name| name.to_str());
    match (declared, claimed) {
        (Some(declared), Some(claimed)) if declared == claimed => VibeStoreStatus::Ready,
        _ => VibeStoreStatus::Unsupported,
    }
}

/// Normalizes Vibe's subset-inclusive counts into a [`TokenBreakdown`] whose
/// `total()` equals Vibe's `input_tokens + output_tokens` exactly, with each
/// subset counted once. Returns [`VibeSubsetError`] when a subset exceeds its
/// superset or any count is negative.
pub fn normalize_vibe_usage(usage: &VibeUsage) -> Result<TokenBreakdown, VibeSubsetError> {
    if usage.input_tokens < 0
        || usage.cached_input_tokens < 0
        || usage.cache_write_tokens < 0
        || usage.output_tokens < 0
        || usage.reasoning_tokens < 0
    {
        return Err(VibeSubsetError);
    }
    let uncached_input =
        usage.input_tokens - usage.cached_input_tokens - usage.cache_write_tokens;
    if uncached_input < 0 {
        return Err(VibeSubsetError);
    }
    let non_reasoning_output = usage.output_tokens - usage.reasoning_tokens;
    if non_reasoning_output < 0 {
        return Err(VibeSubsetError);
    }
    Ok(TokenBreakdown {
        input: uncached_input,
        output: non_reasoning_output,
        cache_read: usage.cached_input_tokens,
        cache_write: usage.cache_write_tokens,
        cache_write_1h: 0,
        reasoning: usage.reasoning_tokens,
    })
}

/// Reads `snapshot_sequence` from `CURRENT`: the number of generations Vibe
/// has published. Absent or unparseable counts as 0, matching a fresh store
/// that has published nothing yet — Vibe creates the journal and generations
/// directories lazily at the first publish, so their absence is only
/// legitimate when no generation has been published.
fn read_snapshot_sequence(dir: &Path) -> u64 {
    let Ok(raw) = fs::read(dir.join("CURRENT")) else {
        return 0;
    };
    let Ok(current) = serde_json::from_slice::<Value>(&raw) else {
        return 0;
    };
    current
        .get("snapshot_sequence")
        .and_then(Value::as_u64)
        .unwrap_or(0)
}

/// One generation's claim over a journal sequence range, with the model its
/// runtime state recorded.
struct VibeSegment {
    first_sequence: u64,
    model: Option<String>,
}

/// Parses one unified-store directory into deduplicated completions.
pub fn parse_vibe_store(dir: &Path) -> VibeParseOutcome {
    let status = vibe_store_status(dir);
    if status != VibeStoreStatus::Ready {
        return VibeParseOutcome {
            status,
            ..Default::default()
        };
    }

    let session_model = read_session_model(dir);
    let snapshot_sequence = read_snapshot_sequence(dir);
    let mut incomplete_records = 0u64;
    let segments = read_segments(dir, snapshot_sequence, &mut incomplete_records);

    let mut seen: HashSet<String> = HashSet::new();
    let mut completions = Vec::new();

    // Fail closed on unreadable or missing history. A store whose CURRENT
    // declares published generations (snapshot_sequence > 0) must still have
    // its journal directory on disk with records in it; any read failure, or
    // a missing or empty directory where history is expected, marks coverage
    // incomplete instead of presenting partial usage as complete. Only a
    // fresh store's missing directory (snapshot_sequence 0) is benign.
    let mut journal_files: Vec<std::path::PathBuf> = Vec::new();
    match fs::read_dir(dir.join("journal")) {
        Ok(rd) => {
            let mut entry_error = false;
            for entry in rd {
                match entry {
                    Ok(entry) => {
                        let path = entry.path();
                        if path.extension().is_some_and(|e| e == "jsonl") {
                            journal_files.push(path);
                        }
                    }
                    Err(_) => entry_error = true,
                }
            }
            if entry_error {
                incomplete_records += 1;
            }
            if journal_files.is_empty() && snapshot_sequence > 0 {
                // History was expected but no journal records survive:
                // rotated or deleted away entirely.
                incomplete_records += 1;
            }
        }
        Err(e) => {
            if e.kind() != std::io::ErrorKind::NotFound || snapshot_sequence > 0 {
                incomplete_records += 1;
            }
        }
    }
    journal_files.sort();

    // Journal files are numbered per store starting at 1, and Vibe rotation
    // keeps only the newest files, deleting early history. When the oldest
    // surviving file is not the first, earlier completions are gone from
    // disk: the remaining totals would undercount, so coverage counts as
    // incomplete and readers fail closed instead of presenting partial usage
    // as complete (the collector preserves prior claims for non-ready
    // targets instead of replacing them).
    if journal_files
        .iter()
        .filter_map(|p| journal_file_sequence(p))
        .min()
        .is_some_and(|min| min > 1)
    {
        incomplete_records += 1;
    }

    for path in journal_files {
        let Ok(file) = fs::File::open(&path) else {
            incomplete_records += 1;
            continue;
        };
        let mut reader = std::io::BufReader::new(file);
        let mut record = Vec::with_capacity(8 * 1024);
        loop {
            match read_bounded_jsonl_record(&mut reader, &mut record, MAX_JSONL_RECORD_BYTES) {
                Ok(BoundedRecordRead::Eof) => break,
                Ok(BoundedRecordRead::Oversized) => {
                    incomplete_records += 1;
                    break;
                }
                Ok(BoundedRecordRead::Line) => {}
                Err(_) => {
                    incomplete_records += 1;
                    break;
                }
            }
            if record.iter().all(u8::is_ascii_whitespace) {
                continue;
            }
            let Ok(value) = serde_json::from_slice::<Value>(&record) else {
                incomplete_records += 1;
                continue;
            };
            let Some((action_id, usage_obj, sequence)) = extract_completion(&value) else {
                continue;
            };
            if action_id.is_empty() {
                incomplete_records += 1;
                continue;
            }
            if !seen.insert(action_id.clone()) {
                // Mirrored record (core_input echoes action_result, or a
                // replayed journal): count the action once.
                continue;
            }
            let Some(usage) = usage_obj else {
                incomplete_records += 1;
                continue;
            };
            if normalize_vibe_usage(&usage).is_err() {
                incomplete_records += 1;
                continue;
            }
            let (model, model_conflicted) = resolve_model(sequence, &segments, &session_model);
            completions.push(VibeCompletion {
                action_id,
                usage,
                model,
                model_conflicted,
                sequence,
            });
        }
    }

    VibeParseOutcome {
        status: VibeStoreStatus::Ready,
        completions,
        incomplete_records,
    }
}

/// Parses the per-store sequence number from a journal file name
/// ("0000000000000083.jsonl" -> 83). Non-numeric names yield None.
fn journal_file_sequence(path: &Path) -> Option<u64> {
    path.file_stem()?.to_str()?.parse::<u64>().ok()
}

/// Extracts `(action_id, usage, sequence)` from a journal record. Returns
/// `None` for record types that are not completion records. A completion
/// record whose usage payload is absent or malformed yields `None` usage so
/// the caller can mark coverage incomplete.
fn extract_completion(value: &Value) -> Option<(String, Option<VibeUsage>, u64)> {
    let record_type = value.get("type")?.as_str()?;
    let payload = value.get("payload")?;
    let sequence = value.get("sequence").and_then(Value::as_u64).unwrap_or(0);
    match record_type {
        "action_result" => {
            let result = payload.get("result")?;
            // Only LLM completion results carry token usage. Tool results,
            // hook outputs, filesystem events and failed tools are normal
            // journal records without usage; counting them as incomplete
            // coverage would fail the whole store closed on every session
            // that used a tool. Unknown types keep the usage-based rule
            // below so a record that does carry usage is never dropped.
            if let Some(t) = result.get("type").and_then(Value::as_str) {
                if matches!(
                    t,
                    "tool_succeeded" | "tool_failed" | "hook_completed" | "filesystem_succeeded"
                ) {
                    return None;
                }
            }
            let action_id = payload
                .get("action_id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            let inner = result.get("result").unwrap_or(result);
            let usage = inner.get("usage").map(vibe_usage_from);
            Some((action_id, usage, sequence))
        }
        "core_input" => {
            let command = payload.get("input")?.get("command")?;
            // Only command records that echo a completion result carry usage.
            let result = command.get("result")?;
            if result.get("usage").is_none() {
                return None;
            }
            let action_id = command
                .get("action_id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            let usage = result.get("usage").map(vibe_usage_from);
            Some((action_id, usage, sequence))
        }
        _ => None,
    }
}

/// Reads raw Vibe token counts from a usage object. Absent fields default to
/// zero, matching Vibe's own serde defaults.
fn vibe_usage_from(value: &Value) -> VibeUsage {
    let get = |key: &str| value.get(key).and_then(Value::as_i64).unwrap_or(0);
    VibeUsage {
        input_tokens: get("input_tokens"),
        cached_input_tokens: get("cached_input_tokens"),
        cache_write_tokens: get("cache_write_tokens"),
        output_tokens: get("output_tokens"),
        reasoning_tokens: get("reasoning_tokens"),
    }
}

/// Reads the session-level fallback model from `meta.json`
/// `config.active_model`.
fn read_session_model(dir: &Path) -> Option<String> {
    let raw = fs::read(dir.join("meta.json")).ok()?;
    let meta = serde_json::from_slice::<Value>(&raw).ok()?;
    meta.get("config")
        .and_then(|c| c.get("active_model"))
        .and_then(Value::as_str)
        .map(str::to_string)
}

/// Reads per-generation segments: each `generations/*/manifest.json` declares
/// the journal sequence its recovery segment starts at, and the sibling
/// `runtime-state.json` records the model in `session_metadata.active_model`.
/// Uses the same fail-closed rules as the journal read: an unreadable
/// directory, an entry error, or an empty directory where published history
/// is expected marks coverage incomplete via `incomplete_records`.
fn read_segments(
    dir: &Path,
    snapshot_sequence: u64,
    incomplete_records: &mut u64,
) -> Vec<VibeSegment> {
    let mut segments = Vec::new();
    match fs::read_dir(dir.join("generations")) {
        Ok(rd) => {
            let mut entries = 0u64;
            let mut entry_error = false;
            for entry in rd {
                let Ok(entry) = entry else {
                    entry_error = true;
                    continue;
                };
                entries += 1;
                let gen_dir = entry.path();
                let first_sequence = fs::read(gen_dir.join("manifest.json"))
                    .ok()
                    .and_then(|raw| serde_json::from_slice::<Value>(&raw).ok())
                    .and_then(|m| {
                        m.get("recovery_journal_segment")
                            .and_then(|s| s.get("first_sequence"))
                            .and_then(Value::as_u64)
                    });
                let Some(first_sequence) = first_sequence else {
                    continue;
                };
                let model = fs::read(gen_dir.join("runtime-state.json"))
                    .ok()
                    .and_then(|raw| serde_json::from_slice::<Value>(&raw).ok())
                    .and_then(|rs| {
                        rs.get("session_metadata")
                            .and_then(|s| s.get("active_model"))
                            .and_then(Value::as_str)
                            .map(str::to_string)
                    });
                segments.push(VibeSegment {
                    first_sequence,
                    model,
                });
            }
            if entry_error {
                *incomplete_records += 1;
            }
            if entries == 0 && snapshot_sequence > 0 {
                // History was expected but no generation directories
                // survive: rotated or deleted away entirely.
                *incomplete_records += 1;
            }
        }
        Err(e) => {
            if e.kind() != std::io::ErrorKind::NotFound || snapshot_sequence > 0 {
                *incomplete_records += 1;
            }
        }
    }
    segments.sort_by_key(|s| s.first_sequence);
    segments
}

/// Resolves the model for a record at `sequence`. The generations with the
/// latest segment start at or before the sequence cover it; several covering
/// generations with different models are conflicting evidence and yield an
/// unknown model. When no generation covers the sequence, or the covering
/// generation recorded no model, the session-level fallback applies.
fn resolve_model(
    sequence: u64,
    segments: &[VibeSegment],
    session_model: &Option<String>,
) -> (Option<String>, bool) {
    let Some(max_start) = segments
        .iter()
        .filter(|s| s.first_sequence <= sequence)
        .map(|s| s.first_sequence)
        .max()
    else {
        return (session_model.clone(), false);
    };
    let models: HashSet<&str> = segments
        .iter()
        .filter(|s| s.first_sequence == max_start)
        .filter_map(|s| s.model.as_deref())
        .collect();
    if models.len() > 1 {
        return (None, true);
    }
    match models.iter().next() {
        Some(model) => (Some((*model).to_string()), false),
        None => (session_model.clone(), false),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// Builds a minimal store directory under the system temp dir and
    /// returns its path. The directory is named after the session_id written
    /// into CURRENT, matching the identity join the reader enforces;
    /// `current_format` controls the version gate.
    fn write_store(current_format: &str, files: &[(&str, String)]) -> std::path::PathBuf {
        write_store_full(current_format, Some(1), Some(10), files)
    }

    /// Variant of [`write_store`] with explicit `snapshot_sequence` and
    /// `store_format_minor` in CURRENT; `None` omits the field entirely.
    fn write_store_full(
        current_format: &str,
        snapshot_sequence: Option<u64>,
        store_format_minor: Option<u64>,
        files: &[(&str, String)],
    ) -> std::path::PathBuf {
        let session_id = unique_session_id();
        let dir = std::env::temp_dir().join(&session_id);
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let mut current = json!({
            "generation": "0000000000000001",
            "session_id": session_id,
            "store_format": current_format,
        });
        if let Some(snapshot_sequence) = snapshot_sequence {
            current["snapshot_sequence"] = json!(snapshot_sequence);
        }
        if let Some(store_format_minor) = store_format_minor {
            current["store_format_minor"] = json!(store_format_minor);
        }
        fs::write(dir.join("CURRENT"), current.to_string()).unwrap();
        for (rel, content) in files {
            let path = dir.join(rel);
            fs::create_dir_all(path.parent().unwrap()).unwrap();
            fs::write(&path, content).unwrap();
        }
        dir
    }

    /// UUID-shaped unique session id per call so parallel tests never share
    /// a store directory.
    fn unique_session_id() -> String {
        use std::sync::atomic::{AtomicU64, Ordering};
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let n = COUNTER.fetch_add(1, Ordering::Relaxed) as u128;
        let hex = format!("{:032x}", (nanos & 0xffffffff_ffffffff) ^ (n << 64));
        format!(
            "{}-{}-{}-{}-{}",
            &hex[0..8],
            &hex[8..12],
            &hex[12..16],
            &hex[16..20],
            &hex[20..32]
        )
    }

    fn usage_json(input: i64, cached: i64, cache_write: i64, output: i64, reasoning: i64) -> Value {
        json!({
            "input_tokens": input,
            "cached_input_tokens": cached,
            "cache_write_tokens": cache_write,
            "output_tokens": output,
            "reasoning_tokens": reasoning,
            "total_tokens": input + output,
        })
    }

    fn action_result_record(seq: u64, action_id: &str, usage: &Value) -> String {
        json!({
            "sequence": seq,
            "type": "action_result",
            "payload": {
                "action_id": action_id,
                "state": "succeeded",
                "result": {
                    "action_id": action_id,
                    "type": "completion_succeeded",
                    "result": {
                        "finish_reason": "stop",
                        "parts": [],
                        "usage": usage,
                    }
                }
            }
        })
        .to_string()
    }

    fn core_input_mirror_record(seq: u64, action_id: &str, usage: &Value) -> String {
        json!({
            "sequence": seq,
            "type": "core_input",
            "payload": {
                "input": {
                    "command": {
                        "action_id": action_id,
                        "type": "completion_succeeded",
                        "result": {
                            "finish_reason": "stop",
                            "parts": [],
                            "usage": usage,
                        }
                    }
                }
            }
        })
        .to_string()
    }

    fn journal_line(records: &[String]) -> String {
        records.join("\n") + "\n"
    }

    #[test]
    fn mirrored_action_records_count_once() {
        let usage = usage_json(1000, 200, 100, 300, 50);
        let dir = write_store(
            VIBE_STORE_FORMAT,
            &[(
                "journal/0000000000000001.jsonl",
                journal_line(&[
                    action_result_record(5, "action-aaa", &usage),
                    core_input_mirror_record(6, "action-aaa", &usage),
                ]),
            )],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert_eq!(
            outcome.completions.len(),
            1,
            "mirrored records sharing an action_id must count once"
        );
        assert_eq!(outcome.completions[0].action_id, "action-aaa");
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn distinct_actions_with_identical_tokens_count_twice() {
        let usage = usage_json(1000, 200, 100, 300, 50);
        let dir = write_store(
            VIBE_STORE_FORMAT,
            &[(
                "journal/0000000000000001.jsonl",
                journal_line(&[
                    action_result_record(5, "action-bbb", &usage),
                    action_result_record(7, "action-ccc", &usage),
                ]),
            )],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(
            outcome.completions.len(),
            2,
            "distinct action_ids must never merge, even with identical token counts"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn normalization_keeps_subsets_counted_once() {
        let usage = VibeUsage {
            input_tokens: 1000,
            cached_input_tokens: 200,
            cache_write_tokens: 100,
            output_tokens: 300,
            reasoning_tokens: 50,
        };
        let breakdown = normalize_vibe_usage(&usage).unwrap();
        assert_eq!(breakdown.input, 700, "uncached input = 1000 - 200 - 100");
        assert_eq!(breakdown.cache_read, 200);
        assert_eq!(breakdown.cache_write, 100);
        assert_eq!(breakdown.output, 250, "non-reasoning output = 300 - 50");
        assert_eq!(breakdown.reasoning, 50);
        assert_eq!(
            breakdown.total(),
            1300,
            "total must equal Vibe's input + output exactly"
        );
    }

    #[test]
    fn invalid_subset_relationships_are_rejected() {
        let cached_exceeds = VibeUsage {
            input_tokens: 100,
            cached_input_tokens: 80,
            cache_write_tokens: 50,
            output_tokens: 10,
            reasoning_tokens: 0,
        };
        assert_eq!(
            normalize_vibe_usage(&cached_exceeds),
            Err(VibeSubsetError),
            "cached + cache-write exceeding input is invalid"
        );
        let reasoning_exceeds = VibeUsage {
            input_tokens: 100,
            cached_input_tokens: 0,
            cache_write_tokens: 0,
            output_tokens: 100,
            reasoning_tokens: 150,
        };
        assert_eq!(
            normalize_vibe_usage(&reasoning_exceeds),
            Err(VibeSubsetError),
            "reasoning exceeding output is invalid"
        );
    }

    #[test]
    fn invalid_subsets_mark_coverage_incomplete() {
        let bad = usage_json(100, 80, 50, 10, 0);
        let good = usage_json(1000, 0, 0, 300, 0);
        let mut files: Vec<(String, String)> = vec![(
            "journal/0000000000000001.jsonl".to_string(),
            journal_line(&[
                action_result_record(5, "action-bad", &bad),
                action_result_record(7, "action-good", &good),
            ]),
        )];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions.len(), 1, "only the valid record counts");
        assert_eq!(outcome.incomplete_records, 1);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn unknown_store_version_fails_closed() {
        let dir = write_store("mistral.vibe.unified-session-store/v2", &[]);
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Unsupported);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Unsupported);
        assert!(outcome.completions.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    // --- store format minor gate ---------------------------------------------------

    #[test]
    fn store_format_minor_above_ceiling_fails_closed() {
        // Minor 12 is the append-only log layout this reader cannot parse;
        // anything above the readable ceiling must fail closed as
        // unsupported rather than be silently misread.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(1), Some(12), &[]);
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Unsupported);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Unsupported);
        assert!(outcome.completions.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn store_format_minor_at_ceiling_remains_readable() {
        // Minor 11 is gzip-compressed pooled chunks only, which this reader
        // never reads, so it stays readable.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), Some(11), &[]);
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Ready);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn store_format_minor_absent_remains_readable() {
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), None, &[]);
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Ready);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn missing_current_file_is_missing() {
        let dir = std::env::temp_dir().join(format!(
            "vibe-store-test-missing-{}-{:?}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Missing);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn corrupt_current_file_fails_closed() {
        let dir = std::env::temp_dir().join(unique_session_id());
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        fs::write(dir.join("CURRENT"), b"not-json").unwrap();
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Unsupported);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Unsupported);
        assert!(outcome.completions.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn mismatched_session_id_fails_closed() {
        let dir = std::env::temp_dir().join(unique_session_id());
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let current = json!({
            "generation": "0000000000000001",
            "session_id": unique_session_id(),
            "snapshot_sequence": 1,
            "store_format": VIBE_STORE_FORMAT,
            "store_format_minor": 10,
        });
        fs::write(dir.join("CURRENT"), current.to_string()).unwrap();
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Unsupported);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Unsupported);
        assert!(outcome.completions.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn missing_session_id_fails_closed() {
        let dir = std::env::temp_dir().join(unique_session_id());
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let current = json!({
            "generation": "0000000000000001",
            "snapshot_sequence": 1,
            "store_format": VIBE_STORE_FORMAT,
            "store_format_minor": 10,
        });
        fs::write(dir.join("CURRENT"), current.to_string()).unwrap();
        assert_eq!(vibe_store_status(&dir), VibeStoreStatus::Unsupported);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Unsupported);
        assert!(outcome.completions.is_empty());
        let _ = fs::remove_dir_all(&dir);
    }

    fn meta_with_model(model: &str) -> String {
        json!({
            "session_id": "11111111-1111-1111-1111-111111111111",
            "config": { "active_model": model }
        })
        .to_string()
    }

    fn generation_files(seq: u64, first_sequence: u64, model: &str) -> Vec<(String, String)> {
        let gen_dir = format!("{:016}", seq);
        vec![
            (
                format!("generations/{gen_dir}/manifest.json"),
                json!({
                    "generation": seq,
                    "recovery_journal_segment": {
                        "first_sequence": first_sequence,
                        "path": "journal/0000000000000001.jsonl"
                    }
                })
                .to_string(),
            ),
            (
                format!("generations/{gen_dir}/runtime-state.json"),
                json!({ "session_metadata": { "active_model": model } }).to_string(),
            ),
        ]
    }

    #[test]
    fn generation_model_beats_session_metadata() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let mut files: Vec<(String, String)> = vec![
            ("meta.json".to_string(), meta_with_model("session-model")),
            (
                "journal/0000000000000001.jsonl".to_string(),
                journal_line(&[action_result_record(5, "action-aaa", &usage)]),
            ),
        ];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions.len(), 1);
        assert_eq!(
            outcome.completions[0].model.as_deref(),
            Some("gen-model"),
            "per-generation runtime state wins over session metadata"
        );
        assert!(!outcome.completions[0].model_conflicted);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn missing_generation_evidence_falls_back_to_session_model() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let dir = write_store(
            VIBE_STORE_FORMAT,
            &[
                ("meta.json", meta_with_model("session-model")),
                (
                    "journal/0000000000000001.jsonl",
                    journal_line(&[action_result_record(5, "action-aaa", &usage)]),
                ),
            ],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions[0].model.as_deref(), Some("session-model"));
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn conflicting_generation_evidence_yields_unknown_model() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let mut files: Vec<(String, String)> = vec![
            ("meta.json".to_string(), meta_with_model("session-model")),
            (
                "journal/0000000000000001.jsonl".to_string(),
                journal_line(&[action_result_record(5, "action-aaa", &usage)]),
            ),
        ];
        // Two generations claim overlapping segments with different models.
        files.extend(generation_files(1, 1, "model-one"));
        files.extend(generation_files(2, 1, "model-two"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions.len(), 1);
        assert_eq!(
            outcome.completions[0].model, None,
            "conflicting evidence must not guess a model"
        );
        assert!(outcome.completions[0].model_conflicted);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn no_model_evidence_yields_unknown_model() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let dir = write_store(
            VIBE_STORE_FORMAT,
            &[(
                "journal/0000000000000001.jsonl",
                journal_line(&[action_result_record(5, "action-aaa", &usage)]),
            )],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions[0].model, None);
        let _ = fs::remove_dir_all(&dir);
    }

    // --- records without action identity ------------------------------------------

    #[test]
    fn usage_without_action_id_is_incomplete_not_counted() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        // action_result without payload.action_id
        let record = json!({
            "sequence": 5,
            "type": "action_result",
            "payload": {
                "state": "succeeded",
                "result": { "result": { "usage": usage } }
            }
        })
        .to_string();
        let mut files: Vec<(String, String)> = vec![(
            "journal/0000000000000001.jsonl".to_string(),
            journal_line(&[record]),
        )];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert!(outcome.completions.is_empty());
        assert_eq!(outcome.incomplete_records, 1);
        let _ = fs::remove_dir_all(&dir);
    }

    // --- non-completion action results must not poison coverage -------------------

    /// Builds an action_result record with a real journal result type and
    /// inner payload, matching the shapes Vibe actually writes.
    fn typed_action_result_record(seq: u64, action_id: &str, result_type: &str, inner: Value) -> String {
        json!({
            "sequence": seq,
            "type": "action_result",
            "payload": {
                "action_id": action_id,
                "state": "succeeded",
                "result": {
                    "action_id": action_id,
                    "type": result_type,
                    "result": inner,
                }
            }
        })
        .to_string()
    }

    #[test]
    fn tool_hook_and_filesystem_results_do_not_poison_coverage() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let mut files: Vec<(String, String)> = vec![(
            "journal/0000000000000001.jsonl".to_string(),
            journal_line(&[
                action_result_record(5, "action-llm", &usage),
                typed_action_result_record(
                    6,
                    "action-tool",
                    "tool_succeeded",
                    json!({"_meta": {}, "content": [], "structured_content": null, "type": "success"}),
                ),
                typed_action_result_record(
                    7,
                    "action-hook",
                    "hook_completed",
                    json!({"hook": "session-end", "output": "ok"}),
                ),
                typed_action_result_record(
                    8,
                    "action-fs",
                    "filesystem_succeeded",
                    json!({"model_path": "/models/x", "type": "load"}),
                ),
                typed_action_result_record(
                    9,
                    "action-tool-failed",
                    "tool_failed",
                    json!({"content": [], "error": "boom", "type": "error"}),
                ),
            ]),
        )];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions.len(), 1, "only the LLM completion counts");
        assert_eq!(
            outcome.incomplete_records, 0,
            "normal tool/hook/filesystem records are not coverage gaps"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn completion_record_without_usage_still_marks_coverage_incomplete() {
        // A completion-typed record that lost its usage payload is a real
        // coverage gap and must keep failing the store closed.
        let mut files: Vec<(String, String)> = vec![(
            "journal/0000000000000001.jsonl".to_string(),
            journal_line(&[typed_action_result_record(
                5,
                "action-llm",
                "completion_succeeded",
                json!({"finish_reason": "stop", "parts": []}),
            )]),
        )];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert!(outcome.completions.is_empty());
        assert_eq!(outcome.incomplete_records, 1);
        let _ = fs::remove_dir_all(&dir);
    }

    // --- journal rotation -----------------------------------------------------------

    #[test]
    fn rotated_journal_marks_coverage_incomplete() {
        // Vibe rotation deletes early journal files; a store whose oldest
        // surviving file is not the first has lost history, so coverage must
        // fail closed rather than present the surviving totals as complete.
        let usage = usage_json(1000, 0, 0, 300, 0);
        let dir = write_store(
            VIBE_STORE_FORMAT,
            &[(
                "journal/0000000000000083.jsonl",
                journal_line(&[action_result_record(5, "action-llm", &usage)]),
            )],
        );
        let outcome = parse_vibe_store(&dir);
        assert!(
            outcome.incomplete_records > 0,
            "a rotated journal must signal incomplete coverage"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn intact_journal_from_file_one_is_not_rotation() {
        let usage = usage_json(1000, 0, 0, 300, 0);
        let mut files: Vec<(String, String)> = vec![
            (
                "journal/0000000000000001.jsonl".to_string(),
                journal_line(&[action_result_record(5, "action-a", &usage)]),
            ),
            (
                "journal/0000000000000083.jsonl".to_string(),
                journal_line(&[action_result_record(6, "action-b", &usage)]),
            ),
        ];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store(VIBE_STORE_FORMAT, &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.completions.len(), 2);
        assert_eq!(outcome.incomplete_records, 0);
        let _ = fs::remove_dir_all(&dir);
    }

    // --- fail-closed history reads ------------------------------------------------

    #[test]
    fn missing_journal_dir_with_published_history_marks_coverage_incomplete() {
        // CURRENT declares a published generation, so journal history is
        // expected on disk; its absence must fail closed instead of reading
        // as a zero-usage store.
        let files = generation_files(1, 1, "gen-model");
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(1), Some(10), &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert!(outcome.completions.is_empty());
        assert_eq!(
            outcome.incomplete_records, 1,
            "a missing journal with snapshot_sequence > 0 must signal incomplete coverage"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn journal_path_as_regular_file_marks_coverage_incomplete() {
        // read_dir fails when journal is a regular file; any read error
        // beyond a fresh store's legitimately missing directory must fail
        // closed. Tests run as root, so EACCES is simulated with
        // NotADirectory here.
        let mut files: Vec<(String, String)> = vec![(
            "journal".to_string(),
            "not a directory".to_string(),
        )];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(1), Some(10), &refs);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert_eq!(
            outcome.incomplete_records, 1,
            "an unreadable journal directory must signal incomplete coverage"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn journal_read_error_fails_closed_even_without_published_history() {
        // Only NotFound on a fresh store (snapshot_sequence 0) is benign; any
        // other read error fails closed regardless of published history.
        let dir = write_store_full(
            VIBE_STORE_FORMAT,
            Some(0),
            Some(10),
            &[("journal", "not a directory".to_string())],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert_eq!(outcome.incomplete_records, 1);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fresh_store_with_zero_snapshot_sequence_is_ready() {
        // Vibe creates journal/ and generations/ lazily at the first
        // generation publish, so a fresh store legitimately has neither.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), Some(10), &[]);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert!(outcome.completions.is_empty());
        assert_eq!(outcome.incomplete_records, 0);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fresh_store_without_snapshot_sequence_is_ready() {
        let dir = write_store_full(VIBE_STORE_FORMAT, None, Some(10), &[]);
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert!(outcome.completions.is_empty());
        assert_eq!(outcome.incomplete_records, 0);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn missing_generations_dir_with_published_history_marks_coverage_incomplete() {
        // The journal survives but the generations directory is gone, so
        // per-generation model evidence is unreadable: coverage must fail
        // closed rather than present the surviving totals as complete.
        let usage = usage_json(1000, 0, 0, 300, 0);
        let dir = write_store_full(
            VIBE_STORE_FORMAT,
            Some(1),
            Some(10),
            &[(
                "journal/0000000000000001.jsonl",
                journal_line(&[action_result_record(5, "action-aaa", &usage)]),
            )],
        );
        let outcome = parse_vibe_store(&dir);
        assert_eq!(outcome.status, VibeStoreStatus::Ready);
        assert_eq!(outcome.completions.len(), 1);
        assert_eq!(
            outcome.incomplete_records, 1,
            "missing generations with snapshot_sequence > 0 must signal incomplete coverage"
        );
        let _ = fs::remove_dir_all(&dir);
    }
}
