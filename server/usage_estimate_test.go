package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	require.Equal(t, estimateDiscoveryEntryLimit, requests[0].DiscoveryEntryLimit,
		"interactive estimates bound directory discovery explicitly")

	for _, refresh := range []bool{false, false} {
		again := f.call(t, refresh)
		require.True(t, again.LiveEstimate)
		require.False(t, again.Saved)
		require.True(t, again.CanonicalPending)
		require.InDelta(t, 0.12, again.Cost, 1e-12)
		require.Equal(t, response.GeneratedAt, again.GeneratedAt, "warm polls preserve observation time")
		require.Equal(t, int32(1), f.readerCalls.Load(), "warm polls reuse the matching in-memory estimate")
	}
	refreshed := f.call(t, true)
	require.True(t, refreshed.LiveEstimate)
	require.Equal(t, int32(2), f.readerCalls.Load(), "explicit refresh performs one bounded new read")
	require.Equal(t, reportStatePending, f.call(t, false).ReportState)
	require.Equal(t, int32(2), f.readerCalls.Load())
	require.Zero(t, f.tokscaleRuns.Load())
}

// @covers AC-COSTS-USAGE-STARTUP-003.1 AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimatePreservesPriceCoverage(t *testing.T) {
	knownFalse, knownTrue := false, true
	replyEntries := func(entries []sessionModelEntry) func(context.Context, sourceReaderRequest, int) (combinedSourceReport, error) {
		return func(_ context.Context, request sourceReaderRequest, _ int) (combinedSourceReport, error) {
			target := request.Targets[0]
			for index := range entries {
				entries[index].SessionID = target.TranscriptID
			}
			return combinedSourceReport{
				Lifetime: append([]sessionModelEntry(nil), entries...), Daily: []sessionModelEntry{},
				Targets: map[string]sourceTargetResult{target.Key: {Status: sourceTargetReady}},
			}, nil
		}
	}

	t.Run("unpriced", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, replyEntries([]sessionModelEntry{{
			Model: "review-unknown-model-991", Input: 12, Output: 3, Cost: 0,
			PriceCoverageComplete: &knownFalse,
		}}))
		response := f.call(t, false)
		require.True(t, response.LiveEstimate)
		require.True(t, response.Found)
		require.False(t, response.CostKnown, "unknown prices must not become a known zero")
		require.Zero(t, response.Cost)
		require.Equal(t, int64(12), response.Input)
		require.Equal(t, int64(3), response.Output)
		require.Len(t, response.Models, 1)
		require.NotNil(t, response.Models[0].CostKnown)
		require.False(t, *response.Models[0].CostKnown)
		require.Nil(t, response.Models[0].ExactCost)
		cached := f.call(t, false)
		require.False(t, cached.CostKnown, "cache preserves unknown price coverage")
		require.Equal(t, int64(12), cached.Input)
		require.Equal(t, int64(3), cached.Output)
		require.Equal(t, int32(1), f.readerCalls.Load())
	})

	t.Run("mixed priced and unpriced", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, replyEntries([]sessionModelEntry{
			{Model: "priced-model", Input: 12, Output: 3, Cost: 0.12, PriceCoverageComplete: &knownTrue},
			{Model: "unpriced-model", Input: 10, Output: 5, Cost: 0, PriceCoverageComplete: &knownFalse},
		}))
		response := f.call(t, false)
		require.True(t, response.LiveEstimate)
		require.False(t, response.CostKnown, "any unpriced row makes the total unknown")
		require.Zero(t, response.Cost)
		require.Equal(t, int64(22), response.Input, "tokens remain available for mixed pricing")
		require.Equal(t, int64(8), response.Output)
		require.Len(t, response.Models, 2)
		require.NotNil(t, response.Models[0].CostKnown)
		require.True(t, *response.Models[0].CostKnown)
		require.InDelta(t, 0.12, response.Models[0].Cost, 1e-12)
		require.NotNil(t, response.Models[0].ExactCost)
		require.NotNil(t, response.Models[1].CostKnown)
		require.False(t, *response.Models[1].CostKnown)
		require.Nil(t, response.Models[1].ExactCost)
	})

	t.Run("measured zero", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, replyEntries([]sessionModelEntry{{
			Model: "free-model", Input: 12, Output: 3, Cost: 0,
			PriceCoverageComplete: &knownTrue,
		}}))
		response := f.call(t, false)
		require.True(t, response.CostKnown, "a fully priced zero stays a known zero")
		require.Zero(t, response.Cost)
		require.Len(t, response.Models, 1)
		require.NotNil(t, response.Models[0].CostKnown)
		require.True(t, *response.Models[0].CostKnown)
		require.NotNil(t, response.Models[0].ExactCost)
		require.Equal(t, "0", *response.Models[0].ExactCost)
	})
}

