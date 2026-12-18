package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

type usageRecordingReader struct {
	mu          sync.Mutex
	items       []pluginsdk.SessionUsageMeasurement
	upserts     int
	listings    int
	writeStatus string
	canonicalFn func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error)
}

func (r *usageRecordingReader) List(ctx context.Context, filter pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
	return r.list(ctx, filter, page)
}

func (r *usageRecordingReader) list(_ context.Context, filter pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listings++
	items := make([]pluginsdk.SessionUsageMeasurement, 0, len(r.items))
	for _, item := range r.items {
		if len(filter.TaskIDs) > 0 && !containsString(filter.TaskIDs, item.TaskID) {
			continue
		}
		if len(filter.SessionIDs) > 0 && !containsString(filter.SessionIDs, item.SessionID) {
			continue
		}
		items = append(items, item)
	}
	start := 0
	if page.Cursor != "" {
		start = 1
	}
	if start >= len(items) {
		return []pluginsdk.SessionUsageMeasurement{}, &pluginsdk.PageInfo{}, nil
	}
	end := len(items)
	limit := int(page.Limit)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	return items[start:end], &pluginsdk.PageInfo{HasMore: end < len(items), NextCursor: "next"}, nil
}

func (r *usageRecordingReader) ListCanonical(ctx context.Context, filter pluginsdk.SessionUsageFilter, page pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
	filter.Canonical = true
	if r.canonicalFn != nil {
		return r.canonicalFn(ctx, filter, page)
	}
	return r.list(ctx, filter, page)
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

type usageRecordingHost struct {
	*fakeHost
	usage *usageRecordingReader
}

var _ pluginsdk.UsageReader = (*usageRecordingReader)(nil)

func (h *usageRecordingHost) Usage() pluginsdk.UsageReader { return h.usage }

type collectorHost struct {
	*usageRecordingHost
}

func (h *collectorHost) Tasks() pluginsdk.TaskReader { return collectorTaskReader{} }

type collectorTaskReader struct{}

func (collectorTaskReader) List(context.Context, pluginsdk.TaskFilter, pluginsdk.Page) ([]pluginsdk.Task, *pluginsdk.PageInfo, error) {
	return nil, nil, errors.New("collector task list is not used")
}

func (collectorTaskReader) Get(_ context.Context, id string) (*pluginsdk.Task, error) {
	return &pluginsdk.Task{ID: id, WorkspaceID: "ws-1"}, nil
}

func (collectorTaskReader) Create(context.Context, pluginsdk.CreateTaskInput) (*pluginsdk.Task, error) {
	return nil, errors.New("collector task create is not used")
}

func (collectorTaskReader) Update(context.Context, pluginsdk.UpdateTaskInput) (*pluginsdk.Task, error) {
	return nil, errors.New("collector task update is not used")
}

func (collectorTaskReader) Move(context.Context, pluginsdk.MoveTaskInput) (*pluginsdk.MoveTaskOutcome, error) {
	return nil, errors.New("collector task move is not used")
}

type doneSignalContext struct {
	context.Context
	signal chan struct{}
	once   sync.Once
}

func (c *doneSignalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.signal) })
	return c.Context.Done()
}

func TestSessionUsageActionUsesSavedValuesBeforeTokscale(t *testing.T) {
	usage := &usageRecordingReader{items: []pluginsdk.SessionUsageMeasurement{{
		WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1", TranscriptID: "00000000-0000-7000-8000-000000000001",
		SourceRecordID: "00000000-0000-7000-8000-000000000001", UsageIdentity: "lifetime:00000000-0000-7000-8000-000000000001", Model: "model-a",
		InputTokens: int64Ptr(10), OutputTokens: int64Ptr(5), TotalTokens: int64Ptr(15),
		Turns: int64Ptr(1), CostSubcents: int64Ptr(1250), CollectedAt: "2026-09-13T10:00:00Z",
	}}}
	host := &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{}, sessions: []pluginsdk.Session{session("session-1", "00000000-0000-7000-8000-000000000001")}}, usage: usage}
	called := 0
	p := newPlugin()
	p.lookPath = noLookPath
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		called++
		return nil, errors.New("tokscale must not run for a saved read")
	}
	p.SetHost(host)

	response, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeySessionUsage,
		Context:   pluginsdk.VerifiedActionContext{WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1"},
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	var body sessionCostResponse
	require.NoError(t, json.Unmarshal(response.Body, &body))
	require.True(t, body.Saved)
	require.InDelta(t, 0.125, body.Cost, 1e-9)
	require.Equal(t, int64(15), body.Total)
	require.Equal(t, 0, called)
}

