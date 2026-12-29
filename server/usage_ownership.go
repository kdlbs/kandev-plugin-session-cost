package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

var errUsageOwnershipPending = errors.New("a retained usage ownership generation is already running")
var errUsageOwnershipPublicationPending = errors.New("usage ownership generation is awaiting Host publication")
var errUsageOwnershipAuthorizationChanged = errors.New("usage ownership grants changed during collection")
var errUsageOwnershipLegacyReconstructionRequired = errors.New("saved usage needs an explicit historical reconstruction")
var errUsageOwnershipIncomplete = errors.New("saved usage reconstruction is incomplete")

const ownershipTargetPageSize = int32(50)

func (p *plugin) ownershipSourceReady(ctx context.Context) bool {
	if p.Host() == nil || p.configuredCommand(ctx) != "" || len(embeddedSourceReader) == 0 {
		return false
	}
	_, ok := pluginsdk.HostUsageOwnership(p.Host())
	return ok
}

type usageOwnershipTargetSnapshot struct {
	Targets            []pluginsdk.UsageCollectionTargetV1
	SnapshotID         string
	SnapshotUpperBound int64
}

type sourceOwnershipReconstruction struct {
	Clients        map[string]string
	Batch          *importBatch
	Requested      bool
	ProvenBindings map[string]sourceOwnershipLegacyProof
	Pending        *pendingOwnershipSeal
	PersistPending func(pendingOwnershipSeal) error
	ClearPending   func(pendingOwnershipSeal) error
}

type sourceOwnershipLegacyProof struct {
	ExternalSessionIDHash string
	DailyCoverage         []pluginsdk.UsageOwnershipDayRangeV1
}

func (p *plugin) persistOwnershipUsage(
	ctx context.Context,
	workspaceID string,
	requested *pluginsdk.UsageCollectionTargetV1,
	coverage usageCoverage,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
) error {
	return p.persistOwnershipUsageWithReader(ctx, workspaceID, requested, coverage, forceReplace, priority, timeout, embeddedSourceReader, p.sourceReaderRunner(priority, timeout))
}

func (p *plugin) persistOwnershipUsageWithReader(
	ctx context.Context,
	workspaceID string,
	requested *pluginsdk.UsageCollectionTargetV1,
	coverage usageCoverage,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
	readerBinary []byte,
	run runner,
) error {
	stream, err := p.collectOwnershipUsageWithReader(ctx, workspaceID, requested, admittedOwnershipBindings(requested), coverage, nil, forceReplace, priority, timeout, readerBinary, run)
	if err == nil {
		err = p.completePendingOwnershipSeal(ctx, workspaceID, stream)
	}
	return err
}

func (p *plugin) collectOwnershipUsage(
	ctx context.Context,
	workspaceID string,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
) (sourceOwnershipStreamResult, error) {
	stream, err := p.collectOwnershipUsageOnSnapshotPending(ctx, workspaceID, nil, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout)
	if err == nil {
		err = p.completePendingOwnershipSeal(ctx, workspaceID, stream)
	}
	return stream, err
}

func (p *plugin) collectOwnershipUsageOnSnapshot(
	ctx context.Context,
	workspaceID string,
	snapshot *usageOwnershipTargetSnapshot,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
) (sourceOwnershipStreamResult, error) {
	stream, err := p.collectOwnershipUsageOnSnapshotPending(ctx, workspaceID, snapshot, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout)
	if err == nil {
		err = p.completePendingOwnershipSeal(ctx, workspaceID, stream)
	}
	return stream, err
}

func (p *plugin) collectOwnershipUsageOnSnapshotPending(
	ctx context.Context,
	workspaceID string,
	snapshot *usageOwnershipTargetSnapshot,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
) (sourceOwnershipStreamResult, error) {
	return p.collectOwnershipUsageOnSnapshotWithReconstruction(ctx, workspaceID, snapshot, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout, nil)
}

func (p *plugin) collectOwnershipUsageOnSnapshotWithReconstruction(
	ctx context.Context,
	workspaceID string,
	snapshot *usageOwnershipTargetSnapshot,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
	reconstruction *sourceOwnershipReconstruction,
) (sourceOwnershipStreamResult, error) {
	return p.collectOwnershipUsageOnSnapshotWithReader(ctx, workspaceID, snapshot, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout, embeddedSourceReader, p.sourceReaderRunner(priority, timeout), reconstruction)
}

func (p *plugin) collectOwnershipUsageWithReader(
	ctx context.Context,
	workspaceID string,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
	readerBinary []byte,
	run runner,
) (sourceOwnershipStreamResult, error) {
	return p.collectOwnershipUsageOnSnapshotWithReader(ctx, workspaceID, nil, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout, readerBinary, run, nil)
}

func (p *plugin) collectOwnershipUsageOnSnapshotWithReader(
	ctx context.Context,
	workspaceID string,
	expectedSnapshot *usageOwnershipTargetSnapshot,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
	readerBinary []byte,
	run runner,
	reconstruction *sourceOwnershipReconstruction,
) (sourceOwnershipStreamResult, error) {
	var batch *importBatch
	if reconstruction != nil {
		batch = reconstruction.Batch
	}
	budget := timeout
	if batch != nil {
		budget = -1
	}
	result, err := p.ownershipCoordinator().submit(ctx, priority, budget, "", func(runCtx context.Context) (any, error) {
		if batch != nil {
			scoped, stop := batch.watch(runCtx, timeout)
			defer stop()
			runCtx = scoped
		}
		return p.collectOwnershipUsageOnSnapshotNow(runCtx, workspaceID, expectedSnapshot, requested, admittedBindings, coverage, coverageOverrides, forceReplace, priority, timeout, readerBinary, run, reconstruction)
	})
	if err != nil {
		if stream, ok := result.(sourceOwnershipStreamResult); ok {
			return stream, err
		}
		return sourceOwnershipStreamResult{}, err
	}
	stream, ok := result.(sourceOwnershipStreamResult)
	if !ok {
		return sourceOwnershipStreamResult{}, errors.New("usage ownership coordinator returned an invalid result")
	}
	return stream, nil
}