// @covers AC-COSTS-USAGE-STARTUP-003.1
func TestUsageHistoryEstimateReusesMatchingInMemorySnapshot(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, nil)
	observedAt := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f.p.now = func() time.Time { return observedAt.Add(5 * time.Second) }
	f.p.toolbar.mu.Lock()
	f.p.toolbar.snapshot = &reportSnapshot{
		generatedAt: observedAt, tokscale: InstallStatus{Installed: true, Source: "path", Command: "tokscale"},
		entries: []sessionModelEntry{
			{SessionID: "other-transcript", Model: "decoy", Input: 999, Cost: 99},
			{SessionID: estimateTranscript, Model: "snapshot-model", Input: 7, Cost: 0.5},
		},
	}
	f.p.toolbar.mu.Unlock()
	response := f.call(t, false)
	require.True(t, response.LiveEstimate)
	require.False(t, response.Saved)
	require.True(t, response.CanonicalPending)
	require.InDelta(t, 0.5, response.Cost, 1e-12)
	require.Equal(t, int64(7), response.Input)
	require.Equal(t, observedAt.Format(time.RFC3339), response.GeneratedAt, "reused snapshots keep their actual observation time")
	require.Zero(t, f.readerCalls.Load(), "a matching in-memory result supplies the estimate without a new read")
	require.Zero(t, f.tokscaleRuns.Load())

	refreshed := f.call(t, true)
	require.True(t, refreshed.LiveEstimate)
	require.InDelta(t, 0.12, refreshed.Cost, 1e-12, "explicit refresh does not reuse a stale snapshot")
	require.Equal(t, int32(1), f.readerCalls.Load())
}

// @covers AC-COSTS-USAGE-STARTUP-003.1 AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimateNeverRunsForMixedUnknownOrFailedPublication(t *testing.T) {
	cases := []struct {
		name      string
		canonical func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error)
		wantError string
	}{
		{
			name: "mixed_ready_generations",
			canonical: func(_ context.Context, _ pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				if page.Cursor == "" {
					return nil, &pluginsdk.PageInfo{HasMore: true, NextCursor: "next", ProjectionStatus: "ready", ProjectionGeneration: "A"}, nil
				}
				return nil, &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "B"}, nil
			},
			wantError: reportErrorInvalidPublication,
		},
		{
			name: "unknown_projection",
			canonical: func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return nil, &pluginsdk.PageInfo{ProjectionStatus: "unknown", ProjectionGeneration: "opaque"}, nil
			},
			wantError: reportErrorInvalidPublication,
		},
		{
			name: "unavailable_host",
			canonical: func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return nil, nil, status.Error(codes.Unavailable, "review outage")
			},
			wantError: reportErrorSavedUnavailable,
		},
		{
			name: "deadline",
			canonical: func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return nil, nil, status.Error(codes.DeadlineExceeded, "review timeout")
			},
			wantError: reportErrorSavedTimeout,
		},
		{
			name: "superseded_publication",
			canonical: func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return nil, nil, status.Error(codes.FailedPrecondition, "publication changed")
			},
			wantError: reportErrorSavedUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageEstimateFixture(t, nil, nil)
			f.host.usage.canonicalFn = tc.canonical
			response := f.call(t, false)
			require.False(t, response.LiveEstimate)
			require.False(t, response.Found)
			require.False(t, response.Saved)
			require.False(t, response.CostKnown)
			require.Zero(t, response.Cost)
			require.False(t, response.CanonicalPending)
			require.False(t, response.ProjectionPending)
			require.Equal(t, reportStateFailed, response.ReportState)
			require.Equal(t, tc.wantError, response.ReportError)
			require.Zero(t, f.readerCalls.Load(), "publication errors must never launch an estimate read")
			require.Zero(t, f.tokscaleRuns.Load())
		})
	}
}

