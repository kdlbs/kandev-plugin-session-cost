package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReconciliationFailureClassUsesOnlyAllowlistedStaticErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "preparing sentinel", err: errUsageTargetsPreparing, want: "target_preparing"},
		{name: "page validation", err: errors.New("Host changed the usage target snapshot"), want: "target_snapshot_changed"},
		{name: "SDK retention acknowledgment", err: status.Error(codes.FailedPrecondition, "the Host did not acknowledge snapshot retention"), want: "snapshot_retention_ack_missing"},
		{name: "unknown detail", err: status.Error(codes.Unknown, "private host detail"), want: "unclassified"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, reconciliationFailureClass(test.err))
		})
	}
}

func TestReconciliationDateWindowsUseSourceCalendarAcrossDST(t *testing.T) {
	location, err := time.LoadLocation("Europe/Lisbon")
	require.NoError(t, err)
	now := time.Date(2026, time.March, 29, 1, 15, 0, 0, location)

	require.Equal(t, "2026-03-23", reconciliationWindowStart(now, location, 7))
	require.Equal(t, "2026-03-29", reconciliationSourceDate(now, location))
}

func TestReconciliationModesStayInsideExistingCoverage(t *testing.T) {
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	imported := []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}, {Start: "2026-10-10", End: "2026-10-12"}}
	collected := []historicalImportInterval{{Start: "2026-10-08", End: "2026-10-12"}}
	retries := []historicalImportInterval{{Start: "2026-09-28", End: "2026-09-28"}}

	daily := reconciliationDates(reconcileModeDaily, imported, collected, retries, now, time.UTC)
	weekly := reconciliationDates(reconcileModeWeekly, imported, collected, retries, now, time.UTC)
	manual := reconciliationDates(reconcileModeManual, imported, collected, nil, now, time.UTC)
	rebuild := reconciliationDates(reconcileModeRebuild, imported, collected, nil, now, time.UTC)

	require.Equal(t, []string{"2026-09-28", "2026-10-08", "2026-10-09", "2026-10-10", "2026-10-11", "2026-10-12"}, daily)
	require.Equal(t, []string{"2026-09-28", "2026-10-01", "2026-10-02", "2026-10-03"}, weekly)
	require.Equal(t, []string{"2026-10-01", "2026-10-02", "2026-10-03", "2026-10-08", "2026-10-09", "2026-10-10", "2026-10-11", "2026-10-12"}, manual)
	require.Equal(t, manual, rebuild, "a rebuild rereads existing coverage without expanding it")
}

func TestReconciliationBeforeImportUsesCollectedCoverageOnly(t *testing.T) {
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	collected := []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-12"}}
	require.Empty(t, reconciliationDates(reconcileModeWeekly, nil, collected, nil, now, time.UTC), "weekly work cannot create historical coverage before import")
	require.Equal(t, []string{"2026-10-06", "2026-10-07", "2026-10-08", "2026-10-09", "2026-10-10", "2026-10-11", "2026-10-12"}, reconciliationDates(reconcileModeDaily, nil, collected, nil, now, time.UTC))
	require.Equal(t, []string{"2026-10-01", "2026-10-02", "2026-10-03", "2026-10-04", "2026-10-05", "2026-10-06", "2026-10-07", "2026-10-08", "2026-10-09", "2026-10-10", "2026-10-11", "2026-10-12"}, reconciliationDates(reconcileModeManual, nil, collected, nil, now, time.UTC))
}

