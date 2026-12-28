package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSessionUsageActionLiveWithoutHistory(t *testing.T) {
	for _, collect := range []bool{false, true} {
		t.Run(fmt.Sprintf("collect=%t", collect), func(t *testing.T) {
			var retainedCalls atomic.Int32
			p, host := historyPlugin(t, retainedProtocolFixture{
				list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
					retainedCalls.Add(1)
					return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.Unimplemented, "history is off")
				},
				report: func(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
					retainedCalls.Add(1)
					return pluginsdk.UsageObservationBatchResultV1{}, status.Error(codes.Unimplemented, "history is off")
				},
			})
			host.config[configKeyCollect] = collect
			host.sessions[0].AgentDisplayName = "Claude Code"
			transcript := "00000000-0000-7000-8000-000000000001"
			var runs atomic.Int32
			p.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
				require.Len(t, args, 1, "live history-off uses only the bounded reader request path")
				require.NotContains(t, fmt.Sprint(name, args), "models", "no broad tokscale command may run")
				body, err := os.ReadFile(args[0])
				require.NoError(t, err)
				var sourceRequest sourceReaderRequest
				require.NoError(t, json.Unmarshal(body, &sourceRequest))
				require.Equal(t, "claude", sourceRequest.Provider)
				require.False(t, sourceRequest.MetadataOnly)
				require.Equal(t, estimateDiscoveryEntryLimit, sourceRequest.DiscoveryEntryLimit,
					"history-off estimates bound directory discovery explicitly")
				require.Len(t, sourceRequest.Targets, 1, "history-off reads one authorized transcript")
				require.Equal(t, transcript, sourceRequest.Targets[0].TranscriptID)
				cost := runs.Add(1)
				entries := []sessionModelEntry{
					{SessionID: transcript, Model: "model", Input: 42, Cost: float64(cost)},
					{SessionID: "other", Model: "other", Input: 99, Cost: 99},
				}
				response, err := json.Marshal(combinedSourceReport{
					Lifetime: entries,
					Daily:    []sessionModelEntry{},
					Targets: map[string]sourceTargetResult{
						sourceRequest.Targets[0].Key: {Status: sourceTargetReady},
					},
				})
				require.NoError(t, err)
				return response, nil
			}
			request := &pluginsdk.PluginActionRequest{ActionKey: actionKeySessionUsage, Context: pluginsdk.VerifiedActionContext{
				ActorID: "viewer", WorkspaceID: "ws", TaskID: "task-1", SessionID: "session-1",
				LiveUsageSource: &pluginsdk.LiveUsageSource{Status: pluginsdk.LiveUsageSourceEligible, TranscriptID: transcript},
			}}
			call := func() sessionCostResponse {
				t.Helper()
				response, err := p.HandleAction(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, 200, response.Status)
				return decode(t, response.Body)
			}
			first := call()
			require.Equal(t, reportStateReady, first.ReportState)
			require.True(t, first.Found)
			require.True(t, first.LiveEstimate)
			require.False(t, first.Saved)
			require.Equal(t, int64(42), first.Input)
			require.InDelta(t, 1, first.Cost, 0)
			require.Equal(t, transcript, first.ACPSessionID)
			require.Equal(t, int32(1), runs.Load())

			cached := call()
			require.Equal(t, reportStateReady, cached.ReportState)
			require.Equal(t, first.GeneratedAt, cached.GeneratedAt, "cached reads preserve observation time")
			require.InDelta(t, 1, cached.Cost, 0)
			require.Equal(t, int32(1), runs.Load(), "repeated opens reuse the bounded estimate")

			request.Body = []byte(`{"refresh":true}`)
			refreshed := call()
			require.Equal(t, reportStateReady, refreshed.ReportState)
			require.InDelta(t, 2, refreshed.Cost, 0)
			require.Equal(t, int32(2), runs.Load(), "explicit refresh performs one new bounded read")
			request.Body = nil
			require.InDelta(t, 2, call().Cost, 0)
			require.Equal(t, int32(2), runs.Load())

			request.Body = []byte(`{"refresh":true}`)
			request.Context.LiveUsageSource = &pluginsdk.LiveUsageSource{Status: pluginsdk.LiveUsageSourceIneligible}
			denied := call()
			require.False(t, denied.Found)
			require.Empty(t, denied.ACPSessionID)
			require.Equal(t, "source_ineligible", denied.ReportError)
			require.Empty(t, denied.Compatibility)
			require.Equal(t, int32(2), runs.Load())
			require.Zero(t, retainedCalls.Load())
			require.Zero(t, host.usage.listings)
			p.toolbar.mu.Lock()
			require.False(t, p.toolbar.active, "history-off does not start a full toolbar report")
			require.Nil(t, p.toolbar.snapshot)
			p.toolbar.mu.Unlock()
		})
	}
}