// @covers AC-COSTS-USAGE-STARTUP-003.1 AC-COSTS-USAGE-STARTUP-003.2
func TestUsageHistoryEstimateCacheAgeAndChangedSource(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f := newUsageEstimateFixture(t, nil, func(_ context.Context, request sourceReaderRequest, call int) (combinedSourceReport, error) {
		target := request.Targets[0]
		return combinedSourceReport{
			Lifetime: []sessionModelEntry{{
				SessionID: target.TranscriptID, Model: "estimate-model", Input: int64(call) * 10,
				Cost: float64(call) * 0.12,
			}},
			Daily: []sessionModelEntry{},
			Targets: map[string]sourceTargetResult{
				target.Key: {Status: sourceTargetReady},
			},
		}, nil
	})
	f.p.now = func() time.Time { return now }
	first := f.call(t, false)
	require.Equal(t, now.Format(time.RFC3339), first.GeneratedAt)
	require.InDelta(t, 0.12, first.Cost, 1e-12)
	require.Equal(t, int32(1), f.readerCalls.Load())
	for step := 1; step <= 10; step++ {
		now = now.Add(2 * time.Second)
		polled := f.call(t, false)
		require.Equal(t, first.GeneratedAt, polled.GeneratedAt)
		require.InDelta(t, 0.12, polled.Cost, 1e-12)
		require.Equal(t, int32(1), f.readerCalls.Load(), "automatic polls reuse the bounded cache")
	}
	now = now.Add(usageEstimateSuccessTTL)
	expired := f.call(t, false)
	require.Equal(t, int32(2), f.readerCalls.Load(), "expired success entries refresh once")
	require.InDelta(t, 0.24, expired.Cost, 1e-12)
	require.Equal(t, now.Format(time.RFC3339), expired.GeneratedAt)
	cachedAgain := f.call(t, false)
	require.InDelta(t, 0.24, cachedAgain.Cost, 1e-12)
	require.Equal(t, int32(2), f.readerCalls.Load(), "the refreshed entry is cached again")
	require.Equal(t, expired.GeneratedAt, cachedAgain.GeneratedAt)
	now = now.Add(time.Second)
	explicit := f.call(t, true)
	require.Equal(t, int32(3), f.readerCalls.Load(), "explicit refresh reads one new observation")
	require.InDelta(t, 0.36, explicit.Cost, 1e-12)
	require.Equal(t, now.Format(time.RFC3339), explicit.GeneratedAt)
}

// @covers AC-COSTS-USAGE-STARTUP-003.1
func TestUsageHistoryEstimateCacheIsBounded(t *testing.T) {
	f := newUsageEstimateFixture(t, nil, nil)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f.p.now = func() time.Time { return now }
	for index := range usageEstimateCacheLimit * 2 {
		entry := usageEstimateCacheEntry{
			workspaceID: fmt.Sprintf("ws-%d", index),
			taskID:      "task",
			sessionID:   "session",
			binding:     fmt.Sprintf("binding-%d", index),
			transcript:  estimateTranscript,
			entries:     []sessionModelEntry{{SessionID: estimateTranscript, Cost: 0.01}},
			generatedAt: now.Add(time.Duration(index) * time.Second),
			expiresAt:   now.Add(time.Hour + time.Duration(index)*time.Second),
		}
		f.p.storeUsageEstimateEntry(fmt.Sprintf("key-%d", index), entry, f.p.estimateEpoch)
	}
	f.p.estimateMu.Lock()
	defer f.p.estimateMu.Unlock()
	require.Len(t, f.p.estimateCache, usageEstimateCacheLimit)
	require.Contains(t, f.p.estimateCache, fmt.Sprintf("key-%d", usageEstimateCacheLimit*2-1))
	require.NotContains(t, f.p.estimateCache, "key-0")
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

	t.Run("configured_command_keeps_scoped_reader_without_broad_cli", func(t *testing.T) {
		f := newUsageEstimateFixture(t, nil, nil)
		f.host.config[configKeyCommand] = "/usr/local/bin/tokscale"
		response := f.call(t, true)
		require.True(t, response.LiveEstimate)
		require.True(t, response.CanonicalPending)
		require.True(t, response.CostKnown)
		require.InDelta(t, 0.12, response.Cost, 1e-12)
		require.Equal(t, int32(1), f.readerCalls.Load(), "eligible scoped estimate still runs once")
		require.Zero(t, f.tokscaleRuns.Load(), "configured broad command is never invoked")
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