func (p *plugin) enqueueOwnershipRefresh(workspaceID string, requested *pluginsdk.UsageCollectionTargetV1, client string) error {
	if workspaceID == "" || requested == nil || requested.SubjectBinding == "" {
		return errors.New("usage ownership workspace and target are required")
	}
	scope := ownershipRefreshScope(workspaceID, *requested, client)
	return p.ownershipCoordinator().enqueueDetached(reportPriorityInteractive, reportTimeout, scope, func(ctx context.Context) (any, error) {
		result, err := p.collectOwnershipUsageOnSnapshotNow(
			ctx, workspaceID, nil, requested, admittedOwnershipBindings(requested), usageCoverage{}, nil, false,
			reportPriorityInteractive, reportTimeout, embeddedSourceReader, p.sourceReaderRunner(reportPriorityInteractive, reportTimeout),
			&sourceOwnershipReconstruction{Clients: map[string]string{sourceOwnershipTargetKey(*requested): client}},
		)
		if err == nil {
			err = p.completePendingOwnershipSeal(ctx, workspaceID, result)
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, errUsageCollectionDisabled) {
			p.recordRefresh(scope, result.Targets[sourceOwnershipTargetKey(*requested)].Status, err)
		}
		return result, err
	})
}

func ownershipRefreshScope(workspaceID string, target pluginsdk.UsageCollectionTargetV1, client string) string {
	return "interactive:" + stableUsageID("ownership-refresh-v2", workspaceID, sourceOwnershipTargetKey(target), client)
}

// Canonical amounts stay in the Host. Only cache completion times and error
// codes so an unchanged publication cannot restart collection on every poll.
type refreshObservation struct {
	at   time.Time
	code string
}

func (p *plugin) recordRefresh(scope string, status sourceTargetStatus, err error) {
	entry := refreshObservation{at: p.now()}
	if err != nil {
		entry.code = classifyReportError(context.Background(), err)
		if errors.Is(err, errUsageSourceUnavailable) {
			switch status {
			case sourceTargetMissing:
				entry.code = "source_missing"
			case sourceTargetUnsupported:
				entry.code = "source_unsupported"
			}
		}
	}
	p.ownershipMu.Lock()
	defer p.ownershipMu.Unlock()
	if p.ownershipClosed {
		return
	}
	if p.refreshIndex == nil {
		p.refreshIndex = make(map[string]refreshObservation)
	}
	p.refreshIndex[scope] = entry
	if len(p.refreshIndex) > usageEstimateCacheLimit {
		oldest := ""
		for k, v := range p.refreshIndex {
			if k != scope && (oldest == "" || v.at.Before(p.refreshIndex[oldest].at)) {
				oldest = k
			}
		}
		delete(p.refreshIndex, oldest)
	}
}

func (p *plugin) recentRefresh(scope string) (refreshObservation, bool) {
	p.ownershipMu.Lock()
	defer p.ownershipMu.Unlock()
	entry, ok := p.refreshIndex[scope]
	ttl := usageEstimateSuccessTTL
	if entry.code != "" {
		ttl = defaultFailureCooldown
	}
	return entry, ok && p.now().Before(entry.at.Add(ttl))
}

func (p *plugin) ownershipRefreshPendingResponse(saved *sessionCostResponse, hasSaved bool, sessionID string, warn, high float64) *sessionCostResponse {
	if hasSaved && saved != nil {
		pending := *saved
		pending.Stale = true
		pending.ReportState = reportStatePending
		pending.ReportError = ""
		pending.CanonicalPending = true
		pending.ProjectionPending = true
		return &pending
	}
	pending := p.canonicalReadFailure(sessionID, warn, high)
	pending.ReportState = reportStatePending
	pending.ReportError = ""
	pending.CanonicalPending = true
	pending.ProjectionPending = true
	return pending
}

