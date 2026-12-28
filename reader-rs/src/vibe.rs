//! Mistral Vibe unified-session-store reader (task 01 of
//! docs/plans/mistral-vibe-session-cost).
//!
//! Parses `$VIBE_HOME/logs/session/unified/<uuid>/` stores:
//! version-gated on the `CURRENT` file's `store_format`, deduplicates
//! mirrored completions by `action_id` (never by token values), normalizes
//! Vibe's token subsets into [`TokenBreakdown`] without double-counting, and
//! resolves the model per generation from `runtime-state.json`
//! `session_metadata.active_model` with `meta.json` `config.active_model` as
//! fallback. If Vibe rotates the first journal, its saved projection can
//! still supply committed token counts with partial coverage.

use std::collections::{HashMap, HashSet};
use std::io::{self, BufReader, Read};
use std::path::{Path, PathBuf};
use std::time::UNIX_EPOCH;

use cap_fs_ext::{DirExt, FollowSymlinks, OpenOptionsFollowExt};
use cap_std::ambient_authority;
use cap_std::fs::{Dir, File, OpenOptions};
use serde::Deserialize;
use serde_json::Value;
use sha2::{Digest, Sha256};
use tokscale_core::TokenBreakdown;

use crate::{BoundedRecordRead, MAX_JSONL_RECORD_BYTES, read_bounded_jsonl_record};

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
const MAX_DOCUMENT_BYTES: u64 = 64 * 1024 * 1024;
const MAX_STORE_ENTRIES: usize = 1024;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum VibeStoreStatus {
    Unsupported,
    Missing,
    ReadFailed,
}

/// Raw token counts as Vibe records them. `input_tokens` already includes
/// cached and cache-write subsets; `output_tokens` already includes
/// reasoning.
#[derive(Debug, Clone, Copy, Default, Deserialize, PartialEq, Eq)]
pub struct VibeUsage {
    pub input_tokens: i64,
    #[serde(default)]
    pub cached_input_tokens: i64,
    #[serde(default)]
    pub cache_write_tokens: i64,
    pub output_tokens: i64,
    #[serde(default)]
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
    pub completions: Vec<VibeCompletion>,
    pub committed_usage: Option<VibeCommittedUsage>,
    /// Records that carried usage but no stable action identity, or whose
    /// subset relationships were invalid. Coverage is incomplete by this
    /// count; totals must not be invented for these records.
    pub incomplete_records: u64,
}

/// Marker for invalid subset relationships (cached + cache-write exceeding
/// input, or reasoning exceeding output).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct VibeSubsetError;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct VibeCommittedUsage {
    pub total: i64,
    pub cache_read: i64,
}

#[derive(Deserialize, PartialEq, Eq)]
struct Current {
    session_id: String,
    store_format: String,
    store_format_minor: Option<u64>,
    #[serde(default)]
    snapshot_sequence: u64,
    generation: Option<String>,
    manifest_sha256: Option<String>,
}

pub struct VibeStore {
    dir: Dir,
    id: String,
}

impl VibeStore {
    pub fn open(home: &Path, id: &str) -> Result<Self, VibeStoreStatus> {
        let home = Dir::open_ambient_dir(home, ambient_authority()).map_err(store_open_error)?;
        let root = home
            .open_dir_nofollow("logs")
            .and_then(|logs| logs.open_dir_nofollow("session"))
            .and_then(|session| session.open_dir_nofollow("unified"))
            .map_err(store_open_error)?;
        Self::open_from(&root, id)
    }

    fn open_from(root: &Dir, id: &str) -> Result<Self, VibeStoreStatus> {
        let dir = root.open_dir_nofollow(id).map_err(store_open_error)?;
        Ok(Self {
            dir,
            id: id.to_owned(),
        })
    }

