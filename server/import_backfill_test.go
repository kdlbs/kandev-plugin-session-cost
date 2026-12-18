package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestImportUsesOneCombinedReadForLifetimeAndAllActiveDays(t *testing.T) {
	t.Setenv("TZ", "UTC")
	enableCollectorSourceReader(t)

	target := engineTarget(0, "2026-10-01", "2026-10-03")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	p := importEnginePlugin(t, fixture)
	var processCalls int
	readerRun := collectorSourceRunner(t, func(request sourceReaderRequest, _ int) combinedSourceReport {
		report := combinedSourceReport{
			Lifetime: []sessionModelEntry{
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", Input: 10, Output: 1, Cost: 0.01, SourceRecordID: "day-1"},
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", Input: 20, Output: 2, Cost: 0.02, SourceRecordID: "day-2"},
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", Input: 30, Output: 3, Cost: 0.03, SourceRecordID: "day-3"},
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", Input: 30, Output: 4, Cost: 0.04, SourceRecordID: "outside-coverage"},
			},
			Daily: []sessionModelEntry{
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-01", Input: 10, Output: 1, Cost: 0.01, SourceRecordID: "day-1"},
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-02", Input: 20, Output: 2, Cost: 0.02, SourceRecordID: "day-2"},
				{SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", SourceDate: "2026-10-03", Input: 30, Output: 3, Cost: 0.03, SourceRecordID: "day-3"},
			},
			Targets: map[string]sourceTargetResult{},
		}
		for _, selected := range request.Targets {
			report.Targets[selected.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "source-v1"}
		}
		return report
	})
	p.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) == 1 {
			encoded, err := os.ReadFile(args[0])
			require.NoError(t, err)
			var request sourceReaderRequest
			require.NoError(t, json.Unmarshal(encoded, &request))
			if !request.MetadataOnly {
				processCalls++
			}
		}
		return readerRun(ctx, name, args...)
	}

	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "combined-import",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, importPhaseCompleted, state.Phase)
	require.Equal(t, 1, processCalls, "one changed source is parsed once for lifetime and dated claims")
	require.Equal(t, 3, state.DaysDone)

	observations := fixture.observations()
	require.Len(t, observations, 4)
	require.Equal(t, "2026-10-01", *observations[0].Coverage.SourceDate)
	require.Equal(t, "2026-10-02", *observations[1].Coverage.SourceDate)
	require.Equal(t, "2026-10-03", *observations[2].Coverage.SourceDate)
	require.Nil(t, observations[3].Coverage, "the one source row outside imported coverage still contributes to lifetime totals")
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.True(t, state.LifetimeAccepted)
	require.Equal(t, sourceTimezone(), state.SourceTimezone)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}}, state.TargetCoverage[0].AcceptedRanges)
	require.Empty(t, state.TargetCoverage[0].Gaps)
	require.Equal(t, stableUsageID("codex-file-metadata-v1", "source-v1"), state.TargetCoverage[0].SourceFingerprint)
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "00000000-0000-7000-8000-000000000000", "the v3 checkpoint keeps source identity opaque")
}

func TestImportCoverageTracksAcceptedRangesAndGapsApartFromCursor(t *testing.T) {
	state := historicalImportState{NextDay: "2026-10-04", SourceTimezone: "UTC"}
	target := engineTarget(0, "2026-10-01", "2026-10-05")
	acceptImportDate(&state, target, "2026-10-01", "UTC")
	acceptImportDate(&state, target, "2026-10-02", "UTC")
	gapImportDate(&state, target, "2026-10-03")
	require.Equal(t, "2026-10-04", state.NextDay, "coverage acknowledgements do not move the transient cursor")
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-02"}}, state.TargetCoverage[0].AcceptedRanges)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-03", End: "2026-10-03"}}, state.TargetCoverage[0].Gaps)
	acceptImportDate(&state, target, "2026-10-03", "UTC")
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}}, state.TargetCoverage[0].AcceptedRanges)
	require.Empty(t, state.TargetCoverage[0].Gaps)
}

func TestImportRefreshesOnlyConflictedTargetBeforeRetryingStaleWrite(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "", "")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	p := importEnginePlugin(t, fixture)
	var conflictIssued bool
	var current pluginsdk.UsageObservationV1
	fixture.write = func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		if conflictIssued {
			return acceptedBatch(batch), nil
		}
		conflictIssued = true
		fixture.sourceInput = 70
		freshResponse := responseForEntries("session-0", "00000000-0000-7000-8000-000000000000", []sessionModelEntry{{
			SessionID: "00000000-0000-7000-8000-000000000000", Model: "model-a", Input: 70, Output: 1, Cost: 0.01,
		}}, 1, 10, p.now())
		observations, err := (tokscaleUsageAdapter{}).observations(target, &freshResponse, usageCoverage{})
		require.NoError(t, err)
		current = observations[0]
		current.Revision = batch.Observations[0].Revision + 1
		current.PayloadDigest, err = current.ComputePayloadDigestV1()
		require.NoError(t, err)
		return pluginsdk.UsageObservationBatchResultV1{
			Status: pluginsdk.UsageReportStatusPartial,
			Results: []pluginsdk.UsageObservationWriteResultV1{{
				Operation: "observation", ItemID: batch.Observations[0].ItemID,
				Status: pluginsdk.UsageObservationStatusConflict, CurrentRevision: current.Revision,
				CurrentDigest: current.PayloadDigest, CurrentObservation: &current,
			}},
		}, nil
	}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "conflict-refresh",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, []string{"combined", "combined"}, fixture.reports, "one full pass and one exact-target refresh")
	require.Len(t, fixture.batches, 2, "the conflicted publication is followed by one exact-target refresh")
	stale := fixture.batches[0].Observations[0]
	require.Equal(t, int64(1), *stale.Tokens.InputTokens)
	refreshed := fixture.batches[1].Observations[0]
	require.Equal(t, stale.ItemID, refreshed.ItemID)
	require.Equal(t, int64(70), *refreshed.Tokens.InputTokens)
	api := p.Host().(*retainedFixtureHost).ownershipAPI.(*protocolOwnershipFixture)
	api.mu.Lock()
	var committed []pluginsdk.UsageObservationV1
	for _, observation := range api.previous {
		if observation.SubjectBinding == target.SubjectBinding {
			committed = append(committed, observation)
		}
	}
	api.mu.Unlock()
	require.Len(t, committed, 1, "the failed generation never commits stale membership")
	require.Equal(t, refreshed.ItemID, committed[0].ItemID)
	require.Equal(t, int64(70), *committed[0].Tokens.InputTokens, "the retry commits the refreshed owner payload")
}