func (p *plugin) collectOwnershipUsageOnSnapshotNow(
	ctx context.Context,
	workspaceID string,
	expectedSnapshot *usageOwnershipTargetSnapshot,
	requested *pluginsdk.UsageCollectionTargetV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	coverageOverrides map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	forceReplace bool,
	priority reportPriority,
	timeout time.Duration,
	readerBinary []byte,
	run runner,
	reconstruction *sourceOwnershipReconstruction,
) (sourceOwnershipStreamResult, error) {
	if err := ctx.Err(); err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	if workspaceID == "" {
		return sourceOwnershipStreamResult{}, errors.New("usage ownership workspace is unavailable")
	}
	if err := p.ensureUsageStatePrivacy(ctx); err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	api, ok := pluginsdk.HostUsageOwnership(p.Host())
	if !ok {
		return sourceOwnershipStreamResult{}, errUsageHistoryUnsupported
	}
	if reconstruction == nil {
		reconstruction = &sourceOwnershipReconstruction{}
	}
	if reconstruction.Pending != nil {
		if err := reconstruction.Pending.validate(workspaceID); err != nil {
			return sourceOwnershipStreamResult{}, err
		}
		if expectedSnapshot != nil && (reconstruction.Pending.SnapshotID != expectedSnapshot.SnapshotID ||
			reconstruction.Pending.SnapshotUpperBound != expectedSnapshot.SnapshotUpperBound) {
			return sourceOwnershipStreamResult{}, errUsageScopeChanged
		}
		return retryPendingOwnershipSeal(ctx, api, *reconstruction.Pending)
	}
	if reconstruction.PersistPending == nil {
		reconstruction.PersistPending = func(pending pendingOwnershipSeal) error {
			return p.savePendingOwnershipSeal(ctx, workspaceID, pending)
		}
	}
	if reconstruction.ClearPending == nil {
		reconstruction.ClearPending = func(pending pendingOwnershipSeal) error {
			return p.deletePendingOwnershipSeal(ctx, workspaceID, pending)
		}
	}
	pending, hasPending, pendingErr := p.loadPendingOwnershipSeal(ctx, workspaceID)
	if pendingErr != nil {
		return sourceOwnershipStreamResult{}, pendingErr
	}
	if !p.collectionEnabled(ctx) {
		if hasPending {
			stream, retryErr := retryPendingOwnershipSeal(ctx, api, pending)
			if retryErr == nil {
				if clearErr := reconstruction.ClearPending(pending); clearErr != nil {
					return stream, clearErr
				}
				return stream, errUsageCollectionDisabled
			}
			if discardPendingOwnershipSeal(retryErr) {
				_ = reconstruction.ClearPending(pending)
			}
			return stream, retryErr
		}
		return sourceOwnershipStreamResult{}, errUsageCollectionDisabled
	}
	if coverage.Date != "" && coverage.Timezone == "" {
		return sourceOwnershipStreamResult{}, errors.New("cannot resolve source timezone; set TZ to an IANA timezone before dated collection")
	}
	reader, err := usageHistory(p.Host())
	if err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	var snapshot usageOwnershipTargetSnapshot
	if expectedSnapshot == nil {
		snapshot, err = p.readOwnershipTargetSnapshot(ctx, reader, workspaceID)
	} else if expectedSnapshot.Targets != nil {
		snapshot = *expectedSnapshot
	} else {
		snapshot, err = p.readOwnershipTargetSnapshotAt(ctx, reader, workspaceID, *expectedSnapshot)
	}
	if err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	if requested != nil {
		found := false
		for _, current := range snapshot.Targets {
			if current.SubjectBinding != requested.SubjectBinding {
				continue
			}
			if !eligibleUsageSource(current) {
				return sourceOwnershipStreamResult{}, errUsageSourceUnavailable
			}
			if sourceOwnershipTargetKey(current) != sourceOwnershipTargetKey(*requested) {
				return sourceOwnershipStreamResult{}, errUsageScopeChanged
			}
			found = true
			break
		}
		if !found {
			return sourceOwnershipStreamResult{}, errUsageScopeChanged
		}
	}
	coverageByBinding, err := p.usageOwnershipDailyCoverage(ctx, workspaceID)
	if err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	for binding, ranges := range coverageOverrides {
		merged, mergeErr := mergeOwnershipDayRanges(coverageByBinding[binding], ranges)
		if mergeErr != nil {
			return sourceOwnershipStreamResult{}, mergeErr
		}
		coverageByBinding[binding] = merged
	}
	if admittedBindings == nil {
		admittedBindings = make(map[string]struct{})
	}
	if requested != nil {
		admittedBindings[requested.SubjectBinding] = struct{}{}
	}
	targets, err := sourceOwnershipTargetsFromSnapshot(snapshot.Targets, coverageByBinding, admittedBindings, coverage, forceReplace)
	if err != nil {
		return sourceOwnershipStreamResult{}, err
	}
	for i := range targets {
		if client := reconstruction.Clients[targets[i].SessionID]; client != "" {
			if targets[i].Client != "" && targets[i].Client != client {
				return sourceOwnershipStreamResult{}, errUsageScopeChanged
			}
			targets[i].Client = client
		}
	}
	if reconstruction.Batch == nil && !reconstruction.Requested {
		preserveUnadmittedOwnershipSources(targets)
	}
	if hasPending {
		matches := pendingOwnershipMatchesTargets(pending, targets)
		if expectedSnapshot != nil && (snapshot.SnapshotID != pending.SnapshotID || snapshot.SnapshotUpperBound != pending.SnapshotUpperBound) {
			matches = false
		}
		stream, retryErr := retryPendingOwnershipSeal(ctx, api, pending)
		if retryErr != nil {
			if discardPendingOwnershipSeal(retryErr) {
				_ = reconstruction.ClearPending(pending)
			}
			return stream, retryErr
		}
		if matches {
			if requested != nil {
				result, found := stream.Targets[sourceOwnershipTargetKey(*requested)]
				if !found || result.Status != sourceTargetReady {
					if clearErr := reconstruction.ClearPending(pending); clearErr != nil {
						return stream, clearErr
					}
					return stream, errUsageSourceUnavailable
				}
			}
			return stream, nil
		}
		if clearErr := reconstruction.ClearPending(pending); clearErr != nil {
			return stream, clearErr
		}
	}
	configuredCommand := p.configuredCommand(ctx)
	result, err := stageSourceOwnershipGenerationWithOptions(ctx, api, workspaceID, snapshot, targets, configuredCommand, run, readerBinary, reconstruction)
	if err != nil {
		if discardPendingOwnershipSeal(err) && reconstruction.ClearPending != nil {
			pending, found, loadErr := p.loadPendingOwnershipSeal(ctx, workspaceID)
			if loadErr == nil && found {
				_ = reconstruction.ClearPending(pending)
			}
		}
		return result, err
	}
	if requested != nil {
		read, found := result.Targets[sourceOwnershipTargetKey(*requested)]
		if !found || read.Status != sourceTargetReady {
			return result, errUsageSourceUnavailable
		}
	}
	return result, nil
}

func discardPendingOwnershipSeal(err error) bool {
	return errors.Is(err, errUsageScopeChanged) || errors.Is(err, errUsageOwnershipAuthorizationChanged) || errors.Is(err, errUsageOwnershipIncomplete)
}

func (p *plugin) completePendingOwnershipSeal(ctx context.Context, workspaceID string, stream sourceOwnershipStreamResult) error {
	if stream.PendingSealGenerationID == "" {
		return nil
	}
	pending, found, err := p.loadPendingOwnershipSeal(ctx, workspaceID)
	if err != nil || !found {
		return err
	}
	if pending.GenerationID != stream.PendingSealGenerationID {
		return errUsageOwnershipPending
	}
	return p.deletePendingOwnershipSeal(ctx, workspaceID, pending)
}

func (p *plugin) readOwnershipTargetSnapshot(ctx context.Context, reader pluginsdk.UsageHistoryReader, workspaceID string) (usageOwnershipTargetSnapshot, error) {
	if err := p.retainWorkspaceUsageSnapshots(ctx, workspaceID); err != nil {
		return usageOwnershipTargetSnapshot{}, err
	}
	query := pluginsdk.UsageCollectionTargetQueryV1{WorkspaceID: workspaceID, Limit: ownershipTargetPageSize}
	page, err := p.readUsageTargetPageResumingPreparation(ctx, reader, query, 0)
	if err != nil {
		return usageOwnershipTargetSnapshot{}, err
	}
	return p.readOwnershipTargetSnapshotPages(ctx, reader, query, page)
}

func (p *plugin) readOwnershipTargetSnapshotAt(ctx context.Context, reader pluginsdk.UsageHistoryReader, workspaceID string, expected usageOwnershipTargetSnapshot) (usageOwnershipTargetSnapshot, error) {
	if expected.SnapshotID == "" {
		return usageOwnershipTargetSnapshot{}, errors.New("usage ownership snapshot is unavailable")
	}
	query := pluginsdk.UsageCollectionTargetQueryV1{
		WorkspaceID: workspaceID, SnapshotID: expected.SnapshotID, Limit: ownershipTargetPageSize,
	}
	page, err := p.readUsageTargetPage(ctx, reader, query, expected.SnapshotUpperBound)
	if err != nil {
		return usageOwnershipTargetSnapshot{}, err
	}
	return p.readOwnershipTargetSnapshotPages(ctx, reader, query, page)
}

