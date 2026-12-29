package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestResponsiveActionHoverPollsAndPersistsOverSavedUsage(t *testing.T) {
	exerciseResponsiveActionPersistence(t, false)
}

func TestResponsiveActionRefreshPollsAndPersistsOverSavedUsage(t *testing.T) {
	exerciseResponsiveActionPersistence(t, true)
}

func exerciseResponsiveActionPersistence(t *testing.T, refresh bool) {
	t.Helper()
	usage := &usageRecordingReader{items: []pluginsdk.SessionUsageMeasurement{{
		WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1", TranscriptID: "00000000-0000-7000-8000-000000000001",
		SourceRecordID: "toolbar-record", UsageIdentity: "lifetime:00000000-0000-7000-8000-000000000001", Model: "model-a",
		InputTokens: int64Ptr(1), TotalTokens: int64Ptr(1), CostSubcents: int64Ptr(100),
		CollectedAt: "2026-09-01T00:00:00Z",
	}}}
	var writes atomic.Int32
	p, host := historyPlugin(t, retainedProtocolFixture{
		list: targetPage,
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			writes.Add(1)
			return acceptedBatch(batch), nil
		},
	})
	api, ok := host.ownershipAPI.(*protocolOwnershipFixture)
	require.True(t, ok)
	handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(api.key, "00000000-0000-7000-8000-000000000001")
	require.NoError(t, err)
	keyDigest := sha256.Sum256([]byte("toolbar-record"))
	identity := "digest:" + hex.EncodeToString(keyDigest[:])
	usage.items[0].ID = stableUsageID("ownership-claim-fixture-v1", fixtureMembershipKey(handle, "retained-core-binding"), identity)
	host.usage = usage
	host.sessions[0].State = "RUNNING"
	release := make(chan struct{})
	var calls atomic.Int64
	var parsedReads atomic.Int32
	p.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		calls.Add(1)
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var sourceRequest sourceReaderRequest
		if err := json.Unmarshal(requestBytes, &sourceRequest); err != nil {
			return nil, err
		}
		if sourceRequest.MetadataOnly {
			return json.Marshal(combinedSourceReport{
				Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{},
				Targets: map[string]sourceTargetResult{"session-1": {Status: sourceTargetReady, Fingerprint: "toolbar-source"}},
			})
		}
		parsedReads.Add(1)
		select {
		case <-release:
			return json.Marshal(combinedSourceReport{
				Lifetime: []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 100, Output: 5, Cost: 1.25, SourceRecordID: "toolbar-record"}},
				Daily:    []sessionModelEntry{},
				Targets:  map[string]sourceTargetResult{"session-1": {Status: sourceTargetReady, Fingerprint: "toolbar-source"}},
			})
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	body, err := json.Marshal(map[string]bool{"refresh": refresh})
	require.NoError(t, err)
	request := &pluginsdk.PluginActionRequest{ActionKey: actionKeySessionUsage, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1"}, Body: body}
	first, err := p.HandleAction(context.Background(), request)
	require.NoError(t, err)
	pending := decode(t, first.Body)
	require.Equal(t, reportStatePending, pending.ReportState)
	require.True(t, pending.Saved)
	require.Equal(t, int64(1), pending.Input)
	request.Body = []byte(`{"refresh":false}`)
	poll, err := p.HandleAction(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, reportStatePending, decode(t, poll.Body).ReportState)
	close(release)
	waitForReport(t, p)
	ready, err := p.HandleAction(context.Background(), request)
	require.NoError(t, err)
	result := decode(t, ready.Body)
	require.Equal(t, reportStateReady, result.ReportState)
	require.True(t, result.Saved)
	require.Equal(t, int64(100), result.Input)
	require.InDelta(t, 1.25, result.Cost, 0.00001)
	require.Equal(t, int32(1), writes.Load(), "the toolbar write is one ownership publication")
	require.Equal(t, int32(1), parsedReads.Load(), "the selected transcript is parsed once after metadata inventory")
	require.Equal(t, int64(2), calls.Load(), "metadata inventory and one claim read use separate reader requests")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(ready.Body, &payload))
	require.NotEmpty(t, payload["last_refresh"])
	require.WithinDuration(t, time.Now(), p.now(), time.Second)

	for range 3 {
		repeated, err := p.HandleAction(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, result.Cost, decode(t, repeated.Body).Cost)
	}
	require.Equal(t, int32(1), writes.Load(), "unchanged hovers do not append another publication")
}

