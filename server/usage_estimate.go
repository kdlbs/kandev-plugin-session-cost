package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	estimateReasonNoTranscript      = "no_transcript"
	estimateReasonPreparing         = "preparing"
	estimateReasonSourceUnavailable = "source_unavailable"
	estimateReasonSourceIneligible  = "source_ineligible"
	estimateReasonSourceAmbiguous   = "source_ambiguous"
	estimateReasonScopeChanged      = "source_scope_changed"
	estimateReasonNoUsage           = "no_usage"
	estimateReasonEstimateFailed    = "estimate_failed"
	// Vibe unified-store probes keep their fail-closed states distinct from
	// generic source failures: an existing store with an unknown format is
	// not the same as a missing transcript or an unreadable Codex rollout.
	estimateReasonVibeUnsupported = "vibe_unsupported"
	// A Vibe store whose records are incomplete (rotated journal, unreadable
	// records) fails closed separately from an unknown store format.
	estimateReasonVibeIncomplete  = "vibe_incomplete"
	estimateReasonAccessDenied    = "access_denied"
	estimateReasonUpgradeRequired = "upgrade_required"
	estimateReasonCanceled        = "canceled"
	usageEstimateFailureCooldown  = 5 * time.Second
	usageEstimateSuccessTTL       = 30 * time.Second
	usageEstimateCacheLimit       = 32
	usageEstimateCacheKeyDomain   = "usage-estimate-v1"
	usageLiveEstimateBinding      = "live-source"
)

type usageEstimateCacheEntry struct {
	workspaceID string
	taskID      string
	sessionID   string
	binding     string
	transcript  string
	entries     []sessionModelEntry
	tokscale    InstallStatus
	generatedAt time.Time
	expiresAt   time.Time
	reason      string
}

func (e usageEstimateCacheEntry) matches(workspaceID, taskID, sessionID, binding, transcript string) bool {
	return e.workspaceID == workspaceID && e.taskID == taskID && e.sessionID == sessionID &&
		e.binding == binding && e.transcript == transcript
}

func (p *plugin) usageEstimateKey(workspaceID, taskID, sessionID, binding, transcript string) string {
	return stableUsageID(usageEstimateCacheKeyDomain, workspaceID, taskID, sessionID, binding, transcript)
}

func (p *plugin) clearUsageEstimateScope(workspaceID, taskID, sessionID string) {
	p.estimateMu.Lock()
	defer p.estimateMu.Unlock()
	p.estimateEpoch++
	for key, entry := range p.estimateCache {
		if (workspaceID == "" || entry.workspaceID == workspaceID) &&
			(taskID == "" || entry.taskID == taskID) &&
			(sessionID == "" || entry.sessionID == sessionID) {
			delete(p.estimateCache, key)
		}
	}
}

func preparingUsageBase(saved *sessionCostResponse) *sessionCostResponse {
	base := &sessionCostResponse{
		KandevSessionID:   "",
		Models:            []sessionModel{},
		WarnThreshold:     defaultWarnThreshold,
		HighThreshold:     defaultHighThreshold,
		CanonicalPending:  true,
		ProjectionPending: true,
		ReportState:       reportStatePending,
		Stale:             true,
	}
	if saved == nil {
		return base
	}
	copy := *saved
	base = &copy
	base.LiveEstimate = false
	base.EstimateReason = ""
	base.Saved = false
	base.Found = false
	base.CostKnown = false
	base.PriceUnverified = false
	base.Cost = 0
	base.CostPerTurn = 0
	base.Input = 0
	base.Output = 0
	base.CacheRead = 0
	base.CacheWrite = 0
	base.Reasoning = 0
	base.Total = 0
	base.Turns = 0
	base.TokenAmounts = nil
	base.Models = []sessionModel{}
	base.Currency = ""
	base.CostBasis = ""
	base.Error = ""
	base.ReportError = ""
	base.Compatibility = ""
	base.ReportState = reportStatePending
	base.CanonicalPending = true
	base.ProjectionPending = true
	base.Stale = true
	return base
}