func (p *plugin) readOwnershipTargetSnapshotPages(
	ctx context.Context,
	reader pluginsdk.UsageHistoryReader,
	query pluginsdk.UsageCollectionTargetQueryV1,
	page pluginsdk.UsageCollectionTargetPageV1,
) (usageOwnershipTargetSnapshot, error) {
	snapshot := usageOwnershipTargetSnapshot{SnapshotID: page.SnapshotID, SnapshotUpperBound: page.SnapshotUpperBound}
	var err error
	for {
		snapshot.Targets = append(snapshot.Targets, page.Targets...)
		if len(snapshot.Targets) > pluginsdk.UsageOwnershipMaxSourcesV1 {
			return usageOwnershipTargetSnapshot{}, errors.New("usage ownership target inventory exceeds its source limit")
		}
		if !page.HasMore {
			break
		}
		query.SnapshotID = snapshot.SnapshotID
		query.Cursor = page.NextCursor
		page, err = p.readUsageTargetPage(ctx, reader, query, snapshot.SnapshotUpperBound)
		if err != nil {
			return usageOwnershipTargetSnapshot{}, err
		}
	}
	return snapshot, nil
}

func (p *plugin) usageOwnershipDailyCoverage(ctx context.Context, workspaceID string) (map[string][]pluginsdk.UsageOwnershipDayRangeV1, error) {
	imported, _, err := p.authorizedHistoricalImportState(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	checkpoint, _, err := p.loadReconciliationCheckpoint(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	ranges := make(map[string][]pluginsdk.UsageOwnershipDayRangeV1)
	for _, target := range imported.TargetCoverage {
		if target.BindingHash == "" || len(target.AcceptedRanges) == 0 {
			continue
		}
		if imported.SourceTimezone == "" {
			return nil, errors.New("imported daily coverage is missing its persisted source timezone")
		}
		for _, interval := range target.AcceptedRanges {
			ranges[target.BindingHash] = append(ranges[target.BindingHash], pluginsdk.UsageOwnershipDayRangeV1{
				StartDay: interval.Start, EndDay: interval.End, SourceTimezone: imported.SourceTimezone,
			})
		}
	}
	for _, binding := range checkpoint.Bindings {
		if binding.BindingHash == "" || len(binding.CollectedRanges) == 0 {
			continue
		}
		if binding.SourceTimezone == "" {
			return nil, errors.New("collected daily coverage is missing its persisted source timezone")
		}
		for _, interval := range binding.CollectedRanges {
			ranges[binding.BindingHash] = append(ranges[binding.BindingHash], pluginsdk.UsageOwnershipDayRangeV1{
				StartDay: interval.Start, EndDay: interval.End, SourceTimezone: binding.SourceTimezone,
			})
		}
	}
	for binding, values := range ranges {
		merged, err := mergeOwnershipDayRanges(nil, values)
		if err != nil {
			return nil, err
		}
		ranges[binding] = merged
	}
	return ranges, nil
}

func sourceOwnershipTargetsFromSnapshot(
	current []pluginsdk.UsageCollectionTargetV1,
	coverageByBinding map[string][]pluginsdk.UsageOwnershipDayRangeV1,
	admittedBindings map[string]struct{},
	coverage usageCoverage,
	forceReplace bool,
) ([]sourceOwnershipTarget, error) {
	result := make([]sourceOwnershipTarget, 0, len(current))
	for _, target := range current {
		if target.SubjectBinding == "" {
			return nil, errors.New("authorized source target is missing its Host binding")
		}
		prior := target.PriorOwnershipSource
		_, admitted := admittedBindings[target.SubjectBinding]
		if prior == nil && !admitted {
			continue
		}
		if !eligibleUsageSource(target) && prior == nil {
			continue
		}
		key := sourceOwnershipTargetKey(target)
		transcriptID := ""
		if eligibleUsageSource(target) && target.ExternalSessionID != nil {
			transcriptID = *target.ExternalSessionID
		}
		if transcriptID == "" && prior == nil {
			continue
		}
		var priorSource *sourceOwnershipPriorSource
		if prior != nil {
			priorSource = &sourceOwnershipPriorSource{
				SourceOrderRank: prior.SourceOrderRank, SourceFingerprint: prior.SourceFingerprint,
				ReaderSemanticsVersion: prior.ReaderSemanticsVersion, SourceRevision: prior.SourceRevision,
			}
		}
		var dailyCoverage []pluginsdk.UsageOwnershipDayRangeV1
		if admitted {
			dailyCoverage = append([]pluginsdk.UsageOwnershipDayRangeV1(nil), coverageByBinding[reconciliationBindingHash(target)]...)
		}
		if admitted && coverage.Date != "" {
			additional := pluginsdk.UsageOwnershipDayRangeV1{StartDay: coverage.Date, EndDay: coverage.Date, SourceTimezone: coverage.Timezone}
			var err error
			dailyCoverage, err = mergeOwnershipDayRanges(dailyCoverage, []pluginsdk.UsageOwnershipDayRangeV1{additional})
			if err != nil {
				return nil, err
			}
		}
		client := registryClient(target)
		// Eligible prior sources still participate in ordering. Admission
		// controls claim replacement, not visibility during inventory.
		result = append(result, sourceOwnershipTarget{
			Client:    client,
			SessionID: key, TranscriptID: transcriptID, SubjectBinding: target.SubjectBinding,
			OwnershipSourceHandle: append([]byte(nil), target.OwnershipSourceHandle...), PriorOwnershipSource: priorSource,
			Admitted: admitted, DailyCoverage: dailyCoverage, ForceReplace: forceReplace && admitted && eligibleUsageSource(target),
		})
	}
	return result, nil
}

// preserveUnadmittedOwnershipSources hides transcripts that this pass does not
// collect. Their saved claims stay in the generation without a source read, so
// the cost of a pass follows the sessions that changed. Aliases of an admitted
// transcript stay visible because they share its source.
func preserveUnadmittedOwnershipSources(targets []sourceOwnershipTarget) {
	collected := make(map[string]bool)
	for _, target := range targets {
		if target.Admitted {
			collected[strings.ToLower(target.TranscriptID)] = true
		}
	}
	for i := range targets {
		target := &targets[i]
		if target.PriorOwnershipSource != nil && len(target.OwnershipSourceHandle) == pluginsdk.UsageOwnershipDigestSizeV1 &&
			!collected[strings.ToLower(target.TranscriptID)] {
			target.TranscriptID = ""
		}
	}
}

func admittedOwnershipBindings(target *pluginsdk.UsageCollectionTargetV1) map[string]struct{} {
	if target == nil || target.SubjectBinding == "" {
		return nil
	}
	return map[string]struct{}{target.SubjectBinding: {}}
}

func sourceOwnershipTargetKey(target pluginsdk.UsageCollectionTargetV1) string {
	return stableUsageID("source-ownership-target-v1", target.TaskID, stringValue(target.SessionID), target.SubjectBinding, stringValue(target.ExternalSessionID))
}

func stageSourceOwnershipGeneration(
	ctx context.Context,
	api pluginsdk.UsageOwnershipAPI,
	workspaceID string,
	snapshot usageOwnershipTargetSnapshot,
	targets []sourceOwnershipTarget,
	configuredCommand string,
	run runner,
	readerBinary []byte,
) (returnErr error) {
	_, returnErr = stageSourceOwnershipGenerationWithResult(ctx, api, workspaceID, snapshot, targets, configuredCommand, run, readerBinary)
	return returnErr
}

func stageSourceOwnershipGenerationWithResult(
	ctx context.Context,
	api pluginsdk.UsageOwnershipAPI,
	workspaceID string,
	snapshot usageOwnershipTargetSnapshot,
	targets []sourceOwnershipTarget,
	configuredCommand string,
	run runner,
	readerBinary []byte,
) (streamResult sourceOwnershipStreamResult, returnErr error) {
	return stageSourceOwnershipGenerationWithOptions(ctx, api, workspaceID, snapshot, targets, configuredCommand, run, readerBinary, nil)
}

func stageSourceOwnershipGenerationWithOptions(
	ctx context.Context,
	api pluginsdk.UsageOwnershipAPI,
	workspaceID string,
	snapshot usageOwnershipTargetSnapshot,
	targets []sourceOwnershipTarget,
	configuredCommand string,
	run runner,
	readerBinary []byte,
	reconstruction *sourceOwnershipReconstruction,
) (streamResult sourceOwnershipStreamResult, returnErr error) {
	reconstructLegacy := reconstruction != nil && reconstruction.Requested
	beginStarted := time.Now()
	var batch *importBatch
	if reconstruction != nil {
		batch = reconstruction.Batch
	}
	requestID := pluginsdk.NewUsageOwnershipRequestIDV1()
	if batch != nil {
		requestID = batch.cursor.Request
	}
	generation, err := api.BeginGeneration(ctx, pluginsdk.UsageOwnershipGenerationBeginRequestV1{
		RequestID: requestID, WorkspaceID: workspaceID,
		TargetSnapshotID: snapshot.SnapshotID, TargetSnapshotUpperBound: snapshot.SnapshotUpperBound,
		ReconstructLegacyObservations: reconstructLegacy,
	})
	if err != nil {
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "begin", Outcome: "failed", Err: err, Elapsed: time.Since(beginStarted)})
		return streamResult, err
	}
	beginErr := error(nil)
	if generation.Status != pluginsdk.UsageOwnershipStatusAcceptedV1 {
		if batch != nil && generation.Status == pluginsdk.UsageOwnershipStatusAbortedV1 {
			return streamResult, errInventoryChanged
		}
		beginErr = usageOwnershipStatusError(generation.Status, "Host did not accept usage ownership staging")
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "begin", Outcome: "failed", Err: beginErr, HostResult: generation.Status, Elapsed: time.Since(beginStarted)})
		return streamResult, beginErr
	}
	logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "begin", Outcome: "completed", HostResult: generation.Status, Elapsed: time.Since(beginStarted)})
	abortGeneration := true
	defer func() {
		if !abortGeneration {
			return
		}
		if batch != nil {
			batch.cursor.Rows = nil
		}
		abortCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = api.AbortGeneration(abortCtx, generation.GenerationID)
	}()
	if batch != nil {
		if batch.cursor.Generation != "" && batch.cursor.Generation != generation.GenerationID {
			return streamResult, errInventoryChanged
		}
		batch.cursor.Generation = generation.GenerationID
		if err := batch.progress(ctx, "inventory", 0, len(targets), streamResult); err != nil {
			return streamResult, err
		}
	}
	streamResult.LegacyReconstructionRequired = generation.LegacyReconstructionRequired
	if generation.LegacyReconstructionRequired {
		if !reconstructLegacy {
			return streamResult, errUsageOwnershipLegacyReconstructionRequired
		}
		targets = restrictTargetsForLegacyReconstruction(targets, reconstruction.ProvenBindings)
	}
	if len(generation.NamespaceKey) != pluginsdk.UsageOwnershipNamespaceKeySizeV1 {
		return streamResult, errors.New("Host returned an invalid usage ownership namespace key")
	}
	pages := make([]pluginsdk.UsageOwnershipManifestPageV1, 0)
	manifestPageIndex := uint32(0)
	lastHostResult := ""
	manifestSink := func(stageCtx context.Context, entries []sourceOwnershipManifestEntry) error {
		lastHostResult = ""
		if len(entries) == 0 || uint32(len(entries)) > generation.Limits.MaxSourcesPerPage || manifestPageIndex >= generation.Limits.MaxManifestPages {
			return errors.New("usage ownership manifest exceeds Host limits")
		}
		page := pluginsdk.UsageOwnershipManifestPageV1{
			GenerationID: generation.GenerationID, PageIndex: manifestPageIndex,
			Sources: make([]pluginsdk.UsageOwnershipSourceManifestV1, 0, len(entries)),
		}
		for _, entry := range entries {
			page.Sources = append(page.Sources, pluginsdk.UsageOwnershipSourceManifestV1{
				SourceHandle: append([]byte(nil), entry.SourceHandle...), SubjectBinding: entry.SubjectBinding,
				SourceOrderRank: entry.SourceOrderRank, SourceFingerprint: entry.SourceFingerprint,
				ReaderSemanticsVersion: entry.ReaderSemanticsVersion, Operation: entry.Operation,
				ExpectedClaimCount: entry.ExpectedClaimCount, ExpectedChunkCount: entry.ExpectedChunkCount,
				ExpectedPriorSourceRevision: entry.ExpectedPriorSourceRevision,
				DailyCoverage:               append([]pluginsdk.UsageOwnershipDayRangeV1(nil), entry.DailyCoverage...),
			})
		}
		if _, err := page.ComputeDigestV1(); err != nil {
			return err
		}
		result, err := api.StageManifestPage(stageCtx, page)
		if err != nil {
			lastHostResult = ""
			return err
		}
		lastHostResult = result.Status
		if batch != nil && batch.tick != nil {
			batch.tick()
		}
		if result.Status != pluginsdk.UsageOwnershipStatusAcceptedV1 || result.AcceptedPageIndex != manifestPageIndex {
			return usageOwnershipStatusError(result.Status, "Host did not acknowledge the usage ownership manifest page")
		}
		pages = append(pages, page)
		manifestPageIndex++
		return nil
	}
	claimSink := func(stageCtx context.Context, sourceChunk sourceOwnershipClaimChunk) error {
		lastHostResult = ""
		if sourceChunk.ChunkIndex > math.MaxUint32 {
			return errors.New("usage ownership claim chunk index exceeds the Host limit")
		}
		claims := make([]pluginsdk.UsageOwnershipClaimV1, 0, len(sourceChunk.Claims))
		for _, claim := range sourceChunk.Claims {
			mapped, err := sourceOwnershipClaimToSDK(claim)
			if err != nil {
				return err
			}
			claims = append(claims, mapped)
		}
		if uint32(len(claims)) > generation.Limits.MaxClaimsPerChunk {
			return errors.New("usage ownership claim chunk exceeds Host limits")
		}
		chunk := pluginsdk.UsageOwnershipClaimChunkV1{
			GenerationID: generation.GenerationID, SourceHandle: append([]byte(nil), sourceChunk.OwnershipSourceHandle...),
			SubjectBinding: sourceChunk.SubjectBinding, ChunkIndex: uint32(sourceChunk.ChunkIndex), Claims: claims,
		}
		if _, err := chunk.ComputeDigestV1(); err != nil {
			return err
		}
		result, err := api.StageClaimChunk(stageCtx, chunk)
		if err != nil {
			lastHostResult = ""
			return err
		}
		lastHostResult = result.Status
		if batch != nil && batch.tick != nil {
			batch.tick()
		}
		if result.Status != pluginsdk.UsageOwnershipStatusAcceptedV1 || result.AcceptedChunkIndex != chunk.ChunkIndex ||
			!bytesEqual(result.SourceHandle, chunk.SourceHandle) || result.SubjectBinding != chunk.SubjectBinding {
			return usageOwnershipStatusError(result.Status, "Host did not acknowledge the usage ownership claim chunk")
		}
		return nil
	}
	streamStarted := time.Now()
	stream, err := streamCombinedSourceOwnershipClaims(ctx, configuredCommand, run, targets, readerBinary, generation.NamespaceKey,
		sourceOwnershipMetadataLimit, claimSink, manifestSink, batch)
	stream.LegacyReconstructionRequired = generation.LegacyReconstructionRequired
	if err != nil {
		if context.Cause(ctx) == context.DeadlineExceeded {
			err = context.DeadlineExceeded
		}
		if batch != nil && len(batch.cursor.Rows) > 0 && !errors.Is(err, errInventoryChanged) && !errors.Is(err, errUsageScopeChanged) {
			abortGeneration = false

		}
		hostResult := ""
		if stream.FailureStage == "claim_stage" || stream.FailureStage == "manifest_stage" {
			hostResult = lastHostResult
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{
			Stage: stream.FailureStage, Outcome: "failed", Err: err, HostResult: hostResult,
			Elapsed: time.Since(streamStarted), Stream: stream,
		})
		return stream, err
	}
	logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{
		Stage: "reader_claims", Outcome: "completed", HostResult: lastHostResult,
		Elapsed: time.Since(streamStarted), Stream: stream,
	})
	if stream.SourceCount > generation.Limits.MaxSources || stream.ChunkCount > generation.Limits.MaxChunks ||
		stream.GenerationSize > generation.Limits.MaxGenerationBytes || uint32(len(pages)) > generation.Limits.MaxManifestPages {
		err := errors.New("usage ownership generation exceeds Host limits")
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "snapshot_coverage", Outcome: "failed", Err: err, Elapsed: 0, Stream: stream})
		return stream, err
	}
	readerAdmissions := make(map[string]struct{})
	for _, target := range targets {
		if target.Admitted {
			readerAdmissions[target.SubjectBinding] = struct{}{}
		}
	}
	coverageStarted := time.Now()
	if err := validateUsageOwnershipSnapshotCoverage(snapshot.Targets, targets, readerAdmissions, stream, pages); err != nil {
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "snapshot_coverage", Outcome: "failed", Err: err, Elapsed: time.Since(coverageStarted), Stream: stream})
		return stream, err
	}
	logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "snapshot_coverage", Outcome: "completed", Elapsed: time.Since(coverageStarted), Stream: stream})
	digest, err := pluginsdk.ComputeUsageOwnershipManifestDigestV1(pages)
	if err != nil {
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "snapshot_coverage", Outcome: "failed", Err: err, Stream: stream})
		return stream, err
	}
	var pendingCheckpoint *pendingOwnershipSeal
	if reconstruction != nil && reconstruction.PersistPending != nil {
		pending, pendingErr := newPendingOwnershipSeal(
			workspaceID, generation, snapshot, digest, uint32(len(pages)),
			pluginsdk.CountUsageOwnershipSourceHandlesV1(pages), stream, targets, reconstructLegacy,
		)
		if pendingErr != nil {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "failed", Err: pendingErr, Stream: stream})
			return stream, pendingErr
		}
		stream.PendingSealGenerationID = pending.GenerationID
		if pendingErr = reconstruction.PersistPending(pending); pendingErr != nil {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "failed", Err: pendingErr, Stream: stream})
			return stream, pendingErr
		}
		pendingCheckpoint = &pending
		abortGeneration = false
	}
	sealStarted := time.Now()
	seal, err := api.SealGeneration(ctx, pluginsdk.UsageOwnershipSealRequestV1{
		GenerationID: generation.GenerationID, ManifestPageCount: uint32(len(pages)),
		SourceCount: pluginsdk.CountUsageOwnershipSourceHandlesV1(pages), ManifestDigest: digest,
	})
	if err != nil {
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "failed", Err: err, Elapsed: time.Since(sealStarted), Stream: stream})
		// A failed response may follow a durable commit. Keep the generation for receipt recovery.
		abortGeneration = false
		receiptStarted := time.Now()
		receiptCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, generation.GenerationID)
		cancel()
		receiptStatus := receipt.Status
		if receipt.Receipt != nil {
			receiptStatus = receipt.Receipt.State
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "receipt_recovery", Outcome: diagnosticOutcomeForErr(receiptErr), Err: receiptErr, HostResult: receiptStatus, Elapsed: time.Since(receiptStarted), Stream: stream})
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, nil
		}
		if sealedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, errUsageOwnershipPublicationPending
		}
		if discardPendingOwnershipSeal(err) {
			abortCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = api.AbortGeneration(abortCtx, generation.GenerationID)
			cancel()
			if pendingCheckpoint != nil && reconstruction.ClearPending != nil {
				_ = reconstruction.ClearPending(*pendingCheckpoint)
			}
			abortGeneration = false
			return stream, err
		}
		return stream, errUsageOwnershipPublicationPending
	}
	switch seal.Status {
	case pluginsdk.UsageOwnershipStatusCommittedV1:
		abortGeneration = false
		if committedOwnershipSealMatches(seal, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "completed", HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
			return stream, nil
		}
		receiptStarted := time.Now()
		receiptCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, generation.GenerationID)
		cancel()
		receiptStatus := receipt.Status
		if receipt.Receipt != nil {
			receiptStatus = receipt.Receipt.State
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "receipt_recovery", Outcome: diagnosticOutcomeForErr(receiptErr), Err: receiptErr, HostResult: receiptStatus, Elapsed: time.Since(receiptStarted), Stream: stream})
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "completed", HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
			return stream, nil
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: errUsageOwnershipPublicationPending, HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
		return stream, errUsageOwnershipPublicationPending
	case pluginsdk.UsageOwnershipStatusSealedV1:
		abortGeneration = false
		receiptStarted := time.Now()
		receiptCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, generation.GenerationID)
		cancel()
		receiptStatus := receipt.Status
		if receipt.Receipt != nil {
			receiptStatus = receipt.Receipt.State
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "receipt_recovery", Outcome: diagnosticOutcomeForErr(receiptErr), Err: receiptErr, HostResult: receiptStatus, Elapsed: time.Since(receiptStarted), Stream: stream})
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "completed", HostResult: pluginsdk.UsageOwnershipStatusCommittedV1, Elapsed: time.Since(sealStarted), Stream: stream})
			return stream, nil
		}
		if sealedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: errUsageOwnershipPublicationPending, HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
			return stream, errUsageOwnershipPublicationPending
		}
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: errUsageOwnershipPublicationPending, HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
		return stream, errUsageOwnershipPublicationPending
	default:
		sealErr := usageOwnershipStatusError(seal.Status, "Host did not seal the complete usage ownership generation")
		logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "failed", Err: sealErr, HostResult: seal.Status, Elapsed: time.Since(sealStarted), Stream: stream})
		if pendingCheckpoint != nil {
			abortCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = api.AbortGeneration(abortCtx, generation.GenerationID)
			cancel()
			if reconstruction != nil && reconstruction.ClearPending != nil {
				_ = reconstruction.ClearPending(*pendingCheckpoint)
			}
			abortGeneration = false
		}
		return stream, sealErr
	}
}