func liveRequest(transcript string, refresh bool) *pluginsdk.PluginActionRequest {
	body := []byte(nil)
	if refresh {
		body = []byte(`{"refresh":true}`)
	}
	return &pluginsdk.PluginActionRequest{
		ActionKey: actionKeySessionUsage,
		Context: pluginsdk.VerifiedActionContext{
			ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1",
			LiveUsageSource: &pluginsdk.LiveUsageSource{Status: pluginsdk.LiveUsageSourceEligible, TranscriptID: transcript},
		},
		Body: body,
	}
}

func TestLiveWithoutHistoryConfiguredCommandUsesScopedReader(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, nil)
	f.host.config[configKeyCommand] = "/usr/local/bin/tokscale"
	response, err := f.p.HandleAction(t.Context(), liveRequest(estimateTranscript, false))
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	decoded := decode(t, response.Body)
	require.True(t, decoded.LiveEstimate)
	require.True(t, decoded.Found)
	require.Equal(t, int32(1), f.readerCalls.Load(), "configured command keeps the scoped reader")
	require.Zero(t, f.tokscaleRuns.Load(), "configured command is not run as a broad report")
}

func TestLiveWithoutHistoryMissingSourceReturnsGuidanceWithoutCLI(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, func(_ context.Context, request sourceReaderRequest, _ int) (combinedSourceReport, error) {
		return combinedSourceReport{
			Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{},
			Targets: map[string]sourceTargetResult{request.Targets[0].Key: {Status: sourceTargetMissing}},
		}, nil
	})
	f.host.config[configKeyCommand] = "/usr/local/bin/tokscale"
	for attempt := 0; attempt < 2; attempt++ {
		response, err := f.p.HandleAction(t.Context(), liveRequest(estimateTranscript, attempt == 1))
		require.NoError(t, err)
		require.Equal(t, 200, response.Status)
		decoded := decode(t, response.Body)
		require.Equal(t, reportStateFailed, decoded.ReportState)
		require.Equal(t, "source_missing", decoded.ReportError)
		require.Equal(t, "source_missing", decoded.Compatibility)
		require.False(t, decoded.Found)
		require.False(t, decoded.CostKnown)
	}
	require.Equal(t, int32(2), f.readerCalls.Load(), "cold and refresh checks use the scoped reader")
	require.Zero(t, f.tokscaleRuns.Load(), "missing sources never fall back to an unscoped CLI report")
}

