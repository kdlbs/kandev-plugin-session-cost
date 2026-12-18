package main

import (
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	reconcileStateKey       = "usage-reconciliation"
	reconcileWorkspaceIndex = "usage-reconcile-workspaces"
	reconcileWorkspaceKey   = "workspace-ids"
	reconcileSchemaVersion  = 1
	reconcilePageSize       = int32(32)
	reconcileSourceBatch    = 8
	reconcileDailyInterval  = 24 * time.Hour
	reconcileWeeklyInterval = 7 * 24 * time.Hour
	reconcileRetryInterval  = 15 * time.Minute
	reconcileReadBudget     = 5 * time.Minute
	reconcileParserVersion  = "session-cost-tokscale-adapter-v1"

	reconcileStatusIdle      = "idle"
	reconcileStatusQueued    = "queued"
	reconcileStatusRunning   = "running"
	reconcileStatusCompleted = "completed"
	reconcileStatusFailed    = "failed"
	reconcileStatusDisabled  = "disabled"

	reconcileModeDaily   = "daily"
	reconcileModeWeekly  = "weekly"
	reconcileModeManual  = "manual"
	reconcileModeRebuild = "rebuild"

	actionKeyReconcileNow     = "usage-reconcile-now"
	actionKeyReconcileRebuild = "usage-reconcile-rebuild"
)

var reconciliationFailureMessage = "usage reconciliation failed; check collection compatibility and source availability"

type reconciliationCheckpoint struct {
	CollectionRevision int64                        `json:"collection_revision,string,omitempty"`
	Version            int                          `json:"version"`
	WorkspaceID        string                       `json:"workspace_id"`
	Status             string                       `json:"status,omitempty"`
	Mode               string                       `json:"mode,omitempty"`
	SnapshotID         string                       `json:"snapshot_id,omitempty"`
	SnapshotUpperBound int64                        `json:"snapshot_upper_bound,string,omitempty"`
	Cursor             string                       `json:"cursor,omitempty"`
	Bindings           []reconciliationBindingState `json:"bindings,omitempty"`
	SeenBindings       []string                     `json:"seen_bindings,omitempty"`
	LastAttemptAt      string                       `json:"last_attempt_at,omitempty"`
	LastSuccessAt      string                       `json:"last_success_at,omitempty"`
	LastCollectedAt    string                       `json:"last_collected_at,omitempty"`
	NextDailyAt        string                       `json:"next_daily_at,omitempty"`
	NextWeeklyAt       string                       `json:"next_weekly_at,omitempty"`
	LastError          string                       `json:"last_error,omitempty"`
}

type reconciliationBindingState struct {
	CollectionRevision    int64                      `json:"collection_revision,string,omitempty"`
	BindingHash           string                     `json:"binding_hash"`
	ExternalSessionIDHash string                     `json:"external_session_id_hash,omitempty"`
	SourceFingerprint     string                     `json:"source_fingerprint,omitempty"`
	RecentFingerprint     string                     `json:"recent_fingerprint,omitempty"`
	ManualFingerprint     string                     `json:"manual_fingerprint,omitempty"`
	CollectionFingerprint string                     `json:"collection_fingerprint,omitempty"`
	SourceTimezone        string                     `json:"source_timezone,omitempty"`
	ParserVersion         string                     `json:"parser_version,omitempty"`
	PricingVersion        string                     `json:"pricing_version,omitempty"`
	AcknowledgedRevision  int64                      `json:"acknowledged_revision,omitempty"`
	CollectedRanges       []historicalImportInterval `json:"collected_ranges,omitempty"`
	RetryRanges           []historicalImportInterval `json:"retry_ranges,omitempty"`
	LastDailySuccessAt    string                     `json:"last_daily_success_at,omitempty"`
	NextDailyAt           string                     `json:"next_daily_at,omitempty"`
	LastWeeklySuccessAt   string                     `json:"last_weekly_success_at,omitempty"`
	NextWeeklyAt          string                     `json:"next_weekly_at,omitempty"`
	LastManualSuccessAt   string                     `json:"last_manual_success_at,omitempty"`
	RetryAttempts         int                        `json:"retry_attempts,omitempty"`
}

type reconciliationStatusView struct {
	Status          string                     `json:"status"`
	LastAttemptAt   string                     `json:"last_attempt_at,omitempty"`
	LastSuccessAt   string                     `json:"last_success_at,omitempty"`
	LastCollectedAt string                     `json:"last_collected_at,omitempty"`
	NextDailyAt     string                     `json:"next_daily_at,omitempty"`
	NextWeeklyAt    string                     `json:"next_weekly_at,omitempty"`
	RetryRanges     []historicalImportInterval `json:"retry_ranges,omitempty"`
	LastError       string                     `json:"last_error,omitempty"`
}

type reconciliationWorkspaceIndex struct {
	Workspaces []string `json:"workspaces,omitempty"`
}

func reconciliationSourceDate(now time.Time, location *time.Location) string {
	if location == nil {
		location = time.UTC
	}
	local := now.In(location)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).Format("2006-01-02")
}

func reconciliationWindowStart(now time.Time, location *time.Location, days int) string {
	if location == nil {
		location = time.UTC
	}
	if days < 1 {
		return ""
	}
	local := now.In(location)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).AddDate(0, 0, 1-days)
	return start.Format("2006-01-02")
}