    fn current(&self) -> Result<Current, VibeStoreStatus> {
        let raw = read_document(&self.dir, Path::new("CURRENT")).map_err(store_open_error)?;
        let current: Current =
            serde_json::from_slice(&raw).map_err(|_| VibeStoreStatus::Unsupported)?;
        if current.store_format != VIBE_STORE_FORMAT
            || current
                .store_format_minor
                .is_some_and(|minor| !(1..=MAX_READABLE_STORE_FORMAT_MINOR).contains(&minor))
            || current.session_id != self.id
        {
            return Err(VibeStoreStatus::Unsupported);
        }
        Ok(current)
    }

    pub fn read(
        &self,
        metadata_only: bool,
    ) -> Result<(String, Option<VibeParseOutcome>), VibeStoreStatus> {
        let current = self.current()?;
        let fingerprint = self
            .fingerprint()
            .map_err(|_| VibeStoreStatus::ReadFailed)?;
        let outcome = if metadata_only {
            None
        } else {
            let outcome = parse_store(self, &current);
            if outcome.incomplete_records > 0
                || self
                    .fingerprint()
                    .map_err(|_| VibeStoreStatus::ReadFailed)?
                    != fingerprint
            {
                return Err(VibeStoreStatus::ReadFailed);
            }
            Some(outcome)
        };
        if self.current()? != current {
            return Err(VibeStoreStatus::ReadFailed);
        }
        Ok((fingerprint, outcome))
    }

    fn fingerprint(&self) -> io::Result<String> {
        let mut files = Vec::new();
        for name in ["CURRENT", "meta.json"] {
            stamp_file(&self.dir, Path::new(name), name.to_owned(), &mut files)?;
        }
        if let Some(journal) = open_history_dir(&self.dir, "journal")? {
            for name in history_names(&journal, true)? {
                stamp_file(
                    &journal,
                    &name,
                    format!("journal/{}", name.display()),
                    &mut files,
                )?;
            }
        }
        if let Some(generations) = open_history_dir(&self.dir, "generations")? {
            for name in history_names(&generations, false)? {
                let generation = generations.open_dir_nofollow(&name)?;
                for file in [
                    "manifest.json",
                    "runtime-state.json",
                    "projection-state.json",
                ] {
                    stamp_file(
                        &generation,
                        Path::new(file),
                        format!("generations/{}/{file}", name.display()),
                        &mut files,
                    )?;
                }
            }
        }
        files.sort_unstable();
        let mut hasher = Sha256::new();
        for (name, len, modified) in files {
            hasher.update(name.as_bytes());
            hasher.update([0]);
            hasher.update(len.to_be_bytes());
            hasher.update(modified.to_be_bytes());
        }
        Ok(format!("sha256:{:x}", hasher.finalize()))
    }
}

fn store_open_error(error: io::Error) -> VibeStoreStatus {
    if error.kind() == io::ErrorKind::NotFound {
        VibeStoreStatus::Missing
    } else {
        VibeStoreStatus::ReadFailed
    }
}

fn open_history_dir(dir: &Dir, name: &str) -> io::Result<Option<Dir>> {
    match dir.open_dir_nofollow(name) {
        Ok(child) => Ok(Some(child)),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(error),
    }
}

fn open_file(dir: &Dir, name: &Path) -> io::Result<File> {
    let mut options = OpenOptions::new();
    options.read(true);
    options.follow(FollowSymlinks::No);
    #[cfg(unix)]
    {
        use cap_std::fs::OpenOptionsExt;
        // Verify the type on the open handle without blocking on a FIFO.
        options.custom_flags(libc::O_NONBLOCK);
    }
    let file = dir.open_with(name, &options)?;
    if !file.metadata()?.is_file() {
        return Err(io::Error::other("Vibe store entry is not a regular file"));
    }
    Ok(file)
}

fn read_document(dir: &Dir, name: &Path) -> io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    open_file(dir, name)?
        .take(MAX_DOCUMENT_BYTES + 1)
        .read_to_end(&mut bytes)?;
    if bytes.len() as u64 > MAX_DOCUMENT_BYTES {
        return Err(io::Error::other(
            "Vibe store document exceeds its size limit",
        ));
    }
    Ok(bytes)
}