func diagnosticOutcomeForErr(err error) string {
	if err != nil {
		return "failed"
	}
	return "completed"
}

func restrictTargetsForLegacyReconstruction(
	targets []sourceOwnershipTarget,
	provenBindings map[string]sourceOwnershipLegacyProof,
) []sourceOwnershipTarget {
	result := make([]sourceOwnershipTarget, 0, len(targets))
	for _, target := range targets {
		proof, proven := provenBindings[stableUsageID("usage-import-binding-v1", target.SubjectBinding)]
		if proven && target.TranscriptID != "" && proof.ExternalSessionIDHash != "" &&
			proof.ExternalSessionIDHash == usageSourceIdentityHash(target.TranscriptID) {
			target.Admitted = true
			target.ForceReplace = true
			target.DailyCoverage = append([]pluginsdk.UsageOwnershipDayRangeV1(nil), proof.DailyCoverage...)
			result = append(result, target)
			continue
		}
		if target.PriorOwnershipSource == nil {
			continue
		}
		target.Admitted = false
		target.ForceReplace = false
		target.DailyCoverage = nil
		result = append(result, target)
	}
	return result
}

func committedOwnershipSealMatches(
	seal pluginsdk.UsageOwnershipSealResultV1,
	generation pluginsdk.UsageOwnershipGenerationV1,
	manifestDigest []byte,
) bool {
	return seal.Status == pluginsdk.UsageOwnershipStatusCommittedV1 && committedOwnershipReceiptMatches(
		pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusFoundV1, Receipt: seal.Receipt},
		nil, generation, manifestDigest,
	)
}

