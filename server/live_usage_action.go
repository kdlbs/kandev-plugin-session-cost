package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

func (p *plugin) liveUsageAction(ctx context.Context, verified pluginsdk.VerifiedActionContext, refresh bool) (*pluginsdk.PluginActionResponse, error) {
	if verified.ActorID == "" || verified.WorkspaceID == "" || verified.TaskID == "" || verified.SessionID == "" {
		return &pluginsdk.PluginActionResponse{Status: 403, Headers: jsonHeaders(), Body: []byte(`{"error":"live usage is no longer accessible"}`)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.hostRead)
	defer cancel()
	host := p.Host()
	if host == nil {
		return nil, errors.New("host unavailable")
	}
	cfg, err := host.GetConfig(ctx)
	if err != nil {
		return nil, errors.New("host unavailable")
	}
	source := *verified.LiveUsageSource
	warn, high := usageThresholds(cfg)
	switch {
	case source.Status == pluginsdk.LiveUsageSourceNoTranscript && source.TranscriptID == "":
		p.clearUsageEstimateScope(verified.WorkspaceID, verified.TaskID, verified.SessionID)
		response := responseForEntries(verified.SessionID, "", nil, warn, high, p.now())
		response.GeneratedAt = ""
		response.ReportState = reportStateReady
		return sessionCostActionResponse(&response, cfg)
	case source.Status == pluginsdk.LiveUsageSourceEligible && source.TranscriptID != "" && strings.TrimSpace(source.TranscriptID) == source.TranscriptID:
		// Start the sync before the read: a response marked pending polls again
		// even if the sync ends while the cached file is being read.
		cursor := p.cursorSyncForSession(ctx, verified.TaskID, verified.SessionID, refresh)
		response := p.readLiveToolbarUsage(ctx, verified.WorkspaceID, verified.TaskID, verified.SessionID, source.TranscriptID, refresh, warn, high)
		applyCursorSync(response, cursor)
		return sessionCostActionResponse(response, cfg)
	default:
		p.clearUsageEstimateScope(verified.WorkspaceID, verified.TaskID, verified.SessionID)
		response := p.canonicalReadFailure(verified.SessionID, warn, high)
		response.ReportError = "source_ineligible"
		return sessionCostActionResponse(response, cfg)
	}
}

// readLiveToolbarUsage serves a verified history-off transcript through one
// bounded, target-scoped raw-source read. It only uses a matching cached result
// or the scoped reader, and returns safe guidance when the source is missing or
// unsupported without starting an unscoped CLI report.
func (p *plugin) readLiveToolbarUsage(ctx context.Context, workspaceID, taskID, session, transcript string, refresh bool, warn, high float64) *sessionCostResponse {
	failed := func(message string) *sessionCostResponse {
		response := responseForEntries(session, transcript, nil, warn, high, p.now())
		response.ReportState = reportStateFailed
		response.ReportError = reportErrorFailed
		response.Error = message
		response.CostKnown = false
		response.LiveEstimate = false
		return &response
	}
	now := p.now()
	key := p.usageEstimateKey(workspaceID, taskID, session, usageLiveEstimateBinding, transcript)
	if entry, _, ok := p.lookupUsageEstimateEntry(key, workspaceID, taskID, session, usageLiveEstimateBinding, transcript, now, refresh); ok {
		observedAt := entry.generatedAt
		if observedAt.IsZero() {
			observedAt = now
		}
		response := responseForEntries(session, transcript, entry.entries, warn, high, observedAt)
		response.GeneratedAt = observedAt.UTC().Format(time.RFC3339)
		response.ReportState = reportStateReady
		response.ReportError = ""
		response.Saved = false
		response.LiveEstimate = response.Found
		response.Tokscale = entry.tokscale
		if !entry.tokscale.Installed && entry.tokscale.Source == "" {
			response.Tokscale.Installed = true
		}
		if err := p.checkTokscaleMembership(ctx, &response, usageCoverage{}, inspectLiveMembership); err != nil {
			p.clearUsageEstimateScope(workspaceID, taskID, session)
			if errors.Is(err, errTokscaleMembership) {
				failure := p.canonicalReadFailure(session, warn, high)
				failure.ReportError = reportErrorFailed
				failure.Compatibility = "source_membership_ambiguous"
				return failure
			}
			return failed("live usage source changed")
		}
		return &response
	}
	p.estimateMu.Lock()
	if p.estimateInFlight[key] {
		p.estimateMu.Unlock()
		response := responseForEntries(session, transcript, nil, warn, high, p.now())
		response.ReportState = reportStatePending
		response.Tokscale = InstallStatus{Installed: true}
		return &response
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

	target := pluginsdk.UsageCollectionTargetV1{
		SubjectBinding:    usageLiveEstimateBinding,
		SessionID:         optionalString(session),
		ExternalSessionID: optionalString(transcript),
	}
	provider := "unsupported"
	if id, name := p.sessionSource(ctx, taskID, session); id != "" {
		if id != transcript {
			return failed("session source changed")
		}
		provider = name
	}
	entries, tokscale, generatedAt, reason := p.readUsageEstimate(ctx, target, transcript, refresh, provider)
	if reason != "" {
		if errors.Is(ctx.Err(), context.Canceled) {
			reason = estimateReasonCanceled
		}
		return scopedSourceFailureResponse(session, transcript, reason, warn, high, p.now())
	}
	if generatedAt.IsZero() {
		generatedAt = p.now()
	}
	response := responseForEntries(session, transcript, entries, warn, high, generatedAt)
	response.GeneratedAt = generatedAt.UTC().Format(time.RFC3339)
	response.ReportState = reportStateReady
	response.ReportError = ""
	response.Tokscale = tokscale
	if !response.Found {
		entry := usageEstimateCacheEntry{
			workspaceID: workspaceID,
			taskID:      taskID,
			sessionID:   session,
			binding:     usageLiveEstimateBinding,
			transcript:  transcript,
			tokscale:    response.Tokscale,
			reason:      estimateReasonNoUsage,
			generatedAt: generatedAt,
			expiresAt:   generatedAt.Add(usageEstimateFailureCooldown),
		}
		p.storeUsageEstimateEntry(key, entry, epoch)
		return &response
	}
	response.LiveEstimate = true
	response.Saved = false
	if err := p.checkTokscaleMembership(ctx, &response, usageCoverage{}, inspectLiveMembership); err != nil {
		p.clearUsageEstimateScope(workspaceID, taskID, session)
		if errors.Is(err, errTokscaleMembership) {
			failure := p.canonicalReadFailure(session, warn, high)
			failure.ReportError = reportErrorFailed
			failure.Compatibility = "source_membership_ambiguous"
			return failure
		}
		return failed("live usage source changed")
	}
	entry := usageEstimateCacheEntry{
		workspaceID: workspaceID,
		taskID:      taskID,
		sessionID:   session,
		binding:     usageLiveEstimateBinding,
		transcript:  transcript,
		entries:     append([]sessionModelEntry(nil), entries...),
		tokscale:    tokscale,
		generatedAt: generatedAt,
		expiresAt:   generatedAt.Add(usageEstimateSuccessTTL),
	}
	p.storeUsageEstimateEntry(key, entry, epoch)
	return &response
}
