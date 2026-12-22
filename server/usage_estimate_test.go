package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const estimateTranscript = "00000000-0000-7000-8000-000000000001"

type usageEstimateFixture struct {
	p            *plugin
	host         *retainedFixtureHost
	readerCalls  atomic.Int32
	tokscaleRuns atomic.Int32
	mu           sync.Mutex
	requests     []sourceReaderRequest
}

func newUsageEstimateFixture(
	t *testing.T,
	list func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error),
	reply func(context.Context, sourceReaderRequest, int) (combinedSourceReport, error),
) *usageEstimateFixture {
	t.Helper()
	p, host := historyPlugin(t, retainedProtocolFixture{list: list})
	fixture := &usageEstimateFixture{p: p, host: host}
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, &pluginsdk.PageInfo{ProjectionStatus: "preparing", ProjectionPending: true}, nil
	}
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		fixture.tokscaleRuns.Add(1)
		return nil, errors.New("tokscale CLI must not run for a preparation estimate")
	}
	p.ownershipSourceRun = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		fixture.readerCalls.Add(1)
		require.Len(t, args, 1)
		body, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceReaderRequest
		require.NoError(t, json.Unmarshal(body, &request))
		fixture.mu.Lock()
		fixture.requests = append(fixture.requests, request)
		fixture.mu.Unlock()
		if reply != nil {
			report, err := reply(ctx, request, int(fixture.readerCalls.Load()))
			if err != nil {
				return nil, err
			}
			return json.Marshal(report)
		}
		require.Len(t, request.Targets, 1)
		target := request.Targets[0]
		return json.Marshal(combinedSourceReport{
			Lifetime: []sessionModelEntry{{
				SessionID: target.TranscriptID, Model: "estimate-model", Input: 10, Output: 5,
				CacheRead: 2, CacheWrite: 0, Reasoning: 1, MessageCount: 2, Cost: 0.12,
			}},
			Daily: []sessionModelEntry{},
			Targets: map[string]sourceTargetResult{
				target.Key: {Status: sourceTargetReady},
			},
		})
	}
	return fixture
}

func (f *usageEstimateFixture) requestRequests() []sourceReaderRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sourceReaderRequest(nil), f.requests...)
}

func (f *usageEstimateFixture) call(t *testing.T, refresh bool) sessionCostResponse {
	t.Helper()
	body := []byte(nil)
	if refresh {
		body = []byte(`{"refresh":true}`)
	}
	response, err := f.p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeySessionUsage,
		Context: pluginsdk.VerifiedActionContext{
			ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1",
		},
		Body: body,
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	return decode(t, response.Body)
}

// @covers AC-COSTS-USAGE-STARTUP-003.1 AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimateServesEligiblePreparationOnce(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, nil)
	response := f.call(t, false)
	require.True(t, response.LiveEstimate)
	require.False(t, response.Saved)
	require.True(t, response.CanonicalPending)
	require.True(t, response.ProjectionPending)
	require.Equal(t, reportStatePending, response.ReportState)
	require.True(t, response.Found)
	require.True(t, response.CostKnown)
	require.InDelta(t, 0.12, response.Cost, 1e-12)
	require.Equal(t, int64(10), response.Input)
	require.Equal(t, int64(5), response.Output)
	require.Equal(t, int64(2), response.CacheRead)
	require.Equal(t, estimateTranscript, response.ACPSessionID)
	require.Zero(t, f.tokscaleRuns.Load(), "preparation estimate must not invoke tokscale")
	require.Equal(t, int32(1), f.readerCalls.Load())
	requests := f.requestRequests()
	require.Len(t, requests, 1)
	require.Len(t, requests[0].Targets, 1, "only one transcript may be read")
	require.Equal(t, estimateTranscript, requests[0].Targets[0].TranscriptID)

	for _, refresh := range []bool{false, true, false} {
		again := f.call(t, refresh)
		require.True(t, again.LiveEstimate)
		require.False(t, again.Saved)
		require.True(t, again.CanonicalPending)
		require.InDelta(t, 0.12, again.Cost, 1e-12)
		require.Equal(t, int32(1), f.readerCalls.Load(), "warm polls reuse the matching in-memory estimate")
	}
	require.Zero(t, f.tokscaleRuns.Load())
}