func TestReconciliationScheduleCoalescesMissedDeadlines(t *testing.T) {
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	checkpoint := reconciliationCheckpoint{
		NextDailyAt:  now.Add(-48 * time.Hour).Format(time.RFC3339Nano),
		NextWeeklyAt: now.Add(-9 * 24 * time.Hour).Format(time.RFC3339Nano),
	}

	require.Equal(t, reconcileModeDaily, dueReconciliationMode(checkpoint, now))
	advanceReconciliationSchedule(&checkpoint, reconcileModeDaily, now)
	require.Equal(t, now.Add(24*time.Hour).Format(time.RFC3339Nano), checkpoint.NextDailyAt)
	require.Equal(t, reconcileModeWeekly, dueReconciliationMode(checkpoint, now), "a missed weekly deadline is run once after the daily catch-up")
	advanceReconciliationSchedule(&checkpoint, reconcileModeWeekly, now)
	require.Equal(t, now.Add(7*24*time.Hour).Format(time.RFC3339Nano), checkpoint.NextWeeklyAt)
	require.Empty(t, dueReconciliationMode(checkpoint, now))
}

func TestResumeUsageReconciliationsSeedsMissingTimersFromImportedCoverage(t *testing.T) {
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	fixture := &reconciliationFixture{target: testTarget()}
	p := reconciliationPlugin(t, fixture, now)
	seedReconciliationImport(t, p, fixture.target, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}}, "sha256:source")
	require.NoError(t, p.rememberReconcileWorkspace(context.Background(), "ws"))

	p.resumeUsageReconciliations()
	checkpoint, found, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, now.Add(reconcileDailyInterval).Format(time.RFC3339Nano), checkpoint.NextDailyAt)
	require.Equal(t, now.Add(reconcileWeeklyInterval).Format(time.RFC3339Nano), checkpoint.NextWeeklyAt)
	require.Empty(t, checkpoint.Mode, "seeding the timers must not start a reconciliation")
}

type reconciliationFixture struct {
	target         pluginsdk.UsageCollectionTargetV1
	metadataStatus sourceTargetStatus
	fingerprint    string
	daily          []sessionModelEntry
	currentAllowed bool
	metadataReads  int
	parsedReads    int
	writes         []pluginsdk.UsageObservationV1
	queries        []pluginsdk.UsageCollectionTargetQueryV1
	onRelease      func()
	preparingCalls int
	preparingReads int
	preparingLimit int
}

func (f *reconciliationFixture) reader() pluginsdk.UsageHistoryReader {
	return retainedProtocolFixture{
		list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			f.queries = append(f.queries, query)
			if query.ReleaseSnapshotRetention && f.onRelease != nil {
				f.onRelease()
			}
			if query.SnapshotRetentionRole != "" && query.SnapshotID != "" {
				return pluginsdk.UsageCollectionTargetPageV1{
					SnapshotID: query.SnapshotID, SnapshotUpperBound: 21, SnapshotRetentionApplied: true,
				}, nil
			}
			if query.SnapshotRetentionRole == usageSnapshotRoleReconciliation && query.SnapshotID == "" && f.preparingReads < f.preparingCalls {
				f.preparingReads++
				f.preparingLimit = int(query.Limit)
				return pluginsdk.UsageCollectionTargetPageV1{Preparing: true}, nil
			}
			if query.CurrentTarget != nil {
				if !f.currentAllowed && query.CurrentTarget.SubjectBinding == f.target.SubjectBinding {
					target := f.target
					target.SourceScopeStatus = "revoked"
					target.ExternalSessionID = nil
					return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
				}
				if query.CurrentTarget.SubjectBinding != f.target.SubjectBinding {
					return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true}, nil
				}
				return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{f.target}}, nil
			}
			if query.SnapshotID == "" {
				page := pluginsdk.UsageCollectionTargetPageV1{
					SnapshotID: "reconcile-snapshot", SnapshotUpperBound: 21,
					SnapshotRetentionApplied: query.SnapshotRetentionRole != "",
				}
				if query.Limit > 1 {
					target := f.target
					if !f.currentAllowed {
						target.SourceScopeStatus = "revoked"
						target.ExternalSessionID = nil
					}
					page.Targets = []pluginsdk.UsageCollectionTargetV1{target}
				}
				return page, nil
			}
			target := f.target
			if !f.currentAllowed {
				target.SourceScopeStatus = "revoked"
				target.ExternalSessionID = nil
			}
			return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: query.SnapshotID, SnapshotUpperBound: 21, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
		},
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			f.writes = append(f.writes, batch.Observations...)
			return acceptedBatch(batch), nil
		},
	}
}

