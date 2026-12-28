package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestCursorACPMapsToTheCursorTokscaleClient(t *testing.T) {
	require.Equal(t, "cursor", estimateProvider("cursor-acp"))
	require.Equal(t, "cursor", estimateProvider("Cursor"))
	require.Equal(t, "unsupported", estimateProvider("antigravity-acp"))
	require.Equal(t, "unsupported", estimateProvider("trae-acp"))
}

// cursorCache points tokscale's config directory at a temporary one.
func cursorCache(t *testing.T, loggedIn bool, syncedAgo time.Duration) string {
	t.Helper()
	config := t.TempDir()
	t.Setenv("TOKSCALE_CONFIG_DIR", config)
	require.NoError(t, os.MkdirAll(filepath.Join(config, "cursor-cache"), 0o700))
	if loggedIn {
		require.NoError(t, os.WriteFile(filepath.Join(config, "cursor-credentials.json"), []byte("{}"), 0o600))
	}
	usage := filepath.Join(config, "cursor-cache", "usage.json")
	if syncedAgo > 0 {
		writeCursorUsage(t, usage, time.Now().Add(-syncedAgo))
	}
	return usage
}

func writeCursorUsage(t *testing.T, path string, at time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	require.NoError(t, os.Chtimes(path, at, at))
}

type cursorFixture struct {
	*usageEstimateFixture
	syncs atomic.Int32
	cost  atomic.Int64
}

// newCursorFixture serves a Cursor session through the live action. The sync
// command blocks on release and then runs apply.
func newCursorFixture(t *testing.T, release <-chan struct{}, apply func() error) *cursorFixture {
	t.Helper()
	f := &cursorFixture{}
	f.cost.Store(1)
	f.usageEstimateFixture = newUsageEstimateFixture(t, nil, func(_ context.Context, request sourceReaderRequest, _ int) (combinedSourceReport, error) {
		return combinedSourceReport{
			Lifetime: []sessionModelEntry{{SessionID: estimateTranscript, Client: "cursor", Model: "gpt", Input: 1, Cost: float64(f.cost.Load())}},
			Daily:    []sessionModelEntry{},
			Targets:  map[string]sourceTargetResult{request.Targets[0].Key: {Status: sourceTargetReady}},
		}, nil
	})
	f.host.sessions[0].AgentDisplayName = "Cursor"
	f.p.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		require.Equal(t, []string{"-y", pinnedTokscale, "cursor", "sync"}, args)
		f.syncs.Add(1)
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if apply != nil {
			return nil, apply()
		}
		return nil, nil
	}
	return f
}

func (f *cursorFixture) live(t *testing.T, refresh bool) sessionCostResponse {
	t.Helper()
	response, err := f.p.HandleAction(t.Context(), liveRequest(estimateTranscript, refresh))
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	return decode(t, response.Body)
}

func (f *cursorFixture) waitSync(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return !f.p.cursor.running() }, 5*time.Second, 5*time.Millisecond)
}

func TestCursorFreshCacheDoesNotSync(t *testing.T) {
	cursorCache(t, true, time.Second)
	f := newCursorFixture(t, nil, nil)
	response := f.live(t, false)
	require.Equal(t, reportStateReady, response.ReportState)
	require.True(t, response.Found)
	require.True(t, response.CostIsEstimate)
	require.NotNil(t, response.CursorSync)
	require.NotEmpty(t, response.CursorSync.SyncedAt)
	require.False(t, response.CursorSync.Syncing)
	require.Zero(t, f.syncs.Load())
}

func TestCursorStaleCacheServesCachedCostThenRevalidates(t *testing.T) {
	usage := cursorCache(t, true, 2*time.Minute)
	release := make(chan struct{})
	var f *cursorFixture
	f = newCursorFixture(t, release, func() error {
		f.cost.Store(2)
		writeCursorUsage(t, usage, time.Now())
		return nil
	})
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() { f.live(t, false) })
	}
	group.Wait()
	first := f.live(t, false)
	require.Equal(t, reportStatePending, first.ReportState)
	require.True(t, first.CursorSync.Syncing)
	require.Equal(t, int32(1), f.syncs.Load(), "concurrent hovers share one sync")

	close(release)
	f.waitSync(t)
	updated := f.live(t, false)
	require.Equal(t, reportStateReady, updated.ReportState)
	require.InDelta(t, 2, updated.Cost, 0, "a finished sync drops the cached estimate")
	require.Equal(t, int32(1), f.syncs.Load())
}

func TestCursorRefreshSyncsAFreshCache(t *testing.T) {
	cursorCache(t, true, time.Second)
	f := newCursorFixture(t, nil, nil)
	f.live(t, true)
	f.waitSync(t)
	require.Equal(t, int32(1), f.syncs.Load())
}

func TestCursorFailedSyncKeepsCostAndBacksOff(t *testing.T) {
	cursorCache(t, true, 2*time.Minute)
	// tokscale exits 0 on failure, so an untouched cache is the only signal.
	for _, failure := range []error{nil, errors.New("boom")} {
		f := newCursorFixture(t, nil, func() error { return failure })
		f.live(t, false)
		f.waitSync(t)
		response := f.live(t, false)
		require.Equal(t, reportStateReady, response.ReportState)
		require.True(t, response.Found)
		require.Equal(t, cursorProblemSyncFailed, response.CursorSync.Problem)
		require.Equal(t, int32(1), f.syncs.Load())
	}
}

func TestCursorWithoutLoginDoesNotSync(t *testing.T) {
	cursorCache(t, false, 0)
	f := newCursorFixture(t, nil, nil)
	response := f.live(t, true)
	require.Equal(t, cursorProblemLoginRequired, response.CursorSync.Problem)
	require.Equal(t, reportStateReady, response.ReportState)
	require.Zero(t, f.syncs.Load())
}