func TestSessionUsageRefreshRetainsSavedValueOnFailure(t *testing.T) {
	usage := &usageRecordingReader{items: []pluginsdk.SessionUsageMeasurement{{
		WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1", TranscriptID: "00000000-0000-7000-8000-000000000001",
		SourceRecordID: "00000000-0000-7000-8000-000000000001", UsageIdentity: "lifetime:00000000-0000-7000-8000-000000000001", Model: "model-a",
		InputTokens: int64Ptr(10), OutputTokens: int64Ptr(5), TotalTokens: int64Ptr(15),
		CostSubcents: int64Ptr(1250), CollectedAt: "2026-09-13T10:00:00Z",
	}}}
	host := &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{"collect_statistics": true}, sessions: []pluginsdk.Session{session("session-1", "00000000-0000-7000-8000-000000000001")}}, usage: usage}
	p := newPlugin()
	p.lookPath = noLookPath
	p.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("report unavailable") }
	p.SetHost(host)

	response, err := p.sessionUsage(context.Background(), "ws-1", "task-1", "session-1", true)
	require.NoError(t, err)
	require.True(t, response.Saved)
	require.True(t, response.Stale)
	require.NotEmpty(t, response.Error)
	require.InDelta(t, 0.125, response.Cost, 1e-9)
}

func TestSessionUsageRefreshUsesCanonicalValueAfterRejectedWrite(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage})
	host.usage.items = []pluginsdk.SessionUsageMeasurement{{
		WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "session-1", TranscriptID: "00000000-0000-7000-8000-000000000001",
		SourceRecordID: "00000000-0000-7000-8000-000000000001", UsageIdentity: "lifetime:00000000-0000-7000-8000-000000000001", Model: "model-a",
		InputTokens: int64Ptr(10), OutputTokens: int64Ptr(5), TotalTokens: int64Ptr(15),
		CostSubcents: int64Ptr(1250), CollectedAt: "2026-09-13T10:00:00Z",
	}}
	host.ownershipAPI.(*protocolOwnershipFixture).sealStatus = pluginsdk.UsageOwnershipStatusConflictV1
	p.run = modelsRunner([]byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a","input":20,"output":10,"total":30,"cost":0.5}]}`), nil)

	response, err := p.responsiveSessionUsage(context.Background(), "ws-1", "task-1", "session-1", true)
	require.NoError(t, err)
	waitForReport(t, p)
	response, err = p.responsiveSessionUsage(context.Background(), "ws-1", "task-1", "session-1", false)
	require.NoError(t, err)
	require.True(t, response.Saved)
	require.True(t, response.Stale)
	require.InDelta(t, 0.125, response.Cost, 1e-9)
	require.Equal(t, int64(15), response.Total)
}

