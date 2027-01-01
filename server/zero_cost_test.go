package main

import (
	"context"
	"errors"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func zeroCostFixture(t *testing.T, change func(*pluginsdk.SessionUsageMeasurement)) *usageEstimateFixture {
	t.Helper()
	f := newUsageEstimateFixture(t, targetPage, nil)
	items := canonicalFixture(17)
	items[0].Model, items[0].CostSubcents, items[0].CostBasis = "opencode-go/model", ptr(0), "reported"
	items[0].Turns = ptr(4)
	if change != nil {
		change(&items[0])
	}
	f.host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return items, canonicalReadyPage("index.1", ""), nil
	}
	return f
}

// A subscription reports zero cost, but the card shows API prices.
func TestReportedZeroCostShowsEstimateAndKeepsSaveState(t *testing.T) {
	f := zeroCostFixture(t, nil)
	scope := ownershipRefreshScope("ws-1", testTarget(), "codex")
	f.p.recordRefresh(scope, sourceTargetReady, nil)
	for range 2 {
		result := f.call(t, false)
		require.True(t, result.LiveEstimate)
		require.False(t, result.Saved)
		require.Equal(t, "estimated", result.CostBasis)
		require.InDelta(t, 0.12, result.Cost, 1e-8)
		require.EqualValues(t, 4, result.Turns, "the saved turn count is kept")
		require.InDelta(t, 0.03, result.CostPerTurn, 1e-8, "cost per turn uses the estimate")
		require.EqualValues(t, 10, result.Input, "tokens and cost come from the same read")
		require.Equal(t, reportStateReady, result.ReportState)
		require.False(t, result.CanonicalPending, "a completed save must not poll again")
	}
	require.EqualValues(t, 1, f.readerCalls.Load(), "polls reuse the estimate")

	f.p.recordRefresh(scope, sourceTargetReady, errors.New("save failed"))
	failed := f.call(t, false)
	require.InDelta(t, 0.12, failed.Cost, 1e-8)
	require.Equal(t, reportStateFailed, failed.ReportState)
	require.Equal(t, reportErrorFailed, failed.ReportError)
}

func TestReportedZeroCostKeepsSavedUsageWithoutAPricedEstimate(t *testing.T) {
	unpriced := false
	for name, reply := range map[string]func(context.Context, sourceReaderRequest, int) (combinedSourceReport, error){
		"read failure": func(context.Context, sourceReaderRequest, int) (combinedSourceReport, error) {
			return combinedSourceReport{}, errors.New("unreadable")
		},
		"no price": func(_ context.Context, r sourceReaderRequest, _ int) (combinedSourceReport, error) {
			target := r.Targets[0]
			return combinedSourceReport{
				Lifetime: []sessionModelEntry{{SessionID: target.TranscriptID, Model: "m", Input: 10, PriceCoverageComplete: &unpriced}},
				Daily:    []sessionModelEntry{}, Targets: map[string]sourceTargetResult{target.Key: {Status: sourceTargetReady}},
			}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := zeroCostFixture(t, nil)
			estimates := newUsageEstimateFixture(t, targetPage, reply)
			f.p.ownershipSourceRun = estimates.p.ownershipSourceRun
			f.p.recordRefresh(ownershipRefreshScope("ws-1", testTarget(), "codex"), sourceTargetReady, nil)
			result := f.call(t, false)
			require.EqualValues(t, 1, estimates.readerCalls.Load())
			require.True(t, result.Saved)
			require.False(t, result.LiveEstimate)
			require.EqualValues(t, 17, result.Input)
			require.Zero(t, result.Cost)
		})
	}
}

func TestOtherSavedCostsAreNotEstimated(t *testing.T) {
	for name, change := range map[string]func(*pluginsdk.SessionUsageMeasurement){
		"reported cost":  func(m *pluginsdk.SessionUsageMeasurement) { m.CostSubcents = ptr(5) },
		"estimated zero": func(m *pluginsdk.SessionUsageMeasurement) { m.CostBasis = "estimated" },
		"no tokens":      func(m *pluginsdk.SessionUsageMeasurement) { m.InputTokens = ptr(0) },
	} {
		t.Run(name, func(t *testing.T) {
			f := zeroCostFixture(t, change)
			f.p.recordRefresh(ownershipRefreshScope("ws-1", testTarget(), "codex"), sourceTargetReady, nil)
			require.True(t, f.call(t, false).Saved)
			require.Zero(t, f.readerCalls.Load())
		})
	}
}

func TestReportedZeroCostEstimateRespectsDeniedTarget(t *testing.T) {
	f := zeroCostFixture(t, nil)
	f.p.recordRefresh(ownershipRefreshScope("ws-1", testTarget(), "codex"), sourceTargetReady, nil)
	require.True(t, f.call(t, false).LiveEstimate)
	f.host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, nil, status.Error(codes.PermissionDenied, "denied")
	}
	_, err := f.p.responsiveSessionUsage(t.Context(), "ws-1", "task-1", "session-1", false)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}