func (f *reconciliationFixture) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	requestData, err := os.ReadFile(args[0])
	if err != nil {
		return nil, err
	}
	var request sourceReaderRequest
	if err := json.Unmarshal(requestData, &request); err != nil {
		return nil, err
	}
	report := combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: make(map[string]sourceTargetResult)}
	for _, target := range request.Targets {
		status := f.metadataStatus
		if status == "" {
			status = sourceTargetReady
		}
		report.Targets[target.Key] = sourceTargetResult{Status: status, Fingerprint: f.fingerprint}
	}
	if request.MetadataOnly {
		f.metadataReads++
	} else {
		f.parsedReads++
		report.Daily = append(report.Daily, f.daily...)
	}
	return json.Marshal(report)
}

func reconciliationPlugin(t *testing.T, fixture *reconciliationFixture, now time.Time) *plugin {
	t.Helper()
	enableCollectorSourceReader(t)
	p, _ := historyPlugin(t, fixture.reader())
	p.now = func() time.Time { return now }
	p.run = fixture.run
	return p
}

func seedReconciliationImport(t *testing.T, p *plugin, target pluginsdk.UsageCollectionTargetV1, ranges []historicalImportInterval, fingerprint string) {
	t.Helper()
	state := historicalImportState{WorkspaceID: "ws", SchemaVersion: importSchemaVersion, Status: importStatusCompleted, SourceTimezone: "UTC"}
	coverage := state.targetCoverage(target)
	coverage.AcceptedRanges = ranges
	coverage.SourceFingerprint = fingerprint
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", state))
}

func primeReconciliationOwnership(t *testing.T, p *plugin, fixture *reconciliationFixture) []pluginsdk.UsageObservationV1 {
	t.Helper()
	err := p.persistOwnershipUsage(context.Background(), "ws", &fixture.target, usageCoverage{}, false, reportPriorityReconcile, reconcileReadBudget)
	require.NoError(t, err)
	baseline := append([]pluginsdk.UsageObservationV1(nil), fixture.writes...)
	fixture.metadataReads = 0
	fixture.parsedReads = 0
	fixture.writes = nil
	return baseline
}