func reconciliationDates(mode string, imported, collected, retries []historicalImportInterval, now time.Time, location *time.Location) []string {
	if location == nil {
		location = time.UTC
	}
	allowed := make(map[string]bool)
	addRanges := func(ranges []historicalImportInterval, before string, from, through string) {
		for _, interval := range ranges {
			start, err := time.ParseInLocation("2006-01-02", interval.Start, location)
			if err != nil {
				continue
			}
			end, err := time.ParseInLocation("2006-01-02", interval.End, location)
			if err != nil || end.Before(start) {
				continue
			}
			for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
				date := day.Format("2006-01-02")
				if (before == "" || date < before) && (from == "" || date >= from) && (through == "" || date <= through) {
					allowed[date] = true
				}
			}
		}
	}
	windowStart := reconciliationWindowStart(now, location, 7)
	switch mode {
	case reconcileModeDaily:
		addRanges(imported, "", windowStart, "")
		addRanges(collected, "", windowStart, "")
		addRanges(retries, "", "", "")
	case reconcileModeWeekly:
		addRanges(imported, windowStart, "", "")
		addRanges(retries, "", "", "")
	case reconcileModeManual, reconcileModeRebuild:
		addRanges(imported, "", "", "")
		addRanges(collected, "", "", "")
		addRanges(retries, "", "", "")
	default:
		return nil
	}
	result := make([]string, 0, len(allowed))
	for date := range allowed {
		result = append(result, date)
	}
	sort.Strings(result)
	return result
}

func dueReconciliationMode(checkpoint reconciliationCheckpoint, now time.Time) string {
	if checkpoint.Mode != "" {
		return checkpoint.Mode
	}
	if dueAt(checkpoint.NextDailyAt, now) {
		return reconcileModeDaily
	}
	if dueAt(checkpoint.NextWeeklyAt, now) {
		return reconcileModeWeekly
	}
	return ""
}

func dueAt(value string, now time.Time) bool {
	if value == "" {
		return false
	}
	due, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && !due.After(now)
}

func advanceReconciliationSchedule(checkpoint *reconciliationCheckpoint, mode string, now time.Time) {
	switch mode {
	case reconcileModeDaily:
		checkpoint.NextDailyAt = now.Add(reconcileDailyInterval).UTC().Format(time.RFC3339Nano)
	case reconcileModeWeekly:
		checkpoint.NextWeeklyAt = now.Add(reconcileWeeklyInterval).UTC().Format(time.RFC3339Nano)
	}
}

func (p *plugin) loadReconciliationCheckpoint(ctx context.Context, workspaceID string) (reconciliationCheckpoint, bool, error) {
	host := p.Host()
	if host == nil || workspaceID == "" {
		return reconciliationCheckpoint{}, false, errors.New("workspace reconciliation scope is unavailable")
	}
	value, found, err := host.GetState(ctx, "workspace", workspaceID, reconcileStateKey)
	if err != nil || !found {
		return reconciliationCheckpoint{Version: reconcileSchemaVersion, WorkspaceID: workspaceID}, found, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return reconciliationCheckpoint{}, false, err
	}
	var checkpoint reconciliationCheckpoint
	if err := json.Unmarshal(encoded, &checkpoint); err != nil {
		return reconciliationCheckpoint{}, false, errors.New("invalid usage reconciliation checkpoint")
	}
	if checkpoint.Version != reconcileSchemaVersion || (checkpoint.WorkspaceID != "" && checkpoint.WorkspaceID != workspaceID) {
		return reconciliationCheckpoint{}, false, errors.New("unsupported usage reconciliation checkpoint")
	}
	checkpoint.WorkspaceID = workspaceID
	return checkpoint, true, nil
}

// Bound lock storage even when workspaces are deleted. Only Host state
// operations run under these locks, never target discovery or source reads.
func (p *plugin) reconciliationLock(workspace string) *sync.Mutex {
	return &p.reconcileStateMu[crc32.ChecksumIEEE([]byte(workspace))%uint32(len(p.reconcileStateMu))]
}

func (p *plugin) saveReconciliationCheckpoint(ctx context.Context, checkpoint reconciliationCheckpoint) error {
	if checkpoint.WorkspaceID == "" {
		return errors.New("workspace reconciliation scope is unavailable")
	}
	mu := p.reconciliationLock(checkpoint.WorkspaceID)
	mu.Lock()
	defer mu.Unlock()
	latest, _, err := p.loadReconciliationCheckpoint(ctx, checkpoint.WorkspaceID)
	if err != nil {
		return err
	}
	if latest.CollectionRevision > checkpoint.CollectionRevision {
		checkpoint.mergeConcurrentCollection(latest)
	}
	return p.storeReconciliationCheckpoint(ctx, checkpoint)
}

// A worker can hold a snapshot across many pages. Preserve only bindings
// touched by collection since that snapshot so intentional removals stick.
func (c *reconciliationCheckpoint) mergeConcurrentCollection(latest reconciliationCheckpoint) {
	c.LastCollectedAt = latest.LastCollectedAt
	if c.NextDailyAt == "" {
		c.NextDailyAt = latest.NextDailyAt
	}
	if c.NextWeeklyAt == "" {
		c.NextWeeklyAt = latest.NextWeeklyAt
	}
	c.Bindings = slices.Clone(c.Bindings)
	for _, src := range latest.Bindings {
		if src.CollectionRevision <= c.CollectionRevision {
			continue
		}
		count := len(c.Bindings)
		dst := reconciliationBinding(c, src.BindingHash)
		if len(c.Bindings) > count {
			*dst = src
			continue
		}
		dst.CollectionRevision = src.CollectionRevision
		dst.CollectedRanges = src.CollectedRanges
		dst.CollectionFingerprint = src.CollectionFingerprint
		dst.RetryRanges = mergeImportIntervals(append(slices.Clone(dst.RetryRanges), src.RetryRanges...))
	}
	c.CollectionRevision = latest.CollectionRevision
}

func (p *plugin) storeReconciliationCheckpoint(ctx context.Context, checkpoint reconciliationCheckpoint) error {
	checkpoint.Version = reconcileSchemaVersion
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return err
	}
	return p.Host().SetState(ctx, "workspace", checkpoint.WorkspaceID, reconcileStateKey, value)
}

func (p *plugin) rememberReconcileWorkspace(ctx context.Context, workspaceID string) error {
	if workspaceID == "" {
		return nil
	}
	return p.updateReconcileWorkspace(ctx, workspaceID, true)
}