fn stamp_file(
    dir: &Dir,
    name: &Path,
    relative: String,
    files: &mut Vec<(String, u64, u128)>,
) -> io::Result<()> {
    let metadata = match dir.symlink_metadata(name) {
        Ok(metadata) if metadata.is_file() => metadata,
        Ok(_) => return Err(io::Error::other("Vibe store entry is not a regular file")),
        Err(error) if error.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(error) => return Err(error),
    };
    let modified = metadata
        .modified()?
        .into_std()
        .duration_since(UNIX_EPOCH)
        .map_err(io::Error::other)?
        .as_nanos();
    files.push((relative, metadata.len(), modified));
    Ok(())
}

fn history_names(dir: &Dir, journal: bool) -> io::Result<Vec<PathBuf>> {
    let mut names = Vec::new();
    for (index, entry) in dir.entries()?.enumerate() {
        if index >= MAX_STORE_ENTRIES {
            return Err(io::Error::other(
                "Vibe store history exceeds its entry limit",
            ));
        }
        let name = PathBuf::from(entry?.file_name());
        let valid = if journal {
            name.extension()
                .is_some_and(|extension| extension == "jsonl")
                && journal_file_sequence(&name).is_some()
        } else {
            name.to_str().is_some_and(is_generation_name)
        };
        if valid {
            names.push(name);
        }
    }
    names.sort_unstable();
    Ok(names)
}