func preparingUsageUnavailable(base *sessionCostResponse, reason string) *sessionCostResponse {
	base.EstimateReason = reason
	return base
}

func estimateTargetError(err error) (reason string, accessDenied bool) {
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, errUsageTargetsPreparing):
		return estimateReasonSourceUnavailable, false
	case errors.Is(err, errUsageSourceUnsafe), errors.Is(err, errUsageSourceUnverified), errors.Is(err, errUsageSourceUnavailable):
		return estimateReasonSourceIneligible, false
	case errors.Is(err, errTokscaleMembership):
		return estimateReasonSourceAmbiguous, false
	case errors.Is(err, errUsageScopeChanged), errors.Is(err, errUsageOwnershipAuthorizationChanged):
		return estimateReasonScopeChanged, false
	case errors.Is(err, errUsageHistoryUnsupported):
		return estimateReasonUpgradeRequired, false
	case canonicalAccessStatus(err) != 0:
		return estimateReasonAccessDenied, true
	case status.Code(err) == codes.Unimplemented:
		return estimateReasonUpgradeRequired, false
	case errors.Is(err, context.Canceled):
		return "", false
	case errors.Is(err, context.DeadlineExceeded):
		return estimateReasonPreparing, false
	default:
		return estimateReasonSourceUnavailable, false
	}
}

// usageEstimateDuringPreparation provides an explicitly provisional live
// estimate only while canonical preparation is genuinely pending and no saved
// amount exists. It never starts a broad report or writes retained usage.
func (p *plugin) usageEstimateDuringPreparation(
	ctx context.Context,
	workspaceID, taskID, sessionID string,
	saved *sessionCostResponse,
	refresh bool,
	warn, high float64,
) (*sessionCostResponse, error) {
	return p.usageEstimateForPendingUsage(ctx, workspaceID, taskID, sessionID, saved, refresh, false, warn, high)
}

func (p *plugin) usageEstimateForPendingUsage(
	ctx context.Context,
	workspaceID, taskID, sessionID string,
	saved *sessionCostResponse,
	refresh, cachedOnly bool,
	warn, high float64,
) (*sessionCostResponse, error) {
	base := preparingUsageBase(saved)
	if base.WarnThreshold == 0 {
		base.WarnThreshold = warn
	}
	if base.HighThreshold == 0 {
		base.HighThreshold = high
	}
	if p.hostRead > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.hostRead)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return base, nil
		}
		return preparingUsageUnavailable(base, estimateReasonPreparing), nil
	}
	transcript, provider := p.sessionSource(ctx, taskID, sessionID)
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return base, nil
		}
		return preparingUsageUnavailable(base, estimateReasonPreparing), nil
	}
	if transcript == "" {
		return preparingUsageUnavailable(base, estimateReasonNoTranscript), nil
	}
	target, err := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, transcript)
	if err != nil {
		reason, accessDenied := estimateTargetError(err)
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
		if accessDenied {
			return nil, err
		}
		if reason == "" {
			return base, nil
		}
		return preparingUsageUnavailable(base, reason), nil
	}
	if !eligibleUsageSource(target) || target.ExternalSessionID == nil || *target.ExternalSessionID != transcript {
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
		return preparingUsageUnavailable(base, estimateReasonSourceIneligible), nil
	}
	key := p.usageEstimateKey(workspaceID, taskID, sessionID, target.SubjectBinding, transcript)
	now := p.now()
	if entry, epoch, ok := p.lookupUsageEstimateEntry(key, workspaceID, taskID, sessionID, target.SubjectBinding, transcript, now, refresh); ok {
		return p.finishUsageEstimate(ctx, base, entry, epoch, workspaceID, taskID, sessionID, transcript, target, warn, high)
	}
	// Retry queues a publication read. Keep a still-authorized cached
	// estimate without starting a competing transcript read.
	if cachedOnly {
		return base, nil
	}
	p.estimateMu.Lock()
	if p.estimateInFlight[key] {
		p.estimateMu.Unlock()
		return preparingUsageUnavailable(base, estimateReasonPreparing), nil
	}
	if p.estimateInFlight == nil {
		p.estimateInFlight = make(map[string]bool)
	}
	p.estimateInFlight[key] = true
	epoch := p.estimateEpoch
	p.estimateMu.Unlock()
	defer func() {
		p.estimateMu.Lock()
		delete(p.estimateInFlight, key)
		p.estimateMu.Unlock()
	}()

	entries, tokscale, generatedAt, reason := p.readUsageEstimate(ctx, target, transcript, refresh, provider)
	if reason != "" {
		if reason == estimateReasonCanceled {
			return base, nil
		}
		if reason == estimateReasonEstimateFailed || reason == estimateReasonNoUsage || reason == estimateReasonNoTranscript {
			p.storeUsageEstimateFailure(key, workspaceID, taskID, sessionID, target.SubjectBinding, transcript, reason, epoch)
		}
		return preparingUsageUnavailable(base, reason), nil
	}
	entry := usageEstimateCacheEntry{
		workspaceID: workspaceID,
		taskID:      taskID,
		sessionID:   sessionID,
		binding:     target.SubjectBinding,
		transcript:  transcript,
		entries:     append([]sessionModelEntry(nil), entries...),
		tokscale:    tokscale,
		generatedAt: generatedAt,
		expiresAt:   generatedAt.Add(usageEstimateSuccessTTL),
	}
	if len(entries) == 0 {
		entry.reason = estimateReasonNoUsage
		entry.expiresAt = p.now().Add(usageEstimateFailureCooldown)
		if _, err := p.finishUsageEstimate(ctx, base, entry, epoch, workspaceID, taskID, sessionID, transcript, target, warn, high); err != nil {
			return nil, err
		}
		p.storeUsageEstimateEntry(key, entry, epoch)
		return preparingUsageUnavailable(base, estimateReasonNoUsage), nil
	}
	response, err := p.finishUsageEstimate(ctx, base, entry, epoch, workspaceID, taskID, sessionID, transcript, target, warn, high)
	if err != nil {
		return nil, err
	}
	if response.LiveEstimate {
		p.storeUsageEstimateEntry(key, entry, epoch)
	}
	return response, nil
}

