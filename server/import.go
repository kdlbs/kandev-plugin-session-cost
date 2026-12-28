package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

const importSourceReadBudget = 5 * time.Minute

const (
	importStateScope = "workspace"
	importStateKey   = "historical-import"
	importPageSize   = int32(50)

	importQueueScope = "plugin"
	importQueueID    = "historical-import"
	importQueueKey   = "import-queue"

	importSchemaVersion = 3

	importPhaseScanning  = "scanning"
	importPhaseDaily     = "daily"
	importPhaseCompleted = "completed"

	importStatusNotStarted  = "not_started"
	importStatusPreparing   = "preparing"
	importStatusQueued      = "queued"
	importStatusRunning     = "running"
	importStatusCompleted   = "completed"
	importStatusFailed      = "failed"
	importStatusCancelled   = "cancelled"
	importStatusDisabled    = "disabled"
	importStatusUnsupported = "unsupported"
	importStatusIncomplete  = "incomplete"

	importStateWriteAttempts = 2
	minImportReportPause     = 5 * time.Second
	maxImportReportPause     = 60 * time.Second
	maxImportDayAttempts     = 3
	minImportETADays         = 3
)

var historicalImportFailureMessage = "historical import failed; check collection compatibility and source availability"

var errImportIncompleteTarget = errors.New("Host returned an incomplete eligible usage target")

// historicalImportInterval is an inclusive source-date range. Merged intervals
// bound the daily step and keep the checkpoint free of usage amounts.
type historicalImportInterval struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type importTargetCoverage struct {
	BindingHash           string                     `json:"binding_hash"`
	ExternalSessionIDHash string                     `json:"external_session_id_hash,omitempty"`
	SourceFingerprint     string                     `json:"source_fingerprint,omitempty"`
	LifetimeAccepted      bool                       `json:"lifetime_accepted,omitempty"`
	LifetimeGap           bool                       `json:"lifetime_gap,omitempty"`
	AcceptedRanges        []historicalImportInterval `json:"accepted_ranges,omitempty"`
	Gaps                  []historicalImportInterval `json:"gaps,omitempty"`
}

// historicalImportState is the schema version 3 checkpoint. It holds run
// position and counts only, never usage amounts or transcript content.
type historicalImportState struct {
	Cursor                        *importCursor              `json:"source_cursor_v1,omitempty"`
	Progress                      importProgress             `json:"progress,omitempty"`
	CompletedSources              int                        `json:"completed_sources,omitempty"`
	RunID                         string                     `json:"run_id,omitempty"`
	SchemaVersion                 int                        `json:"schema_version"`
	WorkspaceID                   string                     `json:"workspace_id"`
	Status                        string                     `json:"status"`
	Phase                         string                     `json:"phase,omitempty"`
	SnapshotID                    string                     `json:"snapshot_id,omitempty"`
	SnapshotUpperBound            int64                      `json:"snapshot_upper_bound,string,omitempty"`
	ScanCursor                    string                     `json:"scan_cursor,omitempty"`
	Intervals                     []historicalImportInterval `json:"intervals,omitempty"`
	TargetCoverage                []importTargetCoverage     `json:"target_coverage,omitempty"`
	LifetimeAccepted              bool                       `json:"lifetime_accepted,omitempty"`
	SourceTimezone                string                     `json:"source_timezone,omitempty"`
	ReconstructLegacyObservations bool                       `json:"reconstruct_legacy_observations,omitempty"`
	LegacyReconstructionRequired  bool                       `json:"legacy_reconstruction_required,omitempty"`
	PendingOwnershipSeal          *pendingOwnershipSeal      `json:"pending_ownership_seal,omitempty"`
	NextDay                       string                     `json:"next_day,omitempty"`
	DaysTotal                     int                        `json:"days_total,omitempty"`
	DaysDone                      int                        `json:"days_done,omitempty"`
	DayAttempts                   int                        `json:"day_attempts,omitempty"`
	ReadAttempts                  int                        `json:"read_attempts,omitempty"`
	DaySecondsTotal               int64                      `json:"day_seconds_total,string,omitempty"`
	SessionsFound                 int                        `json:"sessions_found,omitempty"`
	SessionsImported              int                        `json:"sessions_imported,omitempty"`
	SessionsMissing               int                        `json:"sessions_missing,omitempty"`
	SessionsSkipped               int                        `json:"sessions_skipped,omitempty"`
	SessionsChanged               int                        `json:"sessions_changed,omitempty"`
	SessionsUnverified            int                        `json:"sessions_unverified,omitempty"`
	StartedAt                     string                     `json:"started_at,omitempty"`
	FinishedAt                    string                     `json:"finished_at,omitempty"`
	LastSuccessfulAt              string                     `json:"last_successful_at,omitempty"`
	LastError                     string                     `json:"last_error,omitempty"`
	Undated                       bool                       `json:"undated,omitempty"`
}

// activeImportRun is the single process-wide import worker. Tokscale reads the
// same host transcripts whichever workspace asks, so only one run may exist.
type activeImportRun struct {
	workspaceID string
	runID       string
	cancel      context.CancelFunc
}

// importTarget is one in-memory index entry. It holds identifiers and date
// bounds only; the immutable snapshot makes a restart rebuild deterministic.
type importTarget struct {
	target   pluginsdk.UsageCollectionTargetV1
	first    string
	last     string
	hasRange bool
	removed  bool
}

type importIndex struct {
	entries map[string]*importTarget
	order   []string
}

func newImportIndex() *importIndex {
	return &importIndex{entries: make(map[string]*importTarget)}
}

func (i *importIndex) reset() {
	i.entries = make(map[string]*importTarget)
	i.order = nil
}

// add indexes one eligible target. It reports false for an ineligible or
// unidentifiable target, which is classified by the snapshot scan.
func (i *importIndex) add(target pluginsdk.UsageCollectionTargetV1, today string) bool {
	if !eligibleUsageSource(target) || target.SessionID == nil ||
		target.ExternalSessionID == nil || *target.ExternalSessionID == "" || target.SubjectBinding == "" {
		return false
	}
	entry := &importTarget{target: target}
	if dates := importTargetDateRange(target, today); len(dates) > 0 {
		entry.first, entry.last = dates[0], dates[len(dates)-1]
		entry.hasRange = true
	}
	key := target.SubjectBinding
	if _, exists := i.entries[key]; !exists {
		i.order = append(i.order, key)
	}
	i.entries[key] = entry
	return true
}

func (i *importIndex) keys() []string { return i.order }

func (i *importIndex) intervals() []historicalImportInterval {
	intervals := make([]historicalImportInterval, 0, len(i.order))
	for _, key := range i.order {
		entry := i.entries[key]
		if entry.removed || !entry.hasRange {
			continue
		}
		intervals = append(intervals, historicalImportInterval{Start: entry.first, End: entry.last})
	}
	return mergeImportIntervals(intervals)
}

// importStep reports whether the run loop must stop and, when it does, which
// terminal status the deferred settle writes.
type importStep struct {
	done   bool
	status string
	err    error
}

func importContinue() importStep { return importStep{} }

func importFinish(status string, err error) importStep {
	return importStep{done: true, status: status, err: err}
}

func importFinished() importStep { return importStep{done: true} }