func (p *plugin) updateReconcileWorkspace(ctx context.Context, workspaceID string, add bool) error {
	p.reconcileIndexMu.Lock()
	defer p.reconcileIndexMu.Unlock()
	ids, err := p.reconciliationWorkspaces(ctx)
	if err != nil {
		return err
	}
	i := slices.Index(ids, workspaceID)
	if add == (i >= 0) {
		return nil
	}
	if add {
		ids = append(ids, workspaceID)
	} else {
		ids = slices.Delete(ids, i, i+1)
	}
	index := reconciliationWorkspaceIndex{Workspaces: ids}
	sort.Strings(index.Workspaces)
	encoded, err := json.Marshal(index)
	if err != nil {
		return err
	}
	var indexValue map[string]any
	if err := json.Unmarshal(encoded, &indexValue); err != nil {
		return err
	}
	return p.Host().SetState(ctx, "plugin", reconcileWorkspaceIndex, reconcileWorkspaceKey, indexValue)
}

func (p *plugin) reconciliationWorkspaces(ctx context.Context) ([]string, error) {
	host := p.Host()
	if host == nil {
		return nil, errors.New("host unavailable")
	}
	value, found, err := host.GetState(ctx, "plugin", reconcileWorkspaceIndex, reconcileWorkspaceKey)
	if err != nil || !found {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var index reconciliationWorkspaceIndex
	if err := json.Unmarshal(encoded, &index); err != nil {
		return nil, errors.New("invalid reconciliation workspace index")
	}
	return index.Workspaces, nil
}

func reconciliationBindingHash(target pluginsdk.UsageCollectionTargetV1) string {
	if target.SubjectBinding == "" {
		return ""
	}
	return stableUsageID("usage-import-binding-v1", target.SubjectBinding)
}

func reconciliationBinding(checkpoint *reconciliationCheckpoint, hash string) *reconciliationBindingState {
	for index := range checkpoint.Bindings {
		if checkpoint.Bindings[index].BindingHash == hash {
			return &checkpoint.Bindings[index]
		}
	}
	checkpoint.Bindings = append(checkpoint.Bindings, reconciliationBindingState{BindingHash: hash})
	return &checkpoint.Bindings[len(checkpoint.Bindings)-1]
}

func (p *plugin) recordCollectedUsageDate(ctx context.Context, workspaceID string, target pluginsdk.UsageCollectionTargetV1, date, fingerprint string) error {
	return p.recordCollectionResult(ctx, workspaceID, target, date, fingerprint, true)
}

func (p *plugin) recordCollectionResult(ctx context.Context, workspaceID string, target pluginsdk.UsageCollectionTargetV1, date, fingerprint string, confirmed bool) error {
	if !eligibleUsageSource(target) || date == "" {
		return nil
	}
	if workspaceID == "" {
		return nil
	}
	mu := p.reconciliationLock(workspaceID)
	mu.Lock()
	defer mu.Unlock()
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return err
	}
	now := p.now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	bound := reconciliationBinding(&checkpoint, reconciliationBindingHash(target))
	bound.ExternalSessionIDHash = usageSourceIdentityHash(stringValue(target.ExternalSessionID))
	bound.SourceTimezone = sourceTimezone()
	bound.ParserVersion = reconcileParserVersion
	bound.PricingVersion = pinnedTokscale
	checkpoint.CollectionRevision++
	bound.CollectionRevision = checkpoint.CollectionRevision
	day := historicalImportInterval{Start: date, End: date}
	if confirmed {
		bound.CollectedRanges = mergeImportIntervals(append(bound.CollectedRanges, day))
		bound.RetryRanges = removeReconciliationDate(bound.RetryRanges, date)
		checkpoint.LastCollectedAt = nowText
	} else {
		bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, day))
	}
	if fingerprint != "" {
		if strings.HasPrefix(fingerprint, "sha256:") {
			bound.CollectionFingerprint = fingerprint
		} else {
			bound.CollectionFingerprint = stableUsageID("codex-file-metadata-v1", fingerprint)
		}
	}

	if checkpoint.NextDailyAt == "" {
		checkpoint.NextDailyAt = now.Add(reconcileDailyInterval).Format(time.RFC3339Nano)
	}
	if checkpoint.NextWeeklyAt == "" {
		checkpoint.NextWeeklyAt = now.Add(reconcileWeeklyInterval).Format(time.RFC3339Nano)
	}
	if bound.NextDailyAt == "" {
		bound.NextDailyAt = checkpoint.NextDailyAt
	}
	if bound.NextWeeklyAt == "" {
		bound.NextWeeklyAt = checkpoint.NextWeeklyAt
	}
	if err := p.storeReconciliationCheckpoint(ctx, checkpoint); err != nil {
		return err
	}
	return p.rememberReconcileWorkspace(ctx, workspaceID)
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func reconciliationRanges(checkpoint reconciliationCheckpoint) []historicalImportInterval {
	var ranges []historicalImportInterval
	for _, binding := range checkpoint.Bindings {
		ranges = append(ranges, binding.CollectedRanges...)
	}
	return mergeImportIntervals(ranges)
}

func reconciliationRetries(checkpoint reconciliationCheckpoint) []historicalImportInterval {
	var ranges []historicalImportInterval
	for _, binding := range checkpoint.Bindings {
		ranges = append(ranges, binding.RetryRanges...)
	}
	return mergeImportIntervals(ranges)
}

func reconciliationCoverage(state historicalImportState) ([]historicalImportInterval, []historicalImportInterval) {
	var imported, gaps []historicalImportInterval
	for _, target := range state.TargetCoverage {
		imported = append(imported, target.AcceptedRanges...)
		gaps = append(gaps, target.Gaps...)
	}
	return mergeImportIntervals(imported), mergeImportIntervals(gaps)
}

func reconciliationStatus(checkpoint reconciliationCheckpoint) reconciliationStatusView {
	view := reconciliationStatusView{
		Status: checkpoint.Status, LastAttemptAt: checkpoint.LastAttemptAt,
		LastSuccessAt: checkpoint.LastSuccessAt, LastCollectedAt: checkpoint.LastCollectedAt,
		NextDailyAt: checkpoint.NextDailyAt, NextWeeklyAt: checkpoint.NextWeeklyAt,
		RetryRanges: reconciliationRetries(checkpoint),
	}
	if view.Status == "" {
		view.Status = reconcileStatusIdle
	}
	if checkpoint.Status == reconcileStatusFailed && checkpoint.LastError != "" {
		view.LastError = reconciliationFailureMessage
	}
	return view
}