fn is_generation_name(value: &str) -> bool {
    value.len() == 16 && value.bytes().all(|byte| byte.is_ascii_digit())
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
    let uncached_input = usage
        .input_tokens
        .checked_sub(usage.cached_input_tokens)
        .and_then(|input| input.checked_sub(usage.cache_write_tokens))
        .ok_or(VibeSubsetError)?;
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

/// One generation's claim over a journal sequence range, with the model its
/// runtime state recorded.
struct VibeSegment {
    first_sequence: u64,
    model: Option<String>,
}

fn parse_store(store: &VibeStore, current: &Current) -> VibeParseOutcome {
    let mut outcome = VibeParseOutcome::default();
    let session_model = read_session_model(&store.dir);
    let segments = read_segments(
        &store.dir,
        current.snapshot_sequence,
        &mut outcome.incomplete_records,
    );
    let journal = match open_history_dir(&store.dir, "journal") {
        Ok(Some(journal)) => journal,
        Ok(None) if current.snapshot_sequence == 0 => return outcome,
        _ => {
            outcome.incomplete_records += 1;
            return outcome;
        }
    };
    let journal_files = match history_names(&journal, true) {
        Ok(files) => files,
        Err(_) => {
            outcome.incomplete_records += 1;
            return outcome;
        }
    };
    if journal_files.is_empty() && current.snapshot_sequence > 0 {
        outcome.incomplete_records += 1;
        return outcome;
    }

    // Vibe folds the journal into each generation and keeps only two
    // segments. The current projection retains committed token counts after
    // compaction, but no longer identifies each model call or full breakdown.
    if journal_files
        .first()
        .and_then(|path| journal_file_sequence(path))
        .is_some_and(|first| first > 1)
    {
        outcome.committed_usage = read_committed_usage(store, current, &journal);
        if outcome.committed_usage.is_none() {
            outcome.incomplete_records += 1;
        }
        return outcome;
    }

    let mut seen = HashMap::new();
    for path in journal_files {
        let result = visit_journal(&journal, &path, |value| {
            let Some((action_id, usage, sequence)) = extract_completion(value) else {
                return Ok(());
            };
            let Some(usage) = usage.filter(|usage| normalize_vibe_usage(usage).is_ok()) else {
                outcome.incomplete_records += 1;
                return Ok(());
            };
            if action_id.is_empty() || sequence == 0 {
                outcome.incomplete_records += 1;
                return Ok(());
            }
            if let Some(previous) = seen.get(&action_id) {
                if *previous != usage {
                    outcome.incomplete_records += 1;
                }
                return Ok(());
            }
            seen.insert(action_id.clone(), usage);
            let (model, model_conflicted) = resolve_model(sequence, &segments, &session_model);
            outcome.completions.push(VibeCompletion {
                action_id,
                usage,
                model,
                model_conflicted,
                sequence,
            });
            Ok(())
        });
        if result.is_err() {
            outcome.incomplete_records += 1;
        }
    }
    outcome
}

fn visit_journal(
    journal: &Dir,
    path: &Path,
    mut visit: impl FnMut(&Value) -> io::Result<()>,
) -> io::Result<()> {
    let mut reader = BufReader::new(open_file(journal, path)?);
    let mut record = Vec::with_capacity(8 * 1024);
    loop {
        match read_bounded_jsonl_record(&mut reader, &mut record, MAX_JSONL_RECORD_BYTES)? {
            BoundedRecordRead::Eof => return Ok(()),
            BoundedRecordRead::Oversized => {
                return Err(io::Error::other(
                    "Vibe journal record exceeds its size limit",
                ));
            }
            BoundedRecordRead::Line => {}
        }
        // Vibe's writer does not commit the final record until its newline.
        if !record.ends_with(b"\n") {
            return Ok(());
        }
        if !record.iter().all(u8::is_ascii_whitespace) {
            let value: Value = serde_json::from_slice(&record).map_err(io::Error::other)?;
            if value.get("type").and_then(Value::as_str).is_none() {
                return Err(io::Error::other("Vibe journal record has no type"));
            }
            visit(&value)?;
        }
    }
}

fn read_committed_usage(
    store: &VibeStore,
    current: &Current,
    journal: &Dir,
) -> Option<VibeCommittedUsage> {
    let generation = current
        .generation
        .as_deref()
        .filter(|name| is_generation_name(name))?;
    let generation_dir = store
        .dir
        .open_dir_nofollow("generations")
        .ok()?
        .open_dir_nofollow(generation)
        .ok()?;
    let manifest = read_verified_document(
        &generation_dir,
        "manifest.json",
        current.manifest_sha256.as_deref()?,
    )?;
    if manifest.get("session_id")?.as_str()? != store.id
        || manifest.get("generation")?.as_str()? != generation
        || manifest.get("snapshot_sequence")?.as_u64()? != current.snapshot_sequence
    {
        return None;
    }
    let first_sequence = current.snapshot_sequence.checked_add(1)?;
    let journal_name = format!("{first_sequence:016}.jsonl");
    let segment = manifest.get("recovery_journal_segment")?;
    if segment.get("path")?.as_str()? != format!("journal/{journal_name}")
        || segment.get("first_sequence")?.as_u64()? != first_sequence
    {
        return None;
    }
    let descriptor = manifest.get("projection_state")?;
    if descriptor.get("path")?.as_str()? != "projection-state.json" {
        return None;
    }
    let projection = read_verified_document(
        &generation_dir,
        "projection-state.json",
        descriptor.get("sha256")?.as_str()?,
    )?;
    if projection.get("projection_state_version")?.as_u64()? != 1
        || projection.get("session_id")?.as_str()? != store.id
        || projection.get("snapshot_sequence")?.as_u64()? != current.snapshot_sequence
    {
        return None;
    }
    let mut usage = committed_projection_usage(projection.get("snapshot")?, &store.id).ok()?;
    let mut next_sequence = first_sequence;
    visit_journal(journal, Path::new(&journal_name), |value| {
        if value.get("sequence").and_then(Value::as_u64) != Some(next_sequence) {
            return Err(io::Error::other("Vibe recovery journal has a sequence gap"));
        }
        next_sequence = next_sequence
            .checked_add(1)
            .ok_or_else(|| io::Error::other("Vibe recovery journal sequence overflow"))?;
        let payload = value.get("payload").unwrap_or(&Value::Null);
        let invalid = || io::Error::other("invalid Vibe projection record");
        match value.get("type").and_then(Value::as_str) {
            Some("projection_advanced") => {
                usage = committed_projection_usage(
                    payload.get("snapshot").ok_or_else(invalid)?,
                    &store.id,
                )?;
            }
            Some("projection_delta" | "session_relocated") => {
                for op in payload
                    .get("delta")
                    .and_then(Value::as_array)
                    .ok_or_else(invalid)?
                {
                    if op.get("op").and_then(Value::as_str) == Some("set_envelope") {
                        usage = committed_projection_usage(
                            op.get("state").ok_or_else(invalid)?,
                            &store.id,
                        )?;
                    }
                }
            }
            _ => {}
        }
        Ok(())
    })
    .ok()?;
    usage
}

fn read_verified_document(dir: &Dir, name: &str, digest: &str) -> Option<Value> {
    let raw = read_document(dir, Path::new(name)).ok()?;
    if format!("{:x}", Sha256::digest(&raw)) != digest {
        return None;
    }
    serde_json::from_slice(&raw).ok()
}

fn committed_projection_usage(
    snapshot: &Value,
    id: &str,
) -> io::Result<Option<VibeCommittedUsage>> {
    let session = snapshot.get("session").unwrap_or(&Value::Null);
    if session.get("id").and_then(Value::as_str) != Some(id)
        || snapshot.get("format").and_then(Value::as_str) != Some("harness.public-session-state/v1")
    {
        return Err(io::Error::other("invalid Vibe projection identity"));
    }
    let Some(usage) = session.get("token_usage").filter(|value| !value.is_null()) else {
        return Ok(None);
    };
    let invalid = || io::Error::other("invalid Vibe committed token counts");
    let counts = VibeUsage::deserialize(usage).map_err(io::Error::other)?;
    let total = counts
        .input_tokens
        .checked_add(counts.output_tokens)
        .ok_or_else(invalid)?;
    if usage.get("total_tokens").and_then(Value::as_i64) != Some(total)
        || normalize_vibe_usage(&counts).is_err()
    {
        return Err(invalid());
    }
    Ok(Some(VibeCommittedUsage {
        total,
        cache_read: counts.cached_input_tokens,
    }))
}

/// Journal filenames contain the sequence of their first record.
fn journal_file_sequence(path: &Path) -> Option<u64> {
    let name = path.file_stem()?.to_str()?;
    if !is_generation_name(name) {
        return None;
    }
    name.parse::<u64>().ok().filter(|sequence| *sequence > 0)
}

/// Extracts `(action_id, usage, sequence)` from a journal record. Returns
/// `None` for record types that are not completion records. A completion
/// record whose usage payload is absent or malformed yields `None` usage so
/// the caller can mark coverage incomplete.
fn extract_completion(value: &Value) -> Option<(String, Option<VibeUsage>, u64)> {
    let record_type = value.get("type")?.as_str()?;
    let payload = value.get("payload").unwrap_or(&Value::Null);
    let sequence = value.get("sequence").and_then(Value::as_u64).unwrap_or(0);
    match record_type {
        "action_result" => {
            let result = payload.get("result").unwrap_or(&Value::Null);
            // Only LLM completion results carry token usage. Tool results,
            // hook outputs, filesystem events and failed tools are normal
            // journal records without usage; counting them as incomplete
            // coverage would fail the whole store closed on every session
            // that used a tool. Unknown types keep the usage-based rule
            // below so a record that does carry usage is never dropped.
            if let Some(t) = result.get("type").and_then(Value::as_str) {
                if matches!(
                    t,
                    "tool_succeeded"
                        | "tool_failed"
                        | "hook_completed"
                        | "filesystem_succeeded"
                        | "completion_failed"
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
            let usage = inner.get("usage").and_then(vibe_usage_from);
            Some((action_id, usage, sequence))
        }
        "core_input" => {
            let command = payload.get("input")?.get("command")?;
            // Only command records that echo a completion result carry usage.
            let usage = command.get("result").and_then(|result| result.get("usage"));
            if usage.is_none()
                && command.get("type").and_then(Value::as_str) != Some("completion_succeeded")
            {
                return None;
            }
            let action_id = command
                .get("action_id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            Some((action_id, usage.and_then(vibe_usage_from), sequence))
        }
        _ => None,
    }
}

/// Vibe requires input, output and total. Only subset counts default to zero.
fn vibe_usage_from(value: &Value) -> Option<VibeUsage> {
    let usage = VibeUsage::deserialize(value).ok()?;
    let total = value.get("total_tokens")?.as_i64()?;
    (usage.input_tokens.checked_add(usage.output_tokens)? == total).then_some(usage)
}

/// Reads the session-level fallback model from `meta.json`
/// `config.active_model`.
fn read_session_model(dir: &Dir) -> Option<String> {
    let raw = read_document(dir, Path::new("meta.json")).ok()?;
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
    dir: &Dir,
    snapshot_sequence: u64,
    incomplete_records: &mut u64,
) -> Vec<VibeSegment> {
    let mut segments = Vec::new();
    match open_history_dir(dir, "generations") {
        Ok(Some(generations)) => {
            let entries = match history_names(&generations, false) {
                Ok(entries) => entries,
                Err(_) => {
                    *incomplete_records += 1;
                    return segments;
                }
            };
            if entries.is_empty() && snapshot_sequence > 0 {
                *incomplete_records += 1;
            }
            for name in entries {
                let gen_dir = match generations.open_dir_nofollow(name) {
                    Ok(dir) => dir,
                    Err(_) => {
                        *incomplete_records += 1;
                        continue;
                    }
                };
                let first_sequence = read_document(&gen_dir, Path::new("manifest.json"))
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
                let model = read_document(&gen_dir, Path::new("runtime-state.json"))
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
        }
        Ok(None) if snapshot_sequence == 0 => {}
        _ => *incomplete_records += 1,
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
    use std::fs;

    fn fixture_store(dir: &Path) -> VibeStore {
        let root = Dir::open_ambient_dir(dir.parent().unwrap(), ambient_authority()).unwrap();
        VibeStore::open_from(&root, dir.file_name().unwrap().to_str().unwrap()).unwrap()
    }

    fn vibe_store_status(dir: &Path) -> Result<(), VibeStoreStatus> {
        fixture_store(dir).current().map(|_| ())
    }

    fn parse_vibe_store(dir: &Path) -> VibeParseOutcome {
        let store = fixture_store(dir);
        parse_store(&store, &store.current().unwrap())
    }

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
        let overflowed = VibeUsage {
            cached_input_tokens: i64::MAX,
            cache_write_tokens: i64::MAX,
            ..Default::default()
        };
        assert_eq!(normalize_vibe_usage(&overflowed), Err(VibeSubsetError));
    }

    #[test]
    fn malformed_usage_marks_coverage_incomplete() {
        for usage in [
            Value::Null,
            json!({"output_tokens": 10, "total_tokens": 10}),
            json!({"input_tokens": "100", "output_tokens": 10, "total_tokens": 110}),
            json!({"input_tokens": 100, "output_tokens": 10, "total_tokens": 111}),
            json!({"input_tokens": 100, "output_tokens": 10, "total_tokens": 110, "cached_input_tokens": null}),
        ] {
            let dir = write_store_full(
                VIBE_STORE_FORMAT,
                Some(0),
                Some(10),
                &[(
                    "journal/0000000000000001.jsonl",
                    journal_line(&[action_result_record(1, "completion", &usage)]),
                )],
            );
            let outcome = parse_vibe_store(&dir);
            assert!(outcome.completions.is_empty());
            assert_eq!(outcome.incomplete_records, 1);
            fs::remove_dir_all(&dir).unwrap();
        }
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
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Unsupported));
        let _ = fs::remove_dir_all(&dir);
    }

    // --- store format minor gate ---------------------------------------------------

    #[test]
    fn store_format_minor_above_ceiling_fails_closed() {
        // Minor 12 is the append-only log layout this reader cannot parse;
        // anything above the readable ceiling must fail closed as
        // unsupported rather than be silently misread.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(1), Some(12), &[]);
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Unsupported));
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn store_format_minor_at_ceiling_remains_readable() {
        // Minor 11 is gzip-compressed pooled chunks only, which this reader
        // never reads, so it stays readable.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), Some(11), &[]);
        assert_eq!(vibe_store_status(&dir), Ok(()));
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn store_format_minor_absent_remains_readable() {
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), None, &[]);
        assert_eq!(vibe_store_status(&dir), Ok(()));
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
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Missing));
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn corrupt_current_file_fails_closed() {
        let dir = std::env::temp_dir().join(unique_session_id());
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        fs::write(dir.join("CURRENT"), b"not-json").unwrap();
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Unsupported));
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
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Unsupported));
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
        assert_eq!(vibe_store_status(&dir), Err(VibeStoreStatus::Unsupported));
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
    fn typed_action_result_record(
        seq: u64,
        action_id: &str,
        result_type: &str,
        inner: Value,
    ) -> String {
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
        let mut files: Vec<(String, String)> =
            vec![("journal".to_string(), "not a directory".to_string())];
        files.extend(generation_files(1, 1, "gen-model"));
        let refs: Vec<(&str, String)> = files
            .iter()
            .map(|(a, b)| (a.as_str(), b.clone()))
            .collect();
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(1), Some(10), &refs);
        let outcome = parse_vibe_store(&dir);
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
        assert_eq!(outcome.incomplete_records, 1);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fresh_store_with_zero_snapshot_sequence_is_ready() {
        // Vibe creates journal/ and generations/ lazily at the first
        // generation publish, so a fresh store legitimately has neither.
        let dir = write_store_full(VIBE_STORE_FORMAT, Some(0), Some(10), &[]);
        let outcome = parse_vibe_store(&dir);
        assert!(outcome.completions.is_empty());
        assert_eq!(outcome.incomplete_records, 0);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fresh_store_without_snapshot_sequence_is_ready() {
        let dir = write_store_full(VIBE_STORE_FORMAT, None, Some(10), &[]);
        let outcome = parse_vibe_store(&dir);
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
        assert_eq!(outcome.completions.len(), 1);
        assert_eq!(
            outcome.incomplete_records, 1,
            "missing generations with snapshot_sequence > 0 must signal incomplete coverage"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[test]
    fn store_reader_rejects_symlinked_journal_entries_and_directories() {
        use std::os::unix::fs::symlink;

        let dir = write_store_full(
            VIBE_STORE_FORMAT,
            Some(0),
            Some(10),
            &[("journal/0000000000000001.jsonl", String::new())],
        );
        let store = fixture_store(&dir);
        assert!(store.read(false).is_ok());

        let journal = dir.join("journal");
        let entry = journal.join("0000000000000001.jsonl");
        let alias_target = journal.join("record");
        fs::rename(&entry, &alias_target).unwrap();
        symlink("record", &entry).unwrap();
        assert!(matches!(
            store.read(false),
            Err(VibeStoreStatus::ReadFailed)
        ));

        fs::remove_file(entry).unwrap();
        fs::rename(&journal, dir.join("saved-journal")).unwrap();
        symlink("saved-journal", journal).unwrap();
        assert!(matches!(store.read(true), Err(VibeStoreStatus::ReadFailed)));
        fs::remove_dir_all(&dir).unwrap();
    }
}