func committedOwnershipReceiptMatches(
	result pluginsdk.UsageOwnershipReceiptResultV1,
	lookupErr error,
	generation pluginsdk.UsageOwnershipGenerationV1,
	manifestDigest []byte,
) bool {
	return ownershipReceiptMatches(result, lookupErr, generation, manifestDigest, pluginsdk.UsageOwnershipReceiptStateCommittedV1)
}

func sealedOwnershipReceiptMatches(
	result pluginsdk.UsageOwnershipReceiptResultV1,
	lookupErr error,
	generation pluginsdk.UsageOwnershipGenerationV1,
	manifestDigest []byte,
) bool {
	return ownershipReceiptMatches(result, lookupErr, generation, manifestDigest, pluginsdk.UsageOwnershipReceiptStateSealedV1)
}

func ownershipReceiptMatches(
	result pluginsdk.UsageOwnershipReceiptResultV1,
	lookupErr error,
	generation pluginsdk.UsageOwnershipGenerationV1,
	manifestDigest []byte,
	state string,
) bool {
	if lookupErr != nil || result.Status != pluginsdk.UsageOwnershipStatusFoundV1 || result.Receipt == nil {
		return false
	}
	receipt := result.Receipt
	if receipt.GenerationID != generation.GenerationID || receipt.ReceiptID == "" ||
		receipt.State != state || receipt.BaseScopeGeneration != generation.BaseScopeGeneration ||
		!bytesEqual(receipt.ManifestDigest, manifestDigest) {
		return false
	}
	if state == pluginsdk.UsageOwnershipReceiptStateCommittedV1 {
		return receipt.PublishedScopeGeneration != nil
	}
	return receipt.PublishedScopeGeneration == nil
}