func TestIndexedRefreshKeepsStaleValuesAndScopesFailures(t *testing.T) {
	target := testTarget()
	target.OwnershipSourceHandle = bytesOf(5)
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		return fixtureCurrentTargetPage(q, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "index", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
	}})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	host.sessions[0].State = "RUNNING"
	host.sessions[0].AgentDisplayName = "Pi"
	host.usage.items = canonicalFixture(17)
	host.usage.items[0].CollectedAt = now.Format(time.RFC3339Nano)
	release := make(chan struct{})
	var runs atomic.Int32
	p.ownershipSourceRun = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		runs.Add(1)
		select {
		case <-release:
			return nil, context.DeadlineExceeded
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	read := func() *sessionCostResponse {
		result, err := p.responsiveSessionUsage(t.Context(), "ws", "task-1", "session-1", false)
		require.NoError(t, err)
		require.True(t, result.Saved)
		require.Equal(t, int64(17), result.Input)
		return result
	}
	require.Equal(t, reportStateReady, read().ReportState)
	require.Zero(t, runs.Load())
	now = now.Add(usageEstimateSuccessTTL)
	for range 2 {
		pending := read()
		require.Equal(t, reportStatePending, pending.ReportState)
		require.True(t, pending.Stale)
	}
	close(release)
	waitForReport(t, p)
	require.Equal(t, reportErrorTimeout, read().ReportError)
	require.Equal(t, int32(1), runs.Load())
	host.sessions[0].AgentDisplayName = "Copilot"
	host.usage.items[0].CollectedAt = now.Format(time.RFC3339Nano)
	require.Equal(t, reportStateReady, read().ReportState)
	require.Equal(t, int32(1), runs.Load())
}