func (p *plugin) handleHistoricalImportAction(ctx context.Context, req *pluginsdk.PluginActionRequest) (*pluginsdk.PluginActionResponse, error) {
	ctx, cancel := p.canonicalReadContext(ctx)
	defer cancel()
	if req.Context.WorkspaceID == "" || req.Context.TaskID != "" || req.Context.SessionID != "" || req.Context.RepositoryID != "" {
		return importJSONResponse(400, map[string]string{"error": "workspace context is required"})
	}
	switch req.ActionKey {
	case actionKeyImportStatus:
		state, found, err := p.historicalImportStateForStatus(ctx, req.Context.WorkspaceID)
		if err != nil {
			return nil, err
		}
		if !found {
			state = historicalImportState{WorkspaceID: req.Context.WorkspaceID, SchemaVersion: importSchemaVersion, Status: importStatusNotStarted}
		}
		return p.importStateResponse(ctx, 200, state)
	case actionKeyImportCancel:
		return p.cancelHistoricalImport(ctx, req.Context.WorkspaceID)
	case actionKeyImportStart:
		return p.startHistoricalImport(ctx, req.Context.WorkspaceID)
	default:
		return importJSONResponse(404, map[string]string{"error": "unknown action"})
	}
}

func (p *plugin) startHistoricalImport(ctx context.Context, workspaceID string) (*pluginsdk.PluginActionResponse, error) {
	p.importMu.Lock()
	defer p.importMu.Unlock()

	state, found, err := p.authorizedHistoricalImportState(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if err := p.retainWorkspaceUsageSnapshots(ctx, workspaceID); err != nil {
		return nil, err
	}
	enabled, known := p.collectionSetting(ctx)
	if !known {
		return p.importStateResponse(ctx, 200, state)
	}
	if !enabled {
		return p.disableHistoricalImportLocked(ctx, workspaceID, state, found)
	}
	if p.importActive != nil && p.importActive.workspaceID == workspaceID {
		return p.importStateResponse(ctx, 202, state)
	}
	if _, err := usageHistory(p.Host()); err != nil {
		state.Status = importStatusUnsupported
		state.LastError = err.Error()
		return p.importStateResponse(ctx, 200, state)
	}
	queue, err := p.readImportQueue(ctx)
	if err != nil {
		return nil, err
	}
	if containsImportWorkspace(queue, workspaceID) {
		p.startNextImportLocked()
		return p.importStateResponse(ctx, 202, state)
	}
	startNow := p.importActive == nil && (len(queue) == 0 || queue[0] == workspaceID)
	resume := importResumableState(state, found)
	state.RunID = rand.Text()
	state.SchemaVersion = importSchemaVersion
	state.Status = importStatusRunning
	state.ReconstructLegacyObservations = true
	state.LastError = ""
	state.FinishedAt = ""
	state.DayAttempts = 0
	state.ReadAttempts = 0
	if !resume {
		priorCoverage := state.TargetCoverage
		priorLifetimeAccepted := state.LifetimeAccepted
		priorTimezone := state.SourceTimezone
		legacyReconstructionRequired := state.LegacyReconstructionRequired
		state = historicalImportState{
			WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion, RunID: state.RunID,
			Status: importStatusRunning, Phase: importPhaseScanning, StartedAt: p.now().UTC().Format(time.RFC3339Nano),
			TargetCoverage: priorCoverage, LifetimeAccepted: priorLifetimeAccepted, SourceTimezone: priorTimezone,
			ReconstructLegacyObservations: true, LegacyReconstructionRequired: legacyReconstructionRequired,
		}
	} else if state.StartedAt == "" {
		state.StartedAt = p.now().UTC().Format(time.RFC3339Nano)
	}
	if startNow && state.SnapshotID == "" {
		state = p.prepareHistoricalImportStart(ctx, workspaceID, state)
	}
	if !startNow {
		state.Status = importStatusQueued
	}
	if err := p.rememberReconcileWorkspace(ctx, workspaceID); err != nil {
		return nil, err
	}
	if err := p.appendImportQueueLocked(ctx, workspaceID); err != nil {
		return nil, err
	}
	if err := p.writeHistoricalImportState(ctx, workspaceID, state, true); err != nil {
		_ = p.removeImportQueueEntryLocked(ctx, workspaceID)
		return nil, err
	}
	if startNow {
		p.startNextImportLocked()
	}
	return p.importStateResponse(ctx, 202, state)
}

// prepareHistoricalImportStart obtains the immutable snapshot identity before
// the first report, so a restart resumes the same target membership.
func (p *plugin) prepareHistoricalImportStart(ctx context.Context, workspaceID string, state historicalImportState) historicalImportState {
	reader, err := usageHistory(p.Host())
	if err != nil {
		state.Status = importStatusUnsupported
		state.LastError = err.Error()
		return state
	}
	page, err := p.readUsageTargetPage(ctx, reader, pluginsdk.UsageCollectionTargetQueryV1{
		WorkspaceID: workspaceID, Limit: importPageSize, SnapshotRetentionRole: usageSnapshotRoleImportPending,
	}, 0)
	if errors.Is(err, errUsageTargetsPreparing) {
		state.Status = importStatusPreparing
		return state
	}
	if err != nil {
		state.LastError = err.Error()
		return state
	}
	state.SnapshotID, state.SnapshotUpperBound = page.SnapshotID, page.SnapshotUpperBound
	return state
}

// disableHistoricalImportLocked stops an active run without replacing a
// finished or cancelled checkpoint. A refused start on a finished import must
// leave its runs resumable state intact.
func (p *plugin) disableHistoricalImportLocked(ctx context.Context, workspaceID string, state historicalImportState, found bool) (*pluginsdk.PluginActionResponse, error) {
	if !found || state.SchemaVersion != importSchemaVersion {
		state = historicalImportState{WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion}
	}
	state.LastError = errUsageCollectionDisabled.Error()
	if !importActiveStatus(state.Status) {
		if !found || state.SchemaVersion != importSchemaVersion || state.Status == "" {
			state.Status = importStatusDisabled
		}
		return p.importStateResponse(ctx, 200, state)
	}
	state.Status = importStatusDisabled
	state.FinishedAt = p.now().UTC().Format(time.RFC3339Nano)
	if err := p.writeHistoricalImportState(ctx, workspaceID, state, true); err != nil {
		return nil, err
	}
	_ = p.removeImportQueueEntryLocked(ctx, workspaceID)
	return p.importStateResponse(ctx, 200, state)
}

func importActiveStatus(status string) bool {
	return status == importStatusPreparing || status == importStatusQueued || status == importStatusRunning
}

func importResumableState(state historicalImportState, found bool) bool {
	if !found || state.SchemaVersion != importSchemaVersion {
		return false
	}
	if state.PendingOwnershipSeal != nil {
		return true
	}
	if state.Phase != importPhaseScanning && state.Phase != importPhaseDaily {
		return false
	}
	return state.Status == importStatusFailed || state.Status == importStatusDisabled
}

func (p *plugin) cancelHistoricalImport(ctx context.Context, workspaceID string) (*pluginsdk.PluginActionResponse, error) {
	state, found, err := p.authorizedHistoricalImportState(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if !found {
		return p.importStateResponse(ctx, 200, historicalImportState{WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion, Status: importStatusNotStarted})
	}
	if state.Status == importStatusPreparing || state.Status == importStatusQueued || state.Status == importStatusRunning {
		state.Status = importStatusCancelled
		state.FinishedAt = p.now().UTC().Format(time.RFC3339Nano)
		state.LastError = ""
		if err := p.saveHistoricalImportState(ctx, workspaceID, state); err != nil {
			return nil, err
		}
	}
	p.importMu.Lock()
	_ = p.removeImportQueueEntryLocked(ctx, workspaceID)
	if p.importActive != nil && p.importActive.workspaceID == workspaceID {
		p.importActive.cancel()
	}
	p.importMu.Unlock()
	if state.Status == importStatusCancelled && state.Cursor != nil && state.Cursor.Generation != "" && state.PendingOwnershipSeal == nil {
		if api, ok := pluginsdk.HostUsageOwnership(p.Host()); ok {
			abortCtx, cancel := context.WithTimeout(ctx, pendingOwnershipCancelCallTimeout)
			_, _ = api.AbortGeneration(abortCtx, state.Cursor.Generation)
			cancel()
		}
	}
	if state.PendingOwnershipSeal != nil {
		state = p.finishCancelledImportOwnershipSeal(workspaceID, state)
	}
	return p.importStateResponse(ctx, 200, state)
}

func (p *plugin) finishCancelledImportOwnershipSeal(workspaceID string, state historicalImportState) historicalImportState {
	if state.PendingOwnershipSeal == nil {
		return state
	}
	api, ok := pluginsdk.HostUsageOwnership(p.Host())
	if !ok {
		return state
	}
	pending := *state.PendingOwnershipSeal
	abortCtx, abortCancel := context.WithTimeout(context.Background(), pendingOwnershipCancelCallTimeout)
	abort, abortErr := api.AbortGeneration(abortCtx, pending.GenerationID)
	abortCancel()
	if abortErr != nil {
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: abortErr, HostResult: abort.Status})
		return state
	}
	switch abort.Status {
	case pluginsdk.UsageOwnershipStatusAbortedV1, pluginsdk.UsageOwnershipStatusAlreadyAbortedV1:
		return p.clearCancelledImportOwnershipSeal(workspaceID, state, pending)
	case pluginsdk.UsageOwnershipStatusSealedV1, pluginsdk.UsageOwnershipStatusCommittedV1:
		// A sealed or committed generation cannot be aborted. Recover only after
		// the Host confirms the exact durable receipt for this checkpoint.
	default:
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", HostResult: abort.Status})
		return state
	}
	digest, err := pending.manifestDigestBytes()
	if err != nil {
		return state
	}
	generation := pluginsdk.UsageOwnershipGenerationV1{
		GenerationID: pending.GenerationID, BaseScopeGeneration: pending.BaseScopeGeneration,
	}
	receiptCtx, receiptCancel := context.WithTimeout(context.Background(), pendingOwnershipCancelCallTimeout)
	receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, pending.GenerationID)
	receiptCancel()
	if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
		return p.clearCancelledImportOwnershipSeal(workspaceID, state, pending)
	}
	if !sealedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
		return state
	}
	retryCtx, retryCancel := context.WithTimeout(context.Background(), pendingOwnershipCancelCallTimeout)
	_, retryErr := retryPendingOwnershipSealWithReceiptTimeout(retryCtx, api, pending, pendingOwnershipCancelCallTimeout)
	retryCancel()
	if retryErr == nil {
		return p.clearCancelledImportOwnershipSeal(workspaceID, state, pending)
	}
	logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: retryErr, HostResult: pluginsdk.UsageOwnershipStatusSealedV1})
	return state
}

