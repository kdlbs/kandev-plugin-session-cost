package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	webhookKeySessionCost = "session-cost"
	actionKeySessionUsage = "session-usage"
	actionKeyImportStart  = "historical-import-start"
	actionKeyImportStatus = "historical-import-status"
	actionKeyImportCancel = "historical-import-cancel"
	reportTimeout         = 120 * time.Second

	configKeyCommand       = "command"
	configKeyWarnThreshold = "warn_threshold"
	configKeyShowCostDelta = "show_cost_delta"
	configKeyHighThreshold = "high_threshold"
	configKeyCollect       = "collect_statistics"
	configKeyInterval      = "collection_interval_minutes"

	defaultWarnThreshold = 1.0  // USD — amount turns amber at or above this
	defaultHighThreshold = 10.0 // USD — amount turns red at or above this
)

// plugin implements pluginsdk.Plugin (via UnimplementedPlugin). The legacy
// webhook only directs callers to the authenticated session usage action.
type plugin struct {
	pluginsdk.UnimplementedPlugin

	// Seams injected for tests; production values set in newPlugin.
	run                runner
	ownershipSourceRun runner
	lookPath           func(string) (string, error)
	now                func() time.Time
	reportMu           sync.Mutex
	reports            *reportCoordinator
	toolbar            *toolbarReportCoordinator
	hostRead           time.Duration
	canonicalMu        sync.Mutex
	canonicalSerial    uint64
	canonicalReads     map[string]uint64
	estimateMu         sync.Mutex
	estimateEpoch      uint64
	estimateCache      map[string]usageEstimateCacheEntry
	estimateInFlight   map[string]bool
	usageStateMu       sync.Mutex
	usageStateReady    bool
	usageCleanupMu     sync.Mutex
	usageCleanupCancel context.CancelFunc
	usageCleanupClosed bool
	usageCleanupWait   func(context.Context) bool
	usageMu            sync.Mutex
	ownershipMu        sync.Mutex
	ownershipReports   *reportCoordinator
	ownershipClosed    bool
	refreshIndex       map[string]refreshObservation
	adapter            usageAdapter
	importWait         func(context.Context) bool
	cursor             cursorSync
	collectorMu        sync.Mutex
	collectorStarted   bool
	collectorCancel    context.CancelFunc
	reconcileStateMu   [32]sync.Mutex
	reconcileIndexMu   sync.Mutex
	reconcileMu        sync.Mutex
	reconcileWorkers   map[string]context.CancelFunc
	reconcileClosed    bool
	importStateMu      sync.Mutex
	importRevokedMu    sync.Mutex
	importRevoked      map[string]bool
	importMu           sync.Mutex
	importActive       *activeImportRun
	importShuttingDown bool
}

func newPlugin() *plugin {
	p := &plugin{
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return runCommand(ctx, name, args...)
		},
		lookPath: exec.LookPath,
		now:      time.Now,
		reports:  newReportCoordinator(),
	}
	p.hostRead = 3 * time.Second
	p.toolbar = newToolbarReportCoordinator(p.runReport, func() time.Time { return p.now() })
	return p
}

func (p *plugin) SetHost(host pluginsdk.Host) {
	p.UnimplementedPlugin.SetHost(host)
	ctx := context.Background()
	if err := p.ensureUsageStatePrivacy(ctx); err != nil {
		log.Printf("session-cost state cleanup: %v", err)
		if retryUsageStateCleanup(err) {
			p.startUsageStateCleanup()
		}
		return
	}
	if err := p.restoreUsageSnapshotRetentions(ctx); err != nil {
		log.Printf("session-cost snapshot retention restore failed: %s", status.Code(err))
		if retryUsageStateCleanup(err) {
			p.startUsageStateCleanup()
		}
		return
	}
	p.startUsageWorkers()
}

func (p *plugin) startUsageWorkers() {
	p.startCollector()
	p.resumeHistoricalImports()
	p.resumeUsageReconciliations()
}