func TestResponsiveActionCanonicalReadbackFailureSurvivesReadyReport(t *testing.T) {
	for _, tc := range []struct {
		name          string
		code          codes.Code
		wantStatus    int
		rejectWrite   bool
		wantSaved     bool
		wantInput     int64
		wantState     string
		wantError     string
		compatibility string
	}{
		{name: "invalid_query", code: codes.InvalidArgument, wantStatus: 200, wantState: "failed", wantError: "invalid_query"},
		{name: "denied", code: codes.PermissionDenied, wantStatus: 403, wantState: "failed", wantError: "access_denied"},
		{name: "not_found", code: codes.NotFound, wantStatus: 404, wantState: "failed", wantError: "access_denied"},
		{name: "unauthenticated", code: codes.Unauthenticated, wantStatus: 401, wantState: "failed", wantError: "access_denied"},
		{name: "unsupported", code: codes.Unimplemented, wantStatus: 200, wantState: "failed", wantError: "unavailable", compatibility: "upgrade_required"},
		{name: "rejected_write", code: codes.OK, wantStatus: 200, rejectWrite: true, wantSaved: true, wantInput: 2, wantState: "failed", wantError: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage, report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
				writes.Add(1)
				result := acceptedBatch(batch)
				if tc.rejectWrite {
					for i := range result.Results {
						result.Results[i].Status = pluginsdk.UsageObservationStatusConflict
					}
				}
				return result, nil
			}})
			host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				if writes.Load() > 0 && tc.code != codes.OK {
					return nil, nil, status.Error(tc.code, "canonical readback failed")
				}
				return canonicalFixture(2), canonicalReadyPage("accepted-selection.1", ""), nil
			}
			release := make(chan struct{})
			var runs atomic.Int32
			var parsedReads atomic.Int32
			p.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
				runs.Add(1)
				requestBytes, err := os.ReadFile(args[0])
				if err != nil {
					return nil, err
				}
				var sourceRequest sourceReaderRequest
				if err := json.Unmarshal(requestBytes, &sourceRequest); err != nil {
					return nil, err
				}
				if sourceRequest.MetadataOnly {
					return json.Marshal(combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: map[string]sourceTargetResult{
						"session-1": {Status: sourceTargetReady, Fingerprint: "responsive-source"},
					}})
				}
				parsedReads.Add(1)
				select {
				case <-release:
					return json.Marshal(combinedSourceReport{
						Lifetime: []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "m", Input: 999, Cost: 9, SourceRecordID: "responsive-record"}},
						Daily:    []sessionModelEntry{}, Targets: map[string]sourceTargetResult{"session-1": {Status: sourceTargetReady, Fingerprint: "responsive-source"}},
					})
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			request := &pluginsdk.PluginActionRequest{ActionKey: actionKeySessionUsage, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws", TaskID: "task-1", SessionID: "session-1"}, Body: []byte(`{"refresh":true}`)}
			pending, err := p.HandleAction(context.Background(), request)
			require.NoError(t, err)
			require.Equal(t, reportStatePending, decode(t, pending.Body).ReportState)
			require.Equal(t, int64(2), decode(t, pending.Body).Input)
			close(release)
			waitForReport(t, p)
			request.Body = []byte(`{"refresh":false}`)
			completed, err := p.HandleAction(context.Background(), request)
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, completed.Status)
			if tc.wantStatus != 200 {
				require.Equal(t, int32(1), writes.Load())
				require.Equal(t, int32(1), parsedReads.Load())
				return
			}
			response := decode(t, completed.Body)
			require.Equal(t, tc.wantState, response.ReportState, "a ready source report cannot make a failed canonical readback or admission ready")
			require.Equal(t, tc.wantError, response.ReportError)
			require.Equal(t, tc.compatibility, response.Compatibility)
			require.Equal(t, tc.wantSaved, response.Saved)
			require.Equal(t, tc.wantSaved, response.Found)
			require.Equal(t, tc.wantInput, response.Input)
			require.False(t, response.CanonicalPending)
			if tc.wantSaved {
				require.Equal(t, "accepted-selection.1", response.ProjectionGeneration)
				require.True(t, response.Stale)
				require.InDelta(t, 0.02, response.Cost, 1e-12)
			} else {
				require.False(t, response.CostKnown)
				require.Empty(t, response.ProjectionGeneration)
				require.Empty(t, response.Models)
			}
			require.Equal(t, int32(1), writes.Load())
			require.Equal(t, int32(2), runs.Load(), "metadata inventory and one claim read use separate reader requests")
			require.Equal(t, int32(1), parsedReads.Load(), "the selected transcript is parsed once")
		})
	}
}

func TestIndexedMissingSessionShowsEstimateUntilPublication(t *testing.T) {
	f := newUsageEstimateFixture(t, targetPage, nil)
	var items []pluginsdk.SessionUsageMeasurement
	f.host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return items, canonicalReadyPage("index.1", ""), nil
	}
	scope := ownershipRefreshScope("ws-1", testTarget(), "codex")
	f.p.recordRefresh(scope, sourceTargetReady, nil)
	for range 2 {
		result := f.call(t, false)
		require.True(t, result.LiveEstimate)
		require.False(t, result.Saved)
		require.Equal(t, reportStatePending, result.ReportState)
		require.InDelta(t, 0.12, result.Cost, 1e-8)
	}
	f.p.recordRefresh(scope, sourceTargetReady, context.DeadlineExceeded)
	failed := f.call(t, false)
	require.True(t, failed.LiveEstimate)
	require.Equal(t, reportStateFailed, failed.ReportState)
	require.False(t, failed.CanonicalPending)
	f.p.ownershipSourceRun = func(context.Context, string, ...string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}
	retrying := f.call(t, true)
	require.True(t, retrying.LiveEstimate)
	require.Equal(t, reportStatePending, retrying.ReportState)
	require.InDelta(t, failed.Cost, retrying.Cost, 1e-8)
	waitForReport(t, f.p)
	items = canonicalFixture(17)
	saved := f.call(t, false)
	require.True(t, saved.Saved)
	require.False(t, saved.LiveEstimate)
	require.EqualValues(t, 17, saved.Input)
	require.EqualValues(t, 1, f.readerCalls.Load())
}