func TestLiveWithoutHistoryUnsupportedSourceFailsWithGuidance(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, func(_ context.Context, request sourceReaderRequest, _ int) (combinedSourceReport, error) {
		return combinedSourceReport{
			Lifetime: []sessionModelEntry{},
			Daily:    []sessionModelEntry{},
			Targets:  map[string]sourceTargetResult{request.Targets[0].Key: {Status: sourceTargetUnsupported}},
		}, nil
	})
	for attempt := 0; attempt < 2; attempt++ {
		response, err := f.p.HandleAction(t.Context(), liveRequest(estimateTranscript, attempt == 1))
		require.NoError(t, err)
		require.Equal(t, 200, response.Status)
		decoded := decode(t, response.Body)
		require.Equal(t, reportStateFailed, decoded.ReportState)
		require.Equal(t, "source_unsupported", decoded.ReportError)
		require.Equal(t, "source_unsupported", decoded.Compatibility)
		require.False(t, decoded.Found)
		require.False(t, decoded.CostKnown)
		require.Zero(t, decoded.Total)
	}
	require.Equal(t, int32(2), f.readerCalls.Load())
	require.Zero(t, f.tokscaleRuns.Load(), "unsupported or ambiguous sources never broaden to CLI")
}

func TestLiveMembershipCheckPreservesRetainedCheckpoint(t *testing.T) {
	p, _ := historyPlugin(t, retainedProtocolFixture{})
	response := parsedUsage(t, `{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"new","input":42,"cost":1}]}`)
	key := tokscaleMembershipKey("00000000-0000-7000-8000-000000000001", usageCoverage{})
	saved := tokscaleMembershipCheckpoint{Version: 1, Members: []string{"previous-model"}}
	require.NoError(t, p.writeUsageState(t.Context(), tokscaleMembershipStateID, key, saved))

	require.ErrorIs(t, p.checkTokscaleMembership(t.Context(), response, usageCoverage{}, inspectLiveMembership), errTokscaleMembership)
	var current tokscaleMembershipCheckpoint
	found, err := p.readUsageState(t.Context(), tokscaleMembershipStateID, key, &current)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, saved, current)
}

func TestResponsiveRefreshKeepsLiveOnlyCostsWhenOwnershipCapabilityIsMissing(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.ownershipAPI = nil
	host.config[configKeyCollect] = true
	p.run = collectorSourceRunner(t, func(request sourceReaderRequest, _ int) combinedSourceReport {
		return readyCollectorSourceReport(request, "fixture", []sessionModelEntry{{
			SessionID: "00000000-0000-7000-8000-000000000001", Model: "model", Input: 42, Cost: 0.25,
		}}, []sessionModelEntry{})
	})
	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", true)
	require.NoError(t, err)
	require.True(t, response.Found)
	require.False(t, response.Saved)
	require.Equal(t, int64(42), response.Input)
	require.Equal(t, "upgrade_required", response.Compatibility)
	require.Zero(t, host.usage.upserts, "an incompatible Host must not receive retained writes")
}

func TestRetainedWorkersCannotReadSourcesWhenHistoryIsOff(t *testing.T) {
	var lookups atomic.Int32
	p, host := historyPlugin(t, retainedProtocolFixture{
		list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			lookups.Add(1)
			return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.Unimplemented, "history is off")
		},
	})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.sessions = isolationSessions()[:1]
	var runs atomic.Int32
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		runs.Add(1)
		return nil, nil
	}
	ctx := t.Context()
	require.NoError(t, p.saveCollectorCheckpoint(ctx, host, collectorCheckpoint{
		Initialized: true, Pending: map[string]collectorPending{
			"session-1": {
				TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", WorkspaceID: "ws",
				SubjectBinding: "saved-binding", State: "RUNNING",
			},
		},
	}))
	require.ErrorIs(t, p.collectOnce(ctx), errUsageHistoryUnsupported)
	require.Positive(t, lookups.Load())
	beforeImport := lookups.Load()

	state := historicalImportState{
		WorkspaceID: "ws", RunID: "saved-run", SchemaVersion: importSchemaVersion,
		Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "saved-snapshot", SnapshotUpperBound: 1,
	}
	require.NoError(t, p.writeHistoricalImportState(ctx, "ws", state, true))
	require.NoError(t, p.writeImportQueue(ctx, []string{"ws"}))
	p.resumeHistoricalImports()
	require.Greater(t, lookups.Load(), beforeImport)
	queue, err := p.readImportQueue(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"ws"}, queue)
	require.Zero(t, runs.Load())
}