// sessionCostResponse is the authenticated session-usage action payload the
// chat-toolbar UI renders in its hover popover.
type sessionCostResponse struct {
	priceSummary
	GeneratedAt string        `json:"generated_at"`
	ReportState string        `json:"report_state,omitempty"`
	ReportError string        `json:"report_error,omitempty"`
	Tokscale    InstallStatus `json:"tokscale"`
	// KandevSessionID is the active composer session id the UI asked about.
	KandevSessionID string `json:"kandev_session_id"`
	// ACPSessionID is the agent transcript id it resolved to (server-side),
	// empty if the agent hasn't reported one yet.
	ACPSessionID string `json:"acp_session_id"`
	// Found is true when tokscale had usage recorded for that transcript.
	Found          bool    `json:"found"`
	CostIsEstimate bool    `json:"cost_is_estimate,omitempty"`
	Cost           float64 `json:"cost"`
	Input          int64   `json:"input"`
	Output         int64   `json:"output"`
	CacheRead      int64   `json:"cache_read"`
	CacheWrite     int64   `json:"cache_write"`
	Reasoning      int64   `json:"reasoning"`
	Total          int64   `json:"total"`
	// Turns is populated only by canonical Kandev turn evidence. Tokscale
	// message counts do not establish Kandev turns.
	Turns int64 `json:"turns"`
	// CostPerTurn is the average spend per turn (Cost / Turns), 0 when there
	// are no turns yet. Precomputed here so the UI stays a dumb renderer.
	CostPerTurn float64 `json:"cost_per_turn"`
	CostKnown   bool    `json:"cost_known"`
	// PriceUnverified is set when any model's cost is approximate.
	PriceUnverified bool           `json:"price_unverified,omitempty"`
	TokenAmounts    tokenDisplay   `json:"token_amounts,omitempty"`
	Currency        string         `json:"currency,omitempty"`
	CostBasis       string         `json:"cost_basis,omitempty"`
	Models          []sessionModel `json:"models"`
	Saved           bool           `json:"saved"`
	Stale           bool           `json:"stale"`
	Coverage        string         `json:"coverage"`
	LastRefresh     string         `json:"last_refresh,omitempty"`
	Error           string         `json:"error,omitempty"`
	// WarnThreshold / HighThreshold are the operator-configured USD cutoffs the
	// UI uses to colour the amount (green < warn <= amber < high <= red).
	WarnThreshold float64 `json:"warn_threshold"`
	HighThreshold float64 `json:"high_threshold"`
	// ShowCostDelta turns on the UI's "since last opened" amounts.
	ShowCostDelta bool `json:"show_cost_delta,omitempty"`

	// presence is kept out of the wire response. It carries the source-field
	// presence bits needed when a cumulative tokscale row is saved. A JSON
	// number of zero is a measured zero; an omitted tokscale field must remain
	// nil in the core measurement.
	presence                    map[string]usagePresence
	sourceEntries               []sessionModelEntry
	Compatibility               string `json:"compatibility,omitempty"`
	CanonicalPending            bool   `json:"canonical_pending,omitempty"`
	ProjectionStatus            string `json:"projection_status,omitempty"`
	ProjectionGeneration        string `json:"projection_generation,omitempty"`
	ProjectionPending           bool   `json:"projection_pending,omitempty"`
	PendingProjectionGeneration string `json:"pending_projection_generation,omitempty"`
	LiveEstimate                bool   `json:"live_estimate,omitempty"`
	// CursorSync is set only for Cursor sessions.
	CursorSync     *cursorSyncInfo `json:"cursor_sync,omitempty"`
	EstimateReason string          `json:"estimate_reason,omitempty"`

	genuinePreparation bool
}

type sessionModel struct {
	priceSummary
	TokenAmounts tokenDisplay `json:"token_amounts,omitempty"`
	CostKnown    *bool        `json:"cost_known,omitempty"`
	Currency     string       `json:"currency,omitempty"`
	CostBasis    string       `json:"cost_basis,omitempty"`
	ExactCost    *string      `json:"cost_subcents_exact,omitempty"`
	Model        string       `json:"model"`
	Input        int64        `json:"input"`
	Output       int64        `json:"output"`
	CacheRead    int64        `json:"cache_read"`
	CacheWrite   int64        `json:"cache_write"`
	Reasoning    int64        `json:"reasoning"`
	Provider     string       `json:"provider,omitempty"`
	Cost         float64      `json:"cost"`
	// PriceUnverified marks a cost priced from a listing that is not the
	// model maker's, so the UI can call it approximate.
	PriceUnverified bool `json:"price_unverified,omitempty"`
}

func (_ *plugin) HandleWebhook(_ context.Context, req *pluginsdk.WebhookRequest) (*pluginsdk.WebhookResponse, error) {
	if req == nil || req.WebhookKey != webhookKeySessionCost {
		return jsonResponse(404, []byte(`{"error":"unknown webhook"}`)), nil
	}
	return jsonResponse(200, []byte(`{"compatibility":"upgrade_required","error":"Use the authenticated session-usage action to view or refresh usage."}`)), nil
}