func (p *plugin) reconciliationStatusForWorkspace(ctx context.Context, workspaceID string, imported historicalImportState) (reconciliationStatusView, []historicalImportInterval, []historicalImportInterval, []historicalImportInterval, error) {
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return reconciliationStatusView{}, nil, nil, nil, err
	}
	importedRanges, importGaps := reconciliationCoverage(imported)
	collectedRanges := reconciliationRanges(checkpoint)
	seedReconciliationSchedule(&checkpoint, importedRanges, collectedRanges, p.now().UTC())
	allGaps := append(importGaps, reconciliationRetries(checkpoint)...)
	return reconciliationStatus(checkpoint), importedRanges, collectedRanges, mergeImportIntervals(allGaps), nil
}

func seedReconciliationSchedule(
	checkpoint *reconciliationCheckpoint,
	imported, collected []historicalImportInterval,
	now time.Time,
) bool {
	if checkpoint == nil || (len(imported) == 0 && len(collected) == 0) {
		return false
	}
	changed := false
	if checkpoint.NextDailyAt == "" {
		checkpoint.NextDailyAt = now.Add(reconcileDailyInterval).Format(time.RFC3339Nano)
		changed = true
	}
	if checkpoint.NextWeeklyAt == "" {
		checkpoint.NextWeeklyAt = now.Add(reconcileWeeklyInterval).Format(time.RFC3339Nano)
		changed = true
	}
	return changed
}

func (p *plugin) ensureReconciliationSchedule(
	ctx context.Context,
	workspaceID string,
	imported historicalImportState,
) (reconciliationCheckpoint, error) {
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return reconciliationCheckpoint{}, err
	}
	importedRanges, _ := reconciliationCoverage(imported)
	collectedRanges := reconciliationRanges(checkpoint)
	if seedReconciliationSchedule(&checkpoint, importedRanges, collectedRanges, p.now().UTC()) {
		if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
			return reconciliationCheckpoint{}, err
		}
	}
	return checkpoint, nil
}

func (p *plugin) handleUsageReconciliationAction(ctx context.Context, req *pluginsdk.PluginActionRequest) (*pluginsdk.PluginActionResponse, error) {
	ctx, cancel := p.canonicalReadContext(ctx)
	defer cancel()
	workspaceID := req.Context.WorkspaceID
	if workspaceID == "" || req.Context.TaskID != "" || req.Context.SessionID != "" || req.Context.RepositoryID != "" {
		return importJSONResponse(400, map[string]string{"error": "workspace context is required"})
	}
	enabled, known := p.collectionSetting(ctx)
	if !known {
		return importJSONResponse(503, map[string]string{"error": "collection setting is unavailable"})
	}
	if !enabled {
		return importJSONResponse(409, map[string]string{"error": "collection is disabled"})
	}
	state, found, err := p.authorizedHistoricalImportState(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if !found {
		state = historicalImportState{WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion, Status: importStatusNotStarted}
	}
	mode := reconcileModeManual
	if req.ActionKey == actionKeyReconcileRebuild {
		mode = reconcileModeRebuild
	}
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	importedRanges, _ := reconciliationCoverage(state)
	if len(importedRanges) == 0 && len(reconciliationRanges(checkpoint)) == 0 {
		return importJSONResponse(409, map[string]string{"error": "there is no collected or imported coverage to reconcile"})
	}
	if checkpoint.Status == reconcileStatusQueued || checkpoint.Status == reconcileStatusRunning {
		return p.importStateResponse(ctx, 202, state)
	}
	oldSnapshotID, oldSnapshotUpperBound := checkpoint.SnapshotID, checkpoint.SnapshotUpperBound
	checkpoint.Mode = mode
	checkpoint.Status = reconcileStatusQueued
	checkpoint.Cursor = ""
	checkpoint.SnapshotID = ""
	checkpoint.SnapshotUpperBound = 0
	checkpoint.LastError = ""
	checkpoint.LastAttemptAt = p.now().UTC().Format(time.RFC3339Nano)
	if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
		return nil, err
	}
	if oldSnapshotID != "" {
		_ = p.releaseUsageSnapshot(ctx, workspaceID, oldSnapshotID, oldSnapshotUpperBound, usageSnapshotRoleReconciliation)
	}
	if err := p.rememberReconcileWorkspace(ctx, workspaceID); err != nil {
		return nil, err
	}
	p.startReconciliationWorker(workspaceID)
	return p.importStateResponse(ctx, 202, state)
}