func (p *plugin) storeUsageEstimateFailure(key, workspaceID, taskID, sessionID, binding, transcript, reason string, epoch uint64) {
	entry := usageEstimateCacheEntry{
		workspaceID: workspaceID,
		taskID:      taskID,
		sessionID:   sessionID,
		binding:     binding,
		transcript:  transcript,
		reason:      reason,
		expiresAt:   p.now().Add(usageEstimateFailureCooldown),
	}
	p.storeUsageEstimateEntry(key, entry, epoch)
}

func (p *plugin) lookupUsageEstimateEntry(
	key, workspaceID, taskID, sessionID, binding, transcript string,
	now time.Time,
	refresh bool,
) (usageEstimateCacheEntry, uint64, bool) {
	p.estimateMu.Lock()
	defer p.estimateMu.Unlock()
	entry, ok := p.estimateCache[key]
	if !ok {
		return usageEstimateCacheEntry{}, 0, false
	}
	if !entry.matches(workspaceID, taskID, sessionID, binding, transcript) {
		return usageEstimateCacheEntry{}, 0, false
	}
	expired := !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt)
	if expired || refresh {
		delete(p.estimateCache, key)
		return usageEstimateCacheEntry{}, 0, false
	}
	return entry, p.estimateEpoch, true
}

func (p *plugin) storeUsageEstimateEntry(key string, entry usageEstimateCacheEntry, epoch uint64) {
	p.estimateMu.Lock()
	defer p.estimateMu.Unlock()
	if p.estimateEpoch != epoch {
		return
	}
	if p.estimateCache == nil {
		p.estimateCache = make(map[string]usageEstimateCacheEntry)
	}
	p.estimateCache[key] = entry
	now := p.now()
	for candidate, cached := range p.estimateCache {
		if candidate != key && !cached.expiresAt.IsZero() && !now.Before(cached.expiresAt) {
			delete(p.estimateCache, candidate)
		}
	}
	for len(p.estimateCache) > usageEstimateCacheLimit {
		oldestKey := ""
		var oldestAt time.Time
		for candidate, cached := range p.estimateCache {
			if candidate == key {
				continue
			}
			at := cached.expiresAt
			if at.IsZero() {
				at = cached.generatedAt
			}
			if oldestKey == "" || at.Before(oldestAt) {
				oldestKey, oldestAt = candidate, at
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.estimateCache, oldestKey)
	}
}

func (p *plugin) finishUsageEstimate(
	ctx context.Context,
	base *sessionCostResponse,
	entry usageEstimateCacheEntry,
	epoch uint64,
	workspaceID, taskID, sessionID, transcript string,
	target pluginsdk.UsageCollectionTargetV1,
	warn, high float64,
) (*sessionCostResponse, error) {
	revalidate := func() (string, error) {
		current, err := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, transcript, target.SubjectBinding)
		if err != nil {
			reason, accessDenied := estimateTargetError(err)
			p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
			if accessDenied {
				return "", err
			}
			if reason == "" {
				return estimateReasonPreparing, nil
			}
			return reason, nil
		}
		if !eligibleUsageSource(current) || current.SubjectBinding != target.SubjectBinding ||
			current.ExternalSessionID == nil || *current.ExternalSessionID != transcript {
			p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
			return estimateReasonScopeChanged, nil
		}
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.Canceled) {
				return "", nil
			}
			return estimateReasonPreparing, nil
		}
		return "", nil
	}
	if reason, err := revalidate(); err != nil {
		return nil, err
	} else if reason != "" {
		return preparingUsageUnavailable(base, reason), nil
	}
	if entry.reason != "" {
		return preparingUsageUnavailable(base, entry.reason), nil
	}
	if len(entry.entries) == 0 {
		return preparingUsageUnavailable(base, estimateReasonNoUsage), nil
	}
	observedAt := entry.generatedAt
	if observedAt.IsZero() {
		observedAt = p.now()
	}
	response := responseForEntries(sessionID, transcript, entry.entries, warn, high, observedAt)
	if !response.Found {
		return preparingUsageUnavailable(base, estimateReasonNoUsage), nil
	}
	response.GeneratedAt = observedAt.UTC().Format(time.RFC3339)
	response.Saved = false
	response.CanonicalPending = true
	response.ProjectionPending = true
	response.ReportState = reportStatePending
	response.ReportError = ""
	response.Compatibility = ""
	response.Error = ""
	response.ProjectionStatus = base.ProjectionStatus
	response.PendingProjectionGeneration = base.PendingProjectionGeneration
	response.ProjectionGeneration = ""
	response.Stale = true
	response.LiveEstimate = true
	response.EstimateReason = ""
	if entry.tokscale.Command != "" || entry.tokscale.Source != "" || entry.tokscale.Installed {
		response.Tokscale = entry.tokscale
	}
	if err := p.checkTokscaleMembership(ctx, &response, usageCoverage{}, inspectLiveMembership); err != nil {
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
		if errors.Is(err, errTokscaleMembership) {
			return preparingUsageUnavailable(base, estimateReasonSourceAmbiguous), nil
		}
		if errors.Is(err, context.Canceled) {
			return base, nil
		}
		return preparingUsageUnavailable(base, estimateReasonEstimateFailed), nil
	}
	if reason, err := revalidate(); err != nil {
		return nil, err
	} else if reason != "" {
		return preparingUsageUnavailable(base, reason), nil
	}
	return &response, nil
}