func TestScheduledReconciliationParsesOnlyChangedCoveredSources(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	fingerprint := stableUsageID("codex-file-metadata-v1", "unchanged")
	fixture := &reconciliationFixture{
		target: target, currentAllowed: true, fingerprint: "unchanged",
		preparingCalls: 5,
		daily: []sessionModelEntry{
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-10", Input: 10, Output: 1, SourceRecordID: "record-10"},
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-11", Input: 11, Output: 1, SourceRecordID: "record-11"},
		},
	}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	var preparationWaits int
	p.importWait = func(ctx context.Context) bool {
		preparationWaits++
		return ctx.Err() == nil
	}
	seedReconciliationImport(t, p, target, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, fingerprint)
	fixture.onRelease = func() {
		current, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
		require.NoError(t, err)
		require.Empty(t, current.SnapshotID, "release follows durable checkpoint clearing")
	}
	boundHash := reconciliationBindingHash(target)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusRunning, Mode: reconcileModeDaily,
		Bindings: []reconciliationBindingState{{
			BindingHash: boundHash, CollectedRanges: []historicalImportInterval{{Start: "2026-10-08", End: "2026-10-09"}},
			SourceFingerprint: fingerprint, CollectionFingerprint: stableUsageID("codex-file-metadata-v1", "changed"), SourceTimezone: "UTC",
		}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	oldWrite := primeReconciliationOwnership(t, p, fixture)
	fixture.fingerprint = "changed"
	fixture.daily = []sessionModelEntry{
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-10", Input: 20, Output: 1, SourceRecordID: "record-10"},
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-11", Input: 11, Output: 1, SourceRecordID: "record-11"},
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-12", Input: 12, Output: 1, SourceRecordID: "record-12"},
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-13", Input: 13, Output: 1, SourceRecordID: "record-13"},
	}

	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 1, fixture.metadataReads)
	require.Equal(t, 1, fixture.parsedReads)
	require.Equal(t, []string{"2026-10-10", "2026-10-12", "2026-10-13"}, observationDates(fixture.writes), "lifetime ownership retains a dated claim outside daily coverage")
	require.Len(t, oldWrite, 2)
	require.Equal(t, int64(20), *observationForDate(t, fixture.writes, "2026-10-10").Tokens.InputTokens, "a replaced source row updates its existing observation")
	oldChanged := observationForDate(t, oldWrite, "2026-10-10")
	oldUnchanged := observationForDate(t, oldWrite, "2026-10-11")
	replaced, found := ownershipFixtureObservation(p, oldChanged.SubjectBinding, oldChanged.ItemID)
	require.True(t, found)
	require.Equal(t, int64(2), replaced.Revision, "the Host retains a corrected observation revision")
	missingDay, found := ownershipFixtureObservation(p, oldUnchanged.SubjectBinding, oldUnchanged.ItemID)
	require.True(t, found)
	require.Equal(t, int64(1), missingDay.Revision, "a truncated or absent row never writes a false zero or retracts accepted data")
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-08", End: "2026-10-09"}}, checkpoint.Bindings[0].CollectedRanges)
	require.Equal(t, fingerprint, checkpoint.Bindings[0].SourceFingerprint, "a recent check cannot advance the imported-history baseline")
	require.Equal(t, stableUsageID("codex-file-metadata-v1", "changed"), checkpoint.Bindings[0].RecentFingerprint)
	api := p.Host().(*retainedFixtureHost).ownershipAPI.(*protocolOwnershipFixture)
	api.mu.Lock()
	var sourceRevision int64
	var dailyCoverage []pluginsdk.UsageOwnershipDayRangeV1
	for _, prior := range api.priorSources {
		if prior.SourceFingerprint == "changed" {
			sourceRevision = prior.SourceRevision
		}
	}
	for _, page := range api.pages {
		for _, source := range page.Sources {
			if source.SubjectBinding == target.SubjectBinding {
				dailyCoverage = append([]pluginsdk.UsageOwnershipDayRangeV1(nil), source.DailyCoverage...)
			}
		}
	}
	api.mu.Unlock()
	require.Equal(t, int64(2), sourceRevision, "the Host advances the source generation revision after the changed claims commit")
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-08", EndDay: "2026-10-12", SourceTimezone: "UTC"}}, dailyCoverage, "daily eligibility stays separate from retained lifetime claims")
	require.Equal(t, "UTC", checkpoint.Bindings[0].SourceTimezone)
	require.Equal(t, reconcileParserVersion, checkpoint.Bindings[0].ParserVersion)
	require.Equal(t, pinnedTokscale, checkpoint.Bindings[0].PricingVersion)
	var reconciliationSnapshotOpened, reconciliationSnapshotReleased bool
	for _, query := range fixture.queries {
		if query.SnapshotRetentionRole != usageSnapshotRoleReconciliation {
			continue
		}
		if query.SnapshotID == "" {
			reconciliationSnapshotOpened = true
		}
		if query.SnapshotID == "reconcile-snapshot" && query.ReleaseSnapshotRetention {
			reconciliationSnapshotReleased = true
		}
	}
	require.True(t, reconciliationSnapshotOpened, "new daily snapshots retain the checkpoint across concurrent discovery")
	require.True(t, reconciliationSnapshotReleased, "completed checkpoints release their reconciliation pin")
	require.Equal(t, 5, fixture.preparingReads, "snapshot discovery resumes after the per-call preparation cap")
	require.Equal(t, 1, preparationWaits, "reconciliation backs off once before resuming the same snapshot discovery")
	require.Equal(t, int(reconcilePageSize), fixture.preparingLimit, "snapshot discovery uses the bounded reconciliation page size")
	encoded, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "00000000-0000-7000-8000-000000000000")
}