func (p *plugin) clearCancelledImportOwnershipSeal(workspaceID string, state historicalImportState, pending pendingOwnershipSeal) historicalImportState {
	readCtx, readCancel := context.WithTimeout(context.Background(), pendingOwnershipCancelCallTimeout)
	latest, found, err := p.loadHistoricalImportState(readCtx, workspaceID)
	readCancel()
	if err != nil || !found || latest.RunID != state.RunID || latest.Status != state.Status ||
		latest.PendingOwnershipSeal == nil || latest.PendingOwnershipSeal.GenerationID != pending.GenerationID ||
		latest.PendingOwnershipSeal.ManifestDigest != pending.ManifestDigest {
		if err == nil && found {
			return latest
		}
		return state
	}
	latest.PendingOwnershipSeal = nil
	writeCtx, writeCancel := context.WithTimeout(context.Background(), pendingOwnershipCancelCallTimeout)
	if err := p.saveHistoricalImportState(writeCtx, workspaceID, latest); err != nil {
		writeCancel()
		return state
	}
	writeCancel()
	return latest
}

// runHistoricalImport resumes the checkpoint's own run. Tests use it directly;
// production starts through the queue with an explicit run identity.
func (p *plugin) runHistoricalImport(ctx context.Context, workspaceID string) {
	state, _, _ := p.loadHistoricalImportState(ctx, workspaceID)
	p.runHistoricalImportRun(ctx, workspaceID, state.RunID)
}

func (p *plugin) runHistoricalImportRun(ctx context.Context, workspaceID, runID string) {
	outcome := importStep{}
	defer func() { p.settleHistoricalImport(workspaceID, runID, outcome) }()
	if err := p.retainWorkspaceUsageSnapshots(ctx, workspaceID); err != nil {
		outcome = importFinish(importFailureStatus(err), historyError(err))
		return
	}
	outcome.status, outcome.err = p.advanceHistoricalImport(ctx, workspaceID, runID)
}

// settle is the single exit path for every worker. It writes a terminal status
// only when the run did not write one, and never during plugin shutdown.
func (p *plugin) settleHistoricalImport(workspaceID, runID string, outcome importStep) {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	if active := p.importActive; active != nil && active.workspaceID == workspaceID && active.runID == runID {
		p.importActive = nil
	}
	if p.importShuttingDown {
		return
	}
	p.writeHistoricalImportResult(workspaceID, runID, outcome)
	_ = p.removeImportQueueEntryLocked(context.Background(), workspaceID)
	p.startNextImportLocked()
}

func (p *plugin) writeHistoricalImportResult(workspaceID, runID string, outcome importStep) {
	for attempt := 0; attempt < importStateWriteAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := p.saveHistoricalImportResult(ctx, workspaceID, runID, outcome)
		cancel()
		if err == nil {
			return
		}
		log.Printf("session-cost historical import result write failed: %v", err)
	}
}

func (p *plugin) saveHistoricalImportResult(ctx context.Context, workspaceID, runID string, outcome importStep) error {
	p.importStateMu.Lock()
	defer p.importStateMu.Unlock()
	if p.historicalImportRunRevoked(workspaceID, runID) {
		return nil
	}
	state, found, err := p.loadHistoricalImportState(ctx, workspaceID)
	if err != nil || !found {
		return err
	}
	if runID != "" && state.RunID != runID {
		// A newer run owns this workspace.
		return nil
	}
	if importStatusTerminal(state.Status) {
		return nil
	}
	status := outcome.status
	if status == "" {
		status = importStatusFailed
	}
	state.Status = status
	state.FinishedAt = p.now().UTC().Format(time.RFC3339Nano)
	if status == importStatusCompleted {
		state.Phase = importPhaseCompleted
	}
	if outcome.err != nil {
		state.LastError = outcome.err.Error()
	} else {
		state.LastError = ""
	}
	return p.writeHistoricalImportStateValue(ctx, workspaceID, state)
}