// scopedSourceFailureResponse returns safe guidance for a target-scoped read
// that has no matching result. It never triggers an unscoped CLI report.
func scopedSourceFailureResponse(sessionID, transcript, reason string, warn, high float64, now time.Time) *sessionCostResponse {
	response := responseForEntries(sessionID, transcript, nil, warn, high, now)
	response.ReportState = reportStateFailed
	response.CostKnown = false
	response.LiveEstimate = false
	switch reason {
	case estimateReasonNoTranscript:
		response.ReportError = "source_missing"
		response.Compatibility = "source_missing"
		response.Error = "no readable local agent transcript was found for this session"
	case estimateReasonSourceUnavailable:
		response.ReportError = "source_unsupported"
		response.Compatibility = "source_unsupported"
		response.Error = "this transcript is not supported for live estimates"
	case estimateReasonEstimateFailed:
		response.ReportError = "source_read_failed"
		response.Compatibility = "source_read_failed"
		response.Error = "the local transcript could not be read safely"
	case estimateReasonVibeUnsupported:
		// A Vibe store that exists but whose format is unknown fails closed as
		// explicitly unavailable, distinct from a missing transcript.
		response.ReportError = reportErrorUnavailable
		response.Compatibility = "source_unsupported"
		response.Error = "vibe unified store format is unsupported"
		response.Coverage = "unsupported"
	case estimateReasonVibeIncomplete:
		// A Vibe store whose records are incomplete fails closed as explicitly
		// unavailable rather than presenting partial usage as complete.
		response.ReportError = reportErrorUnavailable
		response.Compatibility = "source_read_failed"
		response.Error = "vibe unified store records are incomplete"
		response.Coverage = "incomplete"
	case estimateReasonPreparing:
		response.ReportError = reportErrorTimeout
		response.Error = "live usage read timed out"
	case estimateReasonCanceled:
		response.ReportError = reportErrorFailed
		response.Error = "live usage read was canceled"
	default:
		response.ReportError = reportErrorFailed
		response.Error = "live usage source is unavailable"
	}
	return &response
}