// HandleAction serves the authenticated saved/refresh flow used by the
// toolbar. The action context is host-verified, then the current usage binding
// is reauthorized in that workspace before any installation-scoped read.
func (p *plugin) HandleAction(ctx context.Context, req *pluginsdk.PluginActionRequest) (*pluginsdk.PluginActionResponse, error) {
	if req == nil {
		return &pluginsdk.PluginActionResponse{Status: 404, Headers: jsonHeaders(), Body: []byte(`{"error":"unknown action"}`)}, nil
	}
	switch req.ActionKey {
	case actionKeyImportStart, actionKeyImportStatus, actionKeyImportCancel:
		return p.handleHistoricalImportAction(ctx, req)
	case actionKeyReconcileNow, actionKeyReconcileRebuild:
		return p.handleUsageReconciliationAction(ctx, req)
	case actionKeySessionUsage:
		// Continue with the task-scoped saved usage action below.
	default:
		return &pluginsdk.PluginActionResponse{Status: 404, Headers: jsonHeaders(), Body: []byte(`{"error":"unknown action"}`)}, nil
	}
	var body struct {
		Refresh bool `json:"refresh"`
	}
	if len(req.Body) > 0 {
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return &pluginsdk.PluginActionResponse{Status: 400, Headers: jsonHeaders(), Body: []byte(`{"error":"invalid request"}`)}, nil
		}
	}
	if req.Context.LiveUsageSource != nil {
		return p.liveUsageAction(ctx, req.Context, body.Refresh)
	}
	if err := p.authorizeSessionUsageActionScope(ctx, req.Context.WorkspaceID, req.Context.TaskID, req.Context.SessionID); err != nil {
		p.clearUsageEstimateScope(req.Context.WorkspaceID, req.Context.TaskID, req.Context.SessionID)
		if errors.Is(err, errUsageHistoryUnsupported) {
			response := p.unavailableSource(nil, req.Context.SessionID, defaultWarnThreshold, defaultHighThreshold, errUsageHistoryUnsupported)
			return sessionCostActionResponse(response, p.config(ctx))
		}
		switch status.Code(err) {
		case codes.PermissionDenied, codes.FailedPrecondition:
			return &pluginsdk.PluginActionResponse{Status: 403, Headers: jsonHeaders(), Body: []byte(`{"error":"saved usage is no longer accessible"}`)}, nil
		case codes.NotFound:
			return &pluginsdk.PluginActionResponse{Status: 404, Headers: jsonHeaders(), Body: []byte(`{"error":"saved usage is no longer accessible"}`)}, nil
		case codes.Unauthenticated:
			return &pluginsdk.PluginActionResponse{Status: 401, Headers: jsonHeaders(), Body: []byte(`{"error":"saved usage is no longer accessible"}`)}, nil
		}
		return nil, err
	}
	cursor := p.cursorSyncForSession(ctx, req.Context.TaskID, req.Context.SessionID, body.Refresh)
	response, err := p.responsiveSessionUsage(ctx, req.Context.WorkspaceID, req.Context.TaskID, req.Context.SessionID, body.Refresh)
	if err != nil {
		if accessStatus := canonicalAccessStatus(err); accessStatus != 0 {
			return &pluginsdk.PluginActionResponse{Status: accessStatus, Headers: jsonHeaders(), Body: []byte(`{"error":"saved usage is no longer accessible"}`)}, nil
		}
		return nil, err
	}
	applyCursorSync(response, cursor)
	return sessionCostActionResponse(response, p.config(ctx))
}

func sessionCostActionResponse(response *sessionCostResponse, cfg map[string]any) (*pluginsdk.PluginActionResponse, error) {
	response.ShowCostDelta, _ = cfg[configKeyShowCostDelta].(bool)
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &pluginsdk.PluginActionResponse{Status: 200, Headers: jsonHeaders(), Body: encoded}, nil
}

