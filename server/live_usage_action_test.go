package main

import (
	"context"
	"fmt"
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
			var runs atomic.Int32
			p.run = func(context.Context, string, ...string) ([]byte, error) {
				cost := runs.Add(1)
				return fmt.Appendf(nil, `{"entries":[{"sessionId":"local","model":"model","input":42,"cost":%d},{"sessionId":"other","model":"other","input":99,"cost":99}]}`, cost), nil
			}
			request := &pluginsdk.PluginActionRequest{ActionKey: actionKeySessionUsage, Context: pluginsdk.VerifiedActionContext{
				ActorID: "viewer", WorkspaceID: "ws", TaskID: "task-1", SessionID: "session-1",
				LiveUsageSource: &pluginsdk.LiveUsageSource{Status: pluginsdk.LiveUsageSourceEligible, TranscriptID: "local"},
			}}
			call := func() sessionCostResponse {
				t.Helper()
				response, err := p.HandleAction(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, 200, response.Status)
				return decode(t, response.Body)
			}
			require.Equal(t, reportStatePending, call().ReportState)
			waitForReport(t, p)
			result := call()
			require.True(t, result.Found)
			require.False(t, result.Saved)
			require.Equal(t, int64(42), result.Input)
			require.InDelta(t, 1, result.Cost, 0)

			request.Body = []byte(`{"refresh":true}`)
			require.Equal(t, reportStatePending, call().ReportState)
			waitForReport(t, p)
			request.Body = nil
			require.InDelta(t, 2, call().Cost, 0)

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
			require.Empty(t, host.state)
		})
	}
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
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model","input":42,"cost":0.25}]}`), nil
	}
	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", true)
	require.NoError(t, err)
	if response.ReportState == reportStatePending {
		waitForReport(t, p)
		response, err = p.responsiveSessionUsage(context.Background(), "ws", "task-1", "session-1", true)
		require.NoError(t, err)
	}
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