func (p *plugin) startReconciliationWorker(workspaceID string) {
	if workspaceID == "" {
		return
	}
	p.reconcileMu.Lock()
	if p.reconcileClosed {
		p.reconcileMu.Unlock()
		return
	}
	if p.reconcileWorkers == nil {
		p.reconcileWorkers = make(map[string]context.CancelFunc)
	}
	if _, exists := p.reconcileWorkers[workspaceID]; exists {
		p.reconcileMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.reconcileWorkers[workspaceID] = cancel
	p.reconcileMu.Unlock()
	go func() {
		defer func() {
			p.reconcileMu.Lock()
			delete(p.reconcileWorkers, workspaceID)
			p.reconcileMu.Unlock()
		}()
		p.runUsageReconciliation(ctx, workspaceID)
	}()
}

func (p *plugin) resumeUsageReconciliations() {
	ctx, cancel := context.WithTimeout(context.Background(), p.hostRead)
	defer cancel()
	if !p.collectionEnabled(ctx) {
		return
	}
	workspaces, err := p.reconciliationWorkspaces(ctx)
	if err != nil {
		return
	}
	for _, workspaceID := range workspaces {
		var imported historicalImportState
		if state, found, importErr := p.loadHistoricalImportState(ctx, workspaceID); importErr == nil && found {
			imported = state
		}
		checkpoint, loadErr := p.ensureReconciliationSchedule(ctx, workspaceID, imported)
		if loadErr == nil && (checkpoint.Mode != "" || dueReconciliationMode(checkpoint, p.now().UTC()) != "") {
			p.scheduleReconciliation(ctx, workspaceID, checkpoint)
		}
	}
}

func (p *plugin) scheduleDueReconciliations(ctx context.Context) bool {
	if !p.collectionEnabled(ctx) {
		return false
	}
	workspaces, err := p.reconciliationWorkspaces(ctx)
	if err != nil {
		return true
	}
	for _, workspaceID := range workspaces {
		checkpoint, _, loadErr := p.loadReconciliationCheckpoint(ctx, workspaceID)
		if loadErr != nil {
			continue
		}
		if checkpoint.Mode == "" && dueReconciliationMode(checkpoint, p.now().UTC()) == "" {
			continue
		}
		p.scheduleReconciliation(ctx, workspaceID, checkpoint)
	}
	return true
}

func (p *plugin) scheduleReconciliation(ctx context.Context, workspaceID string, checkpoint reconciliationCheckpoint) {
	if checkpoint.Mode == "" {
		mode := dueReconciliationMode(checkpoint, p.now().UTC())
		if mode == "" {
			return
		}
		checkpoint.Mode = mode
		checkpoint.Status = reconcileStatusQueued
		checkpoint.LastAttemptAt = p.now().UTC().Format(time.RFC3339Nano)
		if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
			return
		}
	}
	p.startReconciliationWorker(workspaceID)
}

