package main

import (
	"context"
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func canonicalFixture(input int64) []pluginsdk.SessionUsageMeasurement {
	return []pluginsdk.SessionUsageMeasurement{{WorkspaceID: "ws", TaskID: "task-1", SessionID: "session-1", TranscriptID: "00000000-0000-7000-8000-000000000001", InputTokens: ptr(input), CostSubcents: ptr(input * 100), Currency: "USD", Coverage: "complete"}}
}

func TestUsageHistoryProjectionRetainsHostLastCompleteDuringPending(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	preparing := false
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		if preparing {
			return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "complete-generation", ProjectionPending: true}, nil
		}
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "complete-generation"}, nil
	}
	first, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Equal(t, int64(2), first.Input)
	preparing = true
	pending, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Equal(t, int64(2), pending.Input, "incomplete rows cannot replace the completed saved selection")
	require.True(t, pending.CanonicalPending)
	require.True(t, pending.Stale)
	require.Equal(t, reportStatePending, pending.ReportState)
	encoded, err := json.Marshal(pending)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"projection_generation":"complete-generation"`)
	require.NotContains(t, string(encoded), `"pending_projection_generation"`)
}

func TestUsageHistoryProjectionPreparingWithoutRowsDoesNotStartTokscale(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, &pluginsdk.PageInfo{ProjectionStatus: "preparing", ProjectionGeneration: "opaque-7", ProjectionPending: true}, nil
	}
	var tokscaleCalls, readerCalls atomic.Int32
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		for _, arg := range args {
			if arg == "models" {
				tokscaleCalls.Add(1)
				return []byte(`{"entries":[]}`), nil
			}
		}
		readerCalls.Add(1)
		return []byte(`{"entries":[]}`), nil
	}
	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", false)
	require.NoError(t, err)
	p.Close()
	require.Zero(t, tokscaleCalls.Load(), "preparing must never start the broad tokscale CLI")
	require.Equal(t, int32(1), readerCalls.Load(), "only the bounded embedded reader may attempt an estimate")
	require.False(t, response.LiveEstimate, "an invalid reader reply cannot become an estimate")
	require.True(t, response.CanonicalPending)
	require.False(t, response.Found)
	require.False(t, response.CostKnown)
	require.Equal(t, reportStatePending, response.ReportState)
}

func TestHistoricalTrustedRetainedDatesWithoutLiveSession(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := testTarget()
	target.SessionStartedAt = optionalString("2026-10-25T12:00:00Z")
	target.SessionEndedAt = optionalString("2026-10-26T12:00:00Z")
	var reads int
	var writes []pluginsdk.UsageObservationV1
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		page := pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixed", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}
		if query.CurrentTarget != nil {
			page = pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{target}}
		}
		return fixtureCurrentTargetPage(query, page), nil
	}, report: func(_ context.Context, b pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		writes = append(writes, b.Observations...)
		return acceptedBatch(b), nil
	}})
	host.sessions = nil
	host.sessionsFn = func(context.Context, pluginsdk.SessionFilter, pluginsdk.Page) ([]pluginsdk.Session, error) {
		t.Fatal("trusted retained dates required live session lookup")
		return nil, nil
	}
	p.run = importSourceReportRunner(t, []sessionModelEntry{
		{SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", Input: 1, SourceRecordID: "day-25"},
		{SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", Input: 1, SourceRecordID: "day-26"},
	}, []sessionModelEntry{
		{SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", SourceDate: "2026-10-25", Input: 1, SourceRecordID: "day-25"},
		{SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", SourceDate: "2026-10-26", Input: 1, SourceRecordID: "day-26"},
	})
	baseRunner := p.run
	p.run = func(ctx context.Context, command string, args ...string) ([]byte, error) {
		if len(args) == 1 {
			data, readErr := os.ReadFile(args[0])
			require.NoError(t, readErr)
			var request sourceReaderRequest
			require.NoError(t, json.Unmarshal(data, &request))
			if !request.MetadataOnly {
				reads++
			}
		}
		return baseRunner(ctx, command, args...)
	}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1"}))
	p.runHistoricalImport(context.Background(), "ws")
	require.Equal(t, 1, reads, "one bounded source pass supplies lifetime and both covered dates")
	require.Len(t, writes, 2, "dated source claims retain lifetime totals without a duplicate lifetime summary row")
	for i, item := range writes {
		require.Equal(t, []string{"2026-10-25", "2026-10-26"}[i], *item.Coverage.SourceDate)
	}
}

func TestUsageHistoryTokscaleMessageCountIsNotKandevTurns(t *testing.T) {
	response := parsedUsage(t, `{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"m","input":1,"cost":1,"messageCount":9}]}`)
	require.Zero(t, response.Turns)
	require.Zero(t, response.CostPerTurn)
	require.Nil(t, response.TokenAmounts["turns"])
}

func TestUsageHistoryProjectionRejectsMixedPageGenerations(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "complete"}, nil
	}
	_, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	host.usage.canonicalFn = func(_ context.Context, _ pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		if page.Cursor == "" {
			return canonicalFixture(99), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g-next", HasMore: true, NextCursor: "second"}, nil
		}
		return canonicalFixture(100), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g-changed"}, nil
	}
	response, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Zero(t, response.Input)
	require.False(t, response.Found)
	require.False(t, response.Saved)
	require.False(t, response.CostKnown)
	require.False(t, response.CanonicalPending)
	require.Equal(t, reportStateFailed, response.ReportState)
	require.Equal(t, reportErrorInvalidPublication, response.ReportError)
	require.Empty(t, response.ProjectionGeneration)
	host.usage.canonicalFn = func(_ context.Context, _ pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		if page.Cursor == "" {
			return canonicalFixture(3), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "90071992547409931234", HasMore: true, NextCursor: "second"}, nil
		}
		return canonicalFixture(4), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "90071992547409931234"}, nil
	}
	response, found = p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Equal(t, int64(7), response.Input)
	require.False(t, response.CanonicalPending)
	require.Equal(t, "90071992547409931234", response.ProjectionGeneration)
}

func TestUsageHistoryProjectionLagAndRestartKeepOnlyCompleteSelection(t *testing.T) {
	for _, info := range []pluginsdk.PageInfo{
		{ProjectionStatus: "ready", ProjectionGeneration: "last-complete", ProjectionPending: true},
		{ProjectionStatus: "preparing", ProjectionGeneration: "g-next"},
		{ProjectionStatus: "unknown", ProjectionGeneration: "g-next"},
	} {
		t.Run(info.ProjectionStatus, func(t *testing.T) {
			p, host := historyPlugin(t, retainedProtocolFixture{})
			host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "last-complete"}, nil
			}
			_, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
			require.True(t, found)
			host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				if info.ProjectionStatus == "ready" {
					return canonicalFixture(2), &info, nil
				}
				return canonicalFixture(999), &info, nil
			}
			restarted := newPlugin()
			restarted.UnimplementedPlugin.SetHost(host)
			defer restarted.Close()
			response, found := restarted.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
			require.True(t, found)
			if info.ProjectionStatus == "ready" {
				require.True(t, response.CanonicalPending)
				require.Equal(t, int64(2), response.Input)
				require.True(t, response.Saved)
				require.Equal(t, "last-complete", response.ProjectionGeneration)
			} else if info.ProjectionStatus == "preparing" {
				require.True(t, response.CanonicalPending)
				require.Zero(t, response.Input)
				require.False(t, response.Found)
				require.False(t, response.Saved)
				require.False(t, response.CostKnown)
				require.Empty(t, response.ProjectionGeneration)
			} else {
				require.False(t, response.CanonicalPending)
				require.Equal(t, reportStateFailed, response.ReportState)
				require.Equal(t, reportErrorInvalidPublication, response.ReportError)
				require.Zero(t, response.Input)
				require.False(t, response.Found)
				require.False(t, response.Saved)
				require.False(t, response.CostKnown)
				require.Empty(t, response.ProjectionGeneration)
			}
		})
	}
}

func TestUsageHistoryProjectionCompletedEmptySelectionReplacesOldAmount(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1"}, nil
	}
	_, _ = p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g2"}, nil
	}
	response, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.False(t, response.Found)
	require.False(t, response.CanonicalPending)
	require.False(t, response.CostKnown)
	require.Equal(t, "g2", response.ProjectionGeneration)
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(999), &pluginsdk.PageInfo{ProjectionStatus: "preparing", ProjectionGeneration: "g3", ProjectionPending: true}, nil
	}
	response, found = p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.False(t, response.Found)
	require.True(t, response.CanonicalPending)
	require.Empty(t, response.ProjectionGeneration)
	require.False(t, response.Saved)
}

func TestUsageHistoryProjectionRefreshWaitsForCompletedReadback(t *testing.T) {
	var admitted bool
	p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage, report: func(_ context.Context, b pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		admitted = true
		return acceptedBatch(b), nil
	}})
	complete := false
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		if complete {
			return canonicalFixture(7), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g2"}, nil
		}
		if admitted {
			return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1", ProjectionPending: true}, nil
		}
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1"}, nil
	}
	var calls atomic.Int32
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceReaderRequest
		require.NoError(t, json.Unmarshal(requestBytes, &request))
		if request.MetadataOnly {
			targets := make(map[string]sourceTargetResult, len(request.Targets))
			for _, target := range request.Targets {
				targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "stable-source"}
			}
			return json.Marshal(combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: targets})
		}
		calls.Add(1)
		targets := make(map[string]sourceTargetResult, len(request.Targets))
		entries := make([]sessionModelEntry, 0, len(request.Targets))
		for _, target := range request.Targets {
			targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "stable-source"}
			entries = append(entries, sessionModelEntry{SessionID: target.TranscriptID, Model: "m", Input: 999, MessageCount: 19})
		}
		return json.Marshal(combinedSourceReport{Lifetime: entries, Daily: []sessionModelEntry{}, Targets: targets})
	}
	first, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", true)
	require.NoError(t, err)
	require.Equal(t, int64(2), first.Input)
	require.Equal(t, reportStatePending, first.ReportState)
	waitForReport(t, p)
	lag, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", false)
	require.NoError(t, err)
	require.True(t, admitted)
	require.Equal(t, int64(2), lag.Input)
	require.Equal(t, "g1", lag.ProjectionGeneration)
	require.True(t, lag.CanonicalPending)
	again, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", false)
	require.NoError(t, err)
	require.Equal(t, int64(2), again.Input)
	require.Equal(t, reportStatePending, again.ReportState)
	require.Equal(t, int32(1), calls.Load())
	complete = true
	ready, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", false)
	require.NoError(t, err)
	require.Equal(t, int64(7), ready.Input)
	require.Equal(t, "g2", ready.ProjectionGeneration)
	require.False(t, ready.CanonicalPending)
	require.Equal(t, reportStateReady, ready.ReportState)
	require.Zero(t, ready.Turns)
}

func TestUsageHistoryProjectionConcurrentOlderReadCannotReplaceNewerCompletion(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return canonicalFixture(1), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "earlier-request"}, nil
		}
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "later-request"}, nil
	}
	finished := make(chan *sessionCostResponse, 1)
	go func() {
		result, _ := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
		finished <- result
	}()
	<-started
	newest, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Equal(t, int64(2), newest.Input)
	close(release)
	earlier := <-finished
	require.Zero(t, earlier.Input)
	require.False(t, earlier.Found)
	require.False(t, earlier.Saved)
	require.False(t, earlier.CostKnown)
	require.False(t, earlier.CanonicalPending)
	require.Equal(t, reportStateFailed, earlier.ReportState)
	require.Equal(t, reportErrorSavedUnavailable, earlier.ReportError)
	require.Empty(t, earlier.ProjectionGeneration)
}

func TestHistoricalTrustedRangesPreserveUnknownAndCoverageEnd(t *testing.T) {
	useTokscaleUnpinnedBucketForTest(t)
	t.Setenv("TZ", "Europe/Lisbon")
	for _, tt := range []struct {
		name   string
		target pluginsdk.UsageCollectionTargetV1
		want   []string
	}{
		{"source interval", pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", CoverageStart: optionalString("2026-10-24T23:00:00Z"), CoverageEnd: optionalString("2026-10-26T00:00:00Z")}, []string{"2026-10-25"}},
		{"missing end", pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", SessionStartedAt: optionalString("2026-10-25T12:00:00Z")}, nil},
		{"invalid", pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", SessionStartedAt: optionalString("invalid"), SessionEndedAt: optionalString("2026-10-25T12:00:00Z")}, nil},
		{"reversed", pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", CoverageStart: optionalString("2026-10-26T00:00:00Z"), CoverageEnd: optionalString("2026-10-25T12:00:00Z")}, nil},
		{"partial session with source interval", pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", SessionStartedAt: optionalString("2026-10-01T00:00:00Z"), CoverageStart: optionalString("2026-10-24T23:00:00Z"), CoverageEnd: optionalString("2026-10-26T00:00:00Z")}, []string{"2026-10-25"}},
	} {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, trustedTargetDateRange(tt.target)) })
	}
}

func TestHistoricalTrustedLongIntervalCancelsDuringBoundedRead(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := testTarget()
	target.CoverageStart = optionalString("2000-01-01T00:00:00Z")
	target.CoverageEnd = optionalString("2099-01-01T00:00:00Z")
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixed", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
	}})
	host.sessions = nil
	enableCollectorSourceReader(t)
	started := make(chan struct{})
	p.run = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	intervals := []historicalImportInterval{{Start: "2000-01-01", End: "2098-12-31"}}
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
		SnapshotID: "fixed", SnapshotUpperBound: 1, Phase: importPhaseDaily, Intervals: intervals,
		DaysTotal: importIntervalDays(intervals), NextDay: "2000-01-01",
	}, true))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.runHistoricalImport(ctx, "ws")
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the bounded source read never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop the bounded source read")
	}
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCancelled, state.Status)
	require.Equal(t, []historicalImportInterval{{Start: "2000-01-01", End: "2098-12-31"}}, state.Intervals)
	require.Equal(t, "2000-01-01", state.NextDay, "the first daily step resumes at the interval start")
	require.Zero(t, state.DaysDone)
	require.Equal(t, importIntervalDays(state.Intervals), state.DaysTotal)
	require.Greater(t, state.DaysTotal, 1)
}

func TestUsageHistoryProjectionReadyEmptyAllowsManualCalculationWhenDisabled(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.config[configKeyCollect] = false
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g-empty"}, nil
	}
	var calls atomic.Int32
	p.run = collectorSourceRunner(t, func(request sourceReaderRequest, _ int) combinedSourceReport {
		calls.Add(1)
		return readyCollectorSourceReport(request, "fixture", []sessionModelEntry{{
			SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", Cost: 1, MessageCount: 9,
		}}, []sessionModelEntry{})
	})
	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", false)
	require.NoError(t, err)
	require.Equal(t, reportStateReady, response.ReportState)
	require.True(t, response.Found)
	require.False(t, response.Saved)
	require.True(t, response.CostKnown)
	require.InDelta(t, 1, response.Cost, 1e-9)
	require.Zero(t, response.Turns)
	require.Equal(t, int32(1), calls.Load())
	require.Zero(t, host.usage.upserts)
}

func TestUsageHistoryProjectionDeniedReadDoesNotReplayCachedSelection(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1"}, nil
	}
	_, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, nil, status.Error(codes.PermissionDenied, "access revoked")
	}
	response, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.False(t, found)
	require.Nil(t, response)
}

func TestUsageHistoryProjectionUncachedPreparingRowsRemainUnavailable(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(999), &pluginsdk.PageInfo{ProjectionStatus: "preparing", ProjectionGeneration: "uncompleted", ProjectionPending: true}, nil
	}
	response, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.False(t, response.Found)
	require.False(t, response.CostKnown)
	require.False(t, response.Saved)
	require.Zero(t, response.Input)
	require.Empty(t, response.ProjectionGeneration)
	require.Equal(t, "uncompleted", response.PendingProjectionGeneration)
}

func TestUsageHistoryProjectionDisabledRefreshKeepsCompletedSelectionDuringLag(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1"}, nil
	}
	_, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	host.config[configKeyCollect] = false
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return canonicalFixture(2), &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "g1", ProjectionPending: true}, nil
	}
	var calls atomic.Int32
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"entries":[]}`), nil
	}
	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", true)
	require.NoError(t, err)
	require.True(t, response.Saved)
	require.True(t, response.CanonicalPending)
	require.Equal(t, int64(2), response.Input)
	require.Zero(t, calls.Load())
}

func TestUsageHistoryCanonicalKandevTurnsRemainAvailable(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		rows := canonicalFixture(3)
		rows[0].Turns = ptr(3)
		return rows, &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "canonical-turns"}, nil
	}
	response, found := p.savedSessionUsage(context.Background(), "ws", "task-1", "session-1", 1, 10)
	require.True(t, found)
	require.Equal(t, int64(3), response.Turns)
	require.Equal(t, "3", *response.TokenAmounts["turns"])
	require.InDelta(t, 0.01, response.CostPerTurn, 1e-12)
}
