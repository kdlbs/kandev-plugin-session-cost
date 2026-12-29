use super::*;
use rusqlite::{Connection, OpenFlags};
type Error = Box<dyn std::error::Error>;

// Loads one session without opening other sessions of the client. `None` means
// that the client has no session-scoped reader.
pub(super) fn messages(
    client: &str,
    id: &str,
    limit: usize,
) -> Option<Result<Vec<UnifiedMessage>, Error>> {
    let Some(home) = tokscale_core::paths::home_dir() else {
        return Some(Err("no home".into()));
    };
    Some(match client {
        "copilot" => copilot(&provider_root("COPILOT_HOME", home.join(".copilot")), id),
        "claude" => claude(
            &provider_root("CLAUDE_CONFIG_DIR", home.join(".claude")).join("projects"),
            id,
            limit,
        ),
        "opencode" => opencode(
            &provider_root("XDG_DATA_HOME", home.join(".local/share")).join("opencode/opencode.db"),
            id,
        ),
        "antigravity-cli" => antigravity(
            &provider_root("GEMINI_CLI_HOME", home.join(".gemini"))
                .join("antigravity-cli/conversations"),
            id,
        ),
        "grok" => grok(
            &provider_root("GROK_HOME", home.join(".grok")).join("agent-host/sessions"),
            id,
        ),
        "cursor" => cursor(
            &provider_root("TOKSCALE_CONFIG_DIR", home.join(".config/tokscale"))
                .join("cursor-cache"),
            id,
        ),
        _ => return None,
    })
}

fn priced(
    messages: Result<Vec<UnifiedMessage>, Error>,
    pricing: &PricingService,
) -> Result<Vec<Entry>, Error> {
    let mut result = HashMap::new();
    for mut m in messages? {
        let (covered, unverified) = price_message(pricing, &mut m);
        add_message(&mut result, &m, None, covered).price_unverified |= unverified;
    }
    Ok(finish(result))
}

// Keeps the first copy of a message that a session's files repeat.
fn unique(mut messages: Vec<UnifiedMessage>) -> Vec<UnifiedMessage> {
    let mut seen = HashSet::new();
    messages.retain(|m| {
        m.dedup_key
            .as_ref()
            .is_none_or(|key| seen.insert(key.to_string()))
    });
    messages
}

pub(super) fn read(request: &Request, pricing: &PricingService) -> Result<Response, Error> {
    let t = &request.targets[0];
    let entries = messages(
        &request.provider,
        &t.transcript_id,
        request.discovery_entry_limit.unwrap_or(0),
    )
    .unwrap_or_else(|| Err("unsupported provider".into()));
    let entries = priced(entries, pricing);
    let (status, lifetime) = match entries {
        Ok(rows) if rows.is_empty() => (TargetStatus::Missing, vec![]),
        Ok(rows) => (TargetStatus::Ready, rows),
        Err(_) => (TargetStatus::Unsupported, vec![]),
    };
    Ok(Response {
        lifetime,
        daily: vec![],
        targets: BTreeMap::from([(
            t.key.clone(),
            TargetResult {
                status,
                fingerprint: None,
                ownership_source_handle: None,
                source_order_rank: None,
                source_order_key: None,
            },
        )]),
        claim_stream_version: None,
        claim_count: None,
        claim_bytes: None,
    })
}

fn provider_root(name: &str, fallback: PathBuf) -> PathBuf {
    std::env::var_os(name)
        .map(PathBuf::from)
        .filter(|p| p.is_absolute())
        .unwrap_or(fallback)
}

fn claude(root: &Path, id: &str, limit: usize) -> Result<Vec<UnifiedMessage>, Error> {
    let Some(uuid) = normalize_uuid(id) else {
        return Err("invalid session".into());
    };
    if !root.exists() {
        return Ok(vec![]);
    }
    if root.symlink_metadata()?.file_type().is_symlink() {
        return Err("ambiguous root".into());
    }
    let mut matched = None;
    for (i, entry) in fs::read_dir(root)?.enumerate() {
        if i >= limit.min(200_000) {
            return Err("discovery incomplete".into());
        }
        let dir = entry?;
        if !dir.file_type()?.is_dir() {
            continue;
        }
        let path = dir.path().join(format!("{uuid}.jsonl"));
        match fs::symlink_metadata(&path) {
            Err(e) if e.kind() == io::ErrorKind::NotFound => continue,
            Ok(m) if m.is_file() && m.len() <= 512 * 1024 * 1024 && matched.is_none() => {
                matched = Some((path, fingerprint(&m)))
            }
            _ => return Err("ambiguous transcript".into()),
        }
    }
    let Some((path, before)) = matched else {
        return Ok(vec![]);
    };
    let mut files = vec![(path.clone(), before)];
    subagent_transcripts(
        &path.with_extension("").join("subagents"),
        limit.min(200_000),
        &mut 0,
        &mut files,
    )?;
    read_files(&files, id, |file| {
        tokscale_core::sessions::claudecode::parse_claude_file_with_home(file, None)
    })
}

