mod history;
mod scoped;
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs::{self, File, OpenOptions};
use std::io::{self, BufRead, BufReader, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
#[cfg(test)]
use std::sync::{Mutex, OnceLock};
use std::time::{SystemTime, UNIX_EPOCH};

use hmac::{Hmac, Mac};
use serde::{Deserialize, Serialize};
use sha2::Sha256;
use tokscale_core::pricing::PricingService;
use tokscale_core::sessions::{CostSource, UnifiedMessage};
use tokscale_core::{BucketTimezone, ClientId, ScannerSettings, TokenBreakdown};
use walkdir::WalkDir;

mod vibe;

const MAX_REQUEST_BYTES: u64 = 8 * 1024 * 1024;
const MAX_RESPONSE_BYTES: usize = 8 * 1024 * 1024;
const MAX_CLAIM_SPOOL_BYTES: u64 = 512 * 1024 * 1024;
const MAX_JSONL_RECORD_BYTES: usize = 16 * 1024 * 1024;
const MAX_TARGETS: usize = 128;
const MAX_MANIFEST_TARGETS: usize = 8_192;
const MAX_KEYLESS_GROUPS_PER_SOURCE: usize = 1_000_000;
const CLAIM_STREAM_VERSION: u32 = 1;
const CODEX_PARSER_SEMANTICS: &str =
    "codex-rollout-claims-v1/tokscale-core-4.23.0+5569a0397b52c6c445e346814747a772fc3c0a11";
const VIBE_PARSER_SEMANTICS: &str =
    "vibe-unified-claims-v1/tokscale-core-4.23.0+5569a0397b52c6c445e346814747a772fc3c0a11";
const SOURCE_HANDLE_DOMAIN: &[u8] = b"kandev.session_cost.source_handle.v1";
const DEDUP_KEY_DOMAIN: &[u8] = b"kandev.session_cost.dedup_key.v1";

#[cfg(test)]
static PARSED_SOURCE_FILES: OnceLock<Mutex<Vec<PathBuf>>> = OnceLock::new();

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Request {
    #[serde(default)]
    provider: String,
    #[serde(default)]
    metadata_only: bool,
    #[serde(default)]
    claim_stream_version: Option<u32>,
    #[serde(default)]
    namespace_key: Vec<u8>,
    #[serde(default)]
    claim_output_path: Option<PathBuf>,
    #[serde(default)]
    discovery_entry_limit: Option<usize>,
    // Reads only the requested sessions of clients with a session-scoped reader.
    #[serde(default)]
    bounded: bool,
    targets: Vec<Target>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Target {
    #[serde(default)]
    client: String,
    key: String,
    transcript_id: String,
    #[serde(default)]
    subject_bindings: Vec<String>,
    #[serde(default)]
    ownership_source_handle: Vec<u8>,
    #[serde(default)]
    source_order_rank: Option<u64>,
    /// Resolves `logs/session/unified/<transcript_id>` under the Vibe home
    /// instead of scanning CLI transcript roots.
    #[serde(default)]
    vibe_store: bool,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct Response {
    lifetime: Vec<Entry>,
    daily: Vec<Entry>,
    targets: BTreeMap<String, TargetResult>,
    #[serde(skip_serializing_if = "Option::is_none")]
    claim_stream_version: Option<u32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    claim_count: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    claim_bytes: Option<u64>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct TargetResult {
    status: TargetStatus,
    #[serde(skip_serializing_if = "Option::is_none")]
    fingerprint: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    ownership_source_handle: Option<Vec<u8>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    source_order_rank: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    source_order_key: Option<SourceOrderKey>,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct SourceOrderKey {
    root_order: usize,
    path_order_key: String,
}

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
#[derive(Clone, Copy)]
enum TargetStatus {
    Ready,
    Missing,
    Unsupported,
    ReadFailed,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct Entry {
    session_id: String,
    model: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    input: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    output: Option<i64>,
    cache_read: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    cache_write: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    reasoning: Option<i64>,
    message_count: i64,
    provider: String,
    client: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    total: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    date: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    token_coverage_complete: Option<bool>,
    // Upstream #24 wire semantics: cost is always emitted and
    // price_coverage_complete marks whether every contributing message had
    // known pricing, so readers report unknown cost rather than a zero.
    cost: f64,
    price_coverage_complete: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    priced_usd: Option<f64>,
    // The cost uses a listing that is not the model maker's.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    price_unverified: bool,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct SourceClaim {
    ownership_source_handle: Vec<u8>,
    subject_binding: String,
    source_order_rank: u64,
    source_ordinal: u64,
    key_present: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    key_digest: Option<Vec<u8>>,
    model: String,
    model_id: String,
    provider_id: String,
    client: String,
    timezone: Option<String>,
    date: Option<String>,
    undated: bool,
    tokens: TokenBreakdown,
    // A projection can attest to a total and cache reads without supplying
    // the disjoint token categories of a completion.
    #[serde(skip_serializing_if = "Option::is_none")]
    partial_token_total: Option<i64>,
    message_count: i64,
    cost_contribution: Option<f64>,
    cost_source: CostSource,
    price_coverage_complete: bool,
    service_tier: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
struct KeylessClaimGroup {
    source_handle: Vec<u8>,
    subject_binding: String,
    source_order_rank: u64,
    model: String,
    model_id: String,
    provider_id: String,
    client: String,
    timezone: Option<String>,
    date: Option<String>,
    cost_source: String,
    price_coverage_complete: bool,
    cost_contribution_present: bool,
    service_tier: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Hash, PartialOrd, Ord)]
struct GroupKey {
    session_id: String,
    model: String,
    date: Option<String>,
}

#[derive(Debug, Clone)]
struct Candidate {
    canonical_path: PathBuf,
    path_order_key: String,
    compressed: bool,
    root_order: usize,
}

enum JsonlValidationError {
    Io,
    Empty,
    MalformedRecord,
    OversizedRecord,
}

enum BoundedRecordRead {
    Eof,
    Line,
    Oversized,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct Fingerprint {
    len: u64,
    modified: Option<SystemTime>,
}

#[derive(Default)]
struct Aggregate {
    input: i64,
    output: i64,
    cache_read: i64,
    cache_write: i64,
    reasoning: i64,
    message_count: i64,
    provider_ids: HashSet<String>,
    first_client: String,
    cost: f64,
    price_incomplete: bool,
    has_priced_usage: bool,
    price_unverified: bool,
    token_overflowed: bool,
}

fn main() {
    if let Err(error) = run() {
        eprintln!("source reader failed: {error}");
        std::process::exit(1);
    }
}

fn run() -> Result<(), Box<dyn std::error::Error>> {
    let request_path = std::env::args_os().nth(1).ok_or("request file required")?;
    let mut input = Vec::new();
    fs::File::open(&request_path)?
        .take(MAX_REQUEST_BYTES + 1)
        .read_to_end(&mut input)?;
    if input.len() as u64 > MAX_REQUEST_BYTES {
        return Err("source request exceeds its size limit".into());
    }
    let request: Request = serde_json::from_slice(&input)?;
    validate_request(&request)?;
    let claim_spool_path =
        if request.claim_stream_version == Some(CLAIM_STREAM_VERSION) && !request.metadata_only {
            request.claim_output_path.clone()
        } else {
            None
        };
    let claim_spool = match claim_spool_path.as_ref() {
        Some(path) => Some(open_claim_spool(path)?),
        None => None,
    };
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()?;
    let scratch = Path::new(&request_path)
        .parent()
        .ok_or("missing reader directory")?;
    let response = match runtime.block_on(history::read(request, claim_spool, scratch)) {
        Ok(response) => response,
        Err(error) => {
            if let Some(path) = claim_spool_path {
                let _ = fs::remove_file(path);
            }
            return Err(error);
        }
    };
    let output = serde_json::to_vec(&response)?;
    if output.len() > MAX_RESPONSE_BYTES {
        if let Some(path) = claim_spool_path {
            let _ = fs::remove_file(path);
        }
        return Err("source reader response exceeds its size limit".into());
    }
    io::stdout().lock().write_all(&output)?;
    Ok(())
}

fn open_claim_spool(path: &Path) -> io::Result<File> {
    create_private_file(path)
}

fn create_private_file(path: &Path) -> io::Result<File> {
    let mut options = OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(path)
}

fn validate_request(request: &Request) -> Result<(), Box<dyn std::error::Error>> {
    let claim_stream = match request.claim_stream_version {
        None => false,
        Some(CLAIM_STREAM_VERSION) => true,
        Some(_) => return Err("unsupported source claim stream version".into()),
    };
    let target_limit = if claim_stream && request.metadata_only {
        MAX_MANIFEST_TARGETS
    } else if claim_stream {
        1
    } else {
        MAX_TARGETS
    };
    if request.targets.len() > target_limit {
        return Err("source request exceeds its target limit".into());
    }
    if claim_stream {
        if request.namespace_key.len() != 32 {
            return Err("source claim namespace key must be 32 bytes".into());
        }
        if !request.metadata_only
            && request.targets.iter().any(|target| {
                normalize_uuid(&target.transcript_id).is_some()
                    && target.source_order_rank.is_none()
            })
        {
            return Err("source claim request is missing a source rank".into());
        }
        if !request.metadata_only
            && !request.targets.is_empty()
            && (request.claim_output_path.is_none()
                || request
                    .targets
                    .iter()
                    .any(|target| target.subject_bindings.is_empty()))
        {
            return Err("source claim request is missing its output path or Host bindings".into());
        }
    }
    Ok(())
}

#[cfg(test)]
async fn read_sources(request: Request) -> Result<Response, Box<dyn std::error::Error>> {
    read_sources_with_spool(request, None).await
}

async fn read_sources_with_spool(
    request: Request,
    claim_spool: Option<File>,
) -> Result<Response, Box<dyn std::error::Error>> {
    read_sources_in(request, claim_spool, None).await
}

// The Go caller removes its private request directory even on timeout.
// Keep a fixed input for live estimates while Codex appends new events.
// Durable claims still require the full inventory fingerprint checks.
struct LiveSnapshot(PathBuf);

impl Drop for LiveSnapshot {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.0);
    }
}

fn live_snapshot(path: &Path, scratch: &Path, expected: Fingerprint) -> io::Result<LiveSnapshot> {
    let name = path
        .file_name()
        .ok_or_else(|| io::Error::other("missing rollout name"))?;
    let source = File::open(path)?;
    let dest = scratch.join(name);
    let mut output = create_private_file(&dest)?;
    let snapshot = LiveSnapshot(dest);
    let bytes = io::copy(&mut source.take(expected.len), &mut output)?;
    let after = fingerprint(&fs::metadata(path)?);
    if bytes != expected.len || (after != expected && after.len <= expected.len) {
        return Err(io::Error::other("rollout changed during snapshot"));
    }
    drop_partial_record(&snapshot.0)?;
    Ok(snapshot)
}

// A running agent may be midway through writing its last record. Only an
// unterminated record can be in progress; a malformed complete line is corrupt.
fn is_partial_record(record: &[u8]) -> bool {
    !record.ends_with(b"\n") && serde_json::from_slice::<serde::de::IgnoredAny>(record).is_err()
}

fn drop_partial_record(path: &Path) -> io::Result<()> {
    let mut file = fs::OpenOptions::new().read(true).write(true).open(path)?;
    let mut end = file.metadata()?.len();
    let mut block = vec![0; 64 * 1024];
    let mut start = 0;
    while end > 0 {
        let size = end.min(block.len() as u64) as usize;
        end -= size as u64;
        file.seek(SeekFrom::Start(end))?;
        file.read_exact(&mut block[..size])?;
        if let Some(newline) = block[..size].iter().rposition(|byte| *byte == b'\n') {
            start = end + newline as u64 + 1;
            break;
        }
    }
    let len = file.metadata()?.len();
    // Leave an oversized tail for validation to reject.
    if len - start > MAX_JSONL_RECORD_BYTES as u64 {
        return Ok(());
    }
    let mut tail = Vec::new();
    file.seek(SeekFrom::Start(start))?;
    file.read_to_end(&mut tail)?;
    if !tail.is_empty() && is_partial_record(&tail) {
        file.set_len(start)?;
    }
    Ok(())
}

// A live snapshot may lag behind new events, but never accept a rewritten
// prefix as an append. Compare in blocks to avoid buffering the transcript.
fn unchanged_prefix(snapshot: &LiveSnapshot, path: &Path) -> io::Result<bool> {
    let mut original = File::open(&snapshot.0)?;
    let mut current = File::open(path)?;
    let mut left = vec![0; 64 * 1024];
    let mut right = vec![0; left.len()];
    loop {
        let n = original.read(&mut left)?;
        if n == 0 {
            return Ok(true);
        }
        current.read_exact(&mut right[..n])?;
        if left[..n] != right[..n] {
            return Ok(false);
        }
    }
}

async fn read_sources_in(
    request: Request,
    claim_spool: Option<File>,
    scratch: Option<&Path>,
) -> Result<Response, Box<dyn std::error::Error>> {
    validate_request(&request)?;
    tokscale_core::network::go_offline();
    let claim_stream = request.claim_stream_version == Some(CLAIM_STREAM_VERSION);
    let namespace_key = request.namespace_key.clone();
    let metadata_only = request.metadata_only;
    let config = load_config();
    let settings = scanner_settings(&config);
    if let Some(raw_aliases) = config.get("modelAliases") {
        if let Ok(aliases) = serde_json::from_value(raw_aliases.clone()) {
            tokscale_core::model_alias::set_global(&aliases);
        }
    }
    let pricing = if metadata_only {
        None
    } else {
        Some(
            PricingService::get_or_init()
                .await
                .map_err(io::Error::other)?,
        )
    };
    if !request.provider.is_empty() && request.provider != "codex" {
        if claim_stream || metadata_only || request.targets.len() != 1 {
            return Err("live target required".into());
        }
        return scoped::read(&request, pricing.as_ref().unwrap());
    }
    let timezone = BucketTimezone::from_scanner_settings(&settings);
    let source_timezone = effective_source_timezone(&timezone);
    let mut targets = BTreeMap::new();
    let mut ids = HashMap::<String, Vec<String>>::new();
    let mut vibe_ids = HashMap::<String, Vec<String>>::new();
    let mut target_by_key = BTreeMap::<String, Target>::new();

    for target in request.targets {
        if target.key.is_empty() || targets.contains_key(&target.key) {
            continue;
        }
        let Some(id) = normalize_uuid(&target.transcript_id) else {
            targets.insert(
                target.key,
                TargetResult {
                    status: TargetStatus::Unsupported,
                    fingerprint: None,
                    ownership_source_handle: (!target.ownership_source_handle.is_empty())
                        .then_some(target.ownership_source_handle),
                    source_order_rank: target.source_order_rank,
                    source_order_key: None,
                },
            );
            continue;
        };
        if target.vibe_store {
            vibe_ids.entry(id).or_default().push(target.key.clone());
        } else {
            ids.entry(id).or_default().push(target.key.clone());
        }
        target_by_key.insert(target.key.clone(), target.clone());
        targets.insert(
            target.key,
            TargetResult {
                status: TargetStatus::Missing,
                fingerprint: None,
                ownership_source_handle: None,
                source_order_rank: None,
                source_order_key: None,
            },
        );
    }

    if ids.is_empty() && vibe_ids.is_empty() {
        return Ok(Response {
            lifetime: Vec::new(),
            daily: Vec::new(),
            targets,
            claim_stream_version: claim_stream.then_some(CLAIM_STREAM_VERSION),
            claim_count: claim_stream.then_some(0),
            claim_bytes: claim_stream.then_some(0),
        });
    }

    let (candidates, scan_failed, truncated, _) = if ids.is_empty() {
        Default::default()
    } else {
        let (scan_roots, canonical_roots) = codex_roots(&settings)?;
        discover_candidates(
            &scan_roots,
            &canonical_roots,
            &ids,
            request.discovery_entry_limit,
        )
    };
    if truncated {
        // An incomplete directory walk cannot prove uniqueness or absence.
        // Discovery discards all Codex matches. Vibe resolves a separate store.
        for keys in ids.values() {
            set_target_status(&mut targets, keys, TargetStatus::Unsupported);
        }
    }
    let mut source_rank_by_id = source_ranks(&candidates);
    if claim_stream && !metadata_only {
        source_rank_by_id.clear();
        for (id, keys) in ids.iter().chain(vibe_ids.iter()) {
            let mut ranks = keys
                .iter()
                .filter_map(|key| target_by_key.get(key))
                .filter_map(|target| target.source_order_rank);
            let Some(rank) = ranks.next() else {
                return Err("source claim request is missing a source rank".into());
            };
            if ranks.any(|other| other != rank) {
                return Err("source claim request has conflicting source ranks".into());
            }
            source_rank_by_id.insert(id.clone(), rank);
        }
    }

    let mut source_handle_by_id = HashMap::<String, Vec<u8>>::new();
    if claim_stream {
        for (id, keys) in ids.iter().chain(vibe_ids.iter()) {
            let handle = source_handle(&namespace_key, id);
            for key in keys {
                let expected = target_by_key
                    .get(key)
                    .map(|target| target.ownership_source_handle.as_slice())
                    .unwrap_or_default();
                if !expected.is_empty() && expected != handle.as_slice() {
                    return Err("source handle does not match the authorized transcript".into());
                }
                if let Some(result) = targets.get_mut(key) {
                    result.ownership_source_handle = Some(handle.clone());
                    result.source_order_rank = source_rank_by_id.get(id).copied();
                }
            }
            source_handle_by_id.insert(id.clone(), handle);
        }
    }

    let mut lifetime = HashMap::<GroupKey, Aggregate>::new();
    let mut daily = HashMap::<GroupKey, Aggregate>::new();
    let mut partial_lifetime = Vec::new();
    let mut claim_count = 0u64;
    let mut claim_bytes = 0u64;
    let mut claim_spool = claim_spool.map(io::BufWriter::new);

    let mut candidate_ids = candidates.keys().cloned().collect::<Vec<_>>();
    if claim_stream {
        candidate_ids.sort_by(|left, right| {
            source_rank_by_id
                .get(left)
                .cmp(&source_rank_by_id.get(right))
                .then_with(|| left.cmp(right))
        });
    }

    for id in candidate_ids {
        let mut matches = candidates.get(&id).cloned().unwrap_or_default();
        matches = canonical_candidates(matches);
        let keys = ids.get(&id).ok_or("candidate target disappeared")?;
        if claim_stream && metadata_only {
            if let Some(candidate) = matches.first() {
                set_target_order_key(&mut targets, keys, source_order_key(candidate));
            }
        }
        if matches.len() != 1 {
            set_target_status(&mut targets, keys, TargetStatus::Unsupported);
            continue;
        }
        let candidate = &matches[0];
        if candidate.compressed {
            set_target_status(&mut targets, keys, TargetStatus::Unsupported);
            continue;
        }
        let metadata = match fs::metadata(&candidate.canonical_path) {
            Ok(metadata) => metadata,
            Err(_) => {
                set_target_status(&mut targets, keys, TargetStatus::ReadFailed);
                continue;
            }
        };
        if !metadata.is_file() {
            set_target_status(&mut targets, keys, TargetStatus::Unsupported);
            continue;
        }
        if metadata_only {
            set_target_status(&mut targets, keys, TargetStatus::Ready);
            set_target_fingerprint(&mut targets, keys, metadata_fingerprint(&metadata));
            if claim_stream {
                set_target_order_key(&mut targets, keys, source_order_key(candidate));
                let handle = source_handle_by_id
                    .get(&id)
                    .ok_or("source claim handle disappeared")?
                    .clone();
                for key in keys {
                    if let Some(result) = targets.get_mut(key) {
                        result.ownership_source_handle = Some(handle.clone());
                    }
                }
            }
            continue;
        }
        let before = fingerprint(&metadata);
        let snapshot = scratch
            .filter(|_| metadata.len() <= 128 * 1024 * 1024)
            .and_then(|dir| live_snapshot(&candidate.canonical_path, dir, before).ok());
        let input = snapshot
            .as_ref()
            .map_or(&candidate.canonical_path, |file| &file.0);
        // Validate bounded records before Tokscale parsing so malformed or
        // oversized trailing content cannot turn partial usage into a report.
        match validate_codex_jsonl(input) {
            Ok(()) => {}
            Err(JsonlValidationError::OversizedRecord) => {
                set_target_status(&mut targets, keys, TargetStatus::Unsupported);
                continue;
            }
            Err(
                JsonlValidationError::Io
                | JsonlValidationError::Empty
                | JsonlValidationError::MalformedRecord,
            ) => {
                set_target_status(&mut targets, keys, TargetStatus::ReadFailed);
                continue;
            }
        }

        let parsed = parse_codex_file(input);
        let after = match fs::metadata(&candidate.canonical_path) {
            Ok(metadata) => fingerprint(&metadata),
            Err(_) => {
                set_target_status(&mut targets, keys, TargetStatus::ReadFailed);
                continue;
            }
        };
        if before != after
            && !(after.len > before.len
                && snapshot.as_ref().is_some_and(|file| {
                    unchanged_prefix(file, &candidate.canonical_path).unwrap_or(false)
                }))
        {
            set_target_status(&mut targets, keys, TargetStatus::ReadFailed);
            continue;
        }
        if parsed.is_empty() {
            set_target_status(&mut targets, keys, TargetStatus::ReadFailed);
            continue;
        }
        if !parsed.iter().all(|message| valid_message(message, &id)) {
            set_target_status(&mut targets, keys, TargetStatus::Unsupported);
            continue;
        }

        let mut binding_contexts = Vec::new();
        if claim_stream {
            for key in keys {
                let Some(target) = target_by_key.get(key) else {
                    return Err("source claim target disappeared".into());
                };
                for subject_binding in &target.subject_bindings {
                    if subject_binding.is_empty() {
                        return Err("source claim target is missing its Host binding".into());
                    }
                    binding_contexts.push(subject_binding.clone());
                }
            }
            binding_contexts.sort();
            binding_contexts.dedup();
        }

        let mut enriched = parsed;
        let mut price_coverage = Vec::with_capacity(enriched.len());
        for message in &mut enriched {
            let price_coverage_complete = if message.cost_source == CostSource::ProviderReported {
                true
            } else {
                let estimate = pricing
                    .as_ref()
                    .expect("full source reads initialize pricing")
                    .estimate_message(&message);
                message.cost = estimate.cost;
                message.cost_source = CostSource::Estimated;
                estimate.coverage
            };
            if message.timestamp > 0 {
                let date = timezone.day_key(message.timestamp);
                if !date.is_empty() {
                    message.date = date.into();
                }
            }
            price_coverage.push(price_coverage_complete);
        }
        if claim_stream {
            let source_order_rank = source_rank_by_id
                .get(&id)
                .copied()
                .ok_or("source claim rank disappeared")?;
            let source_handle = source_handle_by_id
                .get(&id)
                .ok_or("source claim handle disappeared")?;
            for subject_binding in binding_contexts {
                let mut keyless_claims = BTreeMap::<KeylessClaimGroup, SourceClaim>::new();
                for (source_ordinal, message) in enriched.iter().enumerate() {
                    let source_ordinal = u64::try_from(source_ordinal)
                        .map_err(|_| "source ordinal exceeds its integer range")?;
                    let claim = source_claim(
                        message,
                        &namespace_key,
                        &subject_binding,
                        source_handle,
                        source_order_rank,
                        source_ordinal,
                        price_coverage[source_ordinal as usize],
                        source_timezone.clone(),
                    );
                    if claim.date.is_some() && claim.timezone.is_none() {
                        return Err("source calendar timezone is unavailable".into());
                    }
                    if claim.key_present {
                        write_claim(
                            claim_spool
                                .as_mut()
                                .ok_or("source claim spool is missing")?,
                            &claim,
                            &mut claim_count,
                            &mut claim_bytes,
                        )?;
                    } else {
                        merge_keyless_claim(&mut keyless_claims, claim)?;
                        if keyless_claims.len() > MAX_KEYLESS_GROUPS_PER_SOURCE {
                            return Err("source keyless claim groups exceed their limit".into());
                        }
                    }
                }
                for claim in keyless_claims.into_values() {
                    write_claim(
                        claim_spool
                            .as_mut()
                            .ok_or("source claim spool is missing")?,
                        &claim,
                        &mut claim_count,
                        &mut claim_bytes,
                    )?;
                }
            }
        } else {
            for (ordinal, message) in enriched.iter().enumerate() {
                add_message(&mut lifetime, message, None, price_coverage[ordinal]);
                if valid_day(&message.date) {
                    add_message(
                        &mut daily,
                        message,
                        Some(message.date.to_string()),
                        price_coverage[ordinal],
                    );
                }
            }
        }
        set_target_status(&mut targets, keys, TargetStatus::Ready);
        set_target_fingerprint(&mut targets, keys, metadata_fingerprint(&metadata));
    }

    if claim_stream && !metadata_only {
        read_vibe_claims(
            &vibe_ids,
            &target_by_key,
            &mut targets,
            pricing.as_deref(),
            &namespace_key,
            &source_rank_by_id,
            &source_handle_by_id,
            claim_spool.as_mut(),
            &mut claim_count,
            &mut claim_bytes,
        )?;
    } else {
        partial_lifetime = read_vibe_stores(
            &vibe_ids,
            &mut targets,
            pricing.as_deref(),
            metadata_only,
            claim_stream,
            &mut lifetime,
        );
    }

    for keys in ids.values() {
        if scan_failed {
            for key in keys {
                if let Some(result) = targets.get_mut(key) {
                    if matches!(result.status, TargetStatus::Missing) {
                        result.status = TargetStatus::ReadFailed;
                    }
                }
            }
        }
    }

    if let Some(mut spool) = claim_spool {
        spool.flush()?;
    }
    let mut lifetime = finish(lifetime);
    if !partial_lifetime.is_empty() {
        lifetime.append(&mut partial_lifetime);
        sort_entries(&mut lifetime);
    }
    Ok(Response {
        lifetime,
        daily: if claim_stream {
            Vec::new()
        } else {
            finish(daily)
        },
        targets,
        claim_stream_version: claim_stream.then_some(CLAIM_STREAM_VERSION),
        claim_count: claim_stream.then_some(claim_count),
        claim_bytes: claim_stream.then_some(claim_bytes),
    })
}

fn read_vibe_target(
    id: &str,
    metadata_only: bool,
) -> Result<(String, Option<vibe::VibeParseOutcome>), TargetStatus> {
    let home = std::env::var_os("VIBE_HOME")
        .filter(|value| !value.is_empty())
        .map(PathBuf::from)
        .or_else(|| tokscale_core::paths::home_dir().map(|home| home.join(".vibe")))
        .ok_or(TargetStatus::ReadFailed)?;
    vibe::VibeStore::open(&home, id)
        .and_then(|store| store.read(metadata_only))
        .map_err(|status| match status {
            vibe::VibeStoreStatus::Missing => TargetStatus::Missing,
            vibe::VibeStoreStatus::Unsupported => TargetStatus::Unsupported,
            vibe::VibeStoreStatus::ReadFailed => TargetStatus::ReadFailed,
        })
}

/// Deterministic source order key for a Vibe store. Vibe roots sort after
/// the codex scan roots; the store-relative path keeps keys unique.
fn vibe_source_order_key(id: &str) -> SourceOrderKey {
    SourceOrderKey {
        root_order: usize::MAX,
        path_order_key: format!("logs/session/unified/{id}"),
    }
}

/// Reads Vibe unified-store targets into the lifetime aggregate, or answers
/// metadata requests. Journal records carry no wall-clock timestamp, so Vibe
/// usage is lifetime-only and no day bucket is invented. Unknown or
/// conflicted model attribution and uncovered pricing leave the cost
/// unreported rather than guessed.
fn read_vibe_stores(
    vibe_ids: &HashMap<String, Vec<String>>,
    targets: &mut BTreeMap<String, TargetResult>,
    pricing: Option<&PricingService>,
    metadata_only: bool,
    claim_stream: bool,
    lifetime: &mut HashMap<GroupKey, Aggregate>,
) -> Vec<Entry> {
    let mut partial = Vec::new();
    for (id, keys) in vibe_ids {
        let (fingerprint, outcome) = match read_vibe_target(id, metadata_only) {
            Ok(result) => result,
            Err(status) => {
                set_target_status(targets, keys, status);
                continue;
            }
        };
        if let Some(outcome) = outcome {
            if let Some(usage) = outcome.committed_usage {
                partial.push(Entry {
                    session_id: id.clone(),
                    model: "unknown".into(),
                    input: None,
                    output: None,
                    cache_read: usage.cache_read,
                    cache_write: None,
                    reasoning: None,
                    message_count: 0,
                    provider: "mistral".into(),
                    client: "mistral-vibe".into(),
                    total: Some(usage.total),
                    date: None,
                    token_coverage_complete: Some(false),
                    cost: 0.0,
                    price_coverage_complete: false,
                    priced_usd: None,
                    price_unverified: false,
                });
            }
            for completion in &outcome.completions {
                let (message, coverage) = vibe_completion_message(id, completion, pricing);
                add_message(lifetime, &message, None, coverage);
            }
        }
        set_target_status(targets, keys, TargetStatus::Ready);
        set_target_fingerprint(targets, keys, Some(fingerprint));
        if claim_stream {
            set_target_order_key(targets, keys, vibe_source_order_key(id));
        }
    }
    partial
}

/// Emits ownership claims for Vibe unified-store targets. Each deduplicated
/// completion becomes one undated claim per subject binding, keyed by its
/// action id so replays dedup; records without timestamps stay undated
/// rather than receiving an invented day. Stores with incomplete records
/// fail closed with zero claims.
#[allow(clippy::too_many_arguments)]
fn read_vibe_claims(
    vibe_ids: &HashMap<String, Vec<String>>,
    target_by_key: &BTreeMap<String, Target>,
    targets: &mut BTreeMap<String, TargetResult>,
    pricing: Option<&PricingService>,
    namespace_key: &[u8],
    source_rank_by_id: &HashMap<String, u64>,
    source_handle_by_id: &HashMap<String, Vec<u8>>,
    mut claim_spool: Option<&mut io::BufWriter<File>>,
    claim_count: &mut u64,
    claim_bytes: &mut u64,
) -> Result<(), Box<dyn std::error::Error>> {
    for (id, keys) in vibe_ids {
        let (fingerprint, outcome) = match read_vibe_target(id, false) {
            Ok((fingerprint, Some(outcome))) => (fingerprint, outcome),
            Ok(_) => return Err("Vibe claim reader omitted its usage".into()),
            Err(status) => {
                set_target_status(targets, keys, status);
                continue;
            }
        };
        let rank = *source_rank_by_id
            .get(id)
            .ok_or("source claim rank disappeared")?;
        let handle = source_handle_by_id
            .get(id)
            .ok_or("source claim handle disappeared")?;
        let mut binding_contexts = Vec::new();
        for key in keys {
            let target = target_by_key
                .get(key)
                .ok_or("source claim target disappeared")?;
            for subject_binding in &target.subject_bindings {
                if subject_binding.is_empty() {
                    return Err("source claim target is missing its Host binding".into());
                }
                binding_contexts.push(subject_binding.as_str());
            }
        }
        binding_contexts.sort_unstable();
        binding_contexts.dedup();
        for subject_binding in binding_contexts {
            let spool = claim_spool
                .as_deref_mut()
                .ok_or("source claim spool is missing")?;
            if let Some(usage) = outcome.committed_usage {
                let mut message = UnifiedMessage::new(
                    "mistral-vibe",
                    "unknown",
                    "mistral",
                    id,
                    0,
                    TokenBreakdown {
                        cache_read: usage.cache_read,
                        ..Default::default()
                    },
                    0.0,
                );
                message.message_count = 1;
                message.date = "".into();
                let mut claim = source_claim(
                    &message,
                    namespace_key,
                    subject_binding,
                    handle,
                    rank,
                    0,
                    false,
                    None,
                );
                claim.partial_token_total = Some(usage.total);
                write_claim(spool, &claim, claim_count, claim_bytes)?;
            }
            for (ordinal, completion) in outcome.completions.iter().enumerate() {
                let (message, coverage) = vibe_completion_message(id, completion, pricing);
                let claim = source_claim(
                    &message,
                    namespace_key,
                    subject_binding,
                    handle,
                    rank,
                    u64::try_from(ordinal)
                        .map_err(|_| "source ordinal exceeds its integer range")?,
                    coverage,
                    None,
                );
                write_claim(spool, &claim, claim_count, claim_bytes)?;
            }
        }
        set_target_status(targets, keys, TargetStatus::Ready);
        set_target_fingerprint(targets, keys, Some(fingerprint));
    }
    Ok(())
}

/// Builds one claim message per deduplicated completion. The action id is
/// the dedup key, so replaying a store re-emits the same claim identities.
/// The message stays undated: journal records carry no wall-clock
/// timestamp, and no day may be invented for them.
fn vibe_completion_message(
    id: &str,
    completion: &vibe::VibeCompletion,
    pricing: Option<&PricingService>,
) -> (UnifiedMessage, bool) {
    // The Vibe parser has already validated the subset relationships.
    let tokens = vibe::normalize_vibe_usage(&completion.usage).expect("validated Vibe usage");
    let model = completion
        .model
        .clone()
        .unwrap_or_else(|| "unknown".to_string());
    let mut message = UnifiedMessage::new_with_dedup(
        "mistral-vibe",
        &model,
        "mistral",
        id,
        0,
        tokens,
        0.0,
        Some(completion.action_id.clone()),
    );
    message.message_count = 1;
    message.date = "".into();
    let mut coverage = false;
    if model != "unknown" {
        if let Some(pricing) = pricing {
            let estimate = pricing.estimate_message(&message);
            if estimate.coverage {
                message.cost = estimate.cost;
                message.cost_source = CostSource::Estimated;
                coverage = true;
            }
        }
    }
    (message, coverage)
}

fn set_target_status(
    targets: &mut BTreeMap<String, TargetResult>,
    keys: &[String],
    status: TargetStatus,
) {
    for key in keys {
        if let Some(result) = targets.get_mut(key) {
            result.status = match status {
                TargetStatus::Ready => TargetStatus::Ready,
                TargetStatus::Missing => TargetStatus::Missing,
                TargetStatus::Unsupported => TargetStatus::Unsupported,
                TargetStatus::ReadFailed => TargetStatus::ReadFailed,
            };
        }
    }
}

fn set_target_fingerprint(
    targets: &mut BTreeMap<String, TargetResult>,
    keys: &[String],
    fingerprint: Option<String>,
) {
    for key in keys {
        if let Some(result) = targets.get_mut(key) {
            result.fingerprint = fingerprint.clone();
        }
    }
}

fn set_target_order_key(
    targets: &mut BTreeMap<String, TargetResult>,
    keys: &[String],
    source_order_key: SourceOrderKey,
) {
    for key in keys {
        if let Some(result) = targets.get_mut(key) {
            result.source_order_key = Some(source_order_key.clone());
        }
    }
}

fn source_order_key(candidate: &Candidate) -> SourceOrderKey {
    SourceOrderKey {
        root_order: candidate.root_order,
        path_order_key: candidate.path_order_key.clone(),
    }
}

fn write_claim(
    spool: &mut io::BufWriter<File>,
    claim: &SourceClaim,
    count: &mut u64,
    bytes_written: &mut u64,
) -> Result<(), Box<dyn std::error::Error>> {
    let encoded = serde_json::to_vec(claim)?;
    let row_bytes = u64::try_from(encoded.len())
        .map_err(|_| "source claim row exceeds its integer range")?
        .checked_add(1)
        .ok_or("source claim spool byte count overflow")?;
    let next_bytes = bytes_written
        .checked_add(row_bytes)
        .ok_or("source claim spool byte count overflow")?;
    if next_bytes > MAX_CLAIM_SPOOL_BYTES {
        return Err("source claim spool exceeds its 512 MiB limit".into());
    }
    spool.write_all(&encoded)?;
    spool.write_all(b"\n")?;
    *count = count.checked_add(1).ok_or("source claim count overflow")?;
    *bytes_written = next_bytes;
    Ok(())
}

fn canonical_candidates(mut candidates: Vec<Candidate>) -> Vec<Candidate> {
    candidates.sort_by(|left, right| {
        (left.root_order, &left.path_order_key, &left.canonical_path).cmp(&(
            right.root_order,
            &right.path_order_key,
            &right.canonical_path,
        ))
    });
    candidates.dedup_by(|left, right| left.canonical_path == right.canonical_path);
    candidates
}

fn source_ranks(candidates: &HashMap<String, Vec<Candidate>>) -> HashMap<String, u64> {
    let mut ordered = Vec::<(usize, String, String)>::new();
    for (id, matches) in candidates {
        let matches = canonical_candidates(matches.clone());
        if let Some(candidate) = matches.first() {
            ordered.push((
                candidate.root_order,
                candidate.path_order_key.clone(),
                id.clone(),
            ));
        }
    }
    ordered.sort_by(|left, right| left.cmp(right));
    ordered
        .into_iter()
        .enumerate()
        .map(|(rank, (_, _, id))| (id, rank as u64))
        .collect()
}

fn framed_hmac(namespace_key: &[u8], fields: &[&[u8]]) -> Vec<u8> {
    let mut mac = Hmac::<Sha256>::new_from_slice(namespace_key)
        .expect("HMAC accepts a 32-byte namespace key");
    for field in fields {
        mac.update(&(field.len() as u64).to_be_bytes());
        mac.update(field);
    }
    mac.finalize().into_bytes().to_vec()
}

fn source_handle(namespace_key: &[u8], normalized_transcript_id: &str) -> Vec<u8> {
    framed_hmac(
        namespace_key,
        &[SOURCE_HANDLE_DOMAIN, normalized_transcript_id.as_bytes()],
    )
}

fn dedup_key_digest(namespace_key: &[u8], reader_semantics: &str, dedup_key: &[u8]) -> Vec<u8> {
    framed_hmac(
        namespace_key,
        &[DEDUP_KEY_DOMAIN, reader_semantics.as_bytes(), dedup_key],
    )
}

fn source_claim(
    message: &UnifiedMessage,
    namespace_key: &[u8],
    subject_binding: &str,
    ownership_source_handle: &[u8],
    source_order_rank: u64,
    source_ordinal: u64,
    price_coverage_complete: bool,
    timezone: Option<String>,
) -> SourceClaim {
    let reader_semantics = if message.client == "mistral-vibe" {
        VIBE_PARSER_SEMANTICS
    } else {
        CODEX_PARSER_SEMANTICS
    };
    let key_digest = message
        .dedup_key
        .as_deref()
        .map(|key| dedup_key_digest(namespace_key, reader_semantics, key.as_bytes()));
    source_claim_with_digest(
        message,
        subject_binding,
        ownership_source_handle,
        source_order_rank,
        source_ordinal,
        price_coverage_complete,
        timezone,
        key_digest,
    )
}

fn source_claim_with_digest(
    message: &UnifiedMessage,
    subject_binding: &str,
    ownership_source_handle: &[u8],
    source_order_rank: u64,
    source_ordinal: u64,
    price_coverage_complete: bool,
    timezone: Option<String>,
    key_digest: Option<Vec<u8>>,
) -> SourceClaim {
    let date = valid_day(&message.date).then(|| message.date.to_string());
    let cost_contribution = (message.cost.is_finite()
        && (message.cost_source == CostSource::ProviderReported
            || price_coverage_complete
            || message.cost > 0.0))
        .then_some(message.cost);
    SourceClaim {
        ownership_source_handle: ownership_source_handle.to_vec(),
        subject_binding: subject_binding.to_string(),
        source_order_rank,
        source_ordinal,
        key_present: message.dedup_key.is_some(),
        key_digest,
        model: tokscale_core::model_name_for_grouping(
            &message.client,
            &message.provider_id,
            &message.model_id,
        ),
        model_id: message.model_id.to_string(),
        provider_id: message.provider_id.to_string(),
        client: message.client.to_string(),
        timezone,
        undated: date.is_none(),
        date,
        tokens: TokenBreakdown {
            input: message.tokens.input,
            output: message.tokens.output,
            cache_read: message.tokens.cache_read,
            cache_write: message.tokens.cache_write,
            cache_write_1h: message.tokens.cache_write_1h,
            reasoning: message.tokens.reasoning,
        },
        partial_token_total: None,
        message_count: i64::from(message.message_count),
        cost_contribution,
        cost_source: message.cost_source,
        price_coverage_complete,
        service_tier: message.service_tier.as_ref().map(ToString::to_string),
    }
}

fn merge_keyless_claim(
    claims: &mut BTreeMap<KeylessClaimGroup, SourceClaim>,
    incoming: SourceClaim,
) -> Result<(), Box<dyn std::error::Error>> {
    let group = KeylessClaimGroup {
        source_handle: incoming.ownership_source_handle.clone(),
        subject_binding: incoming.subject_binding.clone(),
        source_order_rank: incoming.source_order_rank,
        model: incoming.model.clone(),
        model_id: incoming.model_id.clone(),
        provider_id: incoming.provider_id.clone(),
        client: incoming.client.clone(),
        timezone: incoming.timezone.clone(),
        date: incoming.date.clone(),
        cost_source: cost_source_key(incoming.cost_source).to_string(),
        price_coverage_complete: incoming.price_coverage_complete,
        cost_contribution_present: incoming.cost_contribution.is_some(),
        service_tier: incoming.service_tier.clone(),
    };
    let Some(current) = claims.get_mut(&group) else {
        claims.insert(group, incoming);
        return Ok(());
    };
    current.source_ordinal = current.source_ordinal.min(incoming.source_ordinal);
    current.tokens.input = current
        .tokens
        .input
        .checked_add(incoming.tokens.input)
        .ok_or("keyless input token sum overflow")?;
    current.tokens.output = current
        .tokens
        .output
        .checked_add(incoming.tokens.output)
        .ok_or("keyless output token sum overflow")?;
    current.tokens.cache_read = current
        .tokens
        .cache_read
        .checked_add(incoming.tokens.cache_read)
        .ok_or("keyless cache-read token sum overflow")?;
    current.tokens.cache_write = current
        .tokens
        .cache_write
        .checked_add(incoming.tokens.cache_write)
        .ok_or("keyless cache-write token sum overflow")?;
    current.tokens.cache_write_1h = current
        .tokens
        .cache_write_1h
        .checked_add(incoming.tokens.cache_write_1h)
        .ok_or("keyless cache-write-1h token sum overflow")?;
    current.tokens.reasoning = current
        .tokens
        .reasoning
        .checked_add(incoming.tokens.reasoning)
        .ok_or("keyless reasoning token sum overflow")?;
    current.message_count = current
        .message_count
        .checked_add(incoming.message_count)
        .ok_or("keyless message count overflow")?;
    current.cost_contribution = match (current.cost_contribution, incoming.cost_contribution) {
        (Some(left), Some(right)) => {
            let total = left + right;
            if !total.is_finite() {
                return Err("keyless cost sum overflow".into());
            }
            Some(total)
        }
        (None, None) => None,
        _ => return Err("keyless cost coverage changed within an aggregate".into()),
    };
    Ok(())
}

fn cost_source_key(source: CostSource) -> &'static str {
    match source {
        CostSource::Unknown => "unknown",
        CostSource::ProviderReported => "providerReported",
        CostSource::Estimated => "estimated",
    }
}

fn parse_codex_file(path: &Path) -> Vec<UnifiedMessage> {
    #[cfg(test)]
    PARSED_SOURCE_FILES
        .get_or_init(Default::default)
        .lock()
        .expect("parse counter lock poisoned")
        .push(path.to_path_buf());
    tokscale_core::sessions::codex::parse_codex_file(path)
}

fn validate_codex_jsonl(path: &Path) -> Result<(), JsonlValidationError> {
    let file = fs::File::open(path).map_err(|_| JsonlValidationError::Io)?;
    let mut reader = BufReader::new(file);
    let mut record = Vec::with_capacity(8 * 1024);
    let mut valid_records = 0_u64;

    loop {
        match read_bounded_jsonl_record(&mut reader, &mut record, MAX_JSONL_RECORD_BYTES)
            .map_err(|_| JsonlValidationError::Io)?
        {
            BoundedRecordRead::Eof => break,
            BoundedRecordRead::Oversized => {
                return Err(JsonlValidationError::OversizedRecord);
            }
            BoundedRecordRead::Line => {
                if record.iter().all(u8::is_ascii_whitespace) {
                    continue;
                }
                if serde_json::from_slice::<serde::de::IgnoredAny>(&record).is_err() {
                    return Err(JsonlValidationError::MalformedRecord);
                }
                valid_records += 1;
            }
        }
    }

    if valid_records == 0 {
        return Err(JsonlValidationError::Empty);
    }
    Ok(())
}

fn read_bounded_jsonl_record<R: BufRead>(
    reader: &mut R,
    record: &mut Vec<u8>,
    max_bytes: usize,
) -> io::Result<BoundedRecordRead> {
    record.clear();
    let mut consumed_any = false;

    loop {
        let (take, has_newline) = {
            let available = reader.fill_buf()?;
            if available.is_empty() {
                return Ok(if consumed_any {
                    BoundedRecordRead::Line
                } else {
                    BoundedRecordRead::Eof
                });
            }
            let take = available
                .iter()
                .position(|byte| *byte == b'\n')
                .map_or(available.len(), |index| index + 1);
            if record.len().saturating_add(take) > max_bytes {
                return Ok(BoundedRecordRead::Oversized);
            }
            record.try_reserve(take).map_err(io::Error::other)?;
            record.extend_from_slice(&available[..take]);
            (take, available[take - 1] == b'\n')
        };
        reader.consume(take);
        consumed_any = true;
        if has_newline {
            return Ok(BoundedRecordRead::Line);
        }
    }
}

fn load_config() -> serde_json::Value {
    let path = tokscale_core::paths::get_config_dir().join("settings.json");
    fs::read(path)
        .ok()
        .and_then(|bytes| serde_json::from_slice(&bytes).ok())
        .unwrap_or_else(|| serde_json::json!({}))
}

fn scanner_settings(config: &serde_json::Value) -> ScannerSettings {
    config
        .get("scanner")
        .cloned()
        .and_then(|value| serde_json::from_value(value).ok())
        .unwrap_or_default()
}

fn effective_source_timezone(timezone: &BucketTimezone) -> Option<String> {
    timezone
        .pinned_name()
        .map(ToString::to_string)
        .or_else(tokscale_core::bucket_tz::detect_local_iana_name)
}

fn codex_roots(
    settings: &ScannerSettings,
) -> Result<(Vec<PathBuf>, Vec<PathBuf>), Box<dyn std::error::Error>> {
    let home = tokscale_core::paths::home_dir().ok_or("home directory unavailable")?;
    let home = home.to_string_lossy().to_string();
    let client = ClientId::Codex.data();
    let codex_home = PathBuf::from(client.root.resolve_with_env_strategy(&home, true));
    let mut roots = vec![PathBuf::from(
        client.resolve_path_with_env_strategy(&home, true),
    )];
    roots.push(codex_home.join("archived_sessions"));
    roots.extend(
        tokscale_core::scanner::headless_roots_with_env_strategy(&home, true)
            .into_iter()
            .map(|root| root.join("codex")),
    );
    if let Some(extra) = settings.extra_scan_paths.get("codex") {
        roots.extend(extra.iter().cloned());
    }
    if let Ok(extra_dirs) = std::env::var("TOKSCALE_EXTRA_DIRS") {
        let enabled = HashSet::from([ClientId::Codex]);
        roots.extend(
            tokscale_core::scanner::parse_extra_dirs(&extra_dirs, &enabled)
                .into_iter()
                .map(|(_, path)| PathBuf::from(path)),
        );
    }
    let mut canonical = Vec::new();
    for root in &roots {
        if let Ok(path) = fs::canonicalize(root) {
            if !canonical.contains(&path) {
                canonical.push(path);
            }
        }
    }
    Ok((roots, canonical))
}

fn discover_candidates(
    scan_roots: &[PathBuf],
    canonical_roots: &[PathBuf],
    targets: &HashMap<String, Vec<String>>,
    entry_limit: Option<usize>,
) -> (HashMap<String, Vec<Candidate>>, bool, bool, usize) {
    discover_candidates_bounded(scan_roots, canonical_roots, targets, entry_limit)
}

fn discover_candidates_bounded(
    scan_roots: &[PathBuf],
    canonical_roots: &[PathBuf],
    targets: &HashMap<String, Vec<String>>,
    entry_limit: Option<usize>,
) -> (HashMap<String, Vec<Candidate>>, bool, bool, usize) {
    let mut candidates = HashMap::<String, Vec<Candidate>>::new();
    let mut scan_failed = false;
    let mut truncated = false;
    let mut scanned = 0usize;
    'roots: for (root_order, root) in scan_roots.iter().enumerate() {
        let Ok(canonical_root) = fs::canonicalize(root) else {
            if root.exists() {
                scan_failed = true;
            }
            continue;
        };
        if !canonical_roots.contains(&canonical_root) {
            continue;
        }
        for entry in WalkDir::new(root).follow_links(false).max_open(16) {
            if entry_limit.is_some_and(|limit| scanned >= limit) {
                truncated = true;
                break 'roots;
            }
            scanned += 1;
            let entry = match entry {
                Ok(entry) => entry,
                Err(error) => {
                    if error
                        .io_error()
                        .is_some_and(|io_error| io_error.kind() != std::io::ErrorKind::NotFound)
                    {
                        scan_failed = true;
                    }
                    continue;
                }
            };
            // Directory enumeration only inspects names. Payload files are
            // opened later, and only for an exact authorized transcript id.
            if !entry.file_type().is_file() && !entry.file_type().is_symlink() {
                continue;
            }
            let Some((id, compressed)) = rollout_uuid(entry.path()) else {
                continue;
            };
            if !targets.contains_key(&id) {
                continue;
            }
            let Ok(canonical_path) = fs::canonicalize(entry.path()) else {
                scan_failed = true;
                continue;
            };
            if !canonical_roots
                .iter()
                .any(|allowed| canonical_path.starts_with(allowed))
            {
                continue;
            }
            let path_order_key = canonical_path
                .strip_prefix(&canonical_root)
                .unwrap_or(&canonical_path)
                .to_string_lossy()
                .replace('\\', "/");
            candidates.entry(id).or_default().push(Candidate {
                canonical_path,
                path_order_key,
                compressed,
                root_order,
            });
        }
    }
    if truncated {
        candidates.clear();
    }
    (candidates, scan_failed, truncated, scanned)
}

fn rollout_uuid(path: &Path) -> Option<(String, bool)> {
    let name = path.file_name()?.to_str()?;
    let (base, compressed) = if let Some(base) = name.strip_suffix(".jsonl.zst") {
        (base, true)
    } else if let Some(base) = name.strip_suffix(".jsonl") {
        (base, false)
    } else {
        return None;
    };
    let stem = base.strip_prefix("rollout-")?;
    let timestamp = stem.get(..20)?;
    if !timestamp
        .bytes()
        .enumerate()
        .all(|(index, byte)| match index {
            4 | 7 => byte == b'-',
            10 => byte == b'T',
            13 | 16 => byte == b'-',
            19 => byte == b'-',
            _ => byte.is_ascii_digit(),
        })
    {
        return None;
    }
    let id = normalize_uuid(stem.get(20..)?)?;
    Some((id, compressed))
}

fn normalize_uuid(value: &str) -> Option<String> {
    if value.len() != 36
        || !value.bytes().enumerate().all(|(index, byte)| match index {
            8 | 13 | 18 | 23 => byte == b'-',
            _ => byte.is_ascii_hexdigit(),
        })
    {
        return None;
    }
    Some(value.to_ascii_lowercase())
}

fn valid_message(message: &UnifiedMessage, target_id: &str) -> bool {
    if message.client != "codex" && message.client != "openclaw" {
        return false;
    }
    let id = message.session_id.as_str();
    let Some((parsed_id, _)) = rollout_uuid(Path::new(&format!("{id}.jsonl"))) else {
        return false;
    };
    parsed_id == target_id
}

fn fingerprint(metadata: &fs::Metadata) -> Fingerprint {
    Fingerprint {
        len: metadata.len(),
        modified: metadata.modified().ok(),
    }
}

fn metadata_fingerprint(metadata: &fs::Metadata) -> Option<String> {
    let modified = metadata
        .modified()
        .ok()?
        .duration_since(UNIX_EPOCH)
        .ok()?
        .as_nanos();
    Some(format!("{}:{modified}", metadata.len()))
}

// Prices a message from its tokens unless the agent reported a cost. Returns
// whether the cost is usable and whether it rests on an unverified listing.
fn price_message(pricing: &PricingService, message: &mut UnifiedMessage) -> (bool, bool) {
    if message.cost_source == CostSource::ProviderReported {
        return (true, false);
    }
    let estimate = pricing.estimate_message(message);
    message.cost = estimate.cost;
    if estimate.coverage {
        return (true, false);
    }
    // Tokscale withholds coverage from listings it cannot tie to the model's
    // maker. Show those, but never one that lacks a rate for tokens used.
    let explanation = pricing.explain_message(message);
    let unverified = estimate.selected.is_some()
        && explanation.uncovered_buckets.is_empty()
        && serde_json::to_value(explanation.submission_safety_gap)
            .is_ok_and(|gap| gap == "unverified_provider_identity");
    (unverified, unverified)
}

fn add_message<'a>(
    aggregates: &'a mut HashMap<GroupKey, Aggregate>,
    message: &UnifiedMessage,
    date: Option<String>,
    price_coverage_complete: bool,
) -> &'a mut Aggregate {
    let key = GroupKey {
        session_id: message.session_id.to_string(),
        model: tokscale_core::model_name_for_grouping(
            &message.client,
            &message.provider_id,
            &message.model_id,
        ),
        date,
    };
    let entry = aggregates.entry(key).or_default();
    add_token_category(
        &mut entry.input,
        message.tokens.input,
        &mut entry.token_overflowed,
    );
    add_token_category(
        &mut entry.output,
        message.tokens.output,
        &mut entry.token_overflowed,
    );
    add_token_category(
        &mut entry.cache_read,
        message.tokens.cache_read,
        &mut entry.token_overflowed,
    );
    add_token_category(
        &mut entry.cache_write,
        message.tokens.cache_write,
        &mut entry.token_overflowed,
    );
    add_token_category(
        &mut entry.reasoning,
        message.tokens.reasoning,
        &mut entry.token_overflowed,
    );
    entry.message_count = entry
        .message_count
        .saturating_add(message.message_count.max(0) as i64);
    if entry.first_client.is_empty() {
        entry.first_client = message.client.to_string();
    }
    entry.provider_ids.insert(message.provider_id.to_string());
    if price_coverage_complete && message.cost.is_finite() && message.cost >= 0.0 {
        entry.has_priced_usage = true;
        entry.cost += message.cost;
    } else {
        entry.price_incomplete = true;
    }
    entry
}

fn add_token_category(total: &mut i64, amount: i64, overflowed: &mut bool) {
    match total.checked_add(amount.max(0)) {
        Some(sum) => *total = sum,
        None => {
            *total = i64::MAX;
            *overflowed = true;
        }
    }
}

fn checked_total(
    input: i64,
    output: i64,
    cache_read: i64,
    cache_write: i64,
    reasoning: i64,
) -> Option<i64> {
    [input, output, cache_read, cache_write, reasoning]
        .into_iter()
        .try_fold(0_i64, i64::checked_add)
}

fn finish(aggregates: HashMap<GroupKey, Aggregate>) -> Vec<Entry> {
    let mut entries: Vec<Entry> = aggregates
        .into_iter()
        .map(|(key, value)| {
            let total = if value.token_overflowed {
                None
            } else {
                checked_total(
                    value.input,
                    value.output,
                    value.cache_read,
                    value.cache_write,
                    value.reasoning,
                )
            };
            let mut providers: Vec<String> = value.provider_ids.into_iter().collect();
            providers.sort_unstable();
            Entry {
                session_id: key.session_id,
                model: key.model,
                input: Some(value.input),
                output: Some(value.output),
                cache_read: value.cache_read,
                cache_write: Some(value.cache_write),
                reasoning: Some(value.reasoning),
                message_count: value.message_count,
                provider: providers.join(", "),
                client: value.first_client,
                total,
                date: key.date,
                token_coverage_complete: None,
                cost: if value.price_incomplete {
                    0.0
                } else {
                    value.cost
                },
                price_coverage_complete: !value.price_incomplete,
                priced_usd: (value.price_incomplete && value.has_priced_usage)
                    .then_some(value.cost),
                price_unverified: value.price_unverified && !value.price_incomplete,
            }
        })
        .collect();
    sort_entries(&mut entries);
    entries
}

fn sort_entries(entries: &mut [Entry]) {
    entries.sort_by(|a, b| {
        (&a.session_id, &a.model, &a.date, &a.provider).cmp(&(
            &b.session_id,
            &b.model,
            &b.date,
            &b.provider,
        ))
    });
}

fn valid_day(value: &str) -> bool {
    value.len() == 10
        && value.bytes().enumerate().all(|(index, byte)| match index {
            4 | 7 => byte == b'-',
            _ => byte.is_ascii_digit(),
        })
}

#[cfg(test)]
mod tests {
    use super::{
        Aggregate, Entry, GroupKey, PARSED_SOURCE_FILES, Request, SourceClaim, Target,
        add_token_category, checked_total, discover_candidates_bounded, finish,
        merge_keyless_claim, open_claim_spool, read_sources, read_sources_with_spool, rollout_uuid,
    };
    use std::collections::{BTreeMap, BTreeSet, HashMap};
    use std::ffi::OsString;
    use std::fs;
    use std::io::Write;
    #[cfg(unix)]
    use std::os::unix::fs::PermissionsExt;
    use std::path::{Path, PathBuf};
    use std::time::{SystemTime, UNIX_EPOCH};

    static ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    const ID: &str = "00000000-0000-7000-8000-000000000001";

    #[test]
    fn ownership_request_returns_a_versioned_empty_claim_stream() {
        let request: Request = serde_json::from_value(serde_json::json!({
            "claimStreamVersion": 1,
            "namespaceKey": vec![0; 32],
            "targets": []
        }))
        .expect("decode ownership request");
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let response = runtime
            .block_on(read_sources(request))
            .expect("read empty ownership inventory");
        let wire = serde_json::to_value(response).expect("serialize ownership response");
        assert_eq!(wire["claimStreamVersion"], 1);
        assert_eq!(wire["claimCount"], 0);
        assert_eq!(wire["claimBytes"], 0);
        assert!(wire.get("claims").is_none());
    }

    #[test]
    fn ownership_digests_match_the_host_framing_vectors() {
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        assert_eq!(
            hex(&super::source_handle(
                &namespace_key,
                "550e8400-e29b-41d4-a716-446655440000"
            )),
            "d9fda0aa46ff692159914b821a2dc895750813315fdd1fc27c19570310fda366"
        );
        assert_eq!(
            hex(&super::dedup_key_digest(
                &namespace_key,
                super::CODEX_PARSER_SEMANTICS,
                b"dedup-key\0\xff"
            )),
            "f64edea832ee5f19ff0c98fe3dd7a8249479ceba2df594d599a3727e5e01a989"
        );
        assert_eq!(
            hex(&super::dedup_key_digest(
                &namespace_key,
                super::CODEX_PARSER_SEMANTICS,
                b""
            )),
            "012b0d0c3cfd45fc88ec08096e01d1e86ff8a2388cd7fae2d3c393e678fc7927"
        );
    }

    #[test]
    fn bounded_inventory_matches_the_client_scan_without_other_sessions() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let project = home.join(".claude").join("projects").join("repo");
        fs::create_dir_all(&project).expect("create Claude project");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CLAUDE_CONFIG_DIR", home.join(".claude").as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", root.path.join("config").as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        let write = |session: &str, message: &str| {
            let row = serde_json::json!({"type":"assistant","sessionId":session,"timestamp":"2026-12-01T10:00:00Z","requestId":message,"message":{"role":"assistant","id":message,"type":"message","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":5}}});
            fs::write(project.join(format!("{session}.jsonl")), format!("{row}\n"))
                .expect("write Claude session");
        };
        let other = "00000000-0000-7000-8000-000000000002";
        write(ID, "first");
        write(other, "second");
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let inventory = |scratch: &str, id: &str, bounded: bool| {
            let scratch = root.path.join(scratch);
            fs::create_dir_all(&scratch).expect("create scratch");
            let mut source = target("claude-0", id);
            source.client = "claude".into();
            source.ownership_source_handle = super::source_handle(&namespace_key, id);
            let response = runtime
                .block_on(super::history::read(
                    Request {
                        provider: String::new(),
                        metadata_only: true,
                        claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
                        namespace_key: namespace_key.clone(),
                        claim_output_path: None,
                        discovery_entry_limit: None,
                        bounded,
                        targets: vec![source],
                    },
                    None,
                    &scratch,
                ))
                .expect("read Claude inventory");
            let result = &response.targets["claude-0"];
            (result.status, result.fingerprint.clone())
        };
        let bounded = inventory("bounded", ID, true);
        assert_eq!(bounded.0, super::TargetStatus::Ready);
        assert_eq!(bounded, inventory("scan", ID, false));
        // A bounded read never opens another session, so its damage is invisible.
        fs::write(project.join(format!("{other}.jsonl")), "not json\n").expect("damage");
        assert_eq!(bounded, inventory("again", ID, true));
        assert_eq!(
            inventory("damaged", other, true).0,
            super::TargetStatus::ReadFailed
        );
    }

    #[test]
    fn ownership_claims_cover_cursor_usage_cache() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let cache = root.path.join("config").join("cursor-cache");
        fs::create_dir_all(&cache).expect("create Cursor cache");
        fs::create_dir_all(&home).expect("create home");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", root.path.join("config").as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        let row = serde_json::json!({"conversationId":ID,"usageEventId":"event-1","model":"gpt-5","timestamp":"1798280973158","tokenUsage":{"inputTokens":10,"outputTokens":5,"totalCents":25.0}});
        fs::write(
            cache.join("usage.json"),
            serde_json::json!({"usageEventsDisplay":[row]}).to_string(),
        )
        .expect("write Cursor cache");
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let mut source = target("cursor-0", ID);
        source.client = "cursor".into();
        source.ownership_source_handle = super::source_handle(&namespace_key, ID);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let response = runtime
            .block_on(super::history::read(
                Request {
                    provider: String::new(),
                    metadata_only: true,
                    claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
                    namespace_key,
                    claim_output_path: None,
                    discovery_entry_limit: None,
                    bounded: false,
                    targets: vec![source],
                },
                None,
                &root.path,
            ))
            .expect("read Cursor inventory");
        assert_eq!(
            response.targets["cursor-0"].status,
            super::TargetStatus::Ready
        );
    }

    #[test]
    fn ownership_claim_read_preserves_source_order_and_all_bindings() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"UTC"}}"#,
        )
        .expect("write isolated Tokscale settings");

        let path = write_rollout(
            &sessions,
            ID,
            "10-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T10:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000001\",\"originator\":\"codex_vscode\",\"cli_version\":\"0.153.0\",\"source\":\"vscode\",\"model_provider\":\"openai\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:01Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-1\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:01Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"turn-1\",\"model\":\"gpt-4o-mini\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:02Z\",\"type\":\"token_usage_record\",\"payload\":{\"thread_id\":\"00000000-0000-7000-8000-000000000001\",\"turn_id\":\"turn-1\",\"response_id\":\"resp-1\",\"usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15}}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:02.005Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15},\"last_token_usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15}}}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:03Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-2\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:03Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"turn-2\",\"model\":\"gpt-4o-mini\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:04Z\",\"type\":\"token_usage_record\",\"payload\":{\"thread_id\":\"00000000-0000-7000-8000-000000000001\",\"turn_id\":\"turn-2\",\"response_id\":\"resp-2\",\"usage\":{\"input_tokens\":5,\"cached_input_tokens\":0,\"output_tokens\":1,\"reasoning_output_tokens\":0,\"total_tokens\":6}}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:04.005Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":17,\"cached_input_tokens\":0,\"output_tokens\":4,\"reasoning_output_tokens\":0,\"total_tokens\":21},\"last_token_usage\":{\"input_tokens\":5,\"cached_input_tokens\":0,\"output_tokens\":1,\"reasoning_output_tokens\":0,\"total_tokens\":6}}}}\n",
            ),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let metadata_request = Request {
            provider: String::new(),
            metadata_only: true,
            claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
            namespace_key: namespace_key.clone(),
            claim_output_path: None,
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![target("source-0", ID)],
        };
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let metadata = runtime
            .block_on(read_sources(metadata_request))
            .expect("read source order metadata");
        let source_key = metadata.targets["source-0"]
            .source_order_key
            .as_ref()
            .expect("ready source has a local ordering key");
        assert_eq!(source_key.root_order, 0);
        assert_eq!(
            source_key.path_order_key,
            "2026/03/08/rollout-2026-03-08T10-00-00-00000000-0000-7000-8000-000000000001.jsonl"
        );
        assert!(
            PARSED_SOURCE_FILES
                .get_or_init(Default::default)
                .lock()
                .expect("parse counter lock poisoned")
                .is_empty(),
            "ordering metadata does not parse source files"
        );

        let spool_path = root.path.join("claims.ndjson");
        let spool = open_claim_spool(&spool_path).expect("create protected claim spool");
        let mut source_target = target("source-0", ID);
        source_target.subject_bindings = vec!["binding-a".into(), "binding-b".into()];
        source_target.ownership_source_handle = super::source_handle(&namespace_key, ID);
        source_target.source_order_rank = Some(7);
        let claim_request = Request {
            provider: String::new(),
            metadata_only: false,
            claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
            namespace_key,
            claim_output_path: Some(spool_path.clone()),
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![source_target],
        };
        let claims = runtime
            .block_on(read_sources_with_spool(claim_request, Some(spool)))
            .expect("read source claims");
        assert_eq!(
            claims.targets["source-0"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(claims.targets["source-0"].source_order_rank, Some(7));
        assert_eq!(claims.claim_count, Some(4));
        assert!(claims.claim_bytes.unwrap_or_default() > 0);
        let spool_rows: Vec<SourceClaim> = fs::read_to_string(&spool_path)
            .expect("read private claim spool")
            .lines()
            .map(|line| serde_json::from_str(line).expect("decode claim row"))
            .collect();
        assert_eq!(spool_rows.len(), 4);
        for binding in ["binding-a", "binding-b"] {
            let rows = spool_rows
                .iter()
                .filter(|claim| claim.subject_binding == binding)
                .collect::<Vec<_>>();
            assert_eq!(rows.len(), 2);
            assert!(rows.iter().all(|claim| claim.source_order_rank == 7));
            assert!(
                rows.iter()
                    .all(|claim| claim.timezone.as_deref() == Some("UTC"))
            );
            assert!(rows.iter().all(|claim| claim.key_present));
            assert!(
                rows.iter()
                    .all(|claim| claim.key_digest.as_ref().is_some_and(|key| key.len() == 32))
            );
            assert_eq!(rows.iter().map(|claim| claim.tokens.input).sum::<i64>(), 17);
        }
        let parsed_files = PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clone();
        assert_eq!(parsed_files, vec![path.clone()]);

        let appended_record = concat!(
            "{\"timestamp\":\"2026-03-08T10:00:05Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-3\"}}\n",
            "{\"timestamp\":\"2026-03-08T10:00:05Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"turn-3\",\"model\":\"gpt-4o-mini\"}}\n",
            "{\"timestamp\":\"2026-03-08T10:00:06Z\",\"type\":\"token_usage_record\",\"payload\":{\"thread_id\":\"00000000-0000-7000-8000-000000000001\",\"turn_id\":\"turn-3\",\"response_id\":\"resp-3\",\"usage\":{\"input_tokens\":8,\"cached_input_tokens\":0,\"output_tokens\":2,\"reasoning_output_tokens\":0,\"total_tokens\":10}}}\n",
            "{\"timestamp\":\"2026-03-08T10:00:06.005Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":25,\"cached_input_tokens\":0,\"output_tokens\":6,\"reasoning_output_tokens\":0,\"total_tokens\":31},\"last_token_usage\":{\"input_tokens\":8,\"cached_input_tokens\":0,\"output_tokens\":2,\"reasoning_output_tokens\":0,\"total_tokens\":10}}}}\n",
        );
        let mut rollout = fs::OpenOptions::new()
            .append(true)
            .open(&path)
            .expect("open rollout to append a real usage turn");
        rollout
            .write_all(appended_record.as_bytes())
            .expect("append a real usage turn");
        rollout.sync_all().expect("flush appended usage turn");

        let updated_metadata = runtime
            .block_on(read_sources(Request {
                provider: String::new(),
                metadata_only: true,
                claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
                namespace_key: (0_u8..32).collect(),
                claim_output_path: None,
                discovery_entry_limit: None,
                bounded: false,
                targets: vec![target("source-0", ID)],
            }))
            .expect("refresh metadata for appended transcript");
        assert_ne!(
            metadata.targets["source-0"].fingerprint,
            updated_metadata.targets["source-0"].fingerprint,
            "appending a usage turn changes the source fingerprint"
        );
        assert_eq!(
            updated_metadata.targets["source-0"].ownership_source_handle,
            Some(super::source_handle(&(0_u8..32).collect::<Vec<_>>(), ID)),
            "the same transcript ID retains its opaque source handle after append"
        );
        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let appended_spool_path = root.path.join("claims-appended.ndjson");
        let appended_spool =
            open_claim_spool(&appended_spool_path).expect("create appended claim spool");
        let mut appended_target = target("source-0", ID);
        appended_target.subject_bindings = vec!["binding-a".into(), "binding-b".into()];
        appended_target.ownership_source_handle =
            super::source_handle(&(0_u8..32).collect::<Vec<_>>(), ID);
        appended_target.source_order_rank = Some(7);
        let appended_claims = runtime
            .block_on(read_sources_with_spool(
                Request {
                    provider: String::new(),
                    metadata_only: false,
                    claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
                    namespace_key: (0_u8..32).collect(),
                    claim_output_path: Some(appended_spool_path.clone()),
                    discovery_entry_limit: None,
                    bounded: false,
                    targets: vec![appended_target],
                },
                Some(appended_spool),
            ))
            .expect("read claims from appended transcript");
        assert_eq!(appended_claims.claim_count, Some(6));
        assert_eq!(
            appended_claims.targets["source-0"].ownership_source_handle,
            Some(super::source_handle(&(0_u8..32).collect::<Vec<_>>(), ID))
        );
        let appended_rows: Vec<SourceClaim> = fs::read_to_string(&appended_spool_path)
            .expect("read appended private claim spool")
            .lines()
            .map(|line| serde_json::from_str(line).expect("decode appended claim row"))
            .collect();
        for binding in ["binding-a", "binding-b"] {
            let rows = appended_rows
                .iter()
                .filter(|claim| claim.subject_binding == binding)
                .collect::<Vec<_>>();
            assert_eq!(rows.len(), 3, "appended usage is retained for {binding}");
            assert!(rows.iter().any(|claim| claim.tokens.input == 8));
        }
        let appended_parse_count = PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clone();
        assert_eq!(appended_parse_count, vec![path]);
        #[cfg(unix)]
        assert_eq!(
            fs::metadata(&spool_path)
                .expect("stat claim spool")
                .permissions()
                .mode()
                & 0o777,
            0o600,
            "claim spool must be owner-only"
        );
        let _ = env;
    }

    #[test]
    fn ownership_claims_include_local_timezone_when_bucket_timezone_is_unpinned() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");

        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("America/Los_Angeles").as_os_str());
        fs::write(config.join("settings.json"), r#"{"scanner":{}}"#)
            .expect("write unpinned Tokscale settings");

        write_rollout(
            &sessions,
            ID,
            "07-30-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T07:30:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000001\",\"originator\":\"codex_vscode\",\"cli_version\":\"0.153.0\",\"source\":\"vscode\",\"model_provider\":\"openai\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T07:30:01Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn-1\"}}\n",
                "{\"timestamp\":\"2026-03-08T07:30:01Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"turn-1\",\"model\":\"gpt-4o-mini\"}}\n",
                "{\"timestamp\":\"2026-03-08T07:30:02Z\",\"type\":\"token_usage_record\",\"payload\":{\"thread_id\":\"00000000-0000-7000-8000-000000000001\",\"turn_id\":\"turn-1\",\"response_id\":\"resp-1\",\"usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15}}}\n",
                "{\"timestamp\":\"2026-03-08T07:30:02.005Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15},\"last_token_usage\":{\"input_tokens\":12,\"cached_input_tokens\":0,\"output_tokens\":3,\"reasoning_output_tokens\":0,\"total_tokens\":15}}}}\n"
            ),
        );

        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let spool_path = root.path.join("claims.ndjson");
        let spool = open_claim_spool(&spool_path).expect("create protected claim spool");
        let mut source_target = target("source-0", ID);
        source_target.subject_bindings = vec!["binding-a".into()];
        source_target.ownership_source_handle = super::source_handle(&namespace_key, ID);
        source_target.source_order_rank = Some(0);
        let request = Request {
            provider: String::new(),
            metadata_only: false,
            claim_stream_version: Some(super::CLAIM_STREAM_VERSION),
            namespace_key,
            claim_output_path: Some(spool_path.clone()),
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![source_target],
        };
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let response = runtime
            .block_on(read_sources_with_spool(request, Some(spool)))
            .expect("read local-calendar source claims");
        assert_eq!(
            response.targets["source-0"].status,
            super::TargetStatus::Ready
        );
        let claim: SourceClaim = fs::read_to_string(&spool_path)
            .expect("read private claim spool")
            .lines()
            .next()
            .map(|line| serde_json::from_str(line).expect("decode claim row"))
            .expect("one source claim");
        assert_eq!(claim.date.as_deref(), Some("2026-03-07"));
        assert_eq!(claim.timezone.as_deref(), Some("America/Los_Angeles"));
        let _ = env;
    }

    #[test]
    fn keyless_claims_merge_checked_tokens_cost_and_message_count() {
        let mut groups = BTreeMap::new();
        let claim = |ordinal, input, cost| SourceClaim {
            ownership_source_handle: vec![7; 32],
            subject_binding: "binding-a".into(),
            source_order_rank: 4,
            source_ordinal: ordinal,
            key_present: false,
            key_digest: None,
            model: "gpt-4o".into(),
            model_id: "gpt-4o".into(),
            provider_id: "openai".into(),
            client: "codex".into(),
            timezone: Some("UTC".into()),
            date: Some("2026-03-08".into()),
            undated: false,
            tokens: super::TokenBreakdown {
                input,
                output: input / 10,
                cache_read: 0,
                cache_write: 0,
                cache_write_1h: 0,
                reasoning: 0,
            },
            partial_token_total: None,
            message_count: 1,
            cost_contribution: Some(cost),
            cost_source: super::CostSource::Estimated,
            price_coverage_complete: true,
            service_tier: None,
        };
        merge_keyless_claim(&mut groups, claim(5, 20, 0.0002)).expect("merge first keyless row");
        merge_keyless_claim(&mut groups, claim(8, 30, 0.0003)).expect("merge second keyless row");
        assert_eq!(groups.len(), 1);
        let aggregate = groups.values().next().expect("keyless aggregate");
        assert_eq!(aggregate.source_ordinal, 5);
        assert_eq!(aggregate.tokens.input, 50);
        assert_eq!(aggregate.tokens.output, 5);
        assert_eq!(aggregate.message_count, 2);
        assert_eq!(aggregate.cost_contribution, Some(0.0005));
    }

    fn hex(bytes: &[u8]) -> String {
        bytes.iter().map(|byte| format!("{byte:02x}")).collect()
    }

    #[test]
    fn rollout_filename_extracts_uuid_from_codex_timestamp() {
        assert_eq!(
            rollout_uuid(Path::new(&format!(
                "rollout-2026-12-16T12-00-00-{ID}.jsonl"
            ))),
            Some((ID.to_string(), false))
        );
    }

    #[test]
    fn rollout_filename_marks_compressed_files_as_unsupported_input() {
        assert_eq!(
            rollout_uuid(Path::new(&format!(
                "rollout-2026-12-16T12-00-00-{ID}.jsonl.zst"
            ))),
            Some((ID.to_string(), true))
        );
    }

    #[test]
    fn rollout_filename_rejects_non_codex_and_malformed_names() {
        assert_eq!(
            rollout_uuid(Path::new(&format!("session-{ID}.jsonl"))),
            None
        );
        assert_eq!(
            rollout_uuid(Path::new(&format!(
                "rollout-2026-12-16T12-00-00X{ID}.jsonl"
            ))),
            None
        );
        assert_eq!(
            rollout_uuid(Path::new("rollout-2026-12-16T12-00-00-not-a-uuid.jsonl")),
            None
        );
    }

    #[test]
    fn token_total_uses_additive_categories_and_omits_overflow() {
        assert_eq!(checked_total(1_200, 370, 50, 0, 0), Some(1_620));
        assert_eq!(checked_total(i64::MAX, 1, 0, 0, 0), None);

        let mut aggregate = Aggregate::default();
        add_token_category(
            &mut aggregate.input,
            i64::MAX,
            &mut aggregate.token_overflowed,
        );
        add_token_category(&mut aggregate.input, 1, &mut aggregate.token_overflowed);
        let mut aggregates = HashMap::new();
        aggregates.insert(
            GroupKey {
                session_id: "synthetic-session".to_string(),
                model: "synthetic-model".to_string(),
                date: None,
            },
            aggregate,
        );
        let rows = finish(aggregates);
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].input, Some(i64::MAX));
        assert_eq!(rows[0].total, None);
    }

    #[test]
    fn combined_reader_matches_pinned_tokscale_lifetime_and_source_days() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");

        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());

        let openai_id = "00000000-0000-7000-8000-000000000001";
        let azure_id = "00000000-0000-7000-8000-000000000002";
        let fork_id = "22222222-2222-7222-8222-222222222222";
        let epoch_id = "00000000-0000-7000-8000-000000000004";
        let unrelated_id = "00000000-0000-7000-8000-000000000005";
        let empty_id = "00000000-0000-7000-8000-000000000007";
        let malformed_id = "00000000-0000-7000-8000-000000000008";
        write_rollout(
            &sessions,
            openai_id,
            "06-55-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T06:55:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000001\",\"source\":\"exec\",\"originator\":\"codex_exec\",\"model_provider\":\"openai\"}}\n",
                "{\"timestamp\":\"2026-03-08T06:55:01Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":120,\"cached_input_tokens\":20,\"output_tokens\":30}}\n",
                "{\"timestamp\":\"2026-03-08T07:10:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":60,\"output_tokens\":10}}\n",
                "{\"timestamp\":\"2026-03-09T03:30:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":40,\"output_tokens\":15}}\n",
                "{\"timestamp\":\"2026-03-09T05:30:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":50,\"output_tokens\":5}}\n",
            ),
        );
        write_rollout(
            &sessions,
            azure_id,
            "14-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T14:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000002\",\"source\":\"exec\",\"originator\":\"codex_exec\",\"model_provider\":\"azure\"}}\n",
                "{\"timestamp\":\"2026-03-08T14:00:01Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":200,\"output_tokens\":40}}\n",
            ),
        );
        write_rollout(
            &sessions,
            fork_id,
            "15-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T15:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"22222222-2222-7222-8222-222222222222\",\"forked_from_id\":\"11111111-1111-7111-8111-111111111111\",\"source\":\"vscode\",\"thread_source\":\"user\",\"model_provider\":\"openai\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:00.001Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"11111111-1111-7111-8111-111111111111\",\"source\":\"vscode\",\"thread_source\":\"user\",\"model_provider\":\"openai\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:00.100Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"11111111-3333-7333-8333-333333333333\",\"model\":\"gpt-4o-mini\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:00.200Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":1000,\"cached_input_tokens\":400,\"output_tokens\":100,\"total_tokens\":1100},\"last_token_usage\":{\"input_tokens\":1000,\"cached_input_tokens\":400,\"output_tokens\":100,\"total_tokens\":1100}}}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:30.100Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"22222222-2222-7444-8444-444444444444\",\"model\":\"gpt-4o-mini\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:30.200Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"22222222-2222-7222-8222-222222222222\",\"forked_from_id\":\"11111111-1111-7111-8111-111111111111\",\"source\":\"vscode\",\"thread_source\":\"user\",\"model_provider\":\"openai\",\"cwd\":\"/repo\"}}\n",
                "{\"timestamp\":\"2026-03-08T15:00:31.100Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":1250,\"cached_input_tokens\":450,\"output_tokens\":120,\"total_tokens\":1370},\"last_token_usage\":{\"input_tokens\":250,\"cached_input_tokens\":50,\"output_tokens\":20,\"total_tokens\":270}}}}\n",
            ),
        );
        write_rollout(
            &sessions,
            epoch_id,
            "16-00-00",
            "{\"timestamp\":\"1970-01-01T00:00:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":17,\"output_tokens\":2}}\n",
        );
        let unrelated_path = write_rollout(
            &sessions,
            unrelated_id,
            "17-00-00",
            &format!(
                "{{\"timestamp\":\"2026-03-08T17:00:00Z\",\"type\":\"not_usage\",\"payload\":\"{}\"}}\n",
                "x".repeat(1_000_000)
            ),
        );
        write_rollout(&sessions, empty_id, "18-00-00", "");
        write_rollout(
            &sessions,
            malformed_id,
            "19-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T19:00:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":88,\"output_tokens\":10}}\n",
                "malformed\n",
            ),
        );
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"America/New_York"}}"#,
        )
        .expect("write isolated Tokscale settings");
        fs::write(
            config.join("custom-pricing.json"),
            r#"{"models":{"gpt-4o-mini":{"input_cost_per_million_tokens":10,"output_cost_per_million_tokens":20,"cache_read_input_token_cost_per_million_tokens":3},"gpt-4o":{"input_cost_per_million_tokens":5,"output_cost_per_million_tokens":15}},"provider_overrides":[{"provider_id":"azure","model_id":"gpt-4o","pricing":{"input_cost_per_million_tokens":30,"output_cost_per_million_tokens":60}}]}"#,
        )
        .expect("write isolated pricing");

        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let request = Request {
            provider: String::new(),
            metadata_only: false,
            claim_stream_version: None,
            namespace_key: Vec::new(),
            claim_output_path: None,
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![
                target("openai-target", openai_id),
                target("openai-alias", openai_id),
                target("azure-target", azure_id),
                target("fork-target", fork_id),
                target("epoch-target", epoch_id),
                target("empty-target", empty_id),
                target("malformed-target", malformed_id),
                target("missing-target", "00000000-0000-7000-8000-000000000006"),
                target("unsupported-target", "custom-source-session"),
            ],
        };
        let runtime = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()
            .expect("create test runtime");
        let actual = runtime
            .block_on(read_sources(request))
            .expect("read selected Codex sources");

        assert_eq!(
            actual.targets["openai-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            actual.targets["openai-alias"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            actual.targets["azure-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            actual.targets["fork-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            actual.targets["epoch-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            actual.targets["empty-target"].status,
            super::TargetStatus::ReadFailed,
            "empty output is inconclusive rather than a zero-usage result"
        );
        assert_eq!(
            actual.targets["malformed-target"].status,
            super::TargetStatus::ReadFailed,
            "malformed trailing records cannot expose partial usage"
        );
        assert_eq!(
            actual.targets["missing-target"].status,
            super::TargetStatus::Missing
        );
        assert_eq!(
            actual.targets["unsupported-target"].status,
            super::TargetStatus::Unsupported
        );

        let parsed_files = PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clone();
        assert_eq!(
            parsed_files.len(),
            4,
            "each selected local file parses once"
        );
        assert_eq!(
            parsed_files.iter().collect::<BTreeSet<_>>().len(),
            4,
            "duplicate Host targets for one transcript share one parse"
        );
        assert!(
            parsed_files.iter().all(|path| path != &unrelated_path),
            "unrelated transcript was not parsed"
        );
        assert!(
            actual.lifetime.iter().any(|entry| {
                entry.session_id.ends_with(&format!("-{fork_id}"))
                    && entry.input == Some(200)
                    && entry.cache_read == 50
                    && entry.output == Some(20)
                    && entry.total == Some(270)
            }),
            "forked rollout contributes only its own usage delta and normalized total"
        );

        let scanner_settings = super::scanner_settings(&super::load_config());
        for day in [
            None,
            Some("2026-03-08"),
            Some("2026-03-09"),
            Some("1970-01-01"),
        ] {
            let mut options = tokscale_core::ReportOptions {
                home_dir: Some(home.to_string_lossy().into_owned()),
                use_env_roots: true,
                clients: Some(vec!["codex".to_string()]),
                group_by: tokscale_core::GroupBy::Session,
                scanner_settings: scanner_settings.clone(),
                ..Default::default()
            };
            if let Some(day) = day {
                options.since = Some(day.to_string());
                options.until = Some(day.to_string());
            }
            let expected = runtime
                .block_on(tokscale_core::get_model_report_v2(options))
                .expect("build pinned Tokscale oracle report");
            let mut expected_rows = expected
                .report
                .entries
                .into_iter()
                .filter_map(|entry| {
                    let session_id = entry.session_id?;
                    is_selected_rollout(&session_id, &[openai_id, azure_id, fork_id, epoch_id])
                        .then(|| {
                            entry_snapshot(
                                session_id,
                                entry.model,
                                entry.input,
                                entry.output,
                                entry.cache_read,
                                entry.cache_write,
                                entry.reasoning,
                                entry.message_count.into(),
                                entry.provider,
                                entry.client,
                                day.map(str::to_string),
                                entry
                                    .input
                                    .checked_add(entry.output)
                                    .and_then(|total| total.checked_add(entry.cache_read))
                                    .and_then(|total| total.checked_add(entry.cache_write))
                                    .and_then(|total| total.checked_add(entry.reasoning)),
                                entry.cost,
                            )
                        })
                })
                .collect::<Vec<_>>();
            expected_rows.sort_by(|left, right| {
                (&left.session_id, &left.model, &left.date, &left.provider).cmp(&(
                    &right.session_id,
                    &right.model,
                    &right.date,
                    &right.provider,
                ))
            });
            let actual_rows = if let Some(day) = day {
                actual
                    .daily
                    .iter()
                    .filter(|entry| entry.date.as_deref() == Some(day))
                    .cloned()
                    .collect::<Vec<_>>()
            } else {
                actual.lifetime.clone()
            };
            assert_eq!(
                snapshots(actual_rows),
                expected_rows,
                "combined reader output must match Tokscale for date filter {day:?}"
            );
        }

        let _ = env;
    }

    #[test]
    fn large_codex_files_stream_with_record_limit_and_preserve_metadata_fingerprints() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");

        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"UTC"}}"#,
        )
        .expect("write isolated Tokscale settings");

        let large_id = "00000000-0000-7000-8000-000000000009";
        let oversized_id = "00000000-0000-7000-8000-000000000010";
        let malformed_id = "00000000-0000-7000-8000-000000000011";
        let large_path = write_large_rollout(&sessions, large_id, "20-00-00");
        let oversized_path = write_oversized_rollout(&sessions, oversized_id, "21-00-00");
        write_rollout(
            &sessions,
            malformed_id,
            "22-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T22:00:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":99,\"output_tokens\":4}}\n",
                "{invalid-json}\n",
            ),
        );
        assert!(
            fs::metadata(&large_path).expect("stat large rollout").len() > 16 * 1024 * 1024,
            "large fixture exceeds the former whole-file cap"
        );
        assert!(
            fs::metadata(&oversized_path)
                .expect("stat oversized-record rollout")
                .len()
                > 16 * 1024 * 1024,
            "oversized-record fixture exceeds the former whole-file cap"
        );
        let decoy_id = "00000000-0000-7000-8000-000000000099";
        let decoy_path = write_rollout(
            &sessions,
            decoy_id,
            "23-00-00",
            "{this decoy payload is malformed and must never be read}\n",
        );
        assert_ne!(decoy_path, large_path);

        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");

        let metadata_request = Request {
            provider: String::new(),
            metadata_only: true,
            claim_stream_version: None,
            namespace_key: Vec::new(),
            claim_output_path: None,
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![
                target("large-target", large_id),
                target("oversized-target", oversized_id),
            ],
        };
        let metadata = runtime
            .block_on(read_sources(metadata_request))
            .expect("read large source metadata");
        assert_eq!(
            metadata.targets["large-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            metadata.targets["oversized-target"].status,
            super::TargetStatus::Ready,
            "metadata discovery fingerprints the source without applying the parse record limit"
        );
        assert!(metadata.targets["large-target"].fingerprint.is_some());
        assert!(metadata.targets["oversized-target"].fingerprint.is_some());
        assert!(
            PARSED_SOURCE_FILES
                .get_or_init(Default::default)
                .lock()
                .expect("parse counter lock poisoned")
                .is_empty(),
            "metadata discovery does not parse large source files"
        );

        let report_request = Request {
            provider: String::new(),
            metadata_only: false,
            claim_stream_version: None,
            namespace_key: Vec::new(),
            claim_output_path: None,
            discovery_entry_limit: None,
            bounded: false,
            targets: vec![
                target("large-target", large_id),
                target("oversized-target", oversized_id),
                target("malformed-target", malformed_id),
            ],
        };
        let report = runtime
            .block_on(read_sources(report_request))
            .expect("read bounded large sources");
        assert_eq!(
            report.targets["large-target"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            report.targets["oversized-target"].status,
            super::TargetStatus::Unsupported,
            "a record above the upstream parser limit is rejected before partial usage can be returned"
        );
        assert_eq!(
            report.targets["malformed-target"].status,
            super::TargetStatus::ReadFailed,
            "invalid JSON after valid usage is retryable"
        );
        assert!(report.lifetime.iter().any(|entry| {
            entry.session_id.ends_with(&format!("-{large_id}"))
                && entry.input == Some(7)
                && entry.output == Some(1)
        }));
        assert!(report.lifetime.iter().all(|entry| {
            !entry.session_id.ends_with(&format!("-{oversized_id}"))
                && !entry.session_id.ends_with(&format!("-{malformed_id}"))
        }));
        let parsed_files = PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clone();
        assert_eq!(parsed_files, vec![large_path]);
        assert!(
            !parsed_files.contains(&decoy_path),
            "an unrelated malformed decoy is enumerated by filename but its payload is never read"
        );

        let _ = env;
    }

    #[test]
    fn metadata_only_fingerprint_tracks_codex_file_changes_without_parsing() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");

        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"UTC"}}"#,
        )
        .expect("write isolated Tokscale settings");

        let path = write_rollout(
            &sessions,
            ID,
            "10-00-00",
            concat!(
                "{\"timestamp\":\"2026-03-08T10:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000001\",\"source\":\"exec\",\"originator\":\"codex_exec\",\"model_provider\":\"openai\"}}\n",
                "{\"timestamp\":\"2026-03-08T10:00:01Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}\n",
            ),
        );
        let metadata_request = format!(
            r#"{{"metadataOnly":true,"targets":[{{"key":"active","transcriptId":"{ID}"}}]}}"#
        );
        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");

        let first_request: Request =
            serde_json::from_str(&metadata_request).expect("decode metadata request");
        let first = runtime
            .block_on(read_sources(first_request))
            .expect("read source metadata");
        assert_eq!(first.targets["active"].status, super::TargetStatus::Ready);
        assert!(
            PARSED_SOURCE_FILES
                .get_or_init(Default::default)
                .lock()
                .expect("parse counter lock poisoned")
                .is_empty(),
            "metadata checks do not read or parse Codex JSONL"
        );
        let first_json = serde_json::to_value(&first).expect("serialize metadata response");
        let first_fingerprint = first_json["targets"]["active"]["fingerprint"]
            .as_str()
            .expect("ready target includes a fingerprint");
        assert!(!first_fingerprint.is_empty());

        fs::OpenOptions::new()
            .append(true)
            .open(&path)
            .expect("open Codex source")
            .write_all(b"{\"type\":\"metadata-fingerprint-change\"}\n")
            .expect("append Codex source change");
        let second_request: Request =
            serde_json::from_str(&metadata_request).expect("decode metadata request");
        let second = runtime
            .block_on(read_sources(second_request))
            .expect("read changed source metadata");
        let second_json =
            serde_json::to_value(&second).expect("serialize changed metadata response");
        let second_fingerprint = second_json["targets"]["active"]["fingerprint"]
            .as_str()
            .expect("changed target includes a fingerprint");
        assert_ne!(
            first_fingerprint, second_fingerprint,
            "file-only changes update the source fingerprint"
        );
        assert!(
            PARSED_SOURCE_FILES
                .get_or_init(Default::default)
                .lock()
                .expect("parse counter lock poisoned")
                .is_empty(),
            "metadata fingerprint changes still do not parse Codex JSONL"
        );

        let _ = env;
    }

    #[test]
    fn discovery_excludes_decoy_payloads_and_bounds_directory_entries() {
        let root = TestDir::new();
        let sessions = root.path.join("sessions");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        let target_path = write_rollout(&sessions, ID, "10-00-00", "");
        let decoy_id = "00000000-0000-7000-8000-000000000002";
        let decoy_path = write_rollout(&sessions, decoy_id, "11-00-00", "{malformed-decoy}\n");
        assert_ne!(target_path, decoy_path);
        let targets = HashMap::from([(ID.to_string(), vec!["source-0".to_string()])]);
        let scan_roots = vec![sessions.clone()];
        let canonical_roots = vec![fs::canonicalize(&sessions).expect("canonical sessions root")];

        let (candidates, failed, truncated, scanned) =
            discover_candidates_bounded(&scan_roots, &canonical_roots, &targets, Some(1024));
        assert!(
            !failed,
            "bounded discovery within the entry budget succeeds"
        );
        assert!(
            !truncated,
            "complete discovery within the entry budget is not truncated"
        );
        assert!(scanned < 1024);
        assert!(candidates.contains_key(ID));
        assert!(
            !candidates.contains_key(decoy_id),
            "decoy filenames are enumerated but never become payload candidates"
        );

        let (limited, limited_failed, limited_truncated, limited_scanned) =
            discover_candidates_bounded(&scan_roots, &canonical_roots, &targets, Some(1));
        assert!(
            !limited_failed,
            "truncating the entry budget is not an I/O failure"
        );
        assert!(
            limited_truncated,
            "exceeding the directory-entry budget marks traversal incomplete"
        );
        assert_eq!(
            limited_scanned, 1,
            "enumeration stops at the configured entry limit"
        );
        assert!(
            limited.is_empty(),
            "an incomplete traversal returns no payload candidate"
        );
    }

    #[test]
    fn truncated_duplicate_discovery_fails_closed_before_publishing_usage() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        let archived = codex_home
            .join("archived_sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&archived).expect("create archived Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"UTC"}}"#,
        )
        .expect("write isolated Tokscale settings");
        fs::write(
            config.join("custom-pricing.json"),
            r#"{"models":{"gpt-4o-mini":{"input_cost_per_million_tokens":10,"output_cost_per_million_tokens":20}}}"#,
        )
        .expect("write isolated pricing");

        let payload = concat!(
            "{\"timestamp\":\"2026-03-08T10:00:00Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"00000000-0000-7000-8000-000000000001\",\"source\":\"exec\",\"originator\":\"codex_exec\",\"model_provider\":\"openai\"}}\n",
            "{\"timestamp\":\"2026-03-08T10:00:01Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}\n",
        );
        write_rollout(&sessions, ID, "10-00-00", payload);
        write_rollout(&archived, ID, "10-00-00", payload);
        PARSED_SOURCE_FILES
            .get_or_init(Default::default)
            .lock()
            .expect("parse counter lock poisoned")
            .clear();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");

        let bounded = runtime
            .block_on(read_sources(Request {
                provider: String::new(),
                metadata_only: false,
                claim_stream_version: None,
                namespace_key: Vec::new(),
                claim_output_path: None,
                discovery_entry_limit: Some(5),
                bounded: false,
                targets: vec![target("source-0", ID)],
            }))
            .expect("read truncated duplicate source");
        assert_eq!(
            bounded.targets["source-0"].status,
            super::TargetStatus::Unsupported,
            "a partial match cannot be published as ready when traversal is incomplete"
        );
        assert!(
            bounded.lifetime.is_empty() && bounded.daily.is_empty(),
            "truncated discovery publishes no partial aggregate"
        );
        assert!(
            PARSED_SOURCE_FILES
                .get_or_init(Default::default)
                .lock()
                .expect("parse counter lock poisoned")
                .is_empty(),
            "truncated discovery fails closed before reading candidate payloads"
        );

        let complete = runtime
            .block_on(read_sources(Request {
                provider: String::new(),
                metadata_only: false,
                claim_stream_version: None,
                namespace_key: Vec::new(),
                claim_output_path: None,
                discovery_entry_limit: None,
                bounded: false,
                targets: vec![target("source-0", ID)],
            }))
            .expect("read complete duplicate source");
        assert_eq!(
            complete.targets["source-0"].status,
            super::TargetStatus::Unsupported,
            "complete discovery rejects the duplicate transcript"
        );
        assert!(complete.lifetime.is_empty() && complete.daily.is_empty());
        let _ = env;
    }

    #[test]
    fn finish_keeps_incomplete_price_coverage_distinct_from_measured_zero() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let home = root.path.join("home");
        let codex_home = root.path.join("codex");
        let config = root.path.join("config");
        let sessions = codex_home
            .join("sessions")
            .join("2026")
            .join("03")
            .join("08");
        fs::create_dir_all(&sessions).expect("create Codex sessions");
        fs::create_dir_all(&config).expect("create config");
        fs::create_dir_all(&home).expect("create home");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("CODEX_HOME", codex_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("settings.json"),
            r#"{"scanner":{"bucketTimezone":"UTC"}}"#,
        )
        .expect("write isolated Tokscale settings");
        let unknown_model = "review-unknown-model-991";
        write_rollout(
            &sessions,
            ID,
            "10-00-00",
            &format!(
                concat!(
                    "{{\"timestamp\":\"2026-03-08T10:00:00Z\",\"type\":\"session_meta\",\"payload\":{{\"id\":\"{}\",\"source\":\"exec\",\"originator\":\"codex_exec\",\"model_provider\":\"openai\"}}}}\n",
                    "{{\"timestamp\":\"2026-03-08T10:00:01Z\",\"type\":\"turn.completed\",\"model\":\"{}\",\"usage\":{{\"input_tokens\":12,\"output_tokens\":3}}}}\n",
                ),
                ID, unknown_model
            ),
        );
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let response = runtime
            .block_on(read_sources(Request {
                provider: String::new(),
                metadata_only: false,
                claim_stream_version: None,
                namespace_key: Vec::new(),
                claim_output_path: None,
                discovery_entry_limit: None,
                bounded: false,
                targets: vec![target("source-0", ID)],
            }))
            .expect("read unpriced source");
        assert_eq!(
            response.targets["source-0"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(response.lifetime.len(), 1);
        let entry = &response.lifetime[0];
        assert_eq!(entry.total, Some(15));
        assert_eq!(entry.cost, 0.0);
        assert!(
            !entry.price_coverage_complete,
            "unpriced tokens must not look like a known zero cost"
        );
        let _ = env;
    }

    fn target(key: &str, transcript_id: &str) -> Target {
        Target {
            client: String::new(),
            key: key.to_string(),
            transcript_id: transcript_id.to_string(),
            subject_bindings: Vec::new(),
            ownership_source_handle: Vec::new(),
            source_order_rank: None,
            vibe_store: false,
        }
    }

    fn write_rollout(sessions: &Path, id: &str, time: &str, contents: &str) -> PathBuf {
        let path = sessions.join(format!("rollout-2026-03-08T{time}-{id}.jsonl"));
        fs::write(&path, contents).expect("write rollout fixture");
        fs::canonicalize(path).expect("canonicalize rollout fixture")
    }

    fn write_large_rollout(sessions: &Path, id: &str, time: &str) -> PathBuf {
        let path = sessions.join(format!("rollout-2026-03-08T{time}-{id}.jsonl"));
        let mut file = fs::File::create(&path).expect("create large Codex fixture");
        let padding = "x".repeat(1024 * 1024);
        for _ in 0..17 {
            writeln!(
                file,
                "{{\"type\":\"unknown_large_record\",\"padding\":\"{padding}\"}}"
            )
            .expect("write bounded large record");
        }
        writeln!(
            file,
            "{{\"timestamp\":\"2026-03-08T20:00:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{{\"input_tokens\":7,\"output_tokens\":1}}}}"
        )
        .expect("write large fixture usage");
        file.sync_all().expect("flush large Codex fixture");
        fs::canonicalize(path).expect("canonicalize large rollout")
    }

    fn write_oversized_rollout(sessions: &Path, id: &str, time: &str) -> PathBuf {
        let path = sessions.join(format!("rollout-2026-03-08T{time}-{id}.jsonl"));
        let mut file = fs::File::create(&path).expect("create oversized Codex fixture");
        file.write_all(b"{\"type\":\"unknown_large_record\",\"padding\":\"")
            .expect("write oversized record prefix");
        let padding = vec![b'x'; 64 * 1024];
        let mut remaining = 16 * 1024 * 1024 + 1;
        while remaining > 0 {
            let count = remaining.min(padding.len());
            file.write_all(&padding[..count])
                .expect("write oversized record payload");
            remaining -= count;
        }
        file.write_all(b"\"}\n").expect("finish oversized record");
        file.write_all(
            b"{\"timestamp\":\"2026-03-08T21:00:00Z\",\"type\":\"turn.completed\",\"model\":\"gpt-4o-mini\",\"usage\":{\"input_tokens\":31,\"output_tokens\":5}}\n",
        )
        .expect("write usage after oversized record");
        file.sync_all().expect("flush oversized fixture");
        fs::canonicalize(path).expect("canonicalize oversized rollout")
    }

    #[derive(Debug, PartialEq)]
    struct SnapshotRow {
        session_id: String,
        model: String,
        input: i64,
        output: i64,
        cache_read: i64,
        cache_write: i64,
        reasoning: i64,
        message_count: i64,
        provider: String,
        client: String,
        date: Option<String>,
        total: Option<i64>,
        cost: f64,
    }

    fn entry_snapshot(
        session_id: String,
        model: String,
        input: i64,
        output: i64,
        cache_read: i64,
        cache_write: i64,
        reasoning: i64,
        message_count: i64,
        provider: String,
        client: String,
        date: Option<String>,
        total: Option<i64>,
        cost: f64,
    ) -> SnapshotRow {
        SnapshotRow {
            session_id,
            model,
            input,
            output,
            cache_read,
            cache_write,
            reasoning,
            message_count,
            provider,
            client,
            date,
            total,
            cost,
        }
    }

    fn snapshots(mut entries: Vec<Entry>) -> Vec<SnapshotRow> {
        let mut rows = entries
            .drain(..)
            .map(|entry| {
                entry_snapshot(
                    entry.session_id,
                    entry.model,
                    entry.input.expect("complete source input"),
                    entry.output.expect("complete source output"),
                    entry.cache_read,
                    entry.cache_write.expect("complete source cache writes"),
                    entry.reasoning.expect("complete source reasoning"),
                    entry.message_count,
                    entry.provider,
                    entry.client,
                    entry.date,
                    entry.total,
                    entry.cost,
                )
            })
            .collect::<Vec<_>>();
        rows.sort_by(|left, right| {
            (&left.session_id, &left.model, &left.date, &left.provider).cmp(&(
                &right.session_id,
                &right.model,
                &right.date,
                &right.provider,
            ))
        });
        rows
    }

    fn is_selected_rollout(session_id: &str, selected: &[&str]) -> bool {
        selected
            .iter()
            .any(|id| session_id.ends_with(&format!("-{id}")))
    }

    struct TestDir {
        path: PathBuf,
    }

    #[test]
    fn live_snapshot_drops_a_half_written_last_record() {
        let root = TestDir::new();
        let path = root.path.join("rollout.jsonl");
        let scratch = TestDir::new();
        for (tail, kept) in [("{\"b\":", ""), ("{\"b\":2}", "{\"b\":2}")] {
            fs::write(&path, format!("{{\"a\":1}}\n{tail}")).expect("write rollout");
            let before = super::fingerprint(&fs::metadata(&path).expect("stat rollout"));
            let snapshot =
                super::live_snapshot(&path, &scratch.path, before).expect("snapshot rollout");
            assert_eq!(
                fs::read_to_string(&snapshot.0).expect("read snapshot"),
                format!("{{\"a\":1}}\n{kept}")
            );
            assert!(super::unchanged_prefix(&snapshot, &path).expect("compare prefix"));
        }
    }
    #[test]
    fn live_snapshot_is_stable_across_appends_and_removed_after_use() {
        let dir = TestDir::new();
        let scratch = TestDir::new();
        let path = dir.path.join("rollout.jsonl");
        fs::write(&path, b"{}\n").unwrap();
        let before = super::fingerprint(&fs::metadata(&path).unwrap());
        let snapshot = super::live_snapshot(&path, &scratch.path, before).unwrap();
        fs::write(&path, b"{}\n{}\n").unwrap();
        assert_eq!(fs::read(&snapshot.0).unwrap(), b"{}\n");
        assert!(super::unchanged_prefix(&snapshot, &path).unwrap());
        fs::write(&path, b"[]\n{}\n").unwrap();
        assert!(!super::unchanged_prefix(&snapshot, &path).unwrap());
        drop(snapshot);
        fs::write(&path, b"").unwrap();
        assert!(super::live_snapshot(&path, &scratch.path, before).is_err());
        assert!(!scratch.path.join("rollout.jsonl").exists());
    }

    impl TestDir {
        fn new() -> Self {
            let nonce = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos();
            let path = std::env::temp_dir().join(format!(
                "session-cost-reader-test-{}-{nonce}",
                std::process::id()
            ));
            fs::create_dir_all(&path).expect("create isolated test directory");
            Self { path }
        }
    }

    impl Drop for TestDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.path);
        }
    }

    struct TestEnvironment {
        previous: Vec<(&'static str, Option<OsString>)>,
    }

    impl TestEnvironment {
        fn new() -> Self {
            Self {
                previous: Vec::new(),
            }
        }

        fn set(&mut self, key: &'static str, value: &std::ffi::OsStr) {
            self.previous.push((key, std::env::var_os(key)));
            unsafe { std::env::set_var(key, value) };
        }
    }

    impl Drop for TestEnvironment {
        fn drop(&mut self) {
            for (key, value) in self.previous.drain(..).rev() {
                match value {
                    Some(value) => unsafe { std::env::set_var(key, value) },
                    None => unsafe { std::env::remove_var(key) },
                }
            }
        }
    }

    /// Builds an isolated environment with a Vibe home and custom pricing for
    /// "mistral-5-0-flash": input $2/M, output $10/M, cache read $0.5/M,
    /// cache write $3/M.
    fn vibe_env(root: &TestDir) -> TestEnvironment {
        let home = root.path.join("home");
        let vibe_home = root.path.join("vibe-home");
        let config = root.path.join("config");
        fs::create_dir_all(&home).expect("create home");
        fs::create_dir_all(&vibe_home).expect("create vibe home");
        fs::create_dir_all(&config).expect("create config");
        let mut env = TestEnvironment::new();
        env.set("HOME", home.as_os_str());
        env.set("USERPROFILE", home.as_os_str());
        env.set("VIBE_HOME", vibe_home.as_os_str());
        env.set("TOKSCALE_CONFIG_DIR", config.as_os_str());
        env.set(
            "TOKSCALE_PRICING_CACHE_ONLY",
            OsString::from("true").as_os_str(),
        );
        env.set("TZ", OsString::from("UTC").as_os_str());
        fs::write(
            config.join("custom-pricing.json"),
            r#"{"models":{"mistral-5-0-flash":{"input_cost_per_million_tokens":2,"output_cost_per_million_tokens":10,"cache_read_input_token_cost_per_million_tokens":0.5,"cache_creation_input_token_cost_per_million_tokens":3}}}"#,
        )
        .expect("write isolated pricing");
        env
    }

    /// Writes a minimal Vibe unified store under
    /// `vibe_home`/logs/session/unified/<id>.
    fn write_vibe_store(
        vibe_home: &Path,
        id: &str,
        store_format: &str,
        journal: &str,
        model: Option<&str>,
    ) {
        let dir = vibe_home
            .join("logs")
            .join("session")
            .join("unified")
            .join(id);
        fs::create_dir_all(dir.join("journal")).expect("create vibe store");
        fs::write(
            dir.join("CURRENT"),
            serde_json::json!({
                "generation": "0000000000000001",
                "session_id": id,
                "snapshot_sequence": 1,
                "store_format": store_format,
                "store_format_minor": 10,
            })
            .to_string(),
        )
        .expect("write CURRENT");
        let meta = match model {
            Some(model) => {
                serde_json::json!({"session_id": id, "config": {"active_model": model}})
            }
            None => serde_json::json!({"session_id": id, "config": {}}),
        };
        fs::write(dir.join("meta.json"), meta.to_string()).expect("write meta.json");
        fs::write(dir.join("journal").join("0000000000000001.jsonl"), journal)
            .expect("write journal");
        // A store with published history (snapshot_sequence > 0) also carries
        // its generations directory; the reader fails closed without it.
        let generation = dir.join("generations").join("0000000000000001");
        fs::create_dir_all(&generation).expect("create vibe generation");
        fs::write(
            generation.join("manifest.json"),
            serde_json::json!({
                "generation": 1,
                "recovery_journal_segment": {
                    "first_sequence": 1,
                    "path": "journal/0000000000000001.jsonl"
                }
            })
            .to_string(),
        )
        .expect("write manifest.json");
        if let Some(model) = model {
            fs::write(
                generation.join("runtime-state.json"),
                serde_json::json!({ "session_metadata": { "active_model": model } }).to_string(),
            )
            .expect("write runtime-state.json");
        }
    }

    fn vibe_action_result(seq: u64, action_id: &str, usage: serde_json::Value) -> String {
        serde_json::json!({
            "sequence": seq,
            "type": "action_result",
            "payload": {
                "action_id": action_id,
                "state": "succeeded",
                "result": {
                    "action_id": action_id,
                    "type": "llm",
                    "result": {"finish_reason": "stop", "parts": [], "usage": usage}
                }
            }
        })
        .to_string()
            + "\n"
    }

    fn run_vibe_request(id: &str) -> super::Response {
        let request: Request = serde_json::from_value(serde_json::json!({
            "targets": [{"key": "live", "transcriptId": id, "vibeStore": true}]
        }))
        .expect("decode vibe request");
        let runtime = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()
            .expect("create test runtime");
        runtime
            .block_on(read_sources(request))
            .expect("read vibe store")
    }

    #[test]
    fn vibe_store_target_reads_session_usage_and_reports_cost_when_covered() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555555";
        let model = "mistral-5-0-flash";
        let usage = serde_json::json!({
            "input_tokens": 1000,
            "cached_input_tokens": 200,
            "cache_write_tokens": 100,
            "output_tokens": 300,
            "reasoning_tokens": 50,
            "total_tokens": 1300,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            Some(model),
        );

        let response = run_vibe_request(id);

        assert_eq!(response.targets["live"].status, super::TargetStatus::Ready);
        assert_eq!(response.lifetime.len(), 1);
        let entry = &response.lifetime[0];
        assert_eq!(entry.session_id, id);
        assert_eq!(entry.client, "mistral-vibe");
        assert_eq!(entry.provider, "mistral");
        assert_eq!(entry.model, model);
        assert_eq!(entry.input, Some(700), "uncached input = 1000 - 200 - 100");
        assert_eq!(entry.cache_read, 200);
        assert_eq!(entry.cache_write, Some(100));
        assert_eq!(entry.output, Some(250), "non-reasoning output = 300 - 50");
        assert_eq!(entry.reasoning, Some(50));
        assert_eq!(entry.message_count, 1);
        assert_eq!(entry.total, Some(1300));
        assert!(
            response.daily.is_empty(),
            "journal records carry no wall-clock timestamp, so no day bucket may be invented"
        );

        // The pricing service is a process global initialized by whichever
        // test reads sources first, so the absolute rate depends on run
        // order. The deterministic contract: cost is reported exactly when
        // the service covers the usage, at the service's own estimate.
        let tokens = tokscale_core::TokenBreakdown {
            input: 700,
            output: 250,
            cache_read: 200,
            cache_write: 100,
            cache_write_1h: 0,
            reasoning: 50,
        };
        let context = tokscale_core::pricing::PricingContext {
            raw_model: model,
            model,
            billing_provider: None,
            upstream_hint: Some("mistral"),
            service_tier: None,
            multi_call_aggregate: false,
        };
        let runtime = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()
            .expect("create test runtime");
        let pricing = runtime
            .block_on(tokscale_core::pricing::PricingService::get_or_init())
            .expect("pricing service");
        let estimate = pricing.estimate_context(&context, &tokens);
        assert_eq!(
            entry.price_coverage_complete, estimate.coverage,
            "price coverage is reported exactly when pricing covers the usage"
        );
        if estimate.coverage {
            assert_eq!(entry.cost, estimate.cost);
        } else {
            assert_eq!(
                entry.cost, 0.0,
                "uncovered usage reports no measured cost, only incomplete coverage"
            );
        }
    }

    #[test]
    fn vibe_completions_price_covered_models_and_leave_others_unpriced() {
        let root = TestDir::new();
        let pricing_path = root.path.join("custom-pricing.json");
        fs::write(
            &pricing_path,
            r#"{"models":{"mistral-5-0-flash":{"input_cost_per_million_tokens":2,"output_cost_per_million_tokens":10,"cache_read_input_token_cost_per_million_tokens":0.5,"cache_creation_input_token_cost_per_million_tokens":3}}}"#,
        )
        .expect("write pricing fixture");
        let pricing = tokscale_core::pricing::PricingService::new_with_custom(
            tokscale_core::pricing::custom::CustomPricing::load_from_path(&pricing_path),
            HashMap::new(),
            HashMap::new(),
        );
        let completion = |action_id: &str, usage: super::vibe::VibeUsage, model: Option<&str>| {
            super::vibe::VibeCompletion {
                action_id: action_id.to_string(),
                usage,
                model: model.map(str::to_string),
                model_conflicted: model.is_none(),
                sequence: 5,
            }
        };
        let outcome = super::vibe::VibeParseOutcome {
            committed_usage: None,
            completions: vec![
                completion(
                    "action-aaa",
                    super::vibe::VibeUsage {
                        input_tokens: 1000,
                        cached_input_tokens: 200,
                        cache_write_tokens: 100,
                        output_tokens: 300,
                        reasoning_tokens: 50,
                    },
                    Some("mistral-5-0-flash"),
                ),
                completion(
                    "action-bbb",
                    super::vibe::VibeUsage {
                        input_tokens: 100,
                        ..Default::default()
                    },
                    Some("mystery-model"),
                ),
                completion(
                    "action-ccc",
                    super::vibe::VibeUsage {
                        input_tokens: 50,
                        ..Default::default()
                    },
                    None,
                ),
            ],
            incomplete_records: 0,
        };

        let messages: Vec<_> = outcome
            .completions
            .iter()
            .map(|completion| {
                super::vibe_completion_message("session-id", completion, Some(&pricing)).0
            })
            .collect();

        assert_eq!(messages.len(), 3, "one message per resolved model");
        let priced = messages
            .iter()
            .find(|message| message.model_id.as_str() == "mistral-5-0-flash")
            .expect("priced group");
        assert_eq!(priced.cost_source, super::CostSource::Estimated);
        // (700*2 + 300*10 + 200*0.5 + 100*3) / 1e6; reasoning bills at the
        // output rate, so output is 250 + 50 = 300.
        assert!(
            (priced.cost - 0.0048).abs() < 1e-12,
            "expected 0.0048, got {}",
            priced.cost
        );
        assert_eq!(priced.message_count, 1);
        assert_eq!(priced.client.as_str(), "mistral-vibe");
        assert_eq!(priced.provider_id.as_str(), "mistral");
        let unpriced = messages
            .iter()
            .find(|message| message.model_id.as_str() == "mystery-model")
            .expect("unpriced group");
        assert_eq!(
            unpriced.cost_source,
            super::CostSource::Unknown,
            "uncovered pricing leaves the cost unknown"
        );
        let unknown = messages
            .iter()
            .find(|message| message.model_id.as_str() == "unknown")
            .expect("unknown-model group");
        assert_eq!(
            unknown.cost_source,
            super::CostSource::Unknown,
            "unknown model attribution stays unpriced"
        );
    }

    #[test]
    fn vibe_store_with_incomplete_records_fails_closed() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555560";
        let good = serde_json::json!({
            "input_tokens": 100,
            "cached_input_tokens": 0,
            "cache_write_tokens": 0,
            "output_tokens": 10,
            "reasoning_tokens": 0,
            "total_tokens": 110,
        });
        let bad = serde_json::json!({
            "input_tokens": 100,
            "cached_input_tokens": 80,
            "cache_write_tokens": 50,
            "output_tokens": 10,
            "reasoning_tokens": 0,
            "total_tokens": 110,
        });
        let journal = format!(
            "{}{}",
            vibe_action_result(5, "action-good", good),
            vibe_action_result(7, "action-bad", bad)
        );
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &journal,
            Some("mistral-5-0-flash"),
        );

        let response = run_vibe_request(id);

        assert_eq!(
            response.targets["live"].status,
            super::TargetStatus::ReadFailed,
            "partial usage must not be presented as a complete report"
        );
        assert!(
            response.lifetime.is_empty(),
            "no entries are emitted when coverage is incomplete"
        );
    }

    #[test]
    fn vibe_store_with_unknown_format_is_unsupported() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555556";
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v2",
            "",
            Some("mistral-5-0-flash"),
        );

        let response = run_vibe_request(id);

        assert_eq!(
            response.targets["live"].status,
            super::TargetStatus::Unsupported,
            "unknown store versions fail closed"
        );
        assert!(response.lifetime.is_empty());
    }

    #[test]
    fn vibe_store_target_without_store_directory_is_missing() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);

        let response = run_vibe_request("11111111-2222-3333-4444-555555555557");

        assert_eq!(
            response.targets["live"].status,
            super::TargetStatus::Missing
        );
        assert!(response.lifetime.is_empty());
    }

    #[test]
    fn vibe_store_with_unpriced_model_reports_tokens_without_cost() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555558";
        let usage = serde_json::json!({
            "input_tokens": 100,
            "cached_input_tokens": 0,
            "cache_write_tokens": 0,
            "output_tokens": 10,
            "reasoning_tokens": 0,
            "total_tokens": 110,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            Some("mystery-model"),
        );

        let response = run_vibe_request(id);

        assert_eq!(response.targets["live"].status, super::TargetStatus::Ready);
        assert_eq!(response.lifetime.len(), 1);
        let entry = &response.lifetime[0];
        assert_eq!(entry.input, Some(100));
        assert_eq!(entry.output, Some(10));
        assert_eq!(entry.cost, 0.0, "unpriced models must not invent a cost");
        assert!(
            !entry.price_coverage_complete,
            "unpriced models mark price coverage incomplete so the cost stays unknown"
        );
        let wire = serde_json::to_value(&response).expect("serialize response");
        assert_eq!(
            wire["lifetime"][0]["priceCoverageComplete"],
            serde_json::json!(false),
            "the coverage flag marks the cost unknown for readers"
        );
    }

    #[test]
    fn vibe_store_without_model_evidence_reports_tokens_without_cost() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555559";
        let usage = serde_json::json!({
            "input_tokens": 100,
            "cached_input_tokens": 0,
            "cache_write_tokens": 0,
            "output_tokens": 10,
            "reasoning_tokens": 0,
            "total_tokens": 110,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            None,
        );

        let response = run_vibe_request(id);

        assert_eq!(response.targets["live"].status, super::TargetStatus::Ready);
        assert_eq!(response.lifetime.len(), 1);
        let entry = &response.lifetime[0];
        assert_eq!(entry.model, "unknown");
        assert_eq!(entry.input, Some(100));
        assert_eq!(
            entry.cost, 0.0,
            "unknown model attribution must remain unpriced"
        );
        assert!(
            !entry.price_coverage_complete,
            "unknown model attribution marks price coverage incomplete"
        );
    }

    fn vibe_claim_request(
        id: &str,
        namespace_key: &[u8],
        spool_path: &Path,
        rank: Option<u64>,
        handle: Option<Vec<u8>>,
    ) -> Request {
        let mut target = serde_json::json!({
            "key": "source-0",
            "transcriptId": id,
            "vibeStore": true,
            "subjectBindings": ["binding-a", "binding-b"]
        });
        if let Some(rank) = rank {
            target["sourceOrderRank"] = serde_json::json!(rank);
        }
        if let Some(handle) = handle {
            target["ownershipSourceHandle"] = serde_json::json!(handle);
        }
        serde_json::from_value(serde_json::json!({
            "claimStreamVersion": 1,
            "namespaceKey": namespace_key,
            "claimOutputPath": spool_path,
            "targets": [target]
        }))
        .expect("decode vibe claim request")
    }

    fn read_claims(
        request: Request,
        spool_path: &Path,
    ) -> Result<super::Response, Box<dyn std::error::Error>> {
        let spool = open_claim_spool(spool_path).expect("create protected claim spool");
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        runtime.block_on(read_sources_with_spool(request, Some(spool)))
    }

    fn spool_rows(spool_path: &Path) -> Vec<SourceClaim> {
        fs::read_to_string(spool_path)
            .expect("read private claim spool")
            .lines()
            .map(|line| serde_json::from_str(line).expect("decode claim row"))
            .collect()
    }

    #[test]
    fn vibe_claim_metadata_returns_fingerprint_order_key_and_handle() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555561";
        let usage = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 0, "cache_write_tokens": 0,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            Some("mistral-5-0-flash"),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let request: Request = serde_json::from_value(serde_json::json!({
            "metadataOnly": true,
            "claimStreamVersion": 1,
            "namespaceKey": namespace_key,
            "targets": [{"key": "source-0", "transcriptId": id, "vibeStore": true}]
        }))
        .expect("decode vibe metadata request");
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create test runtime");
        let metadata = runtime
            .block_on(read_sources(request))
            .expect("read vibe metadata");

        let result = &metadata.targets["source-0"];
        assert_eq!(result.status, super::TargetStatus::Ready);
        let fingerprint = result
            .fingerprint
            .as_ref()
            .expect("vibe metadata carries a fingerprint");
        assert!(
            fingerprint.starts_with("sha256:"),
            "fingerprint = {fingerprint}"
        );
        let order = result
            .source_order_key
            .as_ref()
            .expect("vibe metadata carries a deterministic order key");
        assert_eq!(order.path_order_key, format!("logs/session/unified/{id}"));
        let handle = super::source_handle(&namespace_key, id);
        assert_eq!(
            result.ownership_source_handle.as_deref(),
            Some(handle.as_slice()),
            "vibe metadata carries the ownership source handle"
        );
    }

    #[test]
    fn vibe_claim_read_emits_undated_keyed_claims_per_binding() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555562";
        let first = serde_json::json!({
            "input_tokens": 1000, "cached_input_tokens": 200, "cache_write_tokens": 100,
            "output_tokens": 300, "reasoning_tokens": 50, "total_tokens": 1300,
        });
        let second = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 0, "cache_write_tokens": 0,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        let journal = format!(
            "{}{}",
            vibe_action_result(5, "action-aaa", first),
            vibe_action_result(7, "action-bbb", second)
        );
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &journal,
            Some("mistral-5-0-flash"),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let handle = super::source_handle(&namespace_key, id);
        let spool_path = root.path.join("claims.ndjson");
        let request = vibe_claim_request(
            id,
            &namespace_key,
            &spool_path,
            Some(7),
            Some(handle.clone()),
        );

        let claims = read_claims(request, &spool_path).expect("read vibe claims");

        assert_eq!(
            claims.targets["source-0"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            claims.claim_count,
            Some(4),
            "two completions times two bindings"
        );
        let rows = spool_rows(&spool_path);
        assert_eq!(rows.len(), 4);
        for binding in ["binding-a", "binding-b"] {
            let binding_rows = rows
                .iter()
                .filter(|claim| claim.subject_binding == binding)
                .collect::<Vec<_>>();
            assert_eq!(binding_rows.len(), 2);
            for (ordinal, claim) in binding_rows.iter().enumerate() {
                assert_eq!(claim.source_order_rank, 7);
                assert_eq!(claim.source_ordinal, ordinal as u64);
                assert!(claim.key_present);
                assert!(claim.undated, "vibe journal records carry no timestamps");
                assert!(claim.date.is_none());
                assert!(
                    claim.timezone.is_none(),
                    "undated claims carry no source timezone"
                );
                assert_eq!(claim.client, "mistral-vibe");
                assert_eq!(claim.provider_id, "mistral");
                assert_eq!(claim.message_count, 1);
                assert_eq!(claim.ownership_source_handle, handle);
                assert_eq!(
                    claim.cost_contribution.is_some(),
                    claim.price_coverage_complete,
                    "cost is contributed exactly when pricing covers the usage"
                );
            }
        }
        let digests = rows
            .iter()
            .filter(|claim| claim.subject_binding == "binding-a")
            .map(|claim| claim.key_digest.clone().expect("keyed claim has a digest"))
            .collect::<Vec<_>>();
        let expected = ["action-aaa", "action-bbb"]
            .iter()
            .map(|action| {
                super::dedup_key_digest(
                    &namespace_key,
                    super::VIBE_PARSER_SEMANTICS,
                    action.as_bytes(),
                )
            })
            .collect::<Vec<_>>();
        assert_eq!(
            digests, expected,
            "claim identity keys on the action id so replays dedup"
        );
        let first_tokens = rows
            .iter()
            .find(|claim| claim.subject_binding == "binding-a" && claim.source_ordinal == 0)
            .expect("first claim")
            .tokens
            .clone();
        assert_eq!(first_tokens.input, 700);
        assert_eq!(first_tokens.cache_read, 200);
        assert_eq!(first_tokens.cache_write, 100);
        assert_eq!(first_tokens.output, 250);
        assert_eq!(first_tokens.reasoning, 50);
    }

    #[test]
    fn vibe_claim_read_requires_a_source_rank() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555563";
        let usage = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 0, "cache_write_tokens": 0,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            Some("mistral-5-0-flash"),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let handle = super::source_handle(&namespace_key, id);
        let spool_path = root.path.join("claims.ndjson");
        let request = vibe_claim_request(id, &namespace_key, &spool_path, None, Some(handle));

        let result = read_claims(request, &spool_path);

        assert!(
            result.is_err(),
            "a claim request without a source rank must fail"
        );
    }

    #[test]
    fn vibe_claim_read_rejects_a_foreign_handle() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555564";
        let usage = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 0, "cache_write_tokens": 0,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &vibe_action_result(5, "action-aaa", usage),
            Some("mistral-5-0-flash"),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let spool_path = root.path.join("claims.ndjson");
        let request = vibe_claim_request(
            id,
            &namespace_key,
            &spool_path,
            Some(7),
            Some(vec![0x99; 32]),
        );

        let result = read_claims(request, &spool_path);

        assert!(
            result.is_err(),
            "a claim request whose handle does not match the transcript must fail"
        );
    }

    #[test]
    fn vibe_claim_read_with_incomplete_records_fails_closed() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let id = "11111111-2222-3333-4444-555555555565";
        let good = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 0, "cache_write_tokens": 0,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        let bad = serde_json::json!({
            "input_tokens": 100, "cached_input_tokens": 80, "cache_write_tokens": 50,
            "output_tokens": 10, "reasoning_tokens": 0, "total_tokens": 110,
        });
        let journal = format!(
            "{}{}",
            vibe_action_result(5, "action-good", good),
            vibe_action_result(7, "action-bad", bad)
        );
        write_vibe_store(
            &root.path.join("vibe-home"),
            id,
            "mistral.vibe.unified-session-store/v1",
            &journal,
            Some("mistral-5-0-flash"),
        );
        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let handle = super::source_handle(&namespace_key, id);
        let spool_path = root.path.join("claims.ndjson");
        let request = vibe_claim_request(id, &namespace_key, &spool_path, Some(7), Some(handle));

        let claims = read_claims(request, &spool_path).expect("read vibe claims");

        assert_eq!(
            claims.targets["source-0"].status,
            super::TargetStatus::ReadFailed,
            "partial usage must not be presented as a complete claim stream"
        );
        assert_eq!(claims.claim_count, Some(0), "no claims are emitted");
        assert!(
            spool_rows(&spool_path).is_empty(),
            "the spool stays empty for an unreadable source"
        );
    }

    fn vibe_projection_snapshot(
        id: &str,
        input: i64,
        output: i64,
        cache_read: i64,
    ) -> serde_json::Value {
        serde_json::json!({
            "format": "harness.public-session-state/v1",
            "session": {
                "id": id,
                "token_usage": {
                    "input_tokens": input, "output_tokens": output,
                    "total_tokens": input + output, "cached_input_tokens": cache_read,
                }
            }
        })
    }

    fn publish_vibe_generation(store: &Path, id: &str, sequence: u64, snapshot: serde_json::Value) {
        use sha2::{Digest, Sha256};
        let generation = format!("{sequence:016}");
        let dir = store.join("generations").join(&generation);
        let journal = format!("journal/{:016}.jsonl", sequence + 1);
        fs::create_dir_all(&dir).expect("create generation");
        fs::create_dir_all(store.join("journal")).expect("create journal");
        fs::write(store.join(&journal), b"").expect("open next journal segment");
        let projection = serde_json::to_vec(&serde_json::json!({
            "projection_state_version": 1, "session_id": id,
            "snapshot_sequence": sequence, "snapshot": snapshot,
        }))
        .expect("encode projection");
        fs::write(dir.join("projection-state.json"), &projection).expect("write projection");
        let manifest = serde_json::to_vec(&serde_json::json!({
            "generation": generation, "session_id": id, "snapshot_sequence": sequence,
            "recovery_journal_segment": {"path": journal, "first_sequence": sequence + 1},
            "projection_state": {
                "path": "projection-state.json",
                "sha256": format!("{:x}", Sha256::digest(&projection))
            }
        }))
        .expect("encode manifest");
        fs::write(dir.join("manifest.json"), &manifest).expect("write manifest");
        fs::write(
            store.join("CURRENT"),
            serde_json::json!({
                "store_format": super::vibe::VIBE_STORE_FORMAT, "store_format_minor": 10,
                "session_id": id, "generation": generation, "snapshot_sequence": sequence,
                "manifest_sha256": format!("{:x}", Sha256::digest(&manifest))
            })
            .to_string(),
        )
        .expect("publish generation");
    }

    #[test]
    fn vibe_rotation_keeps_live_and_retained_committed_totals_current() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let _env = vibe_env(&root);
        let store = root.path.join("vibe-home/logs/session/unified").join(ID);
        publish_vibe_generation(&store, ID, 0, vibe_projection_snapshot(ID, 0, 0, 0));
        fs::write(
            store.join("journal/0000000000000001.jsonl"),
            vibe_action_result(
                1,
                "first",
                serde_json::json!({
                    "input_tokens": 400, "output_tokens": 100, "total_tokens": 500,
                }),
            ),
        )
        .expect("write first turn");
        publish_vibe_generation(&store, ID, 2, vibe_projection_snapshot(ID, 400, 100, 0));
        let first = run_vibe_request(ID);
        assert_eq!(first.lifetime[0].total, Some(500));
        assert_eq!(first.lifetime[0].input, Some(400));

        fs::write(
            store.join("journal/0000000000000003.jsonl"),
            vibe_action_result(
                3,
                "second",
                serde_json::json!({
                    "input_tokens": 600, "output_tokens": 200, "total_tokens": 800,
                    "cached_input_tokens": 200,
                }),
            ),
        )
        .expect("write second turn");
        publish_vibe_generation(&store, ID, 4, vibe_projection_snapshot(ID, 1000, 300, 200));
        fs::remove_dir_all(store.join("generations/0000000000000000"))
            .expect("prune initial generation");
        fs::remove_file(store.join("journal/0000000000000001.jsonl"))
            .expect("rotate initial journal");
        let settled = run_vibe_request(ID);
        assert_eq!(settled.targets["live"].status, super::TargetStatus::Ready);
        assert_eq!(settled.lifetime.len(), 1);
        assert_eq!(settled.lifetime[0].total, Some(1300));
        assert_eq!(settled.lifetime[0].cache_read, 200);
        assert_eq!(settled.lifetime[0].input, None);
        assert_eq!(settled.lifetime[0].token_coverage_complete, Some(false));
        assert!(!settled.lifetime[0].price_coverage_complete);

        fs::write(
            store.join("journal/0000000000000005.jsonl"),
            format!(
                "{}\n",
                serde_json::json!({
                    "type": "projection_delta", "sequence": 5,
                    "payload": {"delta": [{
                        "op": "set_envelope", "state": vibe_projection_snapshot(ID, 1200, 400, 250),
                    }]}
                })
            ),
        )
        .expect("update the current projection");
        let live = run_vibe_request(ID);
        assert_eq!(live.lifetime[0].total, Some(1600));

        let namespace_key = (0_u8..32).collect::<Vec<_>>();
        let spool_path = root.path.join("rotated.ndjson");
        let request = vibe_claim_request(ID, &namespace_key, &spool_path, Some(0), None);
        let retained = read_claims(request, &spool_path).expect("read retained total");
        assert_eq!(
            retained.targets["source-0"].status,
            super::TargetStatus::Ready
        );
        assert_eq!(
            retained.claim_count,
            Some(2),
            "one snapshot for each binding"
        );
        for claim in spool_rows(&spool_path) {
            assert_eq!(claim.partial_token_total, Some(1600));
            assert_eq!(claim.tokens.cache_read, 250);
            assert!(!claim.key_present);
            assert!(claim.undated);
            assert!(claim.cost_contribution.is_none());
        }
    }

    #[test]
    fn vibe_only_request_keeps_its_own_discovery_budget() {
        let _env_lock = ENV_LOCK.lock().expect("environment lock poisoned");
        let root = TestDir::new();
        let mut env = vibe_env(&root);
        let codex = root.path.join("codex");
        let sessions = codex.join("sessions");
        fs::create_dir_all(&sessions).expect("create Codex root");
        write_rollout(&sessions, ID, "10-00-00", "");
        env.set("CODEX_HOME", codex.as_os_str());
        write_vibe_store(
            &root.path.join("vibe-home"),
            ID,
            super::vibe::VIBE_STORE_FORMAT,
            &vibe_action_result(
                1,
                "first",
                serde_json::json!({
                    "input_tokens": 9, "output_tokens": 1, "total_tokens": 10,
                }),
            ),
            None,
        );
        let request: Request = serde_json::from_value(serde_json::json!({
            "discoveryEntryLimit": 1,
            "targets": [{"key": "live", "transcriptId": ID, "vibeStore": true}]
        }))
        .expect("decode Vibe request");
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .expect("create runtime");
        let result = runtime.block_on(read_sources(request)).expect("read Vibe");
        assert_eq!(result.targets["live"].status, super::TargetStatus::Ready);
        assert_eq!(result.lifetime[0].total, Some(10));
    }
}