func TestReconciliationSkipsUnchangedSourceAndDoesNotAdvanceRevisions(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	fingerprint := stableUsageID("codex-file-metadata-v1", "same")
	fixture := &reconciliationFixture{target: target, currentAllowed: true, fingerprint: "same"}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	seedReconciliationImport(t, p, target, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}}, fingerprint)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusRunning, Mode: reconcileModeWeekly,
		Bindings: []reconciliationBindingState{{BindingHash: reconciliationBindingHash(target), SourceFingerprint: fingerprint}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	primeReconciliationOwnership(t, p, fixture)
	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 1, fixture.metadataReads)
	require.Zero(t, fixture.parsedReads)
	require.Empty(t, fixture.writes)
	require.Equal(t, reconcileStatusIdle, reconciliationStatus(reconciliationCheckpoint{}).Status)
}

func TestChangedSourceReplacesAllCoveredClaimsAndWeeklyCheckReusesFingerprint(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	oldFingerprint := stableUsageID("codex-file-metadata-v1", "before-append")
	fixture := &reconciliationFixture{
		target: target, currentAllowed: true, fingerprint: "before-append",
		daily: []sessionModelEntry{
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-01", Input: 1, Output: 1, SourceRecordID: "record-01"},
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-12", Input: 2, Output: 1, SourceRecordID: "record-12"},
		},
	}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	seedReconciliationImport(t, p, target, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-12"}}, oldFingerprint)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusRunning, Mode: reconcileModeDaily,
		Bindings: []reconciliationBindingState{{BindingHash: reconciliationBindingHash(target), SourceFingerprint: oldFingerprint}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	primeReconciliationOwnership(t, p, fixture)
	fixture.fingerprint = "after-append"
	fixture.daily = []sessionModelEntry{
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-01", Input: 10, Output: 1, SourceRecordID: "record-01"},
		{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-12", Input: 12, Output: 1, SourceRecordID: "record-12"},
	}
	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 1, fixture.metadataReads)
	require.Equal(t, 1, fixture.parsedReads)
	require.Equal(t, []string{"2026-10-01", "2026-10-12"}, observationDates(fixture.writes))
	require.Equal(t, stableUsageID("codex-file-metadata-v1", "after-append"), checkpoint.Bindings[0].RecentFingerprint)
	require.Equal(t, oldFingerprint, checkpoint.Bindings[0].SourceFingerprint)

	fixture.writes = nil
	fixture.metadataReads = 0
	checkpoint.Mode = reconcileModeWeekly
	checkpoint.SnapshotID = ""
	checkpoint.Cursor = ""
	checkpoint.SeenBindings = nil
	checkpoint.Status = reconcileStatusRunning
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err = p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 1, fixture.metadataReads)
	require.Equal(t, 1, fixture.parsedReads, "weekly reconciliation reuses the verified full-source result")
	require.Empty(t, fixture.writes)
	require.Equal(t, stableUsageID("codex-file-metadata-v1", "after-append"), checkpoint.Bindings[0].SourceFingerprint)
}

func TestReconciliationMissingOrRevokedSourceKeepsCoverageAndWritesNothing(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	fingerprint := stableUsageID("codex-file-metadata-v1", "old")
	fixture := &reconciliationFixture{
		target: target, currentAllowed: true,
		daily: []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-10", Input: 10, Output: 1, SourceRecordID: "record-10"}},
	}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	seedReconciliationImport(t, p, target, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, fingerprint)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusRunning, Mode: reconcileModeDaily,
		Bindings: []reconciliationBindingState{{BindingHash: reconciliationBindingHash(target), SourceFingerprint: fingerprint, SourceTimezone: "UTC"}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	primeReconciliationOwnership(t, p, fixture)
	fixture.metadataStatus = sourceTargetMissing
	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, checkpoint.Bindings[0].RetryRanges)
	require.Empty(t, fixture.writes)
	require.Zero(t, fixture.parsedReads)

	fixture.metadataStatus = sourceTargetReady
	fixture.fingerprint = "new"
	fixture.currentAllowed = false
	checkpoint.Mode = reconcileModeManual
	checkpoint.Status = reconcileStatusRunning
	checkpoint.SnapshotID = ""
	checkpoint.Cursor = ""
	checkpoint.SnapshotUpperBound = 0
	checkpoint.SeenBindings = nil
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	p.runUsageReconciliation(context.Background(), "ws")
	checkpoint, _, err = p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, reconcileStatusCompleted, checkpoint.Status)
	require.Empty(t, fixture.writes, "a revoked current binding cannot reuse its previous grant")
	require.Empty(t, checkpoint.Bindings)
}