// Claude Code writes subagent (and workflow) usage beside the session, not in
// its transcript. `journal.jsonl` and other files there are not transcripts.
fn subagent_transcripts(
    dir: &Path,
    limit: usize,
    seen: &mut usize,
    files: &mut Vec<(PathBuf, Fingerprint)>,
) -> Result<(), Error> {
    match dir.symlink_metadata() {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(()),
        Ok(meta) if meta.is_dir() => {}
        _ => return Err("invalid subagent directory".into()),
    }
    for entry in fs::read_dir(dir)? {
        let path = entry?.path();
        let meta = path.symlink_metadata()?;
        if meta.is_dir() {
            subagent_transcripts(&path, limit, seen, files)?;
            continue;
        }
        let transcript = path
            .file_name()
            .and_then(|name| name.to_str())
            .is_some_and(|name| name.starts_with("agent-") && name.ends_with(".jsonl"));
        if !transcript || meta.len() == 0 {
            continue;
        }
        *seen += 1;
        if *seen > limit || !meta.is_file() || meta.len() > 512 * 1024 * 1024 {
            return Err("discovery incomplete".into());
        }
        files.push((path, fingerprint(&meta)));
    }
    Ok(())
}

fn copilot(root: &Path, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    let uuid = normalize_uuid(id).ok_or("invalid session")?;
    let state = root.join("session-state");
    let session = state.join(uuid);
    for dir in [root, &state, &session] {
        match dir.symlink_metadata() {
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(vec![]),
            Ok(meta) if meta.is_dir() => {}
            _ => return Err("invalid session directory".into()),
        }
    }
    let path = session.join("events.jsonl");
    let before = match path.symlink_metadata() {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(vec![]),
        Ok(meta) if meta.is_file() && meta.len() <= MAX_CLAIM_SPOOL_BYTES => fingerprint(&meta),
        _ => return Err("invalid session file".into()),
    };
    read_files(&[(path, before)], id, |file| {
        tokscale_core::sessions::copilot_session_state::parse_copilot_session_state_file(file)
    })
}

// Cursor keeps no local transcript. Tokscale's synced usage caches key each
// event by conversation ID, which is the ACP session ID. `tokscale cursor sync`
// owns the network access; this only reads what it saved.
fn cursor(root: &Path, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    if normalize_uuid(id).is_none() {
        return Err("invalid session".into());
    }
    match root.symlink_metadata() {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(vec![]),
        Ok(meta) if meta.is_dir() => {}
        _ => return Err("invalid usage cache".into()),
    }
    let mut paths = Vec::new();
    for entry in fs::read_dir(root)? {
        let entry = entry?;
        let name = entry.file_name();
        let Some(name) = name.to_str() else { continue };
        if !name.starts_with("usage")
            || !name.ends_with(".json")
            || name.starts_with("usage.backup")
        {
            continue;
        }
        let meta = entry.path().symlink_metadata()?;
        if !meta.is_file() || meta.len() > MAX_CLAIM_SPOOL_BYTES {
            return Err("invalid usage cache".into());
        }
        paths.push(entry.path());
    }
    paths.sort();
    let mut result = Vec::new();
    for path in paths {
        // Sync replaces a cache atomically, so one read sees one version.
        let mut messages = tokscale_core::sessions::cursor::parse_cursor_file_deduped(&path);
        messages.retain(|m| m.session_id.as_str() == id);
        result.append(&mut messages);
    }
    Ok(unique(result))
}

