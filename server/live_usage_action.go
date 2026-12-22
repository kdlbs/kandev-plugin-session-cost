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
		return sessionCostActionResponse(&response)
	case source.Status == pluginsdk.LiveUsageSourceEligible && source.TranscriptID != "" && strings.TrimSpace(source.TranscriptID) == source.TranscriptID:
		return sessionCostActionResponse(p.readLiveToolbarUsage(ctx, cfg, verified.WorkspaceID, verified.TaskID, verified.SessionID, source.TranscriptID, refresh, warn, high))
	default:
		p.clearUsageEstimateScope(verified.WorkspaceID, verified.TaskID, verified.SessionID)
		response := p.canonicalReadFailure(verified.SessionID, warn, high)
		response.ReportError = "source_ineligible"
		return sessionCostActionResponse(response)
	}
}

// readLiveToolbarUsage serves a verified history-off transcript through one
// bounded raw-source read for supported Codex transcripts. Sources the scoped
// reader cannot address (such as non-Codex local transcripts) keep the existing
// live-only CLI path; ambiguous or unsupported selected files fail closed.
func (p *plugin) readLiveToolbarUsage(ctx context.Context, cfg map[string]any, workspaceID, taskID, session, transcript string, refresh bool, warn, high float64) *sessionCostResponse {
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
	entries, tokscale, generatedAt, reason := p.readUsageEstimate(ctx, target, transcript, refresh)
	if reason != "" {
		if reason == estimateReasonNoTranscript {
			// No Codex rollout matched this verified transcript. Preserve the
			// existing live-only operation for other local agent clients.
			return p.readLiveFallbackUsage(ctx, cfg, session, transcript, refresh, warn, high)
		}
		if reason == estimateReasonSourceUnavailable {
			response := failed("live estimate is unavailable for this source")
			response.ReportError = "source_unsupported"
			response.Compatibility = "source_unsupported"
			return response
		}
		if reason == estimateReasonCanceled || errors.Is(ctx.Err(), context.Canceled) {
			return failed("live usage read was canceled")
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || reason == estimateReasonPreparing {
			return failed("live usage read timed out")
		}
		return failed("live usage source is unavailable")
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

// readLiveFallbackUsage keeps the existing live-only Tokscale report path for
// transcripts that the scoped Codex reader could not address. It preserves the
// configured command and its existing setup and timeout guidance.
func (p *plugin) readLiveFallbackUsage(ctx context.Context, cfg map[string]any, session, transcript string, refresh bool, warn, high float64) *sessionCostResponse {
	command, _ := cfg[configKeyCommand].(string)
	cmd := resolveCommand(strings.TrimSpace(command), p.lookPath)
	view := p.toolbar.Request(cmd, refresh)
	response := responseForEntries(session, transcript, nil, warn, high, p.now())
	if view.snapshot != nil {
		response = responseForEntries(session, transcript, view.snapshot.entries, warn, high, view.snapshot.generatedAt)
		response.Tokscale = view.snapshot.tokscale
		if err := p.checkTokscaleMembership(ctx, &response, usageCoverage{}, inspectLiveMembership); err != nil {
			failure := p.canonicalReadFailure(session, warn, high)
			failure.ReportError = "failed"
			if errors.Is(err, errTokscaleMembership) {
				failure.Compatibility = "source_membership_ambiguous"
			}
			return failure
		}
	}
	response.ReportState, response.ReportError, response.Stale = view.state, view.errCode, view.stale
	response.Tokscale.Command = commandDisplay(cmd)
	response.Tokscale.Source = cmd.Source
	response.Tokscale.Installed = view.errCode != reportErrorUnavailable
	if response.Found {
		response.LiveEstimate = true
		response.Saved = false
	}
	return &response
}
