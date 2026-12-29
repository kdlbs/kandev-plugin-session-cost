use super::*;
use sha2::Digest;

type Error = Box<dyn std::error::Error>;

const DISCOVERY_LIMIT: usize = 200_000;

// Only the ownership protocol may scan whole clients, and only for an explicit
// import or a client that has no session-scoped reader.
pub(super) async fn read(
    mut request: Request,
    spool: Option<File>,
    scratch: &Path,
) -> Result<Response, Error> {
    validate_request(&request)?;
    if request.claim_stream_version.is_none() {
        return read_sources_in(request, spool, Some(scratch)).await;
    }
    let (codex, others): (Vec<_>, Vec<_>) = request
        .targets
        .into_iter()
        .partition(|t| t.client.is_empty() || t.client == "codex");
    request.targets = codex;
    if others.is_empty() {
        return read_sources_with_spool(request, spool).await;
    }
    if !request.metadata_only {
        return replay(
            &others[0],
            &request.namespace_key,
            scratch,
            spool.ok_or("missing claim spool")?,
        );
    }
    let key = request.namespace_key.clone();
    let bounded = request.bounded;
    let mut response = read_sources_with_spool(request, spool).await?;
    let mut clients = std::collections::BTreeSet::new();
    let mut wanted = HashMap::new();
    let mut messages = Vec::new();
    for target in &others {
        let handle = handle_for(target, &key)?;
        let supported = ClientId::from_str(&target.client).is_some();
        let mut status = if supported {
            TargetStatus::Missing
        } else {
            TargetStatus::Unsupported
        };
        let scoped = (bounded && supported)
            .then(|| scoped::messages(&target.client, &target.transcript_id, DISCOVERY_LIMIT))
            .flatten();
        let scan = scoped.is_none();
        match scoped {
            Some(Ok(mut found)) => messages.append(&mut found),
            Some(Err(_)) => status = TargetStatus::ReadFailed,
            None => {}
        }
        if matches!(status, TargetStatus::Missing) {
            if scan {
                clients.insert(target.client.clone());
            }
            wanted.insert(
                (target.client.as_str(), target.transcript_id.as_str()),
                target,
            );
        }
        response.targets.insert(
            target.key.clone(),
            TargetResult {
                status,
                fingerprint: None,
                ownership_source_handle: Some(handle),
                source_order_rank: None,
                source_order_key: None,
            },
        );
    }
    if wanted.is_empty() {
        return Ok(response);
    }
    let settings = scanner_settings(&load_config());
    let timezone = BucketTimezone::from_scanner_settings(&settings);
    let zone = effective_source_timezone(&timezone);
    let pricing = PricingService::get_or_init()
        .await
        .map_err(io::Error::other)?;
    if !clients.is_empty() {
        messages.extend(
            tokscale_core::parse_local_unified_messages_with_pricing_uncached(
                tokscale_core::LocalParseOptions {
                    home_dir: None,
                    use_env_roots: true,
                    clients: Some(clients.into_iter().collect()),
                    since: None,
                    until: None,
                    year: None,
                    scanner_settings: settings,
                },
                None,
            )
            .await?,
        );
    }
    let mut grouped = HashMap::<&str, Vec<Vec<u8>>>::new();
    let mut bytes = 0;
    for mut m in messages {
        let Some(&target) = wanted.get(&(m.client.as_str(), m.session_id.as_str())) else {
            continue;
        };
        let claims = grouped.entry(&target.key).or_default();
        let handle = response.targets[&target.key]
            .ownership_source_handle
            .as_deref()
            .ok_or("missing source handle")?;
        let (covered, _) = price_message(&pricing, &mut m);
        if m.cost_source != CostSource::ProviderReported {
            m.cost_source = CostSource::Estimated;
        }
        if m.timestamp > 0 {
            m.date = timezone.day_key(m.timestamp).into();
        }
        let digest = m.dedup_key.as_ref().map(|id| {
            framed_hmac(
                &key,
                &[DEDUP_KEY_DOMAIN, target.client.as_bytes(), id.as_bytes()],
            )
        });
        let claim = source_claim_with_digest(&m, "", handle, 0, 0, covered, zone.clone(), digest);
        let encoded = serde_json::to_vec(&claim)?;
        bytes += encoded.len() as u64 + 1;
        if bytes > MAX_CLAIM_SPOOL_BYTES {
            return Err("client inventory exceeds spool limit".into());
        }
        claims.push(encoded);
    }
    // The second phase assigns ranks and bindings. Keep only matched usage
    // claims in the private generation directory, never the raw messages.
    for (key, mut claims) in grouped {
        let result = response.targets.get_mut(key).ok_or("missing target")?;
        let handle = result
            .ownership_source_handle
            .as_deref()
            .ok_or("missing handle")?;
        claims.sort_unstable();
        let name = spool_name(handle);
        let mut file = io::BufWriter::new(open_claim_spool(&scratch.join(&name))?);
        let mut digest = Sha256::new();
        for mut row in claims {
            row.push(b'\n');
            digest.update(&row);
            file.write_all(&row)?;
        }
        file.flush()?;
        result.status = TargetStatus::Ready;
        result.source_order_key = Some(SourceOrderKey {
            root_order: u32::MAX as usize,
            path_order_key: name,
        });
        result.fingerprint = Some(format!("{:x}", digest.finalize()));
    }
    Ok(response)
}