func (p *plugin) advanceHistoricalImport(ctx context.Context, workspaceID, runID string) (string, error) {
	host := p.Host()
	if host == nil {
		return importStatusFailed, errors.New("host unavailable")
	}
	reader, err := usageHistory(host)
	if err != nil {
		return importStatusUnsupported, err
	}
	index := newImportIndex()
	indexBuilt := false
	for {
		if ctx.Err() != nil {
			return importStatusCancelled, nil
		}
		enabled, ok := p.awaitImportCollection(ctx)
		if !ok {
			return importStatusCancelled, nil
		}
		if !enabled {
			return importStatusDisabled, errUsageCollectionDisabled
		}
		state, found, err := p.loadHistoricalImportState(ctx, workspaceID)
		if err != nil {
			return importStatusFailed, err
		}
		if !found {
			return "", nil
		}
		if runID != "" && state.RunID != runID {
			return "", nil
		}
		if importStatusTerminal(state.Status) {
			return "", nil
		}
		if state.SchemaVersion != importSchemaVersion {
			return importStatusFailed, errors.New("historical import checkpoint schema is not supported")
		}
		if state.Phase == "" {
			state.Phase = importPhaseScanning
		}
		var step importStep
		switch {
		case state.SnapshotID == "":
			step = p.prepareImportSnapshot(ctx, workspaceID, &state, reader)
		case state.Phase == importPhaseScanning:
			step = p.scanImportSnapshot(ctx, reader, workspaceID, &state, index)
			indexBuilt = true
		case state.Phase == importPhaseDaily && !indexBuilt:
			// The snapshot is immutable, so a restart rebuilds the same index
			// before continuing from NextDay.
			step = p.rebuildImportIndex(ctx, reader, &state, index)
			indexBuilt = !step.done
		case state.Phase == importPhaseDaily:
			step = p.runImportOwnershipGeneration(ctx, workspaceID, &state, index)
		case state.Phase == importPhaseCompleted:
			return "", nil
		default:
			return importStatusFailed, fmt.Errorf("unknown historical import phase %q", state.Phase)
		}
		if step.done {
			return step.status, step.err
		}
	}
}

func (p *plugin) prepareImportSnapshot(ctx context.Context, workspaceID string, state *historicalImportState, reader pluginsdk.UsageHistoryReader) importStep {
	page, err := p.readUsageTargetPage(ctx, reader, pluginsdk.UsageCollectionTargetQueryV1{
		WorkspaceID: workspaceID, Limit: importPageSize, SnapshotRetentionRole: usageSnapshotRoleImportPending,
	}, 0)
	if errors.Is(err, errUsageTargetsPreparing) {
		state.Status = importStatusPreparing
		if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
			return importFinish(importStatusFailed, saveErr)
		}
		if !p.waitTargetPreparation(ctx) {
			return importFinish(importStatusCancelled, nil)
		}
		return importContinue()
	}
	if err != nil {
		return importFinish(importFailureStatus(err), historyError(err))
	}
	state.SnapshotID, state.SnapshotUpperBound = page.SnapshotID, page.SnapshotUpperBound
	state.Phase = importPhaseScanning
	state.Status = importStatusRunning
	if err := p.saveHistoricalImportState(ctx, workspaceID, *state); err != nil {
		return importFinish(importStatusFailed, err)
	}
	return importContinue()
}

// scanImportSnapshot walks every immutable target page and rebuilds the index
// before the ownership generation reads any admitted source payloads.
func (p *plugin) scanImportSnapshot(ctx context.Context, reader pluginsdk.UsageHistoryReader, workspaceID string, state *historicalImportState, index *importIndex) importStep {
	index.reset()
	state.Phase = importPhaseScanning
	state.ScanCursor = ""
	// A restart rebuilds the whole index, so recount from zero.
	state.SessionsFound, state.SessionsImported, state.SessionsMissing, state.SessionsSkipped, state.SessionsChanged, state.SessionsUnverified = 0, 0, 0, 0, 0, 0
	state.Undated = false
	for {
		query := pluginsdk.UsageCollectionTargetQueryV1{
			WorkspaceID: workspaceID, Limit: importPageSize, SnapshotID: state.SnapshotID, Cursor: state.ScanCursor,
		}
		page, err := p.readUsageTargetPage(ctx, reader, query, state.SnapshotUpperBound)
		if err != nil {
			return importFinish(importFailureStatus(err), historyError(err))
		}
		for _, target := range page.Targets {
			state.SessionsFound++
			if !eligibleUsageSource(target) {
				if target.SourceScopeStatus == "mixed" {
					state.SessionsSkipped++
				} else {
					state.SessionsUnverified++
				}
				continue
			}
			if target.TaskID == "" || target.SessionID == nil || *target.SessionID == "" || target.SubjectBinding == "" {
				return importFinish(importStatusFailed, errImportIncompleteTarget)
			}
			if target.ExternalSessionID == nil || *target.ExternalSessionID == "" {
				state.SessionsMissing++
				continue
			}
			index.add(target, collectionDate(p.now()))
		}
		if !page.HasMore {
			break
		}
		state.ScanCursor = page.NextCursor
		if err := p.saveHistoricalImportState(ctx, workspaceID, *state); err != nil {
			return importFinish(importStatusFailed, err)
		}
	}
	state.ScanCursor = ""
	state.Status = importStatusRunning
	state.Phase = importPhaseDaily
	state.Intervals = index.intervals()
	state.DaysTotal = importIntervalDays(state.Intervals)
	state.DaysDone = 0
	state.DayAttempts = 0
	state.DaySecondsTotal = 0
	state.NextDay = ""
	if len(state.Intervals) > 0 {
		state.NextDay = state.Intervals[0].Start
	}
	state.LastError = ""
	if err := p.saveHistoricalImportState(ctx, workspaceID, *state); err != nil {
		return importFinish(importStatusFailed, err)
	}
	if len(index.order) == 0 && !state.ReconstructLegacyObservations {
		state.Intervals = nil
		state.DaysTotal = 0
		state.NextDay = ""
		state.Phase = importPhaseDaily
		p.completeHistoricalImportState(state)
		if err := p.saveHistoricalImportState(ctx, workspaceID, *state); err != nil {
			return importFinish(importStatusFailed, err)
		}
		return importFinished()
	}
	return p.runImportOwnershipGeneration(ctx, workspaceID, state, index)
}

// rebuildImportIndex replays the immutable snapshot after a restart. It never
// changes persisted counts; the earlier classification is already final.
func (p *plugin) rebuildImportIndex(ctx context.Context, reader pluginsdk.UsageHistoryReader, state *historicalImportState, index *importIndex) importStep {
	index.reset()
	cursor := ""
	for {
		query := pluginsdk.UsageCollectionTargetQueryV1{
			WorkspaceID: state.WorkspaceID, Limit: importPageSize, SnapshotID: state.SnapshotID, Cursor: cursor,
		}
		page, err := p.readUsageTargetPage(ctx, reader, query, state.SnapshotUpperBound)
		if err != nil {
			return importFinish(importFailureStatus(err), historyError(err))
		}
		for _, target := range page.Targets {
			index.add(target, collectionDate(p.now()))
		}
		if !page.HasMore {
			if seedReleasedImportCoverage(state, index) {
				if err := p.saveHistoricalImportState(ctx, state.WorkspaceID, *state); err != nil {
					return importFinish(importStatusFailed, err)
				}
			}
			return importContinue()
		}
		cursor = page.NextCursor
	}
}