// @covers AC-COSTS-USAGE-STARTUP-003.1
func TestUsageHistoryEstimateReusesMatchingInMemorySnapshot(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, nil)
	f.p.toolbar.mu.Lock()
	f.p.toolbar.snapshot = &reportSnapshot{
		generatedAt: time.Now(), tokscale: InstallStatus{Installed: true},
		entries: []sessionModelEntry{
			{SessionID: "other-transcript", Model: "decoy", Input: 999, Cost: 99},
			{SessionID: estimateTranscript, Model: "snapshot-model", Input: 7, Cost: 0.5},
		},
	}
	f.p.toolbar.mu.Unlock()
	response := f.call(t, true)
	require.True(t, response.LiveEstimate)
	require.False(t, response.Saved)
	require.True(t, response.CanonicalPending)
	require.InDelta(t, 0.5, response.Cost, 1e-12)
	require.Equal(t, int64(7), response.Input)
	require.Zero(t, f.readerCalls.Load(), "a matching in-memory result supplies the estimate without a new read")
	require.Zero(t, f.tokscaleRuns.Load())
}

// @covers AC-COSTS-USAGE-STARTUP-003.1 AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimateRejectsIneligibleUnsupportedAndMissingEvidence(t *testing.T) {
	t.Run("target_ineligible", func(t *testing.T) {
		f := newUsageEstimateFixture(t, func(ctx context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			target := testTarget()
			target.SourceScopeStatus = "mixed"
			return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
		}, nil)
		response := f.call(t, false)
		require.False(t, response.LiveEstimate)
		require.False(t, response.Saved)
		require.True(t, response.CanonicalPending)
		require.False(t, response.CostKnown)
		require.Zero(t, response.Cost)
		require.Equal(t, estimateReasonSourceIneligible, response.EstimateReason)
		require.Zero(t, f.readerCalls.Load())
		require.Zero(t, f.tokscaleRuns.Load())
	})

	t.Run("configured_broad_command_is_not_fallback", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, nil)
		f.host.config[configKeyCommand] = "custom-tokscale"
		response := f.call(t, true)
		require.False(t, response.LiveEstimate)
		require.True(t, response.CanonicalPending)
		require.False(t, response.CostKnown)
		require.Zero(t, response.Cost)
		require.Equal(t, estimateReasonSourceUnavailable, response.EstimateReason)
		require.Zero(t, f.readerCalls.Load())
		require.Zero(t, f.tokscaleRuns.Load())
	})

	t.Run("no_transcript", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, nil)
		f.host.sessions = nil
		response := f.call(t, false)
		require.False(t, response.LiveEstimate)
		require.True(t, response.CanonicalPending)
		require.False(t, response.Found)
		require.False(t, response.CostKnown)
		require.Equal(t, estimateReasonNoTranscript, response.EstimateReason)
		require.Zero(t, f.readerCalls.Load())
	})

	t.Run("membership_ambiguous", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, nil)
		key := tokscaleMembershipKey(estimateTranscript, usageCoverage{})
		require.NoError(t, f.p.writeUsageState(context.Background(), tokscaleMembershipStateID, key,
			tokscaleMembershipCheckpoint{Version: 1, Members: []string{"previous-model"}}))
		response := f.call(t, false)
		require.False(t, response.LiveEstimate)
		require.True(t, response.CanonicalPending)
		require.False(t, response.Found)
		require.False(t, response.CostKnown)
		require.Equal(t, estimateReasonSourceAmbiguous, response.EstimateReason)
		require.Equal(t, int32(1), f.readerCalls.Load())
	})

	for _, tc := range []struct {
		name   string
		status sourceTargetStatus
		reason string
	}{
		{name: "source_missing", status: sourceTargetMissing, reason: estimateReasonNoTranscript},
		{name: "source_unsupported", status: sourceTargetUnsupported, reason: estimateReasonSourceUnavailable},
		{name: "source_read_failed", status: sourceTargetReadFailed, reason: estimateReasonEstimateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageEstimateFixture(t, nil, func(_ context.Context, request sourceReaderRequest, _ int) (combinedSourceReport, error) {
				return combinedSourceReport{
					Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{},
					Targets: map[string]sourceTargetResult{request.Targets[0].Key: {Status: tc.status}},
				}, nil
			})
			response := f.call(t, false)
			require.False(t, response.LiveEstimate)
			require.True(t, response.CanonicalPending)
			require.False(t, response.Found)
			require.False(t, response.CostKnown)
			require.Zero(t, response.Cost)
			require.Equal(t, tc.reason, response.EstimateReason)
			require.Equal(t, int32(1), f.readerCalls.Load())
			require.Zero(t, f.tokscaleRuns.Load())
		})
	}
}

