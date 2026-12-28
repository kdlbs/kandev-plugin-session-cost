use super::*;
use rusqlite::{Connection, OpenFlags};
type Error = Box<dyn std::error::Error>;

pub(super) fn read(request: &Request, pricing: &PricingService) -> Result<Response, Error> {
    let t = &request.targets[0];
    let home = tokscale_core::paths::home_dir().ok_or("no home")?;
    let id = t.transcript_id.as_str();
    let entries = match request.provider.as_str() {
        "copilot" => copilot(
            &provider_root("COPILOT_HOME", home.join(".copilot")),
            id,
            pricing,
        ),
        "claude" => claude(
            &provider_root("CLAUDE_CONFIG_DIR", home.join(".claude")).join("projects"),
            id,
            request.discovery_entry_limit.unwrap_or(0),
            pricing,
        ),
        "opencode" => opencode(
            &provider_root("XDG_DATA_HOME", home.join(".local/share")).join("opencode/opencode.db"),
            id,
        ),
        "cursor" => cursor(
            &provider_root("TOKSCALE_CONFIG_DIR", home.join(".config/tokscale"))
                .join("cursor-cache"),
            id,
            pricing,
        ),
        _ => Err("unsupported provider".into()),
    };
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

fn claude(
    root: &Path,
    id: &str,
    limit: usize,
    pricing: &PricingService,
) -> Result<Vec<Entry>, Error> {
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
    aggregate_file(&path, before, id, pricing, || {
        tokscale_core::sessions::claudecode::parse_claude_file_with_home(&path, None)
    })
}

fn copilot(root: &Path, id: &str, pricing: &PricingService) -> Result<Vec<Entry>, Error> {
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
    aggregate_file(&path, before, id, pricing, || {
        tokscale_core::sessions::copilot_session_state::parse_copilot_session_state_file(&path)
    })
}

// Cursor keeps no local transcript. Tokscale's synced usage caches key each
// event by conversation ID, which is the ACP session ID. `tokscale cursor sync`
// owns the network access; this only reads what it saved.
fn cursor(root: &Path, id: &str, pricing: &PricingService) -> Result<Vec<Entry>, Error> {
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
    let mut result = HashMap::new();
    let mut seen = HashSet::new();
    for path in paths {
        // Sync replaces a cache atomically, so one read sees one version.
        for mut m in tokscale_core::sessions::cursor::parse_cursor_file_deduped(&path) {
            if m.session_id.as_str() != id {
                continue;
            }
            if let Some(key) = &m.dedup_key {
                if !seen.insert(key.clone()) {
                    continue;
                }
            }
            let priced = if m.cost_source == CostSource::ProviderReported {
                true
            } else {
                let estimate = pricing.estimate_message(&m);
                m.cost = estimate.cost;
                estimate.coverage
            };
            add_message(&mut result, &m, None, priced);
        }
    }
    Ok(finish(result))
}

fn aggregate_file(
    path: &Path,
    before: Fingerprint,
    id: &str,
    pricing: &PricingService,
    parse: impl FnOnce() -> Vec<UnifiedMessage>,
) -> Result<Vec<Entry>, Error> {
    validate_codex_jsonl(path).map_err(|_| "invalid session")?;
    let mut result = HashMap::new();
    let mut seen = HashSet::new();
    for mut m in parse() {
        if m.session_id.as_str() != id {
            return Err("session changed".into());
        }
        if let Some(key) = &m.dedup_key {
            if !seen.insert(key.clone()) {
                continue;
            }
        }
        let priced = if m.cost_source == CostSource::ProviderReported {
            true
        } else {
            let estimate = pricing.estimate_message(&m);
            m.cost = estimate.cost;
            estimate.coverage
        };
        add_message(&mut result, &m, None, priced);
    }
    if fingerprint(&fs::symlink_metadata(path)?) != before {
        return Err("source changed".into());
    }
    Ok(finish(result))
}

// Only select numeric usage and model fields for the authorized session.
// The legacy message schema stores provider USD cost alongside token counters.
fn opencode(path: &Path, id: &str) -> Result<Vec<Entry>, Error> {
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
    let mut stmt=db.prepare("SELECT json_extract(data,'$.modelID'),json_extract(data,'$.providerID'),json_extract(data,'$.tokens.input'),json_extract(data,'$.tokens.output'),json_extract(data,'$.tokens.cache.read'),json_extract(data,'$.tokens.cache.write'),json_extract(data,'$.tokens.reasoning'),json_extract(data,'$.cost') FROM message WHERE session_id=?1 AND json_extract(data,'$.role')='assistant' LIMIT 100001")?;
    let mut rows = stmt.query([id])?;
    let mut result = HashMap::<GroupKey, Aggregate>::new();
    let mut n = 0;
    while let Some(row) = rows.next()? {
        n += 1;
        if n > 100000 {
            return Err("session exceeds limit".into());
        }
        let model: String = row.get(0)?;
        let provider: String = row.get(1)?;
        let group = result
            .entry(GroupKey {
                session_id: id.into(),
                model,
                date: None,
            })
            .or_default();
        group.first_client = "opencode".into();
        group.provider_ids.insert(provider);
        group.message_count += 1;
        for (idx, field) in [
            &mut group.input,
            &mut group.output,
            &mut group.cache_read,
            &mut group.cache_write,
            &mut group.reasoning,
        ]
        .into_iter()
        .enumerate()
        {
            let value = row
                .get::<_, Option<i64>>(idx + 2)?
                .or(if idx >= 2 { Some(0) } else { None })
                .filter(|n| *n >= 0)
                .ok_or("missing tokens")?;
            *field = field.checked_add(value).ok_or("overflow")?;
        }
        match row.get::<_, Option<f64>>(7)? {
            Some(v) if v.is_finite() && v >= 0.0 => {
                group.has_priced_usage = true;
                group.cost += v;
            }
            _ => group.price_incomplete = true,
        }
    }
    Ok(finish(result))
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
        let result = claude(&root, id, 100, &pricing).unwrap();
        assert_eq!(result.len(), 1);
        assert_eq!(result[0].input, Some(10));
        fs::create_dir(root.join("b")).unwrap();
        fs::copy(&file, root.join("b").join(format!("{id}.jsonl"))).unwrap();
        assert!(claude(&root, id, 100, &pricing).is_err());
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
        assert!(cursor(&root, id, &pricing).unwrap().is_empty());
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
        let rows = cursor(&root, id, &pricing).unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].message_count, 2);
        assert_eq!(rows[0].input, Some(20));
        assert_eq!(rows[0].client, "cursor");
        assert!((rows[0].cost - 0.75).abs() < 1e-9);
        assert!(rows[0].price_coverage_complete);
        assert!(cursor(&root, "../", &pricing).is_err());
        #[cfg(unix)]
        {
            std::os::unix::fs::symlink(root.join("usage.json"), root.join("usage.link.json"))
                .unwrap();
            assert!(cursor(&root, id, &pricing).is_err());
        }
        fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn filters_by_authorized_session() {
        let path = std::env::temp_dir().join(format!(
            "cost-source-{}-{}.db",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let db = Connection::open(&path).unwrap();
        db.execute_batch(r#"CREATE TABLE message(session_id TEXT,data TEXT);
 INSERT INTO message VALUES ('ses_ok','{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":10,"output":2},"cost":0.25}'),('ses_other','{}');"#).unwrap();
        let rows = opencode(&path, "ses_ok").unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].cost, 0.25);
        db.execute_batch(r#"INSERT INTO message VALUES ('ses_ok','{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":5,"output":2}}');"#).unwrap();
        let mixed = opencode(&path, "ses_ok").unwrap();
        assert_eq!(mixed[0].input, Some(15));
        assert!(!mixed[0].price_coverage_complete);
        assert_eq!(mixed[0].priced_usd, Some(0.25));
        assert!(opencode(&path, "ses_other").unwrap().is_empty());
        assert!(opencode(&path, "../").is_err());
        drop(db);
        fs::remove_file(path).unwrap();
    }
}