func TestReconciliationRebuildBypassesFingerprintWithinExistingCoverage(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	fingerprint := stableUsageID("codex-file-metadata-v1", "same")
	fixture := &reconciliationFixture{
		target: target, currentAllowed: true, fingerprint: "same",
		daily: []sessionModelEntry{
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-10", Input: 10, Output: 1, SourceRecordID: "record-10"},
			{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-13", Input: 13, Output: 1, SourceRecordID: "record-13"},
		},
	}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	seedReconciliationImport(t, p, target, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, fingerprint)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusRunning, Mode: reconcileModeRebuild,
		Bindings: []reconciliationBindingState{{BindingHash: reconciliationBindingHash(target), SourceFingerprint: fingerprint}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	primeReconciliationOwnership(t, p, fixture)
	p.runUsageReconciliation(context.Background(), "ws")
	require.Equal(t, 1, fixture.metadataReads, "an explicit rebuild rechecks source order without a fingerprint shortcut")
	require.Equal(t, 1, fixture.parsedReads)
	require.Empty(t, fixture.writes, "the same retained claims need no new Host observation writes")
	var owned []pluginsdk.UsageObservationV1
	api := p.Host().(*retainedFixtureHost).ownershipAPI.(*protocolOwnershipFixture)
	api.mu.Lock()
	for _, observation := range api.previous {
		if observation.SubjectBinding == target.SubjectBinding {
			owned = append(owned, observation)
		}
	}
	api.mu.Unlock()
	require.Len(t, owned, 2, "the rebuild retains lifetime claims even when a dated row is outside existing daily coverage")
	ownedDays := make([]string, 0, len(owned))
	for _, item := range owned {
		if item.Coverage != nil && item.Coverage.SourceDate != nil {
			ownedDays = append(ownedDays, *item.Coverage.SourceDate)
		}
	}
	sort.Strings(ownedDays)
	require.Equal(t, []string{"2026-10-10", "2026-10-13"}, ownedDays)
	api.mu.Lock()
	var dailyCoverage []pluginsdk.UsageOwnershipDayRangeV1
	for _, page := range api.pages {
		for _, source := range page.Sources {
			if source.SubjectBinding == target.SubjectBinding {
				dailyCoverage = append([]pluginsdk.UsageOwnershipDayRangeV1(nil), source.DailyCoverage...)
			}
		}
	}
	api.mu.Unlock()
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-10", EndDay: "2026-10-12", SourceTimezone: "UTC"}}, dailyCoverage)
}

func TestManualReconcileStatusExposesCollectedCoverageBeforeImport(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-12")
	fingerprint := stableUsageID("codex-file-metadata-v1", "same")
	fixture := &reconciliationFixture{target: target, currentAllowed: true, fingerprint: "same"}
	now := time.Date(2026, time.October, 12, 12, 0, 0, 0, time.UTC)
	p := reconciliationPlugin(t, fixture, now)
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "ws", Status: reconcileStatusIdle,
		LastCollectedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
		Bindings: []reconciliationBindingState{{
			BindingHash: reconciliationBindingHash(target), ManualFingerprint: fingerprint,
			CollectedRanges: []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, SourceTimezone: "UTC",
		}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))
	primeReconciliationOwnership(t, p, fixture)

	response, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyReconcileNow, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"},
	})
	require.NoError(t, err)
	require.Equal(t, 202, response.Status)
	var view historicalImportView
	require.NoError(t, json.Unmarshal(response.Body, &view))
	require.Empty(t, view.ImportedRanges)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, view.CollectedRanges)
	require.Equal(t, "2026-10-10", view.CollectionStartedAt)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		current, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
		require.NoError(t, err)
		if current.Status == reconcileStatusCompleted {
			break
		}
		time.Sleep(time.Millisecond)
	}
	current, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, reconcileStatusCompleted, current.Status, "manual reconciliation did not finish: %#v", current)
	require.Zero(t, fixture.parsedReads, "a manual check skips an unchanged source")
}