func (p *plugin) runUsageReconciliation(ctx context.Context, workspaceID string) {
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		logReconciliationFailure("checkpoint_load", err)
		return
	}
	if checkpoint.Mode == "" {
		return
	}
	if err := p.retainWorkspaceUsageSnapshots(ctx, workspaceID); err != nil {
		logReconciliationFailure("snapshot_retention", err)
		p.finishReconciliationFailure(ctx, &checkpoint)
		return
	}
	checkpoint.Status = reconcileStatusRunning
	checkpoint.LastAttemptAt = p.now().UTC().Format(time.RFC3339Nano)
	if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
		logReconciliationFailure("checkpoint_start", err)
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		enabled, known := p.collectionSetting(ctx)
		if !known {
			if !p.waitImportBudget(ctx, 0) {
				return
			}
			continue
		}
		if !enabled {
			checkpoint.Status = reconcileStatusDisabled
			_ = p.saveReconciliationCheckpoint(ctx, checkpoint)
			return
		}
		done, err := p.reconcileWorkspaceBatch(ctx, &checkpoint)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errUsageTargetsPreparing) {
				if !p.waitTargetPreparation(ctx) {
					return
				}
				continue
			}
			if reconciliationWorkspaceUnavailable(err) {
				if deleteErr := p.Host().DeleteState(ctx, "workspace", workspaceID, reconcileStateKey); deleteErr != nil {
					logReconciliationFailure("workspace_checkpoint_delete", deleteErr)
				} else if checkpoint.SnapshotID != "" {
					if releaseErr := p.releaseUsageSnapshot(ctx, workspaceID, checkpoint.SnapshotID, checkpoint.SnapshotUpperBound, usageSnapshotRoleReconciliation); releaseErr != nil {
						logReconciliationFailure("snapshot_release", releaseErr)
					}
				}
				return
			}
			logReconciliationFailure("target_batch", err)
			p.finishReconciliationFailure(ctx, &checkpoint)
			return
		}
		if done {
			reader, err := usageHistory(p.Host())
			if err != nil {
				logReconciliationFailure("ownership_reader", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			expected := usageOwnershipTargetSnapshot{SnapshotID: checkpoint.SnapshotID, SnapshotUpperBound: checkpoint.SnapshotUpperBound}
			snapshot, err := p.readOwnershipTargetSnapshotAt(ctx, reader, workspaceID, expected)
			if err != nil {
				logReconciliationFailure("ownership_snapshot_validate", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			mode := checkpoint.Mode
			imported, _, importErr := p.authorizedHistoricalImportState(ctx, workspaceID)
			if importErr != nil {
				logReconciliationFailure("import_snapshot_authorize", importErr)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			admittedBindings := reconciliationAdmissionBindings(&checkpoint, snapshot.Targets, imported, mode, p.now())
			stream, err := p.collectOwnershipUsageOnSnapshotPending(ctx, workspaceID, &snapshot, nil, admittedBindings, usageCoverage{}, nil,
				mode == reconcileModeRebuild, reportPriorityReconcile, reconcileReadBudget)
			if err != nil {
				logReconciliationFailure("ownership_collect", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			if err := p.applyReconciliationOwnershipResults(ctx, &checkpoint, snapshot.Targets, admittedBindings, stream); err != nil {
				logReconciliationFailure("ownership_apply", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
				logReconciliationFailure("checkpoint_publish", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			if err := p.completePendingOwnershipSeal(ctx, workspaceID, stream); err != nil {
				logReconciliationFailure("pending_seal_cleanup", err)
				p.finishReconciliationFailure(ctx, &checkpoint)
				return
			}
			p.finishReconciliationSuccess(ctx, &checkpoint)
			return
		}
		if err := p.saveReconciliationCheckpoint(ctx, checkpoint); err != nil {
			logReconciliationFailure("checkpoint_page", err)
			p.finishReconciliationFailure(ctx, &checkpoint)
			return
		}
	}
}

func logReconciliationFailure(stage string, err error) {
	if err != nil {
		log.Printf("session-cost reconciliation failure stage=%s grpc=%s class=%s", stage, status.Code(err), reconciliationFailureClass(err))
	}
}

func reconciliationFailureClass(err error) string {
	switch {
	case errors.Is(err, errUsageTargetsPreparing):
		return "target_preparing"
	case errors.Is(err, errUsageHistoryUnsupported):
		return "usage_history_unsupported"
	case errors.Is(err, errUsageScopeChanged):
		return "usage_scope_changed"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	switch status.Convert(err).Message() {
	case "Host returned membership during usage target preparation":
		return "target_preparation_membership"
	case "Host changed the usage target snapshot":
		return "target_snapshot_changed"
	case "Host returned a non-advancing usage target cursor":
		return "target_cursor_not_advancing"
	case "Host exceeded usage target page limit":
		return "target_page_limit_exceeded"
	case "Host returned an empty usage binding":
		return "target_binding_empty"
	case "the Host returned a malformed ownership source handle":
		return "ownership_handle_malformed"
	case "the Host returned malformed prior ownership metadata":
		return "ownership_prior_metadata_malformed"
	case "the Host returned target data for snapshot-only validation":
		return "snapshot_validation_reply_malformed"
	case "the Host returned invalid snapshot preparation state":
		return "snapshot_preparation_reply_malformed"
	case "the Host did not acknowledge snapshot retention":
		return "snapshot_retention_ack_missing"
	case "the Host returned target data for snapshot retention":
		return "snapshot_retention_reply_malformed"
	case "the Host does not acknowledge current target lookup":
		return "current_target_ack_missing"
	case "the Host returned enumeration state for a current target lookup":
		return "current_target_reply_malformed"
	default:
		return "unclassified"
	}
}

func (p *plugin) finishReconciliationFailure(ctx context.Context, checkpoint *reconciliationCheckpoint) {
	if ctx.Err() != nil {
		return
	}
	now := p.now().UTC()
	oldSnapshotID, oldSnapshotUpperBound := checkpoint.SnapshotID, checkpoint.SnapshotUpperBound
	checkpoint.Status = reconcileStatusFailed
	checkpoint.LastError = reconciliationFailureMessage
	checkpoint.Mode = ""
	checkpoint.SnapshotID = ""
	checkpoint.SnapshotUpperBound = 0
	checkpoint.Cursor = ""
	checkpoint.SeenBindings = nil
	if checkpoint.NextDailyAt == "" || dueAt(checkpoint.NextDailyAt, now) {
		checkpoint.NextDailyAt = now.Add(reconcileRetryInterval).Format(time.RFC3339Nano)
	}
	if saveErr := p.saveReconciliationCheckpoint(ctx, *checkpoint); saveErr != nil {
		logReconciliationFailure("checkpoint_failure", saveErr)
		return
	}
	if oldSnapshotID != "" {
		if err := p.releaseUsageSnapshot(ctx, checkpoint.WorkspaceID, oldSnapshotID, oldSnapshotUpperBound, usageSnapshotRoleReconciliation); err != nil {
			logReconciliationFailure("snapshot_release", err)
		}
	}
}

func (p *plugin) finishReconciliationSuccess(ctx context.Context, checkpoint *reconciliationCheckpoint) {
	if ctx.Err() != nil {
		return
	}
	now := p.now().UTC()
	mode := checkpoint.Mode
	oldSnapshotID, oldSnapshotUpperBound := checkpoint.SnapshotID, checkpoint.SnapshotUpperBound
	remainingRetries := reconciliationRetries(*checkpoint)
	checkpoint.Status = reconcileStatusCompleted
	checkpoint.Mode = ""
	if len(remainingRetries) == 0 {
		checkpoint.LastError = ""
		checkpoint.LastSuccessAt = now.Format(time.RFC3339Nano)
	} else {
		checkpoint.Status = reconcileStatusFailed
		checkpoint.LastError = reconciliationFailureMessage
	}
	checkpoint.SnapshotID = ""
	checkpoint.SnapshotUpperBound = 0
	checkpoint.Cursor = ""
	checkpoint.SeenBindings = nil
	advanceReconciliationSchedule(checkpoint, mode, now)
	if len(remainingRetries) > 0 {
		checkpoint.NextDailyAt = now.Add(reconcileRetryInterval).Format(time.RFC3339Nano)
	}
	if err := p.saveReconciliationCheckpoint(ctx, *checkpoint); err != nil {
		logReconciliationFailure("checkpoint_finish", err)
		return
	}
	if oldSnapshotID != "" {
		if err := p.releaseUsageSnapshot(ctx, checkpoint.WorkspaceID, oldSnapshotID, oldSnapshotUpperBound, usageSnapshotRoleReconciliation); err != nil {
			logReconciliationFailure("snapshot_release", err)
		}
	}
}

func (p *plugin) reconcileWorkspaceBatch(ctx context.Context, checkpoint *reconciliationCheckpoint) (bool, error) {
	reader, err := usageHistory(p.Host())
	if err != nil {
		logReconciliationFailure("target_reader", err)
		return false, err
	}
	var page pluginsdk.UsageCollectionTargetPageV1
	if checkpoint.SnapshotID == "" {
		page, err = p.readUsageTargetPage(ctx, reader, pluginsdk.UsageCollectionTargetQueryV1{
			WorkspaceID: checkpoint.WorkspaceID, Limit: reconcilePageSize, SnapshotRetentionRole: usageSnapshotRoleReconciliation,
		}, 0)
		if err != nil {
			if !errors.Is(err, errUsageTargetsPreparing) {
				logReconciliationFailure("snapshot_open", err)
			}
			return false, err
		}
		checkpoint.SnapshotID = page.SnapshotID
		checkpoint.SnapshotUpperBound = page.SnapshotUpperBound
		checkpoint.Cursor = ""
		checkpoint.SeenBindings = nil
	} else {
		query := pluginsdk.UsageCollectionTargetQueryV1{
			WorkspaceID: checkpoint.WorkspaceID, Limit: reconcilePageSize,
			SnapshotID: checkpoint.SnapshotID, Cursor: checkpoint.Cursor,
		}
		page, err = p.readUsageTargetPage(ctx, reader, query, checkpoint.SnapshotUpperBound)
		if err != nil {
			logReconciliationFailure("target_page", err)
			return false, err
		}
	}
	for _, target := range page.Targets {
		if !eligibleUsageSource(target) || target.SessionID == nil || *target.SessionID == "" ||
			target.ExternalSessionID == nil || *target.ExternalSessionID == "" || target.SubjectBinding == "" {
			continue
		}
		bindingHash := reconciliationBindingHash(target)
		checkpoint.SeenBindings = appendUnique(checkpoint.SeenBindings, bindingHash)
		bound := reconciliationBinding(checkpoint, bindingHash)
		bound.ExternalSessionIDHash = usageSourceIdentityHash(*target.ExternalSessionID)
		bound.SourceTimezone = sourceTimezone()
		bound.ParserVersion = reconcileParserVersion
		bound.PricingVersion = pinnedTokscale
	}
	done, err := advanceReconciliationCursor(checkpoint, page)
	if err != nil {
		logReconciliationFailure("target_page_advance", err)
	}
	return done, err
}

func (p *plugin) applyReconciliationOwnershipResults(
	ctx context.Context,
	checkpoint *reconciliationCheckpoint,
	targets []pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	stream sourceOwnershipStreamResult,
) error {
	imported, _, err := p.authorizedHistoricalImportState(ctx, checkpoint.WorkspaceID)
	if err != nil {
		return err
	}
	importedByBinding := make(map[string]importTargetCoverage, len(imported.TargetCoverage))
	for _, coverage := range imported.TargetCoverage {
		importedByBinding[coverage.BindingHash] = coverage
	}
	now := p.now().UTC()
	for _, target := range targets {
		if target.SubjectBinding != "" && target.PriorOwnershipSource != nil && !eligibleUsageSource(target) {
			continue
		}
		if !eligibleUsageSource(target) || target.SessionID == nil || target.ExternalSessionID == nil || target.SubjectBinding == "" {
			continue
		}
		if _, admitted := admittedBindings[target.SubjectBinding]; !admitted {
			continue
		}
		bindingHash := reconciliationBindingHash(target)
		result, found := stream.Targets[sourceOwnershipTargetKey(target)]
		if !found {
			return errors.New("usage ownership result omitted a reconciliation target")
		}
		bound := reconciliationBinding(checkpoint, bindingHash)
		switch result.Status {
		case sourceTargetReady:
			fingerprint := reconciliationFingerprintHash(result.Fingerprint)
			p.rememberReconciliationFingerprint(checkpoint, bindingHash, checkpoint.Mode, fingerprint)
			if fingerprint != "" {
				bound.CollectionFingerprint = fingerprint
			}
			bound.RetryRanges = nil
			bound.RetryAttempts = 0
			p.acknowledgeReconciliationCheck(checkpoint, bindingHash, checkpoint.Mode, now, nil)
		case sourceTargetMissing:
			if target.PriorOwnershipSource == nil {
				p.removeReconciliationBinding(checkpoint, bindingHash)
				continue
			}
			bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, importedByBinding[bindingHash].AcceptedRanges...))
			bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, bound.CollectedRanges...))
		case sourceTargetReadFailed, sourceTargetUnsupported:
			if target.PriorOwnershipSource == nil {
				return errUsageHistoryUnsupported
			}
			bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, importedByBinding[bindingHash].AcceptedRanges...))
			bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, bound.CollectedRanges...))
		default:
			return errors.New("source reader returned an invalid reconciliation target status")
		}
	}
	return nil
}

func reconciliationAdmissionBindings(
	checkpoint *reconciliationCheckpoint,
	targets []pluginsdk.UsageCollectionTargetV1,
	imported historicalImportState,
	mode string,
	now time.Time,
) map[string]struct{} {
	importedByBinding := make(map[string]importTargetCoverage, len(imported.TargetCoverage))
	for _, coverage := range imported.TargetCoverage {
		importedByBinding[coverage.BindingHash] = coverage
	}
	checkpointByBinding := make(map[string]reconciliationBindingState, len(checkpoint.Bindings))
	for _, binding := range checkpoint.Bindings {
		checkpointByBinding[binding.BindingHash] = binding
	}
	location := time.UTC
	if zone := sourceTimezone(); zone != "" {
		if parsed, err := time.LoadLocation(zone); err == nil {
			location = parsed
		}
	}
	admitted := make(map[string]struct{})
	for _, target := range targets {
		if !eligibleUsageSource(target) || target.SubjectBinding == "" || target.SessionID == nil || target.ExternalSessionID == nil || *target.ExternalSessionID == "" {
			continue
		}
		bindingHash := reconciliationBindingHash(target)
		importCoverage := importedByBinding[bindingHash]
		checkpointCoverage := checkpointByBinding[bindingHash]
		dates := reconciliationDates(mode, importCoverage.AcceptedRanges, checkpointCoverage.CollectedRanges, checkpointCoverage.RetryRanges, now, location)
		lifetimeOnly := (mode == reconcileModeManual || mode == reconcileModeRebuild) && importCoverage.LifetimeAccepted
		if len(dates) != 0 || lifetimeOnly {
			admitted[target.SubjectBinding] = struct{}{}
		}
	}
	return admitted
}

type reconcileTargetPlan struct {
	target       pluginsdk.UsageCollectionTargetV1
	bindingHash  string
	dates        []string
	fingerprints []string
	fingerprint  string
}

func reconciliationFingerprints(mode string, binding *reconciliationBindingState, coverage importTargetCoverage) []string {
	var candidates []string
	add := func(value string) {
		if value == "" {
			return
		}
		for _, current := range candidates {
			if current == value {
				return
			}
		}
		candidates = append(candidates, value)
	}
	switch mode {
	case reconcileModeDaily:
		if binding.RecentFingerprint != "" {
			add(binding.RecentFingerprint)
		} else if coverage.SourceFingerprint != "" {
			add(coverage.SourceFingerprint)
		} else if len(coverage.AcceptedRanges) == 0 {
			add(binding.CollectionFingerprint)
		}
	case reconcileModeWeekly:
		if binding.SourceFingerprint != "" {
			add(binding.SourceFingerprint)
		} else {
			add(coverage.SourceFingerprint)
		}
	case reconcileModeManual:
		if binding.ManualFingerprint != "" {
			add(binding.ManualFingerprint)
		} else {
			add(binding.RecentFingerprint)
			add(binding.SourceFingerprint)
			if len(candidates) == 0 {
				add(coverage.SourceFingerprint)
			}
		}
	}
	return candidates
}

func reconciliationFingerprintsMatch(candidates []string, fingerprint string) bool {
	if fingerprint == "" || len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		if candidate != fingerprint {
			return false
		}
	}
	return true
}