func usageOwnershipStatusError(status, fallback string) error {
	switch status {
	case pluginsdk.UsageOwnershipStatusUnsupportedVersionV1:
		return errUsageHistoryUnsupported
	case pluginsdk.UsageOwnershipStatusScopeChangedV1:
		return errUsageScopeChanged
	case pluginsdk.UsageOwnershipStatusAuthorizationChangedV1:
		return errUsageOwnershipAuthorizationChanged
	case pluginsdk.UsageOwnershipStatusLegacyReconstructionRequiredV1:
		return errUsageOwnershipLegacyReconstructionRequired
	case pluginsdk.UsageOwnershipStatusIncompleteV1:
		return errUsageOwnershipIncomplete
	case pluginsdk.UsageOwnershipStatusConflictV1:
		return &usageWriteRejectedError{status: status}
	default:
		return errors.New(fallback)
	}
}

func validateUsageOwnershipSnapshotCoverage(
	snapshot []pluginsdk.UsageCollectionTargetV1,
	targets []sourceOwnershipTarget,
	admittedBindings map[string]struct{},
	stream sourceOwnershipStreamResult,
	pages []pluginsdk.UsageOwnershipManifestPageV1,
) error {
	byKey := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		byKey[target.SessionID] = struct{}{}
	}
	manifested := make(map[string]struct{})
	for _, page := range pages {
		for _, source := range page.Sources {
			manifested[stableUsageID("ownership-membership-v1", string(source.SourceHandle), source.SubjectBinding)] = struct{}{}
		}
	}
	for _, current := range snapshot {
		hasTranscript := current.ExternalSessionID != nil && *current.ExternalSessionID != ""
		if current.PriorOwnershipSource == nil && (!eligibleUsageSource(current) || !hasTranscript) {
			continue
		}
		if current.PriorOwnershipSource == nil {
			if _, admitted := admittedBindings[current.SubjectBinding]; !admitted {
				continue
			}
		}
		key := sourceOwnershipTargetKey(current)
		_, exists := byKey[key]
		if !exists {
			return errors.New("usage ownership reader inventory omitted a snapshot target")
		}
		result, exists := stream.Targets[key]
		if !exists {
			return errors.New("usage ownership reader did not resolve a snapshot target")
		}
		if eligibleUsageSource(current) && result.Status != sourceTargetReady && current.PriorOwnershipSource == nil {
			continue
		}
		if len(result.OwnershipSourceHandle) == 0 {
			if current.PriorOwnershipSource == nil && !eligibleUsageSource(current) {
				continue
			}
			return errors.New("usage ownership source has no opaque Host handle")
		}
		membership := stableUsageID("ownership-membership-v1", string(result.OwnershipSourceHandle), current.SubjectBinding)
		if _, exists := manifested[membership]; !exists {
			return errors.New("usage ownership manifest omitted an authorized source binding")
		}
	}
	return nil
}