func ownershipFixtureObservation(p *plugin, binding, itemID string) (pluginsdk.UsageObservationV1, bool) {
	host := p.Host().(*retainedFixtureHost)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, observation := range api.previous {
		if observation.SubjectBinding == binding && observation.ItemID == itemID {
			return observation, true
		}
	}
	return pluginsdk.UsageObservationV1{}, false
}

func observationDates(observations []pluginsdk.UsageObservationV1) []string {
	var dates []string
	for _, observation := range observations {
		if observation.Coverage != nil && observation.Coverage.SourceDate != nil {
			dates = append(dates, *observation.Coverage.SourceDate)
		}
	}
	return dates
}

func observationForDate(t *testing.T, observations []pluginsdk.UsageObservationV1, date string) pluginsdk.UsageObservationV1 {
	t.Helper()
	for _, observation := range observations {
		if observation.Coverage != nil && observation.Coverage.SourceDate != nil && *observation.Coverage.SourceDate == date {
			return observation
		}
	}
	t.Fatalf("no usage observation for source date %s", date)
	return pluginsdk.UsageObservationV1{}
}

func TestReconciliationSavePreservesConcurrentCollection(t *testing.T) {
	p := newPlugin()
	p.UnimplementedPlugin.SetHost(&fakeHost{})
	ctx := context.Background()
	stale := reconciliationCheckpoint{WorkspaceID: "ws", Status: reconcileStatusRunning}
	require.NoError(t, p.saveReconciliationCheckpoint(ctx, stale))
	target := testTarget()
	require.NoError(t, p.recordCollectedUsageDate(ctx, "ws", target, "2026-10-12", "new"))
	stale.Status = reconcileStatusCompleted
	require.NoError(t, p.saveReconciliationCheckpoint(ctx, stale))
	got, _, err := p.loadReconciliationCheckpoint(ctx, "ws")
	require.NoError(t, err)
	require.Equal(t, reconcileStatusCompleted, got.Status)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}}, reconciliationRanges(got))
	require.NotEmpty(t, got.LastCollectedAt)
	require.NotEmpty(t, got.NextDailyAt)
}

type unavailableWorkspaceHost struct {
	*fakeHost
	seen bool
	code codes.Code
}

func (h *unavailableWorkspaceHost) GetState(ctx context.Context, scope, id, key string) (map[string]any, bool, error) {
	if id == "gone" {
		return nil, false, status.Error(h.code, "unavailable workspace")
	}
	if id == "other" {
		h.seen = true
	}
	return h.fakeHost.GetState(ctx, scope, id, key)
}

func TestRetentionRestoreSkipsRevokedWorkspace(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.PermissionDenied, codes.Unavailable} {
		p := newPlugin()
		h := &unavailableWorkspaceHost{fakeHost: &fakeHost{}, code: code}
		p.UnimplementedPlugin.SetHost(h)
		ctx := context.Background()
		require.NoError(t, p.rememberReconcileWorkspace(ctx, "gone"))
		require.NoError(t, p.rememberReconcileWorkspace(ctx, "other"))
		err := p.restoreUsageSnapshotRetentions(ctx)
		if code == codes.Unavailable {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.True(t, h.seen)
		}
		ids, err := p.reconciliationWorkspaces(ctx)
		require.NoError(t, err)
		if code == codes.Unavailable {
			require.Contains(t, ids, "gone")
		} else {
			require.Equal(t, []string{"other"}, ids)
		}
	}
}