func reconciliationFingerprintHash(fingerprint string) string {
	if fingerprint == "" {
		return ""
	}
	if strings.HasPrefix(fingerprint, "sha256:") {
		return fingerprint
	}
	return stableUsageID("codex-file-metadata-v1", fingerprint)
}

func (p *plugin) rememberReconciliationFingerprint(checkpoint *reconciliationCheckpoint, bindingHash, mode, fingerprint string) {
	if fingerprint == "" {
		return
	}
	binding := reconciliationBinding(checkpoint, bindingHash)
	switch mode {
	case reconcileModeDaily:
		binding.RecentFingerprint = fingerprint
	case reconcileModeWeekly:
		binding.SourceFingerprint = fingerprint
	case reconcileModeManual, reconcileModeRebuild:
		binding.RecentFingerprint = fingerprint
		binding.SourceFingerprint = fingerprint
		binding.ManualFingerprint = fingerprint
	}
}

func appendUnique(values []string, value string) []string {
	for _, current := range values {
		if current == value {
			return values
		}
	}
	return append(values, value)
}

func reconciliationTargetUnavailable(err error) bool {
	if usageSourceIneligible(err) {
		return true
	}
	switch status.Code(err) {
	case codes.NotFound, codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

func reconciliationWorkspaceUnavailable(err error) bool {
	switch status.Code(err) {
	case codes.NotFound, codes.PermissionDenied, codes.Unauthenticated:
		return true
	default:
		return false
	}
}

func hasReconciliationRetry(retries []historicalImportInterval, dates []string) bool {
	for _, date := range dates {
		if importDayCovered(retries, date) {
			return true
		}
	}
	return false
}

func advanceReconciliationCursor(checkpoint *reconciliationCheckpoint, page pluginsdk.UsageCollectionTargetPageV1) (bool, error) {
	if page.HasMore {
		checkpoint.Cursor = page.NextCursor
		return false, nil
	}
	seen := make(map[string]bool, len(checkpoint.SeenBindings))
	for _, hash := range checkpoint.SeenBindings {
		seen[hash] = true
	}
	bindings := checkpoint.Bindings[:0]
	for _, bound := range checkpoint.Bindings {
		if seen[bound.BindingHash] {
			bindings = append(bindings, bound)
		}
	}
	checkpoint.Bindings = bindings
	return true, nil
}

func (p *plugin) addReconciliationRetry(checkpoint *reconciliationCheckpoint, bindingHash string, dates []string) {
	bound := reconciliationBinding(checkpoint, bindingHash)
	for _, date := range dates {
		bound.RetryRanges = mergeImportIntervals(append(bound.RetryRanges, historicalImportInterval{Start: date, End: date}))
	}
	bound.RetryAttempts++
	now := p.now().UTC()
	checkpoint.NextDailyAt = now.Add(reconcileRetryInterval).Format(time.RFC3339Nano)
	bound.NextDailyAt = checkpoint.NextDailyAt
}

func (p *plugin) acknowledgeReconciliationCheck(checkpoint *reconciliationCheckpoint, bindingHash, mode string, now time.Time, dates []string) {
	bound := reconciliationBinding(checkpoint, bindingHash)
	if mode == reconcileModeDaily || mode == reconcileModeWeekly || mode == reconcileModeManual || mode == reconcileModeRebuild {
		for _, date := range dates {
			bound.RetryRanges = removeReconciliationDate(bound.RetryRanges, date)
		}
	}
	if mode == reconcileModeDaily {
		bound.LastDailySuccessAt = now.Format(time.RFC3339Nano)
		bound.NextDailyAt = now.Add(reconcileDailyInterval).Format(time.RFC3339Nano)
	}
	if mode == reconcileModeWeekly {
		bound.LastWeeklySuccessAt = now.Format(time.RFC3339Nano)
		bound.NextWeeklyAt = now.Add(reconcileWeeklyInterval).Format(time.RFC3339Nano)
	}
	if mode == reconcileModeManual || mode == reconcileModeRebuild {
		bound.LastManualSuccessAt = now.Format(time.RFC3339Nano)
	}
}

func removeReconciliationDate(ranges []historicalImportInterval, date string) []historicalImportInterval {
	var result []historicalImportInterval
	day, err := time.ParseInLocation("2006-01-02", date, sourceLocation())
	if err != nil {
		return ranges
	}
	previous := day.AddDate(0, 0, -1).Format("2006-01-02")
	next := day.AddDate(0, 0, 1).Format("2006-01-02")
	for _, interval := range ranges {
		switch {
		case date < interval.Start || date > interval.End:
			result = append(result, interval)
		case interval.Start == date && interval.End == date:
			continue
		case interval.Start == date:
			result = append(result, historicalImportInterval{Start: next, End: interval.End})
		case interval.End == date:
			result = append(result, historicalImportInterval{Start: interval.Start, End: previous})
		default:
			result = append(result, historicalImportInterval{Start: interval.Start, End: previous}, historicalImportInterval{Start: next, End: interval.End})
		}
	}
	return result
}

func (p *plugin) removeReconciliationBinding(checkpoint *reconciliationCheckpoint, hash string) {
	filtered := checkpoint.Bindings[:0]
	for _, bound := range checkpoint.Bindings {
		if bound.BindingHash != hash {
			filtered = append(filtered, bound)
		}
	}
	checkpoint.Bindings = filtered
}