fn handle_for(target: &Target, key: &[u8]) -> Result<Vec<u8>, Error> {
    let id = &target.transcript_id;
    if id.is_empty() || id.len() > 1024 || id.trim() != id || id.contains(['\0', '\r', '\n']) {
        return Err("invalid external session ID".into());
    }
    let handle = match normalize_uuid(id) {
        Some(uuid) => source_handle(key, &uuid),
        None => framed_hmac(key, &[SOURCE_HANDLE_DOMAIN, b"opaque", id.as_bytes()]),
    };
    if handle != target.ownership_source_handle {
        return Err("source identity changed".into());
    }
    Ok(handle)
}

fn spool_name(handle: &[u8]) -> String {
    format!("usage-{:x}", Sha256::digest(handle))
}

fn replay(target: &Target, key: &[u8], scratch: &Path, spool: File) -> Result<Response, Error> {
    let handle = handle_for(target, key)?;
    let rank = target.source_order_rank.ok_or("missing rank")?;
    let path = scratch.join(spool_name(&handle));
    let mut writer = io::BufWriter::new(spool);
    let (mut count, mut bytes) = (0, 0);
    let mut digest = Sha256::new();
    for binding in &target.subject_bindings {
        digest = Sha256::new();
        for (ordinal, row) in BufReader::new(File::open(&path)?).split(b'\n').enumerate() {
            let row = row?;
            digest.update(&row);
            digest.update(b"\n");
            let mut claim: SourceClaim = serde_json::from_slice(&row)?;
            if claim.client != target.client || claim.ownership_source_handle != handle {
                return Err("inventory mismatch".into());
            }
            claim.subject_binding = binding.clone();
            claim.source_order_rank = rank;
            claim.source_ordinal = ordinal as u64;
            write_claim(&mut writer, &claim, &mut count, &mut bytes)?;
        }
    }
    writer.flush()?;
    Ok(Response {
        lifetime: vec![],
        daily: vec![],
        targets: BTreeMap::from([(
            target.key.clone(),
            TargetResult {
                status: TargetStatus::Ready,
                fingerprint: Some(format!("{:x}", digest.finalize())),
                ownership_source_handle: Some(handle),
                source_order_rank: Some(rank),
                source_order_key: None,
            },
        )]),
        claim_stream_version: Some(CLAIM_STREAM_VERSION),
        claim_count: Some(count),
        claim_bytes: Some(bytes),
    })
}