func TestPersistSessionUsagePreservesSourceTokenCategories(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage})
	p.run = modelsRunner([]byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a","input":0,"output":5,"cacheRead":0,"cacheWrite":0,"reasoning":0,"cost":0}]}`), nil)

	var report sessionModelsReport
	require.NoError(t, json.Unmarshal([]byte(`{"entries":[{
		"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a","input":0,"output":5,"cacheRead":0,"cacheWrite":0,"reasoning":0,"cost":0
	}]}`), &report))
	response := responseForEntries("session-1", "00000000-0000-7000-8000-000000000001", report.Entries, 1, 10, time.Now())
	require.NoError(t, p.persistSessionUsage(context.Background(), "ws-1", "task-1", "session-1", &response))

	host.usage.mu.Lock()
	defer host.usage.mu.Unlock()
	require.Len(t, host.usage.items, 1)
	item := host.usage.items[0]
	require.NotNil(t, item.InputTokens)
	require.Equal(t, int64(0), *item.InputTokens, "an emitted zero remains known")
	require.NotNil(t, item.OutputTokens)
	require.NotNil(t, item.CacheReadTokens, "the pinned source reader supplies every token category")
	require.Zero(t, *item.CacheReadTokens)
	require.NotNil(t, item.CacheWriteTokens)
	require.Zero(t, *item.CacheWriteTokens)
	require.NotNil(t, item.ReasoningTokens)
	require.Zero(t, *item.ReasoningTokens)
	require.NotNil(t, item.TotalTokens)
	require.Equal(t, int64(5), *item.TotalTokens)
	require.Nil(t, item.Turns, "tokscale does not supply Kandev turn evidence")
	require.NotNil(t, item.CostSubcents)
	require.Equal(t, int64(0), *item.CostSubcents, "an emitted zero cost remains known")
	require.Equal(t, "estimated", item.CostBasis)
}

func TestHistoricalImportResumesAndPersistsDatedUsage(t *testing.T) {
	started := "2026-09-12T10:00:00Z"
	usage := &usageRecordingReader{}
	host := &usageRecordingHost{
		fakeHost: &fakeHost{
			config:   map[string]any{configKeyCollect: true},
			sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", StartedAt: started, UpdatedAt: started, State: "COMPLETED"}},
		},
		usage: usage,
	}
	target := testTarget()
	target.SessionStartedAt, target.SessionEndedAt = optionalString(started), optionalString(started)
	var retainedWrites []pluginsdk.UsageObservationV1
	reader := retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		if query.CurrentTarget != nil {
			return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
		}
		return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixture-snapshot", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
	}, report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		for _, observation := range batch.Observations {
			retainedWrites = append(retainedWrites, observation)
		}
		return acceptedBatch(batch), nil
	}}
	p := newPlugin()
	p.lookPath = noLookPath
	p.run = importSourceReportRunner(t,
		[]sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 10, Output: 5, Cost: 0.125}},
		[]sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", SourceDate: collectionDate(parseSessionTime(started)), Input: 10, Output: 5, Cost: 0.125}},
	)
	retainedHost := &retainedFixtureHost{usageRecordingHost: host, reader: reader}
	attachProtocolOwnershipFixture(t, p, retainedHost)
	p.UnimplementedPlugin.SetHost(retainedHost)
	p.importWait = func(context.Context) bool { return true }
	defer stopPluginWorkers(p)

	response, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStart,
		Context:   pluginsdk.VerifiedActionContext{WorkspaceID: "ws-1"},
	})
	require.NoError(t, err)
	require.Equal(t, 202, response.Status)
	require.Eventually(t, func() bool {
		state, found, stateErr := host.GetState(context.Background(), importStateScope, "ws-1", importStateKey)
		return stateErr == nil && found && state["status"] == importStatusCompleted
	}, time.Second, 10*time.Millisecond)

	state, found, err := host.GetState(context.Background(), importStateScope, "ws-1", importStateKey)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, float64(1), state["sessions_imported"])
	require.Equal(t, float64(1), state["sessions_found"])
	require.NotContains(t, state, "undated", "a single-day dated session is not undated")
	require.Len(t, retainedWrites, 1, "one source claim carries lifetime totals and its source-day coverage")
	var dated *pluginsdk.UsageObservationV1
	for i := range retainedWrites {
		if retainedWrites[i].Coverage == nil {
			continue
		}
		copy := retainedWrites[i]
		dated = &copy
	}
	require.NotNil(t, dated, "the active day still saves dated usage")
	require.Equal(t, int64(15), *dated.Tokens.TotalTokens, "lifetime totals remain on the full source claim")
	require.Equal(t, "2026-09-12", *dated.Coverage.SourceDate)
}