func TestCursorMissingUsageIsNotASourceFailure(t *testing.T) {
	cursorCache(t, true, time.Second)
	f := newCursorFixture(t, nil, nil)
	f.p.ownershipSourceRun = missingSourceRunner(t)
	response := f.live(t, false)
	require.Equal(t, reportStateReady, response.ReportState)
	require.False(t, response.Found)
	require.Empty(t, response.Compatibility)
}

func TestCursorClosedPluginStartsNoSync(t *testing.T) {
	cursorCache(t, true, 2*time.Minute)
	f := newCursorFixture(t, nil, nil)
	f.p.Close()
	f.p.startCursorSync(map[string]any{}, false)
	require.False(t, f.p.cursor.running())
	require.Zero(t, f.syncs.Load())
}

func TestCursorSlowFailureBacksOffFromItsEnd(t *testing.T) {
	cursorCache(t, true, 10*time.Minute)
	release := make(chan struct{})
	f := newCursorFixture(t, release, nil)
	start := time.Now()
	var elapsed atomic.Int64
	f.p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	f.live(t, false)
	elapsed.Store(int64(90 * time.Second))
	close(release)
	f.waitSync(t)

	response := f.live(t, false)
	require.False(t, response.CursorSync.Syncing)
	require.Equal(t, cursorProblemSyncFailed, response.CursorSync.Problem)
	require.Equal(t, int32(1), f.syncs.Load())
}

func TestCursorFailedRefreshOfAFreshCacheIsReported(t *testing.T) {
	usage := cursorCache(t, true, time.Second)
	f := newCursorFixture(t, nil, nil)
	f.live(t, true)
	f.waitSync(t)
	require.Equal(t, cursorProblemSyncFailed, f.live(t, false).CursorSync.Problem)

	// A later write, such as a manual sync, clears the problem.
	writeCursorUsage(t, usage, time.Now())
	require.Empty(t, f.live(t, false).CursorSync.Problem)
}

func TestCursorSavedUsageIsReadAgainAfterASync(t *testing.T) {
	usage := cursorCache(t, true, 2*time.Minute)
	release := make(chan struct{})
	p, _ := historyPlugin(t, retainedProtocolFixture{list: targetPage})
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		<-release
		writeCursorUsage(t, usage, time.Now())
		return nil, nil
	}
	p.ownershipSourceRun = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := pluginsdk.Session{ID: "session-1", TaskID: "task-1", State: "COMPLETED"}
	saved := &sessionCostResponse{Found: true, Saved: true, ReportState: reportStateReady}
	savedAt := time.Now().Add(-time.Hour)
	read := func() *sessionCostResponse {
		copy := *saved
		return p.indexedSessionUsage("ws-1", done, testTarget(), cursorClient, &copy, savedAt, false, 1, 10)
	}
	require.Equal(t, reportStateReady, read().ReportState)

	_, finished := p.startCursorSync(map[string]any{}, false)
	require.NotNil(t, finished)
	require.Equal(t, reportStatePending, read().ReportState, "a saved amount waits for the running sync")
	scope := ownershipRefreshScope("ws-1", testTarget(), cursorClient)
	require.False(t, p.ownershipCoordinator().hasScope(scope), "the cache is not read while it is being synced")

	close(release)
	<-finished
	require.Equal(t, reportStatePending, read().ReportState)
	require.True(t, p.ownershipCoordinator().hasScope(scope), "a sync makes the older saved amount outdated")
}

func TestCursorSavedAmountCarriesNoSyncTime(t *testing.T) {
	response := &sessionCostResponse{Found: true, Saved: true, ReportState: reportStateReady}
	applyCursorSync(response, &cursorSyncInfo{SyncedAt: "2026-12-28T08:00:00Z"})
	require.Empty(t, response.CursorSync.SyncedAt)
}

func missingSourceRunner(t *testing.T) runner {
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		body, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceReaderRequest
		require.NoError(t, json.Unmarshal(body, &request))
		return json.Marshal(combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: map[string]sourceTargetResult{request.Targets[0].Key: {Status: sourceTargetMissing}}})
	}
}

func TestCursorCollectionPassSyncsBeforeReading(t *testing.T) {
	cursorCache(t, true, 2*time.Minute)
	// Non-Codex clients are read only with a Host-issued source handle.
	target := testTarget()
	target.OwnershipSourceHandle = make([]byte, pluginsdk.UsageOwnershipDigestSizeV1)
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		return fixtureCurrentTargetPage(q, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixed", SnapshotUpperBound: 17, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
	}})
	host.sessions[0].AgentDisplayName = "Cursor"
	host.sessions[0].State = "RUNNING"
	p.UnimplementedPlugin.SetHost(&cursorCollectorHost{host})
	var order []string
	// The ownership fixture routes its source reads through run as well.
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) == 1 {
			order = append(order, "read")
			return json.Marshal(combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: map[string]sourceTargetResult{}})
		}
		order = append(order, "sync")
		require.Equal(t, []string{"cursor", "sync"}, args[len(args)-2:])
		return nil, nil
	}
	// The fixture reader does not implement every non-Codex publication step,
	// so only the call order is asserted.
	_ = p.collectOnce(t.Context())
	require.GreaterOrEqual(t, len(order), 2)
	require.Equal(t, "sync", order[0])
	require.Equal(t, 1, strings.Count(strings.Join(order, ","), "sync"))
}

type cursorCollectorHost struct{ *retainedFixtureHost }

func (*cursorCollectorHost) Tasks() pluginsdk.TaskReader { return collectorTaskReader{} }