fn read_files(
    files: &[(PathBuf, Fingerprint)],
    id: &str,
    parse: impl Fn(&Path) -> Vec<UnifiedMessage>,
) -> Result<Vec<UnifiedMessage>, Error> {
    let mut result = Vec::new();
    for (path, before) in files {
        // A subagent that has only just started has nothing to count yet.
        if complete_records(path)? == 0 {
            continue;
        }
        result.append(&mut session_messages(parse(path), id)?);
        // Running agents keep appending, so the estimate may lag. A file that
        // shrank, or was rewritten without growing, is not an append.
        let meta = fs::symlink_metadata(path)?;
        let after = fingerprint(&meta);
        if !meta.is_file() || (after != *before && after.len <= before.len) {
            return Err("source changed".into());
        }
    }
    Ok(unique(result))
}

fn session_messages(messages: Vec<UnifiedMessage>, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    if messages.iter().any(|m| m.session_id.as_str() != id) {
        return Err("session changed".into());
    }
    Ok(messages)
}

// Bounds and validates records before Tokscale parses them, so that corrupt
// content cannot turn partial usage into a report.
fn complete_records(path: &Path) -> Result<u64, Error> {
    let mut reader = BufReader::new(fs::File::open(path)?);
    let mut record = Vec::with_capacity(8 * 1024);
    let mut records = 0;
    loop {
        match read_bounded_jsonl_record(&mut reader, &mut record, MAX_JSONL_RECORD_BYTES)? {
            BoundedRecordRead::Eof => return Ok(records),
            BoundedRecordRead::Oversized => return Err("invalid session".into()),
            BoundedRecordRead::Line if record.iter().all(u8::is_ascii_whitespace) => {}
            BoundedRecordRead::Line if is_partial_record(&record) => return Ok(records),
            BoundedRecordRead::Line => {
                serde_json::from_slice::<serde::de::IgnoredAny>(&record)?;
                records += 1;
            }
        }
    }
}

// Reads the one file that belongs to a session, for agents whose layout names
// it after the session ID.
fn session_file(
    path: &Path,
    id: &str,
    parse: impl FnOnce(&Path) -> Vec<UnifiedMessage>,
) -> Result<Vec<UnifiedMessage>, Error> {
    match path.symlink_metadata() {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(vec![]),
        Ok(meta) if meta.is_file() && meta.len() <= MAX_CLAIM_SPOOL_BYTES => {}
        _ => return Err("invalid session file".into()),
    }
    Ok(unique(session_messages(parse(path), id)?))
}

fn antigravity(root: &Path, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    let uuid = normalize_uuid(id).ok_or("invalid session")?;
    session_file(&root.join(format!("{uuid}.db")), id, |file| {
        tokscale_core::sessions::antigravity_cli::parse_antigravity_cli_file(file)
    })
}

fn grok(root: &Path, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    let uuid = normalize_uuid(id).ok_or("invalid session")?;
    let session = root.join(uuid);
    if session.symlink_metadata().is_ok_and(|meta| !meta.is_dir()) {
        return Err("invalid session directory".into());
    }
    session_file(&session.join("usage.json"), id, |file| {
        tokscale_core::sessions::grok::parse_grok_agent_host_usage_file(file)
    })
}

// Tokscale's OpenCode parser reads every session in the database, so select the
// authorized session's rows here. `session_message` is the current layout and
// `message` the older one; an upgraded database can hold both.
const OPENCODE_QUERIES: [&str; 2] = [
    "SELECT id,data FROM session_message WHERE session_id=?1 AND type='assistant' AND json_extract(data,'$.tokens') IS NOT NULL LIMIT 100001",
    "SELECT id,data FROM message WHERE session_id=?1 AND json_extract(data,'$.role')='assistant' AND json_extract(data,'$.tokens') IS NOT NULL LIMIT 100001",
];

fn opencode(path: &Path, id: &str) -> Result<Vec<UnifiedMessage>, Error> {
    if !id.starts_with("ses_")
        || id.len() > 160
        || id.len() <= 4
        || !id[4..]
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_')
    {
        return Err("invalid session".into());
    }
    if !path.exists() {
        return Ok(vec![]);
    }
    if !path.symlink_metadata()?.is_file() {
        return Err("invalid store".into());
    }
    let db = Connection::open_with_flags(
        path,
        OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX,
    )?;
    db.execute_batch("PRAGMA query_only=ON; PRAGMA trusted_schema=OFF;")?;
    let mut result = Vec::new();
    let mut readable = false;
    let mut unreadable = None;
    for query in OPENCODE_QUERIES {
        // A database has only the layouts its OpenCode versions created.
        let mut statement = match db.prepare(query) {
            Ok(statement) => statement,
            Err(error) => {
                unreadable = Some(error);
                continue;
            }
        };
        readable = true;
        let mut rows = statement.query([id])?;
        let mut count = 0;
        while let Some(row) = rows.next()? {
            count += 1;
            if count > 100000 {
                return Err("session exceeds limit".into());
            }
            result.push(opencode_message(
                id,
                row.get(0)?,
                &row.get::<_, String>(1)?,
            )?);
        }
    }
    match unreadable {
        Some(error) if !readable => Err(error.into()),
        _ => Ok(unique(result)),
    }
}