func TestHistoricalImportIsDisabledWithCollectionOff(t *testing.T) {
	p := newPlugin()
	host := &fakeHost{config: map[string]any{configKeyCollect: false}}
	p.SetHost(host)
	response, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStart,
		Context:   pluginsdk.VerifiedActionContext{WorkspaceID: "ws-1"},
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	var state historicalImportState
	require.NoError(t, json.Unmarshal(response.Body, &state))
	require.Equal(t, importStatusDisabled, state.Status)
}

func stopPluginWorkers(p *plugin) {
	p.collectorMu.Lock()
	if p.collectorCancel != nil {
		p.collectorCancel()
	}
	p.collectorMu.Unlock()
	p.importMu.Lock()
	if p.importActive != nil {
		p.importActive.cancel()
	}
	p.importMu.Unlock()
}

func TestReportCoordinatorRunsOneReportForConcurrentCallers(t *testing.T) {
	coordinator := newReportCoordinator()
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var startOnce sync.Once
	calls := 0
	runner := func(context.Context, string, ...string) ([]byte, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		startOnce.Do(func() { close(started) })
		<-release
		return []byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a"}]}`), nil
	}
	cmd := resolvedCommand{Argv: []string{"tokscale"}}
	first := make(chan error, 1)
	go func() {
		_, err := coordinator.run(context.Background(), cmd, runner)
		first <- err
	}()
	<-started
	second := make(chan error, 1)
	joined := make(chan struct{})
	go func() {
		ctx := &doneSignalContext{Context: context.Background(), signal: joined}
		_, err := coordinator.run(ctx, cmd, runner)
		second <- err
	}()
	<-joined
	close(release)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	mu.Lock()
	require.Equal(t, 1, calls)
	mu.Unlock()
}

func TestRunDatedReportPassesInclusiveSourceDateBounds(t *testing.T) {
	var got []string
	p := newPlugin()
	p.run = func(_ context.Context, command string, args ...string) ([]byte, error) {
		got = append([]string{command}, args...)
		return []byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a"}]}`), nil
	}

	entries, err := p.runDatedReport(context.Background(), resolvedCommand{Argv: []string{"tokscale"}}, "2026-09-12", "2026-09-12")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, []string{
		"tokscale", "models", "--json", "--group-by", "session,model",
		"--since", "2026-09-12", "--until", "2026-09-12",
	}, got)
}

func TestPersistSessionUsageIsIdempotentAcrossMultipleModels(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage})
	p.run = modelsRunner([]byte(`{"entries":[
		{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a","provider":"provider-a","input":10,"output":2,"cost":0.01},
		{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-b","provider":"provider-b","input":20,"output":3,"cost":0.02}
	]}`), nil)
	response := &sessionCostResponse{
		ACPSessionID: "00000000-0000-7000-8000-000000000001",
		Found:        true,
		CostKnown:    true,
		Turns:        2,
		Models: []sessionModel{
			{Model: "model-a", Provider: "provider-a", Input: 10, Output: 2, Cost: 0.01},
			{Model: "model-b", Provider: "provider-b", Input: 20, Output: 3, Cost: 0.02},
		},
		sourceEntries: []sessionModelEntry{
			{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Provider: "provider-a", Input: 10, Output: 2, Cost: 0.01},
			{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-b", Provider: "provider-b", Input: 20, Output: 3, Cost: 0.02},
		},
	}
	require.NoError(t, p.persistSessionUsage(context.Background(), "ws-1", "task-1", "session-1", response))
	host.usage.mu.Lock()
	first := append([]pluginsdk.SessionUsageMeasurement(nil), host.usage.items...)
	host.usage.mu.Unlock()
	require.Len(t, first, 2)
	require.NoError(t, p.persistSessionUsage(context.Background(), "ws-1", "task-1", "session-1", response))
	host.usage.mu.Lock()
	defer host.usage.mu.Unlock()
	require.Len(t, host.usage.items, 2)
	for i, item := range host.usage.items {
		require.Equal(t, first[i].ID, item.ID)
		require.Equal(t, first[i].Revision, item.Revision)
		require.Equal(t, first[i].PayloadDigest, item.PayloadDigest, "the second identical generation preserves unchanged claims")
	}
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.mu.Lock()
	defer api.mu.Unlock()
	require.EqualValues(t, 2, api.generation)
	require.Empty(t, api.chunks, "unchanged claims are not restaged")
	require.Len(t, api.pages, 1)
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, api.pages[0].Sources[0].Operation)
}