// sessionCost is the whole flow: resolve the active session's ACP transcript
// id via the Host data API (server-side matching — the UI only ever sends
// kandev ids), run tokscale grouped by session, and pick out the row for that
// transcript.
func (p *plugin) sessionCost(ctx context.Context, taskID, activeSessionID string) ([]byte, error) {
	resp, err := p.calculateSessionCost(ctx, taskID, activeSessionID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(resp)
}

func (p *plugin) calculateSessionCost(ctx context.Context, taskID, activeSessionID string) (*sessionCostResponse, error) {
	return p.calculateSessionCostInScope(ctx, "", taskID, activeSessionID)
}

func (p *plugin) calculateSessionCostInScope(ctx context.Context, workspaceID, taskID, activeSessionID string) (*sessionCostResponse, error) {
	warn, high := p.configuredThresholds(ctx)
	response := sessionCostResponse{
		GeneratedAt:     p.now().UTC().Format(time.RFC3339),
		KandevSessionID: activeSessionID,
		Models:          []sessionModel{},
		WarnThreshold:   warn,
		HighThreshold:   high,
		Coverage:        "missing",
		CostKnown:       true,
	}
	transcript, client := p.sessionSource(ctx, taskID, activeSessionID)
	response.ACPSessionID = transcript
	if response.ACPSessionID == "" {
		return &response, nil
	}
	target, err := p.currentSourceTarget(ctx, workspaceID, taskID, activeSessionID, response.ACPSessionID)
	if err != nil {
		return p.unavailableSource(nil, activeSessionID, warn, high, err), nil
	}
	entries, tokscale, generatedAt, reason := p.readUsageEstimate(ctx, target, response.ACPSessionID, false, client)
	if ctx.Err() == nil {
		revalidated, revalidateErr := p.currentSourceTarget(ctx, workspaceID, taskID, activeSessionID, response.ACPSessionID)
		if revalidateErr != nil {
			return p.unavailableSource(nil, activeSessionID, warn, high, revalidateErr), nil
		}
		if revalidated.SubjectBinding != target.SubjectBinding {
			return p.unavailableSource(nil, activeSessionID, warn, high, errUsageScopeChanged), nil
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
		return scopedSourceFailureResponse(activeSessionID, response.ACPSessionID, reason, warn, high, p.now()), nil
	}
	if generatedAt.IsZero() {
		generatedAt = p.now()
	}
	response = responseForEntries(activeSessionID, response.ACPSessionID, entries, warn, high, generatedAt)
	response.ReportState = reportStateReady
	response.ReportError = ""
	if tokscale.Command != "" || tokscale.Source != "" || tokscale.Installed {
		response.Tokscale = tokscale
	}
	if response.Found {
		if err := p.checkTokscaleSnapshot(ctx, &response); err != nil {
			return p.unavailableSource(nil, activeSessionID, warn, high, err), nil
		}
	}
	return &response, nil
}

func jsonHeaders() map[string]string { return map[string]string{"Content-Type": "application/json"} }

func (p *plugin) reportCoordinator() *reportCoordinator {
	p.reportMu.Lock()
	if p.reports == nil {
		p.reports = newReportCoordinator()
	}
	reports := p.reports
	p.reportMu.Unlock()
	return reports
}

func (p *plugin) ownershipCoordinator() *reportCoordinator {
	p.ownershipMu.Lock()
	if p.ownershipReports == nil {
		p.ownershipReports = newReportCoordinator()
		if p.ownershipClosed {
			p.ownershipReports.Close()
		}
	}
	coordinator := p.ownershipReports
	p.ownershipMu.Unlock()
	return coordinator
}

func (p *plugin) runReport(ctx context.Context, cmd resolvedCommand) ([]sessionModelEntry, error) {
	return p.reportCoordinator().run(ctx, cmd, p.run)
}

func (p *plugin) runDatedReport(ctx context.Context, cmd resolvedCommand, since, until string) ([]sessionModelEntry, error) {
	scope := "date:" + since + ":" + until
	return p.reportCoordinator().runScoped(ctx, cmd, scope, p.run, "--since", since, "--until", until)
}

func (p *plugin) sessionUsage(ctx context.Context, workspaceID, taskID, sessionID string, refresh bool) (*sessionCostResponse, error) {
	warn, high := p.configuredThresholds(ctx)
	saved, hasSaved, readErr := p.loadSavedSessionUsage(ctx, workspaceID, taskID, sessionID, warn, high)
	if readErr != nil {
		p.clearUsageEstimateScope(workspaceID, taskID, sessionID)
		return nil, readErr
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
	if hasSaved && saved.Found && !p.collectionEnabled(ctx) {
		return saved, nil
	}
	if hasSaved && (saved.Found || saved.CanonicalPending) && !refresh {
		return saved, nil
	}
	if p.collectionEnabled(ctx) && p.ownershipSourceReady(ctx) {
		transcript, client := p.sessionSource(ctx, taskID, sessionID)
		if transcript == "" || client == "unsupported" {
			return p.unavailableSource(saved, sessionID, warn, high, errUsageSourceUnavailable), nil
		}
		target, targetErr := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, transcript)
		if targetErr != nil {
			return p.unavailableSource(saved, sessionID, warn, high, targetErr), nil
		}
		if writeErr := p.enqueueOwnershipRefresh(workspaceID, &target, client); writeErr != nil {
			return p.unavailableSource(saved, sessionID, warn, high, writeErr), nil
		}
		return p.ownershipRefreshPendingResponse(saved, hasSaved, sessionID, warn, high), nil
	}
	response, err := p.calculateSessionCostInScope(ctx, workspaceID, taskID, sessionID)
	if err != nil {
		return nil, err
	}
	if response.ReportError == "source_ineligible" {
		// Keep the per-session classification instead of degrading it to the
		// generic unavailable source copy.
		return p.unavailableSource(saved, sessionID, warn, high, errUsageSourceUnavailable), nil
	}
	if response.Compatibility == "source_context_unavailable" {
		return p.unavailableSource(saved, sessionID, warn, high), nil
	}
	if response.Compatibility == "source_context_preparing" {
		return p.unavailableSource(saved, sessionID, warn, high, errUsageTargetsPreparing), nil
	}
	if response.Compatibility == "upgrade_required" {
		return p.unavailableSource(saved, sessionID, warn, high, errUsageHistoryUnsupported), nil
	}
	if response.Compatibility == "source_membership_ambiguous" {
		return p.unavailableSource(saved, sessionID, warn, high, errTokscaleMembership), nil
	}
	if response.Found && p.collectionEnabled(ctx) {
		response.Compatibility = "upgrade_required"
		response.ReportState = reportStateFailed
		response.ReportError = reportErrorUnavailable
		response.Error = errUsageHistoryUnsupported.Error()
		return response, nil
	}
	if hasSaved && !response.Found {
		saved.Stale = true
		saved.Error = response.Error
		return saved, nil
	}
	return response, nil
}

// Admission receipts describe source rows. Only a canonical read may supply
// displayed saved amounts, including when the projection is still pending.
func (p *plugin) canonicalUsageAfterWrite(ctx context.Context, workspaceID, taskID, sessionID string, calculated, _ *sessionCostResponse, writeErr error) *sessionCostResponse {
	canonical, found, readErr := p.loadSavedSessionUsage(ctx, workspaceID, taskID, sessionID, calculated.WarnThreshold, calculated.HighThreshold)
	if readErr != nil {
		unavailable := p.canonicalReadFailure(sessionID, calculated.WarnThreshold, calculated.HighThreshold)
		if canonicalAccessStatus(readErr) != 0 {
			unavailable.ReportError = reportErrorAccessDenied
		}
		unavailable.Error = "saved usage is no longer accessible"
		return unavailable
	}
	if canonical == nil {
		empty := responseForEntries(sessionID, calculated.ACPSessionID, nil, calculated.WarnThreshold, calculated.HighThreshold, p.now())
		empty.CostKnown = false
		canonical = &empty
	}
	if canonical.Compatibility == "upgrade_required" || canonical.ReportError == reportErrorInvalidQuery ||
		canonical.ReportError == reportErrorInvalidPublication {
		return canonical
	}
	canonical.Stale = canonical.Stale || writeErr != nil || !found
	if writeErr != nil {
		canonical.ReportState = reportStateFailed
		canonical.ReportError = reportErrorFailed
		canonical.Error = "usage was calculated but could not be accepted"
		if errors.Is(writeErr, errTokscaleMembership) {
			canonical.Compatibility = "source_membership_ambiguous"
			canonical.ReportError = "source_membership"
			canonical.Error = errTokscaleMembership.Error()
		}
		if errors.Is(writeErr, errUsageHistoryUnsupported) {
			canonical.Compatibility = "upgrade_required"
			canonical.ReportError = reportErrorUnavailable
			canonical.Error = errUsageHistoryUnsupported.Error()
		}
	} else if !found {
		canonical.CanonicalPending = true
		canonical.ProjectionPending = true
		canonical.ReportState = reportStatePending
	}
	return canonical
}

func responseFromSaved(items []pluginsdk.SessionUsageMeasurement, sessionID string, warn, high float64) sessionCostResponse {
	response := sessionCostResponse{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339), KandevSessionID: sessionID,
		Models: []sessionModel{}, WarnThreshold: warn, HighThreshold: high, Saved: true,
		Coverage: "complete", Tokscale: InstallStatus{Installed: true},
	}
	type modelKey struct{ model, provider string }
	var modelOrder []modelKey
	modelRows := make(map[modelKey][]pluginsdk.SessionUsageMeasurement)
	for _, item := range items {
		if response.ACPSessionID == "" {
			response.ACPSessionID = item.TranscriptID
		}
		response.Found = true
		if item.Coverage != "complete" || (item.TotalTokens != nil && item.InputTokens == nil && item.OutputTokens == nil) {
			response.Coverage = "partial"
		}
		response.Stale = response.Stale || item.Stale
		key := modelKey{item.Model, item.Provider}
		if _, exists := modelRows[key]; !exists {
			modelOrder = append(modelOrder, key)
		}
		modelRows[key] = append(modelRows[key], item)
		stamp, err := time.Parse(time.RFC3339Nano, item.CollectedAt)
		previous, prevErr := time.Parse(time.RFC3339Nano, response.LastRefresh)
		if err == nil && (prevErr != nil || stamp.After(previous)) || err != nil && prevErr != nil && item.CollectedAt > response.LastRefresh {
			response.LastRefresh = item.CollectedAt
		}
	}
	amounts := savedMetricAmounts(items)
	response.priceSummary = amounts.priceSummary
	response.applyTokenDisplay(amounts.tokens)
	response.Cost, response.CostKnown = amounts.cost, amounts.costKnown
	response.Currency, response.CostBasis = amounts.currency, amounts.basis
	for _, key := range modelOrder {
		amounts := savedMetricAmounts(modelRows[key])
		known := amounts.costKnown
		response.Models = append(response.Models, sessionModel{
			priceSummary: amounts.priceSummary, TokenAmounts: amounts.tokens, CostKnown: &known, Currency: amounts.currency, CostBasis: amounts.basis, ExactCost: amounts.exactCost,
			Model: key.model, Provider: key.provider, Cost: amounts.cost,
			Input: displayInt64(amounts.tokens["input"]), Output: displayInt64(amounts.tokens["output"]),
			CacheRead: displayInt64(amounts.tokens["cache_read"]), CacheWrite: displayInt64(amounts.tokens["cache_write"]),
			Reasoning: displayInt64(amounts.tokens["reasoning"]),
		})
	}
	if response.CostKnown && response.Turns > 0 {
		response.CostPerTurn = response.Cost / float64(response.Turns)
	}
	return response
}

func valueOrZero(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

type usageCoverage struct {
	Date     string
	Timezone string
}

func (p *plugin) persistSessionUsage(ctx context.Context, workspaceID, taskID, sessionID string, response *sessionCostResponse) error {
	return p.persistSessionUsageWithCoverage(ctx, workspaceID, taskID, sessionID, response, usageCoverage{})
}

func (p *plugin) persistSessionUsageWithCoverage(ctx context.Context, workspaceID, taskID, sessionID string, response *sessionCostResponse, coverage usageCoverage) error {
	if coverage.Date != "" && coverage.Timezone == "" {
		return errors.New("cannot resolve source timezone; set TZ to an IANA timezone before dated collection")
	}
	if !p.collectionEnabled(ctx) {
		return nil
	}
	if p.Host() == nil || workspaceID == "" || taskID == "" || sessionID == "" || response.ACPSessionID == "" {
		return errors.New("usage collection requires workspace, task, session and transcript context")
	}
	target, err := p.resolveUsageTarget(ctx, workspaceID, taskID, sessionID, response.ACPSessionID)
	if err != nil {
		return err
	}
	return p.persistOwnershipUsage(ctx, workspaceID, &target, coverage, false, reportPriorityInteractive, reportTimeout)
}

type usageWriteRejectedError struct {
	status  string
	results []pluginsdk.UsageObservationWriteResultV1
}

func (e *usageWriteRejectedError) Error() string {
	return fmt.Sprintf("usage write %s was rejected", e.status)
}

func ptr(value int64) *int64 { return &value }

func ptrIf(known bool, value int64) *int64 {
	if !known {
		return nil
	}
	return ptr(value)
}

func responsePresenceForModel(response *sessionCostResponse, model sessionModel) usagePresence {
	if response != nil && response.presence != nil {
		if presence, ok := response.presence[usagePresenceKey(model.Model, model.Provider)]; ok {
			return presence
		}
	}
	return usagePresence{
		input: true, output: true, cacheRead: true, cacheWrite: true,
		reasoning: true, total: true, cost: true,
	}
}

// resolveACPSessionID looks up the active kandev session's ACP transcript id
// through the Host data API (capability api_read: ["sessions"]). Best-effort:
// returns "" when the Host is unavailable, the capability is denied, or the
// agent has not reported a transcript id yet.
func (p *plugin) resolveACPSessionID(ctx context.Context, taskID, activeSessionID string) string {
	id, _ := p.sessionSource(ctx, taskID, activeSessionID)
	return id
}
func (p *plugin) sessionSource(ctx context.Context, taskID, activeSessionID string) (string, string) {
	s := p.sourceSession(ctx, taskID, activeSessionID)
	return s.ACPSessionID, sessionClient(s)
}

func (p *plugin) sourceSession(ctx context.Context, taskID, activeSessionID string) pluginsdk.Session {
	host := p.Host()
	if host == nil || activeSessionID == "" {
		return pluginsdk.Session{}
	}
	filter := pluginsdk.SessionFilter{}
	if taskID != "" {
		filter.TaskIDs = []string{taskID}
	}
	filter.SessionIDs = []string{activeSessionID}
	page := pluginsdk.Page{Limit: 200}
	for {
		sessions, info, err := host.Sessions().List(ctx, filter, page)
		if err != nil {
			log.Printf("resolving acp session id: %v", err)
			return pluginsdk.Session{}
		}
		for _, s := range sessions {
			if s.ID == activeSessionID {
				return s
			}
		}
		if info == nil || !info.HasMore || info.NextCursor == "" {
			break
		}
		page.Cursor = info.NextCursor
	}
	return pluginsdk.Session{}
}

func (p *plugin) configuredCommand(ctx context.Context) string {
	command, _ := p.config(ctx)[configKeyCommand].(string)
	return strings.TrimSpace(command)
}

// configuredThresholds reads the amber/red USD cutoffs from operator config,
// falling back to sane defaults. A configured value only wins when positive.
func (p *plugin) configuredThresholds(ctx context.Context) (warn, high float64) {
	return usageThresholds(p.config(ctx))
}

func usageThresholds(cfg map[string]any) (warn, high float64) {
	warn = positiveFloatOr(cfg[configKeyWarnThreshold], defaultWarnThreshold)
	high = positiveFloatOr(cfg[configKeyHighThreshold], defaultHighThreshold)
	if high < warn {
		high = warn
	}
	return warn, high
}

func (p *plugin) config(ctx context.Context) map[string]any {
	host := p.Host()
	if host == nil {
		return map[string]any{}
	}
	cfg, err := host.GetConfig(ctx)
	if err != nil {
		log.Printf("reading plugin config: %v", err)
		return map[string]any{}
	}
	return cfg
}

// positiveFloatOr coerces a JSON config value (numbers arrive as float64) to a
// positive float, or returns the fallback.
func positiveFloatOr(v any, fallback float64) float64 {
	if f, ok := v.(float64); ok && f > 0 {
		return f
	}
	return fallback
}

// sessionMatches reports whether a tokscale session key belongs to the given
// ACP transcript id. Different agent CLIs key their transcripts differently:
//   - Claude uses the bare transcript UUID, so kandev's acp.session_id matches
//     tokscale's sessionId exactly.
//   - Codex keys sessions by the rollout filename "rollout-<timestamp>-<uuid>",
//     so the ACP UUID is the trailing segment.
//
// Matching exact-or-suffix covers both without over-matching (the UUID is
// globally unique and hyphen-delimited).
func sessionMatches(tokscaleSessionID, acpSessionID string) bool {
	if acpSessionID == "" {
		return false
	}
	return tokscaleSessionID == acpSessionID ||
		strings.HasSuffix(tokscaleSessionID, "-"+acpSessionID)
}

func jsonResponse(status int32, body []byte) *pluginsdk.WebhookResponse {
	return &pluginsdk.WebhookResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    body,
	}
}

// sessionModelEntry mirrors one element of `tokscale models --json --group-by
// session,model` output (tokscale 4.15.x). Only the fields used are declared.
type sessionModelEntry struct {
	SessionID          string `json:"sessionId"`
	Model              string `json:"model"`
	Input              int64  `json:"input"`
	Output             int64  `json:"output"`
	CacheRead          int64  `json:"cacheRead"`
	CacheWrite         int64  `json:"cacheWrite"`
	Reasoning          int64  `json:"reasoning"`
	MessageCount       int64  `json:"messageCount"`
	Provider           string `json:"provider,omitempty"`
	Client             string `json:"client,omitempty"`
	SourceDate         string `json:"date,omitempty"`
	Source             string `json:"source,omitempty"`
	ModelProvider      string `json:"modelProvider,omitempty"`
	AgentClient        string `json:"agentClient,omitempty"`
	ServingPlatform    string `json:"servingPlatform,omitempty"`
	SourceRecordID     string `json:"sourceRecordId,omitempty"`
	SupersedesRecordID string `json:"supersedesRecordId,omitempty"`
	// PriceCoverageComplete is emitted by the packaged scoped reader. Older
	// CLI output omits it, so nil keeps the established presence-based rule.
	PriceCoverageComplete *bool `json:"priceCoverageComplete,omitempty"`
	TokenCoverageComplete *bool `json:"tokenCoverageComplete,omitempty"`
	costValue             *int64
	PriceUnverified       bool     `json:"priceUnverified,omitempty"`
	PricedUSD             *float64 `json:"pricedUsd,omitempty"`
	pricedAmount          *int64
	Cost                  float64 `json:"cost"`

	presenceRecorded    bool
	inputPresent        bool
	outputPresent       bool
	cacheReadPresent    bool
	cacheWritePresent   bool
	reasoningPresent    bool
	messageCountPresent bool
	costPresent         bool
	totalPresent        bool
	totalValue          *int64
}

// UnmarshalJSON records whether tokscale emitted each optional value. The
// default json decoder turns an omitted integer into zero, which would make a
// missing category indistinguishable from a measured zero when the row is
// persisted for native statistics.
func (e *sessionModelEntry) UnmarshalJSON(data []byte) error {
	type plain sessionModelEntry
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*e = sessionModelEntry(decoded)
	e.presenceRecorded = true
	e.inputPresent = hasJSONValue(fields, "input")
	e.outputPresent = hasJSONValue(fields, "output")
	e.cacheReadPresent = hasJSONValue(fields, "cacheRead")
	e.cacheWritePresent = hasJSONValue(fields, "cacheWrite")
	e.reasoningPresent = hasJSONValue(fields, "reasoning")
	e.messageCountPresent = hasJSONValue(fields, "messageCount")
	e.costPresent = hasJSONValue(fields, "cost")
	if e.costPresent {
		var err error
		e.costValue, err = parseUSDAmount(string(fields["cost"]))
		if err != nil {
			return fmt.Errorf("parsing tokscale cost: %w", err)
		}
	}
	if hasJSONValue(fields, "pricedUsd") {
		var err error
		e.pricedAmount, err = parseUSDAmount(string(fields["pricedUsd"]))
		if err != nil {
			return fmt.Errorf("parsing priced usage subtotal: %w", err)
		}
	}
	for _, v := range []int64{e.Input, e.Output, e.CacheRead, e.CacheWrite, e.Reasoning, e.MessageCount} {
		if v < 0 {
			return errors.New("negative tokscale token or message count")
		}
	}
	if raw, ok := firstJSONValue(fields, "total", "totalTokens"); ok {
		var total int64
		if err := json.Unmarshal(raw, &total); err != nil {
			return fmt.Errorf("parsing tokscale total: %w", err)
		}
		e.totalPresent = true
		e.totalValue = &total
	}
	return nil
}

func hasJSONValue(fields map[string]json.RawMessage, key string) bool {
	raw, ok := fields[key]
	return ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func firstJSONValue(fields map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, key := range keys {
		if hasJSONValue(fields, key) {
			return fields[key], true
		}
	}
	return nil, false
}

type usagePresence struct {
	input, output, cacheRead, cacheWrite, reasoning, cost bool
	total                                                 bool
	totalValue                                            *int64
}

func usagePresenceKey(model, provider string) string {
	return model + "\x00" + provider
}

func presenceForEntry(entry sessionModelEntry) usagePresence {
	if !entry.presenceRecorded {
		costKnown := true
		if entry.PriceCoverageComplete != nil {
			costKnown = *entry.PriceCoverageComplete
		}
		return usagePresence{
			input: true, output: true, cacheRead: true, cacheWrite: true,
			reasoning: true, total: true, cost: costKnown,
		}
	}
	costKnown := entry.costPresent
	if entry.PriceCoverageComplete != nil && !*entry.PriceCoverageComplete {
		costKnown = false
	}
	totalKnown := entry.totalPresent
	return usagePresence{
		input: entry.inputPresent, output: entry.outputPresent, cacheRead: entry.cacheReadPresent,
		cacheWrite: entry.cacheWritePresent, reasoning: entry.reasoningPresent,
		cost:  costKnown,
		total: totalKnown, totalValue: entry.totalValue,
	}
}

type sessionModelsReport struct {
	Entries []sessionModelEntry `json:"entries"`
}

// runSessionModels runs tokscale grouped by session and model and returns the
// per-(session,model) entries.
func runSessionModels(ctx context.Context, cmd resolvedCommand, run runner, extraArgs ...string) ([]sessionModelEntry, error) {
	args := append(append([]string{}, cmd.Argv[1:]...), "models", "--json", "--group-by", "session,model")
	args = append(args, extraArgs...)
	out, err := run(ctx, cmd.Argv[0], args...)
	if err != nil {
		return nil, fmt.Errorf("running %s: %w", cmd.Argv[0], err)
	}
	var report sessionModelsReport
	if err := json.Unmarshal(out, &report); err != nil {
		return nil, fmt.Errorf("parsing tokscale output: %w", err)
	}
	if report.Entries == nil {
		return nil, fmt.Errorf("parsing tokscale output: missing entries array")
	}
	for _, entry := range report.Entries {
		if entry.SessionID == "" || entry.Model == "" {
			return nil, fmt.Errorf("parsing tokscale entry: missing identity")
		}
	}
	markPinnedTokscaleTotals(report.Entries, cmd)
	return report.Entries, nil
}