fn opencode_message(session: &str, row_id: String, data: &str) -> Result<UnifiedMessage, Error> {
    let data: serde_json::Value = serde_json::from_str(data)?;
    let text = |flat: &str, nested: &str| {
        data.pointer(flat)
            .or_else(|| data.pointer(nested))
            .and_then(serde_json::Value::as_str)
            .ok_or("missing model")
    };
    let count = |pointer: &str| match data.pointer(pointer) {
        None | Some(serde_json::Value::Null) => Some(0),
        Some(value) => value.as_i64().filter(|n| *n >= 0),
    };
    let required = |pointer: &str| data.pointer(pointer).and(count(pointer));
    let tokens = tokscale_core::TokenBreakdown {
        input: required("/tokens/input").ok_or("missing tokens")?,
        output: required("/tokens/output").ok_or("missing tokens")?,
        cache_read: count("/tokens/cache/read").ok_or("invalid tokens")?,
        cache_write: count("/tokens/cache/write").ok_or("invalid tokens")?,
        reasoning: count("/tokens/reasoning").ok_or("invalid tokens")?,
        ..Default::default()
    };
    // A zero cost means OpenCode had no price for the reply; estimate those.
    let cost = data
        .pointer("/cost")
        .and_then(serde_json::Value::as_f64)
        .filter(|cost| cost.is_finite() && *cost > 0.0);
    let mut message = UnifiedMessage::new(
        "opencode",
        text("/modelID", "/model/id")?,
        text("/providerID", "/model/providerID")?,
        session,
        data.pointer("/time/created")
            .and_then(serde_json::Value::as_f64)
            .unwrap_or(0.0) as i64,
        tokens,
        cost.unwrap_or(0.0),
    );
    if cost.is_some() {
        message.cost_source = CostSource::ProviderReported;
    }
    message.dedup_key = Some(
        data.pointer("/id")
            .and_then(serde_json::Value::as_str)
            .map_or(row_id, str::to_string),
    );
    Ok(message)
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn claude_requires_one_matching_session() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = std::env::temp_dir().join(format!(
            "cost-project-{}-{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(root.join("a")).unwrap();
        let file = root.join("a").join(format!("{id}.jsonl"));
        let row = serde_json::json!({"type":"assistant","sessionId":id,"timestamp":"2026-12-01T10:00:00Z","requestId":"req","message":{"role":"assistant","id":"msg1","type":"message","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":5}}});
        fs::write(&file, format!("{row}\n{row}\n")).unwrap();
        let result = priced(claude(&root, id, 100), &pricing).unwrap();
        assert_eq!(result.len(), 1);
        assert_eq!(result[0].input, Some(10));
        fs::create_dir(root.join("b")).unwrap();
        fs::copy(&file, root.join("b").join(format!("{id}.jsonl"))).unwrap();
        assert!(priced(claude(&root, id, 100), &pricing).is_err());
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn cursor_reads_only_the_authorized_conversation() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = std::env::temp_dir().join(format!(
            "cost-cursor-{}-{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        assert!(priced(cursor(&root, id), &pricing).unwrap().is_empty());
        fs::create_dir_all(root.join("archive")).unwrap();
        let event = |conversation: &str, event: &str, cents: f64| serde_json::json!({"conversationId":conversation,"usageEventId":event,"model":"gpt-5","timestamp":"1798280973158","chargedCents":1.0,"tokenUsage":{"inputTokens":10,"outputTokens":5,"cacheReadTokens":2,"totalCents":cents}});
        let write = |name: &str, rows: Vec<serde_json::Value>| {
            fs::write(
                root.join(name),
                serde_json::json!({"usageEventsDisplay":rows}).to_string(),
            )
            .unwrap();
        };
        write(
            "usage.json",
            vec![event(id, "a", 25.0), event("other", "b", 900.0)],
        );
        // A second account cache repeats one event and adds another.
        write(
            "usage.second.json",
            vec![event(id, "a", 25.0), event(id, "c", 50.0)],
        );
        write("usage.backup.json", vec![event(id, "d", 900.0)]);
        write("archive/usage.json", vec![event(id, "e", 900.0)]);
        let rows = priced(cursor(&root, id), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].message_count, 2);
        assert_eq!(rows[0].input, Some(20));
        assert_eq!(rows[0].client, "cursor");
        assert!((rows[0].cost - 0.75).abs() < 1e-9);
        assert!(rows[0].price_coverage_complete);
        assert!(priced(cursor(&root, "../"), &pricing).is_err());
        #[cfg(unix)]
        {
            std::os::unix::fs::symlink(root.join("usage.json"), root.join("usage.link.json"))
                .unwrap();
            assert!(priced(cursor(&root, id), &pricing).is_err());
        }
        fs::remove_dir_all(root).unwrap();
    }
    fn opencode_db(name: &str, sql: &str) -> (PathBuf, Connection) {
        let path = std::env::temp_dir().join(format!(
            "cost-{name}-{}-{}.db",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let db = Connection::open(&path).unwrap();
        db.execute_batch(sql).unwrap();
        (path, db)
    }
    #[test]
    fn filters_by_authorized_session() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let (path, db) = opencode_db(
            "opencode-v1",
            r#"CREATE TABLE message(id TEXT,session_id TEXT,data TEXT);
 INSERT INTO message VALUES ('a','ses_ok','{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":10,"output":2,"cache":{"read":0,"write":0}},"cost":0.25,"time":{"created":1798486816872}}'),('b','ses_other','{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":90,"output":9,"cache":{"read":0,"write":0}},"cost":9,"time":{"created":1798486816873}}');"#,
        );
        let rows = priced(opencode(&path, "ses_ok"), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].input, Some(10));
        assert_eq!(rows[0].cost, 0.25);
        db.execute_batch(r#"INSERT INTO message VALUES ('c','ses_ok','{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":5,"output":2,"cache":{"read":0,"write":0}},"time":{"created":1798486816874}}');"#).unwrap();
        let mixed = priced(opencode(&path, "ses_ok"), &pricing).unwrap();
        assert_eq!(mixed[0].input, Some(15));
        assert!(!mixed[0].price_coverage_complete);
        assert_eq!(mixed[0].priced_usd, Some(0.25));
        assert!(
            priced(opencode(&path, "ses_none"), &pricing)
                .unwrap()
                .is_empty()
        );
        assert!(priced(opencode(&path, "../"), &pricing).is_err());
        drop(db);
        fs::remove_file(path).unwrap();
    }
    #[test]
    fn opencode_reads_session_message_and_prices_zero_cost() {
        let pricing = PricingService::new(
            HashMap::from([(
                "m".to_string(),
                tokscale_core::pricing::ModelPricing {
                    input_cost_per_token: Some(0.01),
                    output_cost_per_token: Some(0.02),
                    ..Default::default()
                },
            )]),
            HashMap::new(),
        );
        // The newest reply is still streaming, so it has no tokens yet.
        let (path, db) = opencode_db(
            "opencode-v2",
            r#"CREATE TABLE session_v2(id TEXT,directory TEXT,title TEXT);
 CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,data TEXT);
 INSERT INTO session_message VALUES
 ('a','ses_ok','assistant','{"model":{"id":"m","providerID":"p"},"tokens":{"input":10,"output":2,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0,"time":{"created":1798486816872}}'),
 ('b','ses_ok','assistant','{"model":{"id":"m","providerID":"p"},"time":{"created":1798486816873}}'),
 ('c','ses_ok','user','{"time":{"created":1798486816874}}');"#,
        );
        let rows = priced(opencode(&path, "ses_ok"), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].model, "m");
        assert_eq!(rows[0].message_count, 1);
        assert_eq!(rows[0].input, Some(10));
        assert!((rows[0].cost - 0.14).abs() < 1e-9);
        assert!(rows[0].price_coverage_complete);
        drop(db);
        fs::remove_file(path).unwrap();
    }

    fn temp_dir(name: &str) -> PathBuf {
        let path = std::env::temp_dir().join(format!(
            "cost-{name}-{}-{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(&path).unwrap();
        path
    }
    fn claude_row(id: &str, message: &str, sidechain: bool) -> String {
        serde_json::json!({"type":"assistant","sessionId":id,"isSidechain":sidechain,"agentId":"a1","timestamp":"2026-12-01T10:00:00Z","requestId":message,"message":{"role":"assistant","id":message,"type":"message","model":"claude-sonnet-4-5","usage":{"input_tokens":10,"output_tokens":5}}}).to_string() + "\n"
    }
    #[test]
    fn claude_counts_subagent_transcripts_of_the_session() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let other = "00000000-0000-7000-8000-000000000002";
        let root = temp_dir("claude-sub");
        let project = root.join("a");
        let subagents = project.join(id).join("subagents");
        fs::create_dir_all(subagents.join("workflows/w1")).unwrap();
        fs::write(
            project.join(format!("{id}.jsonl")),
            claude_row(id, "main", false),
        )
        .unwrap();
        fs::write(
            subagents.join("agent-a1.jsonl"),
            claude_row(id, "sub", true),
        )
        .unwrap();
        fs::write(
            subagents.join("workflows/w1/agent-a2.jsonl"),
            claude_row(id, "deep", true),
        )
        .unwrap();
        fs::write(
            subagents.join("workflows/w1/journal.jsonl"),
            claude_row(id, "journal", true),
        )
        .unwrap();
        fs::create_dir_all(project.join(other).join("subagents")).unwrap();
        fs::write(
            project.join(other).join("subagents/agent-b.jsonl"),
            claude_row(other, "other", true),
        )
        .unwrap();
        let rows = priced(claude(&root, id, 100), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].message_count, 3);
        assert_eq!(rows[0].input, Some(30));
        assert!(priced(claude(&root, id, 1), &pricing).is_err());
        fs::remove_dir_all(root).unwrap();
    }
    fn varint(mut value: u64, out: &mut Vec<u8>) {
        while value >= 0x80 {
            out.push(value as u8 | 0x80);
            value >>= 7;
        }
        out.push(value as u8);
    }
    fn number(field: u64, value: u64) -> Vec<u8> {
        let mut out = vec![];
        varint(field << 3, &mut out);
        varint(value, &mut out);
        out
    }
    fn bytes(field: u64, value: &[u8]) -> Vec<u8> {
        let mut out = vec![];
        varint(field << 3 | 2, &mut out);
        varint(value.len() as u64, &mut out);
        out.extend_from_slice(value);
        out
    }
    #[test]
    fn antigravity_reads_only_the_session_database() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = temp_dir("agy");
        assert!(priced(antigravity(&root, id), &pricing).unwrap().is_empty());
        let usage = [number(2, 100), number(3, 20), bytes(11, b"r1")].concat();
        let generation = bytes(1, &[bytes(4, &usage), bytes(19, b"gemini-test")].concat());
        let db = Connection::open(root.join(format!("{id}.db"))).unwrap();
        db.execute_batch("CREATE TABLE gen_metadata(idx integer,data blob,size integer); CREATE TABLE trajectory_metadata_blob(id text,data blob);").unwrap();
        db.execute("INSERT INTO gen_metadata VALUES (0,?1,0)", [&generation])
            .unwrap();
        let created = bytes(2, &number(1, 1_798_486_816));
        db.execute(
            "INSERT INTO trajectory_metadata_blob VALUES ('main',?1)",
            [&created],
        )
        .unwrap();
        drop(db);
        let rows = priced(antigravity(&root, id), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].input, Some(100));
        assert!(!rows[0].price_coverage_complete);
        assert!(priced(antigravity(&root, "../"), &pricing).is_err());
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn grok_reads_only_the_session_usage_snapshot() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = temp_dir("grok");
        assert!(priced(grok(&root, id), &pricing).unwrap().is_empty());
        let usage = serde_json::json!({"inputTokens":100,"outputTokens":20,"cachedReadTokens":40,"cacheCreationTokens":0,"reasoningTokens":5,"totalTokens":120,"modelCalls":1,"primaryModelId":"composer-test"});
        let mut turn = usage.clone();
        turn["turnNumber"] = 1.into();
        turn["turnId"] = "t1".into();
        turn["endedAt"] = "2026-12-28T20:27:04Z".into();
        turn["modelUsage"] = serde_json::json!({"composer-test": usage});
        fs::create_dir(root.join(id)).unwrap();
        fs::write(
            root.join(id).join("usage.json"),
            serde_json::json!({"sessionId":id,"updatedAt":"2026-12-28T20:27:04Z","session":turn,"turns":[turn]}).to_string(),
        )
        .unwrap();
        let rows = priced(grok(&root, id), &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].total, Some(120));
        assert!(priced(grok(&root, "../"), &pricing).is_err());
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn opencode_counts_a_migrated_message_once() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let data = r#"{"modelID":"m","providerID":"p","role":"assistant","tokens":{"input":10,"output":2},"cost":0.5,"time":{"created":1}}"#;
        let (path, db) = opencode_db(
            "opencode-both",
            &format!(
                "CREATE TABLE message(id TEXT,session_id TEXT,data TEXT); CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,data TEXT); INSERT INTO message VALUES ('a','ses_ok','{data}'); INSERT INTO session_message VALUES ('a','ses_ok','assistant','{data}');"
            ),
        );
        let rows = priced(opencode(&path, "ses_ok"), &pricing).unwrap();
        assert_eq!(rows[0].message_count, 1);
        assert_eq!(rows[0].cost, 0.5);
        drop(db);
        fs::remove_file(path).unwrap();
    }
    #[test]
    fn claude_reads_a_transcript_that_is_still_being_written() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = temp_dir("claude-live");
        let project = root.join("a");
        let subagents = project.join(id).join("subagents");
        fs::create_dir_all(&subagents).unwrap();
        let main = project.join(format!("{id}.jsonl"));
        let done = claude_row(id, "done", false);
        fs::write(&main, format!("{done}{{\"type\":\"assi")).unwrap();
        // A subagent that has only just started has no complete record.
        fs::write(subagents.join("agent-a1.jsonl"), "{\"type\":").unwrap();
        let rows = priced(claude(&root, id, 100), &pricing).unwrap();
        assert_eq!(rows[0].message_count, 1);
        fs::write(&main, format!("{done}not json\n{done}")).unwrap();
        assert!(priced(claude(&root, id, 100), &pricing).is_err());
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn appends_during_a_read_are_accepted_but_truncation_is_not() {
        let pricing = PricingService::new(HashMap::new(), HashMap::new());
        let id = "00000000-0000-7000-8000-000000000001";
        let root = temp_dir("append");
        let path = root.join(format!("{id}.jsonl"));
        fs::write(&path, claude_row(id, "first", false)).unwrap();
        let files = [(path.clone(), fingerprint(&fs::metadata(&path).unwrap()))];
        let parse = |file: &Path| {
            tokscale_core::sessions::claudecode::parse_claude_file_with_home(file, None)
        };
        let appended = read_files(&files, id, |file| {
            let messages = parse(file);
            let mut text = fs::read_to_string(file).unwrap();
            text.push_str(&claude_row(id, "second", false));
            fs::write(file, text).unwrap();
            messages
        });
        assert_eq!(priced(appended, &pricing).unwrap()[0].message_count, 1);
        let truncated = read_files(&files, id, |file| {
            let messages = parse(file);
            fs::write(file, "").unwrap();
            messages
        });
        assert!(truncated.is_err());
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn unverified_listing_is_priced_and_marked_but_a_missing_rate_is_not() {
        let listing = |key: &str, output: Option<f64>| {
            PricingService::new(
                HashMap::from([(
                    key.to_string(),
                    tokscale_core::pricing::ModelPricing {
                        input_cost_per_token: Some(0.01),
                        output_cost_per_token: output,
                        ..Default::default()
                    },
                )]),
                HashMap::new(),
            )
        };
        let message = || {
            UnifiedMessage::new(
                "antigravity-cli",
                "gemini-test",
                "google",
                "s",
                0,
                tokscale_core::TokenBreakdown {
                    input: 10,
                    output: 2,
                    ..Default::default()
                },
                0.0,
            )
        };
        let price =
            |pricing: &PricingService| priced(Ok(vec![message()]), pricing).unwrap().remove(0);
        let resold = price(&listing("nano-gpt/google/gemini-test", Some(0.02)));
        assert!(resold.price_coverage_complete && resold.price_unverified);
        assert!((resold.cost - 0.14).abs() < 1e-9);
        let first_party = price(&listing("google/gemini-test", Some(0.02)));
        assert!(first_party.price_coverage_complete && !first_party.price_unverified);
        let incomplete = price(&listing("nano-gpt/google/gemini-test", None));
        assert!(!incomplete.price_coverage_complete && !incomplete.price_unverified);
    }
}