func sessionClient(session pluginsdk.Session) string {
	// Older SDKs expose only the launch-time display name, not the registry ID.
	if client := registryClient(session); client != "" {
		return client
	}
	return estimateProvider(session.AgentDisplayName)
}

func registryClient(value any) string {
	source, ok := value.(interface{ RegistryID() string })
	if !ok || source.RegistryID() == "" {
		return ""
	}
	id := strings.ToLower(strings.TrimSpace(source.RegistryID()))
	if client := estimateProvider(id); client != "unsupported" {
		return client
	}
	if strings.HasSuffix(id, "-acp") || id == "" {
		return "unsupported"
	}
	// The embedded Tokscale registry validates other exact client IDs.
	return id
}

func estimateProvider(name string) string {
	id := strings.ToLower(strings.TrimSpace(name))
	switch id {
	case "claude code", "claude", "claude-code", "claude-acp":
		return "claude"
	case "opencode", "open code", "opencode-acp":
		return "opencode"
	case "codex", "openai codex", "codex cli", "codex app server", "codex-app-server", "codex-acp":
		return "codex"
	case "github copilot", "copilot cli", "copilot":
		return "copilot"
	case "auggie":
		return "augment"
	case "kilocode", "kilocode-acp":
		return "kilo"
	case "devin", "devin-acp":
		return "devin-cli"
	case "mistral vibe", "mistral-vibe-acp":
		return "vibe"
	case "amp", "droid", "gemini", "goose", "grok", "hermes", "kimi", "kiro", "muse", "omp", "pi", "qoder", "qwen", "zcode":
		return id
	case "cursor", "cursor-acp":
		// Cursor's usage events carry the ACP session ID as conversationId.
		return cursorClient
	case "antigravity-acp", "antigravity-cli", "antigravity":
		// Antigravity names each conversation database after the ACP session ID.
		return "antigravity-cli"
	case "trae-acp":
		// The corresponding IDE client does not establish ACP session identity.
		return "unsupported"
	default:
		if client, ok := strings.CutSuffix(id, "-acp"); ok && client != "" {
			return client
		}
		return "unsupported"
	}
}
func (p *plugin) readUsageEstimate(ctx context.Context, target pluginsdk.UsageCollectionTargetV1, transcript string, refresh bool, provider string) ([]sessionModelEntry, InstallStatus, time.Time, string) {
	if target.ExternalSessionID == nil || *target.ExternalSessionID != transcript {
		return nil, InstallStatus{}, time.Time{}, estimateReasonScopeChanged
	}
	// The scoped embedded reader is independent of the operator's configured
	// broad CLI command and never invokes it. A configured command therefore
	// does not disable eligible scoped estimates.
	if p.Host() == nil {
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	}
	if len(embeddedSourceReader) == 0 {
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	}
	if c, cancel := p.estimateContext(ctx); cancel != nil {
		defer cancel()
		ctx = c
	}
	// A Vibe ACP transcript answers from its unified store through the same
	// scoped estimate flow: the probe result returns through this function's
	// (entries, tokscale, generatedAt, reason) shape so callers keep their
	// cache, dedup, and response building unchanged. Non-Vibe transcripts and
	// probe failures fall through to the scoped reader below.
	if entries, tokscale, generatedAt, reason, handled := p.readVibeEstimate(ctx, transcript); handled {
		return entries, tokscale, generatedAt, reason
	}
	// Reuse a fresh matching in-memory report before launching the bounded
	// reader, unless the caller explicitly asked for a refresh.
	if provider == "" || provider == "unsupported" {
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	}
	if matched, tokscale, generatedAt, ok := p.matchingToolbarEstimate(transcript, p.now(), refresh); ok && provider == "codex" {
		return matched, tokscale, generatedAt, ""
	}
	budget := p.hostRead
	if budget <= 0 {
		budget = canonicalReadTimeout
	}
	one := target
	report, err := runCombinedSourceReaderWithOptions(
		ctx,
		"",
		p.sourceReaderRunner(reportPriorityInteractive, budget),
		[]pluginsdk.UsageCollectionTargetV1{one},
		embeddedSourceReader,
		false,
		1,
		estimateDiscoveryEntryLimit, provider,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, InstallStatus{}, time.Time{}, estimateReasonCanceled
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, InstallStatus{}, time.Time{}, estimateReasonPreparing
		}
		return nil, InstallStatus{}, time.Time{}, estimateReasonEstimateFailed
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, InstallStatus{}, time.Time{}, estimateReasonPreparing
		}
		return nil, InstallStatus{}, time.Time{}, estimateReasonCanceled
	}
	key := ""
	if target.SessionID != nil {
		key = *target.SessionID
	}
	result, ok := report.Targets[key]
	if !ok {
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	}
	switch result.Status {
	case sourceTargetReady:
		var entries []sessionModelEntry
		for _, entry := range report.Lifetime {
			if sessionMatches(entry.SessionID, transcript) {
				entries = append(entries, entry)
			}
		}
		return entries, InstallStatus{Installed: true}, p.now(), ""
	case sourceTargetMissing:
		// Cursor has no transcript to miss; its usage is not synced yet.
		if provider == cursorClient {
			return nil, InstallStatus{Installed: true}, p.now(), ""
		}
		return nil, InstallStatus{}, time.Time{}, estimateReasonNoTranscript
	case sourceTargetUnsupported:
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	case sourceTargetReadFailed:
		return nil, InstallStatus{}, time.Time{}, estimateReasonEstimateFailed
	default:
		return nil, InstallStatus{}, time.Time{}, estimateReasonSourceUnavailable
	}
}

func (p *plugin) estimateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := p.hostRead
	if budget <= 0 {
		budget = canonicalReadTimeout
	}
	return context.WithTimeout(ctx, budget)
}

func (p *plugin) matchingToolbarEstimate(transcript string, now time.Time, refresh bool) ([]sessionModelEntry, InstallStatus, time.Time, bool) {
	if refresh || p.toolbar == nil || transcript == "" {
		return nil, InstallStatus{}, time.Time{}, false
	}
	p.toolbar.mu.Lock()
	snapshot := p.toolbar.snapshot
	p.toolbar.mu.Unlock()
	if snapshot == nil || snapshot.generatedAt.IsZero() || now.Sub(snapshot.generatedAt) >= usageEstimateSuccessTTL {
		return nil, InstallStatus{}, time.Time{}, false
	}
	var matched []sessionModelEntry
	for _, entry := range snapshot.entries {
		if sessionMatches(entry.SessionID, transcript) {
			matched = append(matched, entry)
		}
	}
	if len(matched) == 0 {
		return nil, InstallStatus{}, time.Time{}, false
	}
	return matched, snapshot.tokscale, snapshot.generatedAt, true
}