// @covers AC-COSTS-USAGE-STARTUP-003.2 AC-COSTS-USAGE-STARTUP-001.2
func TestUsageHistoryEstimateCancellationClearsRequestOwnedRead(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	f := newUsageEstimateFixture(t, nil, func(ctx context.Context, _ sourceReaderRequest, _ int) (combinedSourceReport, error) {
		close(started)
		<-release
		return combinedSourceReport{Lifetime: []sessionModelEntry{{SessionID: estimateTranscript, Model: "late", Input: 99, Cost: 9}}, Daily: []sessionModelEntry{}}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *pluginsdk.PluginActionResponse, 1)
	go func() {
		response, err := f.p.HandleAction(ctx, &pluginsdk.PluginActionRequest{
			ActionKey: actionKeySessionUsage,
			Context:   pluginsdk.VerifiedActionContext{ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1"},
		})
		if err != nil {
			done <- nil
			return
		}
		done <- response
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("bounded estimate read did not start")
	}
	cancel()
	close(release)
	var action *pluginsdk.PluginActionResponse
	select {
	case action = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled estimate request did not return")
	}
	if action != nil && action.Status == 200 {
		decoded := decode(t, action.Body)
		require.False(t, decoded.LiveEstimate, "a canceled request must not publish its late estimate")
		require.NotEqual(t, int64(99), decoded.Input)
	}
	// The canceled read is not cached; the next request starts a fresh read.
	f.p.ownershipSourceRun = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		f.readerCalls.Add(1)
		body, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceReaderRequest
		require.NoError(t, json.Unmarshal(body, &request))
		return json.Marshal(combinedSourceReport{
			Lifetime: []sessionModelEntry{{SessionID: request.Targets[0].TranscriptID, Model: "fresh", Input: 3, Cost: 0.03}},
			Daily:    []sessionModelEntry{},
			Targets:  map[string]sourceTargetResult{request.Targets[0].Key: {Status: sourceTargetReady}},
		})
	}
	response := f.call(t, false)
	require.True(t, response.LiveEstimate)
	require.Equal(t, int64(3), response.Input)
	require.Equal(t, int32(2), f.readerCalls.Load())
}

// @covers AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimateDenialClearsCachedEstimate(t *testing.T) {
	denied := atomic.Bool{}
	f := newUsageEstimateFixture(t, func(ctx context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		if denied.Load() {
			return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.PermissionDenied, "scope no longer authorized")
		}
		return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{Targets: []pluginsdk.UsageCollectionTargetV1{testTarget()}}), nil
	}, nil)
	first := f.call(t, false)
	require.True(t, first.LiveEstimate)
	require.Equal(t, int32(1), f.readerCalls.Load())

	denied.Store(true)
	response, err := f.p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeySessionUsage,
		Context:   pluginsdk.VerifiedActionContext{ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1"},
	})
	require.NoError(t, err)
	require.Equal(t, 403, response.Status)

	denied.Store(false)
	after := f.call(t, false)
	require.True(t, after.LiveEstimate)
	require.Equal(t, int32(2), f.readerCalls.Load(), "a denial must not leave a reusable cached estimate")
}

// @covers AC-COSTS-USAGE-STARTUP-003.1
func TestUsageHistoryEstimateUsesOnlyTheExactCurrentTarget(t *testing.T) {
	f := newUsageEstimateFixture(t, func(ctx context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		target := testTarget()
		target.SubjectBinding = "changed-binding"
		target.SessionID = optionalString("session-2")
		return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
	}, nil)
	response, err := f.p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeySessionUsage,
		Context:   pluginsdk.VerifiedActionContext{ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1"},
	})
	require.NoError(t, err)
	require.Equal(t, 404, response.Status)
	require.Zero(t, f.readerCalls.Load())
}
