package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Close cancels all process-owned work before the signal handler exits.
func (p *plugin) Close() {
	p.usageCleanupMu.Lock()
	p.usageCleanupClosed = true
	if p.usageCleanupCancel != nil {
		p.usageCleanupCancel()
	}
	p.usageCleanupMu.Unlock()
	p.collectorMu.Lock()
	if p.collectorCancel != nil {
		p.collectorCancel()
	}
	p.collectorMu.Unlock()
	p.reconcileMu.Lock()
	p.reconcileClosed = true
	for _, cancel := range p.reconcileWorkers {
		cancel()
	}
	p.reconcileMu.Unlock()
	p.importMu.Lock()
	p.importShuttingDown = true
	activeImport := p.importActive
	p.importMu.Unlock()
	if activeImport != nil {
		// Shutdown cancels the worker without writing a terminal status; the
		// restart rule resumes from the persisted position instead.
		activeImport.cancel()
	}
	if p.toolbar != nil {
		p.toolbar.Close()
	}
	p.ownershipMu.Lock()
	p.ownershipClosed = true
	ownershipReports := p.ownershipReports
	p.ownershipMu.Unlock()
	if ownershipReports != nil {
		ownershipReports.Close()
	}
	p.reportMu.Lock()
	reports := p.reports
	p.reportMu.Unlock()
	if reports != nil {
		reports.Close()
	}
	p.estimateMu.Lock()
	p.estimateEpoch++
	p.estimateCache = nil
	p.estimateInFlight = nil
	p.estimateMu.Unlock()
}

