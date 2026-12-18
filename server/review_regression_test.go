package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestReportDoesNotJoinCancelledProcess(t *testing.T) {
	c := newReportCoordinator()
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	run := func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		}
		return []byte(`{"entries":[]}`), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := c.run(ctx, resolvedCommand{Argv: []string{"fixture"}}, run); first <- err }()
	<-started
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	waiting := make(chan struct{})
	second := make(chan error, 1)
	go func() {
		_, err := c.run(&doneSignalContext{Context: context.Background(), signal: waiting}, resolvedCommand{Argv: []string{"fixture"}}, run)
		second <- err
	}()
	<-waiting
	close(release)
	require.NoError(t, <-second)
	require.Equal(t, int32(2), calls.Load())
}

func TestRejectedBatchIncludesEveryAcceptedModel(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		target := testTarget()
		return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "rejected-generation", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
	}})
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.sealStatus = pluginsdk.UsageOwnershipStatusConflictV1
	transcript := *testTarget().ExternalSessionID
	p.run = importSourceReportRunner(t,
		[]sessionModelEntry{{SessionID: transcript, Model: "a", Cost: 1}, {SessionID: transcript, Model: "b", Cost: 2}},
		[]sessionModelEntry{},
	)
	response := sessionCostResponse{ACPSessionID: transcript}
	err := p.persistSessionUsage(context.Background(), "ws", "task-1", "session-1", &response)
	var rejected *usageWriteRejectedError
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, pluginsdk.UsageOwnershipStatusConflictV1, rejected.status)
	api.mu.Lock()
	var models []string
	previousClaims := len(api.previous)
	for _, chunk := range api.chunks {
		for _, claim := range chunk.Claims {
			if claim.RawModelID != "" {
				models = append(models, claim.RawModelID)
			}
		}
	}
	api.mu.Unlock()
	require.ElementsMatch(t, []string{"a", "b"}, models, "a generation includes every accepted model before its atomic seal is rejected")
	require.Zero(t, previousClaims, "a rejected ownership generation publishes no partial claims")
}

func TestDatedCollectionRotatesTerminalWork(t *testing.T) {
	sessions := []pluginsdk.Session{{ID: "active", State: "RUNNING"}, {ID: "terminal", State: "COMPLETED"}}
	pending := map[string]collectorPending{
		"active": {Dates: []string{"2026-10-05"}}, "terminal": {Dates: []string{"2026-10-01"}},
	}
	require.Equal(t, "2026-10-05", nextCollectionDate(pending, sessions))
	require.Equal(t, "2026-10-01", nextCollectionDate(pending, sessions, "2026-10-05"))
	require.Equal(t, "2026-10-05", nextCollectionDate(pending, sessions, "2026-10-01"))
}

func TestImportCancellationCannotBecomeFailure(t *testing.T) {
	p := newPlugin()
	p.SetHost(&fakeHost{})
	ctx := context.Background()
	require.NoError(t, p.saveHistoricalImportState(ctx, "ws", historicalImportState{SchemaVersion: importSchemaVersion, Status: importStatusCancelled}))
	p.settleHistoricalImport("ws", "", importStep{status: importStatusFailed, err: context.Canceled})
	state, _, err := p.loadHistoricalImportState(ctx, "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCancelled, state.Status)
	require.Empty(t, state.LastError)
}

func TestHistoricalImportResumesPendingDate(t *testing.T) {
	transcript := "00000000-0000-7000-8000-000000000001"
	usage := &usageRecordingReader{}
	baseHost := &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}, sessions: []pluginsdk.Session{
		{ID: "session", TaskID: "task", ACPSessionID: transcript, StartedAt: "2026-09-30T10:00:00Z", UpdatedAt: "2026-10-01T10:00:00Z", State: "COMPLETED"},
	}}, usage: usage}
	target := testTarget()
	target.TaskID, target.SessionID, target.ExternalSessionID = "task", optionalString("session"), optionalString(transcript)
	target.SessionStartedAt, target.SessionEndedAt = optionalString("2026-10-01T00:00:00Z"), optionalString("2026-10-01T23:59:59Z")
	var writes []pluginsdk.UsageObservationV1
	reader := retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		if query.CurrentTarget != nil {
			return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
		}
		return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixture-snapshot", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
	}, report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		writes = append(writes, batch.Observations...)
		return acceptedBatch(batch), nil
	}}
	host := &retainedFixtureHost{usageRecordingHost: baseHost, reader: reader}
	p := newPlugin()
	attachProtocolOwnershipFixture(t, p, host)
	p.SetHost(host)
	p.importWait = func(context.Context) bool { return true }
	defer stopPluginWorkers(p)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
		SnapshotID: "fixture-snapshot", SnapshotUpperBound: 1, Phase: importPhaseDaily,
		Intervals: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-01"}}, DaysTotal: 1, NextDay: "2026-10-01",
		SessionsFound: 1, SessionsImported: 1,
	}))
	p.run = importSourceReportRunner(t, nil, []sessionModelEntry{{
		SessionID: transcript, Model: "a", SourceDate: "2026-10-01", Cost: 1,
	}})
	p.runHistoricalImport(context.Background(), "ws")
	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status, state.LastError)
	require.Len(t, writes, 1)
	require.NotNil(t, writes[0].Coverage)
	require.Equal(t, "2026-10-01", *writes[0].Coverage.SourceDate)
}

func TestImportWaitHonorsPreviousReportDurationAndCancellation(t *testing.T) {
	require.Equal(t, 5*time.Second, importReportPause(0))
	require.Equal(t, 12*time.Second, importReportPause(12*time.Second))
	require.Equal(t, 60*time.Second, importReportPause(5*time.Minute))

	p := newPlugin()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.False(t, p.waitImportBudget(ctx, 0), "cancellation stops the pause before it starts")
}

func TestSourceDateAndTimezoneShareTZOverride(t *testing.T) {
	useTokscaleUnpinnedBucketForTest(t)
	t.Setenv("TZ", "Asia/Tokyo")
	require.Equal(t, "Asia/Tokyo", sourceTimezone())
	require.Equal(t, "2026-10-01", collectionDate(time.Date(2026, 9, 30, 16, 0, 0, 0, time.UTC)))
	p := newPlugin()
	err := p.persistSessionUsageWithCoverage(context.Background(), "ws", "task", "session", &sessionCostResponse{}, usageCoverage{Date: "2026-10-01"})
	require.Error(t, err)
	require.False(t, errors.Is(err, context.Canceled))
}