func (p *plugin) runImportOwnershipGeneration(ctx context.Context, workspaceID string, state *historicalImportState, index *importIndex) importStep {
	if err := p.validateUsageSnapshot(ctx, workspaceID, state.SnapshotID, state.SnapshotUpperBound); err != nil {
		return p.importSnapshotStep(ctx, workspaceID, state, err)
	}
	if ctx.Err() != nil {
		return importFinish(importStatusCancelled, nil)
	}
	enabled, collectionOK := p.awaitImportCollection(ctx)
	if !collectionOK {
		return importFinish(importStatusCancelled, nil)
	}
	if !enabled {
		return importFinish(importStatusDisabled, errUsageCollectionDisabled)
	}
	zone := sourceTimezone()
	coverageOverrides := make(map[string][]pluginsdk.UsageOwnershipDayRangeV1)
	admittedBindings := make(map[string]struct{}, len(index.entries))
	for _, key := range index.keys() {
		entry := index.entries[key]
		if entry == nil || entry.removed {
			continue
		}
		admittedBindings[entry.target.SubjectBinding] = struct{}{}
		if !entry.hasRange {
			continue
		}
		if zone == "" {
			return importFinish(importStatusFailed, errors.New("cannot resolve source timezone for historical import coverage"))
		}
		coverageOverrides[reconciliationBindingHash(entry.target)] = append(coverageOverrides[reconciliationBindingHash(entry.target)], pluginsdk.UsageOwnershipDayRangeV1{
			StartDay: entry.first, EndDay: entry.last, SourceTimezone: zone,
		})
	}
	expected := &usageOwnershipTargetSnapshot{SnapshotID: state.SnapshotID, SnapshotUpperBound: state.SnapshotUpperBound}
	var proofs map[string]sourceOwnershipLegacyProof
	if state.PendingOwnershipSeal == nil {
		var err error
		proofs, err = p.sourceOwnershipLegacyProofs(ctx, workspaceID, *state)
		if err != nil {
			return importFinish(importStatusFailed, err)
		}
	}
	reconstruction := &sourceOwnershipReconstruction{
		Requested: state.ReconstructLegacyObservations, ProvenBindings: proofs,
		Pending: state.PendingOwnershipSeal,
	}
	if state.PendingOwnershipSeal == nil {
		reconstruction.Batch = p.newImportBatch(state)
	}
	reconstruction.PersistPending = func(pending pendingOwnershipSeal) error {
		state.Cursor = nil
		state.Progress.Stage = "publishing"
		state.Progress.ETA = 0
		state.PendingOwnershipSeal = &pending
		return p.saveHistoricalImportState(ctx, workspaceID, *state)
	}
	reconstruction.ClearPending = func(pending pendingOwnershipSeal) error {
		if state.PendingOwnershipSeal == nil || state.PendingOwnershipSeal.GenerationID != pending.GenerationID {
			return errUsageOwnershipPending
		}
		state.PendingOwnershipSeal = nil
		return p.saveHistoricalImportState(ctx, workspaceID, *state)
	}
	readCtx := ctx
	stream, err := p.collectOwnershipUsageOnSnapshotWithReconstruction(
		readCtx, workspaceID, expected, nil, admittedBindings, usageCoverage{}, coverageOverrides, false,
		reportPriorityImport, importSourceReadBudget,
		reconstruction,
	)
	if ctx.Err() != nil {
		return importFinish(importStatusCancelled, nil)
	}
	if err != nil {
		if errors.Is(err, errInventoryChanged) || errors.Is(err, errUsageScopeChanged) || (state.Cursor != nil && len(state.Cursor.Rows) == 0) {
			state.Cursor = nil
		}
		if stream.LegacyReconstructionRequired || errors.Is(err, errUsageOwnershipLegacyReconstructionRequired) {
			state.LegacyReconstructionRequired = true
		}
		if errors.Is(err, errUsageOwnershipIncomplete) || errors.Is(err, errUsageOwnershipLegacyReconstructionRequired) {
			state.PendingOwnershipSeal = nil
			state.Status = importStatusIncomplete
			state.Phase = importPhaseCompleted
			state.NextDay = ""
			state.ReadAttempts = 0
			state.FinishedAt = p.now().UTC().Format(time.RFC3339Nano)
			state.LastError = ""
			for _, key := range index.keys() {
				entry := index.entries[key]
				if entry == nil || entry.removed {
					continue
				}
				state.SessionsUnverified++
			}
			if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
				return importFinish(importStatusFailed, saveErr)
			}
			return importFinish(importStatusIncomplete, nil)
		}
		if errors.Is(err, errUsageOwnershipAuthorizationChanged) {
			state.PendingOwnershipSeal = nil
			if !p.collectionEnabled(ctx) {
				return importFinish(importStatusDisabled, errUsageCollectionDisabled)
			}
			state.SnapshotID, state.SnapshotUpperBound, state.ScanCursor = "", 0, ""
			state.Phase, state.Status = importPhaseScanning, importStatusRunning
			state.ReadAttempts, state.NextDay = 0, ""
			state.DaysTotal, state.DaysDone, state.DayAttempts, state.DaySecondsTotal = 0, 0, 0, 0
			if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
				return importFinish(importStatusFailed, saveErr)
			}
			return importContinue()
		}
		if errors.Is(err, errUsageScopeChanged) {
			state.PendingOwnershipSeal = nil
			state.Status, state.Phase = importStatusFailed, importPhaseScanning
			state.SnapshotID, state.SnapshotUpperBound, state.ScanCursor = "", 0, ""
			state.SessionsChanged++
			state.LastError = "usage source binding changed during import; restart to rebuild the authorized snapshot"
			if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
				return importFinish(importStatusFailed, saveErr)
			}
			return importFinish(importStatusFailed, err)
		}
		if errors.Is(err, errUsageOwnershipPublicationPending) {
			if !p.waitImportBudget(ctx, 0) {
				return importFinish(importStatusCancelled, nil)
			}
			return importContinue()
		}
		return p.retryImportRead(ctx, workspaceID, state, index, err)
	}
	state.LegacyReconstructionRequired = false
	var imported, missing, skipped, unverified int
	var undated bool
	for _, key := range index.keys() {
		entry := index.entries[key]
		if entry == nil || entry.removed || entry.target.SessionID == nil {
			continue
		}
		result, found := stream.Targets[sourceOwnershipTargetKey(entry.target)]
		if !found {
			if stream.LegacyReconstructionRequired {
				unverified++
				continue
			}
			return p.retryImportRead(ctx, workspaceID, state, index, errors.New("usage ownership result omitted an import target"))
		}
		hasPrior := entry.target.PriorOwnershipSource != nil
		switch result.Status {
		case sourceTargetReady:
			coverage := state.targetCoverage(entry.target)
			if result.Fingerprint != "" {
				coverage.SourceFingerprint = sourceFingerprintHash(result.Fingerprint)
			}
			imported++
			if !stream.LegacyReconstructionRequired {
				undated = undated || !entry.hasRange
			}
			acceptImportLifetime(state, entry.target)
			if entry.hasRange && !stream.LegacyReconstructionRequired {
				coverage.AcceptedRanges = mergeImportIntervals(append(coverage.AcceptedRanges, historicalImportInterval{Start: entry.first, End: entry.last}))
				coverage.Gaps = removeImportInterval(coverage.Gaps, entry.first, entry.last)
			}
		case sourceTargetMissing:
			if hasPrior {
				unverified++
				continue
			}
			missing++
			entry.removed = true
			gapImportLifetime(state, entry.target)
		case sourceTargetUnsupported:
			if hasPrior {
				unverified++
				continue
			}
			skipped++
			entry.removed = true
		case sourceTargetReadFailed:
			if hasPrior {
				unverified++
				continue
			}
			unverified++
			entry.removed = true
		default:
			return p.retryImportRead(ctx, workspaceID, state, index, errors.New("source reader returned an invalid target status"))
		}
	}
	state.SessionsImported += imported
	state.SessionsMissing += missing
	state.SessionsSkipped += skipped
	state.SessionsUnverified += unverified
	state.Undated = state.Undated || undated
	state.LifetimeAccepted = true
	if stream.LegacyReconstructionRequired {
		state.Intervals, _ = reconciliationCoverage(*state)
	} else {
		state.Intervals = index.intervals()
	}
	state.DaysTotal = importIntervalDays(state.Intervals)
	state.DaysDone = state.DaysTotal
	state.DayAttempts = 0
	state.DaySecondsTotal = 0
	state.NextDay = ""
	if state.DaysTotal > 0 && !stream.LegacyReconstructionRequired {
		state.SourceTimezone = zone
	}
	state.LastError = ""
	state.LastSuccessfulAt = p.now().UTC().Format(time.RFC3339Nano)
	state.PendingOwnershipSeal = nil
	p.completeHistoricalImportState(state)
	state.ReadAttempts = 0
	if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
		return importFinish(importStatusFailed, saveErr)
	}
	if _, scheduleErr := p.ensureReconciliationSchedule(ctx, workspaceID, *state); scheduleErr != nil {
		log.Printf("session-cost reconciliation schedule initialization failed: %s", usageOwnershipDiagnosticGRPCCode(scheduleErr))
	}
	return importFinished()
}