// Host calls have one short budget. Reports retain the upstream process-owned
// pending/ready/failed contract and share the collector's serialized runner.
func (p *plugin) responsiveSessionUsage(ctx context.Context, workspaceID, taskID, sessionID string, refresh bool) (*sessionCostResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, p.hostRead)
	defer cancel()
	host := p.Host()
	if host == nil {
		return nil, fmt.Errorf("host unavailable")
	}
	cfg, err := host.GetConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("host unavailable")
	}
	warn, high := usageThresholds(cfg)
	saved, hasSaved, err := p.loadSavedSessionUsage(ctx, workspaceID, taskID, sessionID, warn, high)
	if err != nil {
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
		return nil, err
	}
	if hasSaved && saved != nil && saved.genuinePreparation && !saved.Found && !saved.Saved {
		estimate, estimateErr := p.usageEstimateDuringPreparation(ctx, workspaceID, taskID, sessionID, saved, refresh, warn, high)
		if estimateErr != nil {
			return nil, estimateErr
		}
		return estimate, nil
	}
	if hasSaved {
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
	}
	if hasSaved && savedUsageReadOnly(saved) {
		return saved, nil
	}
	// Until current source homogeneity is authoritative, disabled collection
	// keeps an existing canonical selection even on a forced refresh.
	if hasSaved && saved.Found && cfg[configKeyCollect] != true {
		return saved, nil
	}
	ownershipReady := cfg[configKeyCollect] == true && p.ownershipSourceReady(ctx)
	if ownershipReady && !refresh {
		p.toolbar.mu.Lock()
		failure := p.toolbar.failure
		p.toolbar.mu.Unlock()
		if failure != nil && p.now().Sub(failure.at) < p.toolbar.cooldown {
			if hasSaved && saved != nil {
				stale := *saved
				stale.Stale = true
				stale.ReportState = reportStateFailed
				stale.ReportError = failure.code
				return &stale, nil
			}
			failed := p.canonicalReadFailure(sessionID, warn, high)
			failed.ReportState = reportStateFailed
			failed.ReportError = failure.code
			return failed, nil
		}
		if hasSaved && (saved.Found || saved.CanonicalPending) && failure == nil {
			if saved.CanonicalPending {
				saved.ReportState = reportStatePending
			} else {
				if target, targetErr := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, saved.ACPSessionID); targetErr == nil &&
					p.ownershipRefreshActive(workspaceID, target.SubjectBinding) {
					return p.ownershipRefreshPendingResponse(saved, hasSaved, sessionID, warn, high), nil
				}
				saved.ReportState = reportStateReady
			}
			return saved, nil
		}
	}
	p.toolbar.mu.Lock()
	active := p.toolbar.active
	failure := p.toolbar.failure != nil
	snapshot := p.toolbar.snapshot
	p.toolbar.mu.Unlock()
	savedAt, _ := time.Parse(time.RFC3339Nano, func() string {
		if saved != nil {
			return saved.LastRefresh
		}
		return ""
	}())
	if !ownershipReady && hasSaved && (saved.Found || saved.CanonicalPending) && !refresh && !active && (saved.CanonicalPending || (!failure && (snapshot == nil || !snapshot.generatedAt.After(savedAt)))) {
		if saved.CanonicalPending {
			saved.ReportState = reportStatePending
		} else {
			saved.ReportState = reportStateReady
		}
		return saved, nil
	}
	acpID, provider := p.sessionSource(ctx, taskID, sessionID)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("host unavailable")
	}
	if provider != "codex" && hasSaved && saved.Found {
		return saved, nil
	}
	response := responseForEntries(sessionID, acpID, nil, warn, high, p.now())
	response.ReportState = reportStateReady
	if acpID == "" {
		if hasSaved && (saved.Found || saved.CanonicalPending) {
			saved.Stale = true
			if !saved.CanonicalPending {
				saved.ReportState = reportStateFailed
				saved.ReportError = reportErrorUnavailable
			}
			return saved, nil
		}
		response.GeneratedAt = ""
		response.Tokscale.Installed = false
		return &response, nil
	}
	command, _ := cfg[configKeyCommand].(string)
	cmd := resolveCommand(strings.TrimSpace(command), p.lookPath)
	if ownershipReady && provider == "codex" && (!hasSaved || refresh || failure) {
		target, targetErr := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, acpID)
		if targetErr != nil {
			return p.unavailableSource(saved, sessionID, warn, high, targetErr), nil
		}
		if p.ownershipRefreshActive(workspaceID, target.SubjectBinding) {
			return p.ownershipRefreshPendingResponse(saved, hasSaved, sessionID, warn, high), nil
		}
		if writeErr := p.enqueueOwnershipRefresh(workspaceID, &target); writeErr != nil {
			return p.unavailableSource(saved, sessionID, warn, high, writeErr), nil
		}
		pending := p.ownershipRefreshPendingResponse(saved, hasSaved, sessionID, warn, high)
		pending.Tokscale.Command = commandDisplay(cmd)
		pending.Tokscale.Source = cmd.Source
		pending.Tokscale.Installed = true
		return pending, nil
	}
	target, targetErr := p.currentSourceTarget(ctx, workspaceID, taskID, sessionID, acpID)
	if targetErr != nil {
		return p.unavailableSource(saved, sessionID, warn, high, targetErr), nil
	}
	entries, tokscale, generatedAt, reason := p.readUsageEstimate(ctx, target, acpID, refresh, provider)
	if ctx.Err() == nil {
		revalidated, revalidateErr := p.currentSourceTarget(ctx, workspaceID, taskID, sessionID, acpID)
		if revalidateErr != nil {
			return p.unavailableSource(saved, sessionID, warn, high, revalidateErr), nil
		}
		if revalidated.SubjectBinding != target.SubjectBinding {
			return p.unavailableSource(saved, sessionID, warn, high, errUsageScopeChanged), nil
		}
	}
	if reason == "" && ctx.Err() != nil {
		if ctx.Err() == context.Canceled {
			reason = estimateReasonCanceled
		} else {
			reason = estimateReasonPreparing
		}
	}
	if reason != "" {
		response = *scopedSourceFailureResponse(sessionID, acpID, reason, warn, high, p.now())
	} else {
		if generatedAt.IsZero() {
			generatedAt = p.now()
		}
		response = responseForEntries(sessionID, acpID, entries, warn, high, generatedAt)
		response.ReportState = reportStateReady
		response.ReportError = ""
		if tokscale.Command != "" || tokscale.Source != "" || tokscale.Installed {
			response.Tokscale = tokscale
		}
		if response.Found {
			if err := p.checkTokscaleSnapshot(ctx, &response); err != nil {
				return p.unavailableSource(saved, sessionID, warn, high, err), nil
			}
		}
	}
	if !response.Found && hasSaved {
		retained := *saved
		retained.Stale = response.ReportState == reportStateFailed || retained.Stale
		if response.ReportState == reportStateFailed {
			retained.ReportState = reportStateFailed
			retained.ReportError = response.ReportError
			retained.Compatibility = response.Compatibility
			retained.Error = response.Error
		}
		response = retained
	}
	if provider != "codex" && response.Found && !response.Saved {
		response.LiveEstimate = true
		return &response, nil
	}
	if cfg[configKeyCollect] == true {
		if hasSaved {
			if response.ReportState != reportStateFailed {
				response = *saved
			}
		} else if response.Found {
			response.Compatibility = "upgrade_required"
			response.ReportState = reportStateFailed
			response.ReportError = reportErrorUnavailable
			response.Error = errUsageHistoryUnsupported.Error()
		} else if response.Compatibility == "" {
			response = responseForEntries(sessionID, acpID, nil, warn, high, p.now())
			response.CostKnown = false
		}
	}
	if response.CanonicalPending {
		response.ReportState = reportStatePending
	}
	return &response, nil
}
