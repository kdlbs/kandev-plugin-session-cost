package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

// Close cancels all process-owned work before the signal handler exits.
func (p *plugin) Close() {
	p.cursor.close()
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
	p.refreshIndex = nil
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

// responsiveSessionUsage reports indexed usage, and prices usage that an agent
// recorded at zero cost.
func (p *plugin) responsiveSessionUsage(ctx context.Context, workspaceID, taskID, sessionID string, refresh bool) (*sessionCostResponse, error) {
	// Each phase applies its own hostRead budget, so the estimate does not
	// inherit the time the saved read has already used.
	response, err := p.indexedOrEstimatedUsage(ctx, workspaceID, taskID, sessionID, refresh)
	if err != nil || !reportsZeroCost(response) {
		return response, err
	}
	estimate, err := p.usageEstimateForPendingUsage(ctx, workspaceID, taskID, sessionID, response, refresh, false, response.WarnThreshold, response.HighThreshold)
	if err != nil {
		return nil, err
	}
	if !estimate.LiveEstimate || !estimate.CostKnown {
		return response, nil
	}
	// The estimate replaces only the amounts. Saving continues as before, so
	// keep its state.
	estimate.ReportState, estimate.ReportError, estimate.Error = response.ReportState, response.ReportError, response.Error
	estimate.Compatibility = response.Compatibility
	estimate.CanonicalPending, estimate.ProjectionPending = response.CanonicalPending, response.ProjectionPending
	estimate.ProjectionGeneration = response.ProjectionGeneration
	estimate.Stale = response.Stale
	// Turns come only from saved Kandev evidence, so keep the saved count.
	estimate.Turns = response.Turns
	// The JSON turn count comes from TokenAmounts, so it must match Turns.
	turns := strconv.FormatInt(estimate.Turns, 10)
	if estimate.TokenAmounts != nil {
		estimate.TokenAmounts["turns"] = &turns
	}
	estimate.CostPerTurn = 0
	if estimate.Turns > 0 {
		estimate.CostPerTurn = estimate.Cost / float64(estimate.Turns)
	}
	return estimate, nil
}

// reportsZeroCost finds saved tokens that an agent reported as free. Agents
// such as OpenCode report zero for models covered by a subscription, and the
// card shows API prices. The Host also treats a reported zero as no price.
func reportsZeroCost(response *sessionCostResponse) bool {
	if response == nil || !response.Saved || !response.Found {
		return false
	}
	for _, model := range response.Models {
		if model.CostBasis != "reported" || model.ExactCost == nil || *model.ExactCost != "0" {
			continue
		}
		for key, count := range model.TokenAmounts {
			// Turns are not tokens, so they do not make a zero cost chargeable.
			if key != "turns" && count != nil && *count != "0" {
				return true
			}
		}
	}
	return false
}

// Host calls have one short budget. Reports retain the upstream process-owned
// pending/ready/failed contract and share the collector's serialized runner.
func (p *plugin) indexedOrEstimatedUsage(ctx context.Context, workspaceID, taskID, sessionID string, refresh bool) (*sessionCostResponse, error) {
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
	if hasSaved && (saved.Found || savedUsageReadOnly(saved)) && !reportsZeroCost(saved) {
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
	p.toolbar.mu.Lock()
	active := p.toolbar.active
	failure := p.toolbar.failure != nil
	snapshot := p.toolbar.snapshot
	p.toolbar.mu.Unlock()
	var savedAt time.Time
	if saved != nil {
		savedAt, _ = time.Parse(time.RFC3339Nano, saved.LastRefresh)
	}
	if !ownershipReady && hasSaved && (saved.Found || saved.CanonicalPending) && !refresh && !active && (saved.CanonicalPending || (!failure && (snapshot == nil || !snapshot.generatedAt.After(savedAt)))) {
		if saved.CanonicalPending {
			saved.ReportState = reportStatePending
		} else {
			saved.ReportState = reportStateReady
		}
		return saved, nil
	}
	session := p.sourceSession(ctx, taskID, sessionID)
	acpID, provider := session.ACPSessionID, sessionClient(session)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("host unavailable")
	}
	if hasSaved && saved.Found && acpID == "" && !refresh {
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
	if ownershipReady {
		target, targetErr := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, acpID)
		if targetErr != nil {
			if !refresh && hasSaved && saved.Found {
				return saved, nil
			}
			return p.unavailableSource(saved, sessionID, warn, high, targetErr), nil
		}
		if client := registryClient(target); client != "" {
			if registryClient(session) != "" && client != provider {
				return p.unavailableSource(saved, sessionID, warn, high, errUsageScopeChanged), nil
			}
			provider = client
		}
		if provider == "codex" || provider != "unsupported" && len(target.OwnershipSourceHandle) == pluginsdk.UsageOwnershipDigestSizeV1 {
			// Give the first refresh a chance to publish without a second
			// transcript read. Polls can fall back if it is slow or failed.
			scope := ownershipRefreshScope(workspaceID, target, provider)
			_, recent := p.recentRefresh(scope)
			canEstimate := refresh || recent || p.ownershipCoordinator().hasScope(scope)
			indexed := p.indexedSessionUsage(workspaceID, session, target, provider, saved, savedAt, refresh, warn, high)
			// A ready index can still have no entry for this session. Keep
			// publishing in the background while showing a scoped estimate.
			if canEstimate && !indexed.Found && (indexed.ReportState == reportStatePending || indexed.ReportError == reportErrorFailed || indexed.ReportError == reportErrorTimeout) {
				switch provider {
				case "codex", "claude", "opencode", "copilot", "antigravity-cli", "grok", cursorClient:
					estimate, err := p.usageEstimateForPendingUsage(ctx, workspaceID, taskID, sessionID, indexed, false, refresh, warn, high)
					if err != nil {
						return nil, err
					}
					if estimate.LiveEstimate {
						if indexed.ReportState == reportStateFailed {
							estimate.CanonicalPending, estimate.ProjectionPending = false, false
							estimate.ReportState, estimate.ReportError = indexed.ReportState, indexed.ReportError
						}
						return estimate, nil
					}
				}
			}
			if indexed.ReportState == reportStatePending {
				indexed.Tokscale.Command = commandDisplay(cmd)
				indexed.Tokscale.Source = cmd.Source
				indexed.Tokscale.Installed = true
			}
			return indexed, nil
		}
	}
	if hasSaved && saved.Found && provider != "codex" {
		return saved, nil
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

// The Host's authorized canonical selection is the session index. A refresh
// never substitutes raw reader output for the next canonical publication.
func (p *plugin) indexedSessionUsage(workspace string, session pluginsdk.Session, target pluginsdk.UsageCollectionTargetV1, client string, saved *sessionCostResponse, savedAt time.Time, refresh bool, warn, high float64) *sessionCostResponse {
	scope := ownershipRefreshScope(workspace, target, client)
	found := saved != nil && saved.Found
	pending := func() *sessionCostResponse {
		return p.ownershipRefreshPendingResponse(saved, found, session.ID, warn, high)
	}
	if p.ownershipCoordinator().hasScope(scope) {
		return pending()
	}
	outdated := false
	if client == cursorClient {
		syncing, syncedAt := p.cursor.state()
		// Reading now would publish the cache from before this sync. A later
		// poll queues the read.
		if syncing {
			return pending()
		}
		last, ok := p.recentRefresh(scope)
		outdated = savedAt.Before(syncedAt) && (!ok || last.at.Before(syncedAt))
	}
	if !refresh && !outdated {
		if last, ok := p.recentRefresh(scope); ok {
			if last.code != "" && !savedAt.After(last.at) {
				failed := p.canonicalReadFailure(session.ID, warn, high)
				if found {
					failed = saved
					failed.Stale = true
				}
				failed.ReportState, failed.ReportError = reportStateFailed, last.code
				if last.code == "source_missing" || last.code == "source_unsupported" {
					failed.Compatibility = last.code
				}
				return failed
			}
			if !found {
				return pending()
			}
			return saved
		}
		if found && (!isActiveState(session.State) || !saved.Stale && p.now().Sub(savedAt) < usageEstimateSuccessTTL) {
			return saved
		}
	}
	if err := p.enqueueOwnershipRefresh(workspace, &target, client); err != nil {
		return p.unavailableSource(saved, session.ID, warn, high, err)
	}
	return pending()
}