func (p *plugin) retryImportRead(ctx context.Context, workspaceID string, state *historicalImportState, index *importIndex, err error) importStep {
	status := importFailureStatus(err)
	if status == importStatusDisabled || status == importStatusUnsupported {
		return importFinish(status, err)
	}
	recordImportFailureGap(state, index)
	state.ReadAttempts++
	if state.ReadAttempts >= maxImportDayAttempts {
		if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
			return importFinish(importStatusFailed, saveErr)
		}
		return importFinish(importStatusFailed, err)
	}
	state.LastError = err.Error()
	if saveErr := p.saveHistoricalImportState(ctx, workspaceID, *state); saveErr != nil {
		return importFinish(importStatusFailed, saveErr)
	}
	if !p.waitImportBudget(ctx, 0) {
		return importFinish(importStatusCancelled, nil)
	}
	return importContinue()
}

// importSnapshotStep discards a checkpoint only when its captured scope is invalidated.
func (p *plugin) importSnapshotStep(ctx context.Context, workspaceID string, state *historicalImportState, err error) importStep {
	if !invalidatesHistoricalImportScope(err) {
		return importFinish(importFailureStatus(err), err)
	}
	p.discardHistoricalImportState(ctx, workspaceID, *state)
	return importFinished()
}

func (p *plugin) completeHistoricalImportState(state *historicalImportState) {
	now := p.now().UTC().Format(time.RFC3339Nano)
	state.Phase = importPhaseCompleted
	state.Status = importStatusCompleted
	state.NextDay = ""
	state.LastSuccessfulAt = now
	state.FinishedAt = now
	state.LastError = ""
	state.ReconstructLegacyObservations = false
	state.LegacyReconstructionRequired = false
	state.PendingOwnershipSeal = nil
}

func importFailureStatus(err error) string {
	if errors.Is(err, errUsageCollectionDisabled) {
		return importStatusDisabled
	}
	if errors.Is(historyError(err), errUsageHistoryUnsupported) {
		return importStatusUnsupported
	}
	return importStatusFailed
}

func importStatusTerminal(status string) bool {
	switch status {
	case importStatusCompleted, importStatusIncomplete, importStatusFailed, importStatusCancelled, importStatusDisabled, importStatusUnsupported:
		return true
	default:
		return false
	}
}

func importReportPause(previous time.Duration) time.Duration {
	if previous < minImportReportPause {
		return minImportReportPause
	}
	if previous > maxImportReportPause {
		return maxImportReportPause
	}
	return previous
}