func sourceOwnershipClaimToSDK(claim sourceOwnershipClaim) (pluginsdk.UsageOwnershipClaimV1, error) {
	if err := validateSourceOwnershipClaim(claim); err != nil {
		return pluginsdk.UsageOwnershipClaimV1{}, err
	}
	if claim.MessageCount <= 0 {
		return pluginsdk.UsageOwnershipClaimV1{}, errors.New("source ownership claim has an invalid message count")
	}
	tokens, err := sourceOwnershipTokenAmounts(claim.Tokens)
	if err != nil {
		return pluginsdk.UsageOwnershipClaimV1{}, err
	}
	if claim.PartialTokenTotal != nil {
		tokens = &pluginsdk.UsageTokenAmountsV1{
			CacheReadTokens: ptr(claim.Tokens.CacheRead),
			TotalTokens:     claim.PartialTokenTotal,
		}
	}
	costSource := ""
	switch claim.CostSource {
	case "Unknown":
		costSource = pluginsdk.UsageOwnershipCostUnknownV1
	case "ProviderReported":
		costSource = pluginsdk.UsageOwnershipCostProviderReportedV1
	case "Estimated":
		costSource = pluginsdk.UsageOwnershipCostEstimatedV1
	default:
		return pluginsdk.UsageOwnershipClaimV1{}, errors.New("source ownership claim contains an unsupported cost source")
	}
	if costSource == pluginsdk.UsageOwnershipCostUnknownV1 && claim.CostContribution != nil {
		return pluginsdk.UsageOwnershipClaimV1{}, errors.New("unknown source ownership cost includes an amount")
	}
	cost := &pluginsdk.UsageOwnershipCostV1{
		ExactUSD: claim.CostContribution, Source: costSource,
		PriceCoverageComplete: claim.PriceCoverageComplete,
	}
	if costSource == pluginsdk.UsageOwnershipCostEstimatedV1 {
		cost.PriceVersion = ownershipStringPointer(pinnedTokscale)
	}
	timezone := ""
	if claim.Date != nil {
		if claim.Timezone == nil || *claim.Timezone == "" {
			return pluginsdk.UsageOwnershipClaimV1{}, errors.New("dated source ownership claim is missing its source timezone")
		}
		timezone = *claim.Timezone
	}
	return pluginsdk.UsageOwnershipClaimV1{
		SourceOrdinal: claim.SourceOrdinal, MessageCount: uint64(claim.MessageCount), KeyPresent: claim.KeyPresent,
		KeyDigest: append([]byte(nil), claim.KeyDigest...), ModelGroup: claim.Model, RawModelID: claim.ModelID,
		ModelProvider: claim.ProviderID, Client: claim.Client, SourceDay: claim.Date, SourceTimezone: timezone,
		Undated: claim.Undated, Tokens: tokens, Cost: cost, ServiceTier: claim.ServiceTier,
	}, nil
}

func sourceOwnershipTokenAmounts(source sourceOwnershipTokens) (*pluginsdk.UsageTokenAmountsV1, error) {
	values := []int64{source.Input, source.Output, source.CacheRead, source.CacheWrite, source.Reasoning}
	for _, value := range values {
		if value < 0 {
			return nil, errors.New("source ownership claim has a negative token amount")
		}
	}
	var total *int64
	sum := int64(0)
	overflow := false
	for _, value := range values {
		if sum > math.MaxInt64-value {
			overflow = true
			break
		}
		sum += value
	}
	if !overflow {
		total = &sum
	}
	return &pluginsdk.UsageTokenAmountsV1{
		InputTokens: ptr(source.Input), OutputTokens: ptr(source.Output),
		CacheReadTokens: ptr(source.CacheRead), CacheWriteTokens: ptr(source.CacheWrite),
		ReasoningTokens: ptr(source.Reasoning), TotalTokens: total,
	}, nil
}

func ownershipStringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