func TestCollectionSettingsDefaultAndMinimum(t *testing.T) {
	p := newPlugin()
	p.SetHost(&fakeHost{config: map[string]any{}})
	require.False(t, p.collectionEnabled(context.Background()))
	require.Equal(t, 5*time.Minute, p.collectionInterval(context.Background()))

	p.SetHost(&fakeHost{config: map[string]any{configKeyInterval: float64(0)}})
	require.Equal(t, time.Minute, p.collectionInterval(context.Background()))
	p.SetHost(&fakeHost{config: map[string]any{configKeyInterval: float64(2000)}})
	require.Equal(t, 24*time.Hour, p.collectionInterval(context.Background()))
}

func TestCollectorSkipsIdleWorkspace(t *testing.T) {
	called := 0
	p := newPlugin()
	p.lookPath = noLookPath
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		called++
		return nil, nil
	}
	p.SetHost(&fakeHost{config: map[string]any{configKeyCollect: true}, sessions: []pluginsdk.Session{{
		ID: "session-unknown", TaskID: "task-1", ACPSessionID: "transcript-unknown", State: "ARCHIVED",
	}}})
	defer stopPluginWorkers(p)
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 0, called)
}

func TestCollectorDoesNotImportOldTerminalHistoryOnFirstScan(t *testing.T) {
	fixedNow := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	called := 0
	p := newPlugin()
	p.now = func() time.Time { return fixedNow }
	p.lookPath = noLookPath
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		called++
		return []byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"model-a"}]}`), nil
	}
	host := &fakeHost{
		config: map[string]any{configKeyCollect: true},
		sessions: []pluginsdk.Session{{
			ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED",
			StartedAt: fixedNow.Add(-24 * time.Hour).Format(time.RFC3339Nano),
			UpdatedAt: fixedNow.Add(-24 * time.Hour).Format(time.RFC3339Nano),
		}},
	}
	p.SetHost(host)

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 0, called, "first enablement leaves older terminal history to explicit import")
}

func TestCollectorStopsRetryingTerminalSessionAfterSuccessfulCollection(t *testing.T) {
	enableCollectorSourceReader(t)
	fixedNow := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	called := 0
	p := newPlugin()
	p.now = func() time.Time { return fixedNow }
	p.lookPath = noLookPath
	p.run = collectorSourceRunner(t, func(request sourceReaderRequest, reads int) combinedSourceReport {
		if !request.MetadataOnly {
			called++
		}
		return readyCollectorSourceReport(request, "stable-file", []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 1, Output: 1, Cost: 0.01, SourceRecordID: "record"}}, []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 1, Output: 1, Cost: 0.01, SourceDate: collectionDate(fixedNow), SourceRecordID: "record"}})
	})
	host := &collectorHost{usageRecordingHost: &usageRecordingHost{
		fakeHost: &fakeHost{
			config:   map[string]any{configKeyCollect: true},
			sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED", StartedAt: fixedNow.Format(time.RFC3339Nano), EndedAt: optionalString(fixedNow.Format(time.RFC3339Nano)), UpdatedAt: fixedNow.Format(time.RFC3339Nano)}},
		},
		usage: &usageRecordingReader{},
	}}
	retained := &retainedFixtureHost{usageRecordingHost: host.usageRecordingHost, reader: retainedProtocolFixture{list: targetPage}}
	attachProtocolOwnershipFixture(t, p, retained)
	p.UnimplementedPlugin.SetHost(&collectorOwnershipHost{collectorHost: host, retained: retained})
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"last_scan_at": fixedNow.Add(-time.Hour).Format(time.RFC3339Nano), "initialized": true,
	}))
	defer stopPluginWorkers(p)

	require.NoError(t, p.collectOnce(context.Background()))
	require.NoError(t, p.collectOnce(context.Background()))
	require.NoError(t, p.collectOnce(context.Background()))
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 1, called, "stable source metadata reuses committed claims during terminal stabilization")
}

func TestCollectorRetriesTerminalSessionForDelayedTranscript(t *testing.T) {
	enableCollectorSourceReader(t)
	fixedNow := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	called := 0
	p := newPlugin()
	p.now = func() time.Time { return fixedNow }
	p.lookPath = noLookPath
	fingerprintVersion := 1
	p.run = collectorSourceRunner(t, func(request sourceReaderRequest, reads int) combinedSourceReport {
		if !request.MetadataOnly {
			called++
		} else if reads > 0 && fingerprintVersion == 1 {
			fingerprintVersion = 2
		}
		var lifetime, daily []sessionModelEntry
		if reads >= 2 {
			lifetime = []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 11, SourceRecordID: "late-record"}}
			daily = []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: 11, SourceDate: collectionDate(fixedNow), SourceRecordID: "late-record"}}
		}
		return readyCollectorSourceReport(request, fmt.Sprintf("stable-file-%d", fingerprintVersion), lifetime, daily)
	})
	host := &collectorHost{&usageRecordingHost{fakeHost: &fakeHost{
		config:   map[string]any{configKeyCollect: true},
		sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED", StartedAt: fixedNow.Format(time.RFC3339Nano), EndedAt: optionalString(fixedNow.Format(time.RFC3339Nano)), UpdatedAt: fixedNow.Format(time.RFC3339Nano)}},
	}, usage: &usageRecordingReader{}}}
	retained := &retainedFixtureHost{usageRecordingHost: host.usageRecordingHost, reader: retainedProtocolFixture{list: targetPage}}
	attachProtocolOwnershipFixture(t, p, retained)
	p.UnimplementedPlugin.SetHost(&collectorOwnershipHost{collectorHost: host, retained: retained})
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"last_scan_at": fixedNow.Add(-time.Hour).Format(time.RFC3339Nano), "initialized": true,
	}))
	defer stopPluginWorkers(p)

	for i := 0; i < maxFinalCollectionAttempts; i++ {
		require.NoError(t, p.collectOnce(context.Background()))
	}
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 2, called, "a changed source fingerprint triggers one full read to capture late terminal usage")
	host.usage.mu.Lock()
	defer host.usage.mu.Unlock()
	var latest int64
	for _, item := range host.usage.items {
		if item.InputTokens != nil && *item.InputTokens > latest {
			latest = *item.InputTokens
		}
	}
	require.Equal(t, int64(11), latest, "the next final read captures usage appended after completion")
}

func TestCollectorCorrectsFoundDatedSnapshotAfterTranscriptFlush(t *testing.T) {
	enableCollectorSourceReader(t)
	fixedNow := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	called := 0
	p := newPlugin()
	p.now = func() time.Time { return fixedNow }
	p.lookPath = noLookPath
	fingerprintVersion := 1
	p.run = collectorSourceRunner(t, func(request sourceReaderRequest, reads int) combinedSourceReport {
		if !request.MetadataOnly {
			called++
		} else if reads > 0 && fingerprintVersion == 1 {
			fingerprintVersion = 2
		}
		input := int64(1)
		if reads > 1 {
			input = 2
		}
		lifetime := []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: input, Output: 1, Cost: 0.01, SourceRecordID: "record"}}
		daily := []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: "model-a", Input: input, Output: 1, Cost: 0.01, SourceDate: collectionDate(fixedNow), SourceRecordID: "record"}}
		return readyCollectorSourceReport(request, fmt.Sprintf("stable-file-%d", fingerprintVersion), lifetime, daily)
	})
	usage := &usageRecordingReader{}
	host := &collectorHost{usageRecordingHost: &usageRecordingHost{
		fakeHost: &fakeHost{
			config: map[string]any{configKeyCollect: true},
			sessions: []pluginsdk.Session{{
				ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED",
				StartedAt: fixedNow.Format(time.RFC3339Nano), EndedAt: optionalString(fixedNow.Format(time.RFC3339Nano)), UpdatedAt: fixedNow.Format(time.RFC3339Nano),
			}},
		},
		usage: usage,
	}}
	retained := &retainedFixtureHost{usageRecordingHost: host.usageRecordingHost, reader: retainedProtocolFixture{list: targetPage}}
	attachProtocolOwnershipFixture(t, p, retained)
	p.UnimplementedPlugin.SetHost(&collectorOwnershipHost{collectorHost: host, retained: retained})
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"last_scan_at": fixedNow.Add(-time.Hour).Format(time.RFC3339Nano), "initialized": true,
	}))

	for i := 0; i < 2; i++ {
		require.NoError(t, p.collectOnce(context.Background()))
	}
	require.Equal(t, 2, called, "a changed source fingerprint allows the corrected full read")

	usage.mu.Lock()
	defer usage.mu.Unlock()
	var dated *pluginsdk.SessionUsageMeasurement
	for i := range usage.items {
		if usage.items[i].SourceDate == "2026-09-13" {
			copy := usage.items[i]
			dated = &copy
			break
		}
	}
	require.NotNil(t, dated)
	require.NotNil(t, dated.InputTokens)
	require.Equal(t, int64(2), *dated.InputTokens, "a Found response is retried so delayed transcript writes can correct the bucket")
}

func TestNextCollectionDatePrioritizesActiveSnapshots(t *testing.T) {
	sessions := []pluginsdk.Session{
		{ID: "terminal", State: "COMPLETED"},
		{ID: "active", State: "RUNNING"},
	}
	pending := map[string]collectorPending{
		"terminal": {Dates: []string{"2026-09-01"}},
		"active":   {Dates: []string{"2026-09-13"}},
	}

	require.Equal(t, "2026-09-13", nextCollectionDate(pending, sessions))
}

func int64Ptr(value int64) *int64 { return &value }

func TestTerminalCollectionBoundsUnconfirmedDates(t *testing.T) {
	for _, failure := range []sourceTargetStatus{sourceTargetMissing, sourceTargetReadFailed, sourceTargetUnsupported} {
		t.Run(string(failure), func(t *testing.T) {
			enableCollectorSourceReader(t)
			fixedNow := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
			p := newPlugin()
			p.now = func() time.Time { return fixedNow }
			p.lookPath = noLookPath
			p.run = collectorSourceRunner(t, func(request sourceReaderRequest, reads int) combinedSourceReport {
				r := readyCollectorSourceReport(request, "", nil, nil)
				for k := range r.Targets {
					r.Targets[k] = sourceTargetResult{Status: failure}
				}
				return r
			})
			host := &collectorHost{usageRecordingHost: &usageRecordingHost{
				fakeHost: &fakeHost{
					config:   map[string]any{configKeyCollect: true},
					sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED", StartedAt: fixedNow.Format(time.RFC3339Nano), EndedAt: optionalString(fixedNow.Format(time.RFC3339Nano)), UpdatedAt: fixedNow.Format(time.RFC3339Nano)}},
				},
				usage: &usageRecordingReader{},
			}}
			retained := &retainedFixtureHost{usageRecordingHost: host.usageRecordingHost, reader: retainedProtocolFixture{list: targetPage}}
			attachProtocolOwnershipFixture(t, p, retained)
			p.UnimplementedPlugin.SetHost(&collectorOwnershipHost{collectorHost: host, retained: retained})
			require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
				"last_scan_at": fixedNow.Add(-time.Hour).Format(time.RFC3339Nano), "initialized": true,
			}))
			defer stopPluginWorkers(p)

			require.NoError(t, p.collectOnce(context.Background()))
			require.NoError(t, p.collectOnce(context.Background()))
			require.NoError(t, p.collectOnce(context.Background()))
			require.NoError(t, p.collectOnce(context.Background()))
			cp, err := p.loadCollectorCheckpoint(context.Background(), host)
			require.NoError(t, err)
			require.Empty(t, cp.Pending)
			saved, found, err := p.loadReconciliationCheckpoint(context.Background(), "ws-1")
			require.NoError(t, err)
			require.True(t, found)
			require.Empty(t, reconciliationRanges(saved))
			require.Len(t, reconciliationRetries(saved), 1)

		})
	}
}