func (p *plugin) waitTargetPreparation(ctx context.Context) bool {
	if p.importWait != nil {
		return p.importWait(ctx)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// waitImportBudget waits as long as the previous report took, clamped to the
// import pacing range.
func (p *plugin) waitImportBudget(ctx context.Context, previous time.Duration) bool {
	if p.importWait != nil {
		return p.importWait(ctx)
	}
	timer := time.NewTimer(importReportPause(previous))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func mergeImportIntervals(intervals []historicalImportInterval) []historicalImportInterval {
	sorted := make([]historicalImportInterval, 0, len(intervals))
	for _, interval := range intervals {
		if interval.Start == "" || interval.End == "" || interval.End < interval.Start {
			continue
		}
		sorted = append(sorted, interval)
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End < sorted[j].End
	})
	merged := make([]historicalImportInterval, 0, len(sorted))
	for _, interval := range sorted {
		if len(merged) == 0 {
			merged = append(merged, interval)
			continue
		}
		last := &merged[len(merged)-1]
		if interval.Start <= importDayAfter(last.End) {
			if interval.End > last.End {
				last.End = interval.End
			}
			continue
		}
		merged = append(merged, interval)
	}
	return merged
}

func importIntervalDays(intervals []historicalImportInterval) int {
	location := sourceLocation()
	total := 0
	for _, interval := range intervals {
		start, err := time.ParseInLocation("2006-01-02", interval.Start, location)
		if err != nil {
			continue
		}
		end, err := time.ParseInLocation("2006-01-02", interval.End, location)
		if err != nil {
			continue
		}
		for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
			total++
		}
	}
	return total
}

func importDayCovered(intervals []historicalImportInterval, day string) bool {
	for _, interval := range intervals {
		if day >= interval.Start && day <= interval.End {
			return true
		}
	}
	return false
}

// nextImportDay returns the first covered day after day, or "" when the merged
// interval list is exhausted.
func nextImportDay(intervals []historicalImportInterval, day string) string {
	for _, interval := range intervals {
		if day < interval.Start {
			return interval.Start
		}
		if day < interval.End {
			return importDayAfter(day)
		}
	}
	return ""
}

func importDayAfter(day string) string {
	parsed, err := time.ParseInLocation("2006-01-02", day, sourceLocation())
	if err != nil {
		return ""
	}
	return parsed.AddDate(0, 0, 1).Format("2006-01-02")
}

func importDayBefore(day string) string {
	parsed, err := time.ParseInLocation("2006-01-02", day, sourceLocation())
	if err != nil {
		return ""
	}
	return parsed.AddDate(0, 0, -1).Format("2006-01-02")
}

func (state *historicalImportState) targetCoverage(target pluginsdk.UsageCollectionTargetV1) *importTargetCoverage {
	bindingHash := stableUsageID("usage-import-binding-v1", target.SubjectBinding)
	for index := range state.TargetCoverage {
		if state.TargetCoverage[index].BindingHash == bindingHash {
			return &state.TargetCoverage[index]
		}
	}
	coverage := importTargetCoverage{BindingHash: bindingHash}
	if target.ExternalSessionID != nil {
		coverage.ExternalSessionIDHash = usageSourceIdentityHash(*target.ExternalSessionID)
	}
	state.TargetCoverage = append(state.TargetCoverage, coverage)
	sort.Slice(state.TargetCoverage, func(i, j int) bool {
		return state.TargetCoverage[i].BindingHash < state.TargetCoverage[j].BindingHash
	})
	for index := range state.TargetCoverage {
		if state.TargetCoverage[index].BindingHash == bindingHash {
			return &state.TargetCoverage[index]
		}
	}
	return nil
}

func (p *plugin) sourceOwnershipLegacyProofs(
	ctx context.Context,
	workspaceID string,
	state historicalImportState,
) (map[string]sourceOwnershipLegacyProof, error) {
	proofs := make(map[string]sourceOwnershipLegacyProof)
	conflicted := make(map[string]struct{})
	add := func(bindingHash, externalHash string, ranges []pluginsdk.UsageOwnershipDayRangeV1) error {
		if bindingHash == "" || externalHash == "" || len(ranges) == 0 {
			return nil
		}
		if _, invalid := conflicted[bindingHash]; invalid {
			return nil
		}
		proof, found := proofs[bindingHash]
		if found && proof.ExternalSessionIDHash != externalHash {
			delete(proofs, bindingHash)
			conflicted[bindingHash] = struct{}{}
			return nil
		}
		merged, err := mergeOwnershipDayRanges(proof.DailyCoverage, ranges)
		if err != nil {
			return err
		}
		proof.ExternalSessionIDHash = externalHash
		proof.DailyCoverage = merged
		proofs[bindingHash] = proof
		return nil
	}
	for _, target := range state.TargetCoverage {
		var ranges []pluginsdk.UsageOwnershipDayRangeV1
		if state.SourceTimezone != "" {
			for _, interval := range target.AcceptedRanges {
				ranges = append(ranges, pluginsdk.UsageOwnershipDayRangeV1{
					StartDay: interval.Start, EndDay: interval.End, SourceTimezone: state.SourceTimezone,
				})
			}
		}
		if err := add(target.BindingHash, target.ExternalSessionIDHash, ranges); err != nil {
			return nil, err
		}
	}
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	for _, binding := range checkpoint.Bindings {
		var ranges []pluginsdk.UsageOwnershipDayRangeV1
		if binding.SourceTimezone != "" {
			for _, interval := range binding.CollectedRanges {
				ranges = append(ranges, pluginsdk.UsageOwnershipDayRangeV1{
					StartDay: interval.Start, EndDay: interval.End, SourceTimezone: binding.SourceTimezone,
				})
			}
		}
		if err := add(binding.BindingHash, binding.ExternalSessionIDHash, ranges); err != nil {
			return nil, err
		}
	}
	return proofs, nil
}

func addImportDate(intervals []historicalImportInterval, day string) []historicalImportInterval {
	return mergeImportIntervals(append(intervals, historicalImportInterval{Start: day, End: day}))
}

func removeImportDate(intervals []historicalImportInterval, day string) []historicalImportInterval {
	return removeImportInterval(intervals, day, day)
}

func removeImportInterval(intervals []historicalImportInterval, startDay, endDay string) []historicalImportInterval {
	start, startErr := time.ParseInLocation("2006-01-02", startDay, sourceLocation())
	end, endErr := time.ParseInLocation("2006-01-02", endDay, sourceLocation())
	if startErr != nil || endErr != nil || end.Before(start) {
		return intervals
	}
	previous := start.AddDate(0, 0, -1).Format("2006-01-02")
	next := end.AddDate(0, 0, 1).Format("2006-01-02")
	updated := make([]historicalImportInterval, 0, len(intervals)+1)
	for _, interval := range intervals {
		if endDay < interval.Start || startDay > interval.End {
			updated = append(updated, interval)
			continue
		}
		if interval.Start < startDay {
			updated = append(updated, historicalImportInterval{Start: interval.Start, End: previous})
		}
		if interval.End > endDay {
			updated = append(updated, historicalImportInterval{Start: next, End: interval.End})
		}
	}
	return mergeImportIntervals(updated)
}

func acceptImportLifetime(state *historicalImportState, target pluginsdk.UsageCollectionTargetV1) {
	coverage := state.targetCoverage(target)
	coverage.LifetimeAccepted = true
	coverage.LifetimeGap = false
}

func gapImportLifetime(state *historicalImportState, target pluginsdk.UsageCollectionTargetV1) {
	coverage := state.targetCoverage(target)
	coverage.LifetimeGap = true
}

func acceptImportDate(state *historicalImportState, target pluginsdk.UsageCollectionTargetV1, day, timezone string) {
	coverage := state.targetCoverage(target)
	coverage.AcceptedRanges = addImportDate(coverage.AcceptedRanges, day)
	coverage.Gaps = removeImportDate(coverage.Gaps, day)
	if timezone != "" && state.SourceTimezone == "" {
		state.SourceTimezone = timezone
	}
}

func gapImportDate(state *historicalImportState, target pluginsdk.UsageCollectionTargetV1, day string) {
	coverage := state.targetCoverage(target)
	coverage.Gaps = addImportDate(coverage.Gaps, day)
}

func recordImportFailureGap(state *historicalImportState, index *importIndex) {
	if state.Phase == importPhaseScanning {
		for _, key := range index.keys() {
			entry := index.entries[key]
			if entry != nil && !entry.removed {
				gapImportLifetime(state, entry.target)
			}
		}
		return
	}
	if state.Phase != importPhaseDaily {
		return
	}
	if state.DaysDone == 0 {
		for _, key := range index.keys() {
			entry := index.entries[key]
			if entry != nil && !entry.removed && entry.hasRange {
				coverage := state.targetCoverage(entry.target)
				coverage.Gaps = mergeImportIntervals(append(coverage.Gaps, historicalImportInterval{Start: entry.first, End: entry.last}))
			}
		}
		return
	}
	if state.NextDay == "" {
		return
	}
	for _, key := range index.keys() {
		entry := index.entries[key]
		if entry != nil && !entry.removed && entry.hasRange && state.NextDay >= entry.first && state.NextDay <= entry.last {
			gapImportDate(state, entry.target, state.NextDay)
		}
	}
}

func seedReleasedImportCoverage(state *historicalImportState, index *importIndex) bool {
	if state.Phase != importPhaseDaily || state.DaysDone == 0 || len(state.TargetCoverage) > 0 {
		return false
	}
	completed := make([]historicalImportInterval, 0, len(state.Intervals))
	for _, interval := range state.Intervals {
		if state.NextDay == "" || state.NextDay > interval.End {
			completed = append(completed, interval)
			continue
		}
		if state.NextDay > interval.Start {
			completed = append(completed, historicalImportInterval{Start: interval.Start, End: importDayBefore(state.NextDay)})
		}
	}
	if len(completed) == 0 {
		return false
	}
	for _, key := range index.keys() {
		entry := index.entries[key]
		if entry == nil || entry.removed || !entry.hasRange {
			continue
		}
		coverage := state.targetCoverage(entry.target)
		for _, interval := range completed {
			start := interval.Start
			if entry.first > start {
				start = entry.first
			}
			end := interval.End
			if entry.last < end {
				end = entry.last
			}
			if start <= end {
				coverage.AcceptedRanges = append(coverage.AcceptedRanges, historicalImportInterval{Start: start, End: end})
			}
		}
		coverage.AcceptedRanges = mergeImportIntervals(coverage.AcceptedRanges)
		coverage.LifetimeAccepted = true
	}
	state.LifetimeAccepted = true
	return true
}

func importETASeconds(state historicalImportState) (int64, bool) {
	if state.DaysDone < minImportETADays || state.DaysTotal <= state.DaysDone || state.DaySecondsTotal <= 0 {
		return 0, false
	}
	average := state.DaySecondsTotal / int64(state.DaysDone)
	return average * int64(state.DaysTotal-state.DaysDone), true
}

func importJSONResponse(status int, body any) (*pluginsdk.PluginActionResponse, error) {
	if state, ok := body.(historicalImportState); ok {
		body = publicImportView(state)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &pluginsdk.PluginActionResponse{Status: status, Headers: jsonHeaders(), Body: encoded}, nil
}

func (p *plugin) importStateResponse(ctx context.Context, status int, state historicalImportState) (*pluginsdk.PluginActionResponse, error) {
	view := publicImportView(state)
	view.CollectionEnabled, view.CollectionSettingKnown = p.collectionSetting(ctx)
	reconciliation, imported, collected, gaps, err := p.reconciliationStatusForWorkspace(ctx, state.WorkspaceID, state)
	if err != nil {
		return nil, err
	}
	view.Reconciliation = reconciliation
	view.ImportedRanges = imported
	view.CollectedRanges = collected
	view.CoverageGaps = gaps
	if len(collected) > 0 {
		view.CollectionStartedAt = collected[0].Start
	}
	return importJSONResponse(status, view)
}

func (p *plugin) loadHistoricalImportState(ctx context.Context, workspaceID string) (historicalImportState, bool, error) {
	host := p.Host()
	if host == nil {
		return historicalImportState{}, false, errors.New("host unavailable")
	}
	value, found, err := host.GetState(ctx, importStateScope, workspaceID, importStateKey)
	if err != nil || !found {
		return historicalImportState{}, found, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return historicalImportState{}, false, err
	}
	var state historicalImportState
	if err := json.Unmarshal(encoded, &state); err != nil {
		return historicalImportState{WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion, Status: importStatusNotStarted}, true, nil
	}
	state.WorkspaceID = workspaceID
	if state.SchemaVersion != importSchemaVersion {
		// A pre-release or unreadable checkpoint carries no resumable position.
		return historicalImportState{WorkspaceID: workspaceID, SchemaVersion: importSchemaVersion, Status: importStatusNotStarted}, true, nil
	}
	if state.Status == "" {
		state.Status = importStatusNotStarted
	}
	return state, true, nil
}

func (p *plugin) saveHistoricalImportState(ctx context.Context, workspaceID string, state historicalImportState) error {
	return p.writeHistoricalImportState(ctx, workspaceID, state, false)
}

func (p *plugin) writeHistoricalImportState(ctx context.Context, workspaceID string, state historicalImportState, starting bool) error {
	p.importStateMu.Lock()
	defer p.importStateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.historicalImportRunRevoked(workspaceID, state.RunID) {
		return context.Canceled
	}
	if !starting {
		old, found, err := p.loadHistoricalImportState(ctx, workspaceID)
		if err != nil {
			return err
		}
		if found && ((old.RunID != "" && old.RunID != state.RunID) || (old.Status == importStatusCancelled && state.Status != importStatusCancelled)) {
			return context.Canceled
		}
	}
	return p.writeHistoricalImportStateValue(ctx, workspaceID, state)
}

func (p *plugin) historicalImportRunRevoked(workspaceID, runID string) bool {
	p.importRevokedMu.Lock()
	defer p.importRevokedMu.Unlock()
	return p.importRevoked[stableUsageID(workspaceID, runID)]
}

func (p *plugin) markHistoricalImportRunRevoked(workspaceID, runID string) {
	p.importRevokedMu.Lock()
	defer p.importRevokedMu.Unlock()
	if p.importRevoked == nil {
		p.importRevoked = make(map[string]bool)
	}
	p.importRevoked[stableUsageID(workspaceID, runID)] = true
}

func (p *plugin) writeHistoricalImportStateValue(ctx context.Context, workspaceID string, state historicalImportState) error {
	host := p.Host()
	if host == nil {
		return errors.New("host unavailable")
	}
	state.WorkspaceID = workspaceID
	if err := validatePendingHistoricalImportStateSize(state); err != nil {
		return err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return err
	}
	return host.SetState(ctx, importStateScope, workspaceID, importStateKey, value)
}

func validatePendingHistoricalImportStateSize(state historicalImportState) error {
	if state.PendingOwnershipSeal == nil {
		return nil
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(encoded) > maxPendingOwnershipBytes {
		return errors.New("pending historical import checkpoint exceeds the Host state transport budget")
	}
	return nil
}

// importQueueEntry is the plugin-scope start-order queue.
type importQueueEntry struct {
	WorkspaceIDs []string `json:"workspace_ids"`
}

func (p *plugin) readImportQueue(ctx context.Context) ([]string, error) {
	host := p.Host()
	if host == nil {
		return nil, errors.New("host unavailable")
	}
	value, found, err := host.GetState(ctx, importQueueScope, importQueueID, importQueueKey)
	if err != nil || !found {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var queue importQueueEntry
	if err := json.Unmarshal(encoded, &queue); err != nil {
		return nil, err
	}
	return queue.WorkspaceIDs, nil
}

func (p *plugin) writeImportQueue(ctx context.Context, workspaceIDs []string) error {
	host := p.Host()
	if host == nil {
		return errors.New("host unavailable")
	}
	encoded, err := json.Marshal(importQueueEntry{WorkspaceIDs: workspaceIDs})
	if err != nil {
		return err
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return err
	}
	return host.SetState(ctx, importQueueScope, importQueueID, importQueueKey, value)
}

func containsImportWorkspace(queue []string, workspaceID string) bool {
	for _, candidate := range queue {
		if candidate == workspaceID {
			return true
		}
	}
	return false
}

func (p *plugin) appendImportQueueLocked(ctx context.Context, workspaceID string) error {
	queue, err := p.readImportQueue(ctx)
	if err != nil {
		return err
	}
	if containsImportWorkspace(queue, workspaceID) {
		return nil
	}
	return p.writeImportQueue(ctx, append(queue, workspaceID))
}

func (p *plugin) removeImportQueueEntryLocked(ctx context.Context, workspaceID string) error {
	queue, err := p.readImportQueue(ctx)
	if err != nil || !containsImportWorkspace(queue, workspaceID) {
		return err
	}
	kept := make([]string, 0, len(queue))
	for _, candidate := range queue {
		if candidate != workspaceID {
			kept = append(kept, candidate)
		}
	}
	return p.writeImportQueue(ctx, kept)
}

// resumeHistoricalImports starts the queue head after startup cleanup. A queue
// entry can outlive workspace access, so each entry is reauthorized first.
func (p *plugin) resumeHistoricalImports() {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	p.startNextImportLocked()
}

func (p *plugin) startNextImportLocked() {
	if p.importShuttingDown || p.importActive != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.hostRead)
	defer cancel()
	queue, err := p.readImportQueue(ctx)
	if err != nil {
		log.Printf("session-cost import queue: %v", err)
		return
	}
	for len(queue) > 0 {
		workspaceID := queue[0]
		state, found, err := p.authorizedHistoricalImportState(ctx, workspaceID)
		if err != nil {
			log.Printf("session-cost import queue authorization: %v", err)
			return
		}
		if !found || (state.Status != importStatusQueued && state.Status != importStatusRunning && state.Status != importStatusPreparing) {
			queue = queue[1:]
			if err := p.writeImportQueue(ctx, queue); err != nil {
				log.Printf("session-cost import queue: %v", err)
			}
			continue
		}
		runID := state.RunID
		if runID == "" {
			runID = rand.Text()
			state.RunID = runID
			state.Status = importStatusRunning
			if err := p.writeHistoricalImportState(ctx, workspaceID, state, true); err != nil {
				log.Printf("session-cost import resume: %v", err)
				return
			}
		}
		runCtx, cancelRun := context.WithCancel(context.Background())
		p.importActive = &activeImportRun{workspaceID: workspaceID, runID: runID, cancel: cancelRun}
		go p.runHistoricalImportRun(runCtx, workspaceID, runID)
		return
	}
}
