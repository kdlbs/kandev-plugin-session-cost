package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

// importEngineFixture serves one immutable snapshot in pages and records every
// source report and admitted batch.
type importEngineFixture struct {
	targets         []pluginsdk.UsageCollectionTargetV1
	snapshotTargets []pluginsdk.UsageCollectionTargetV1
	pageSize        int
	batches         []pluginsdk.UsageObservationBatchV1
	reports         []string
	metadataReads   int
	onReport        func(context.Context)
	reportErr       func() error
	dedupeRows      bool
	today           func() string
	write           func(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error)
	sourceInput     int64
}

func (f *importEngineFixture) reader() pluginsdk.UsageHistoryReader {
	return retainedProtocolFixture{list: f.list, report: f.report}
}

func (f *importEngineFixture) list(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	if q.ValidateSnapshotOnly {
		return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: q.SnapshotID, SnapshotUpperBound: 99}, nil
	}
	if q.SnapshotRetentionRole != "" && q.SnapshotID != "" {
		return pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: q.SnapshotID, SnapshotUpperBound: 99, SnapshotRetentionApplied: true,
		}, nil
	}
	if q.CurrentTarget != nil {
		return pluginsdk.UsageCollectionTargetPageV1{Targets: f.targets}, nil
	}
	if q.SnapshotRetentionRole == usageSnapshotRoleImportPending && q.SnapshotID == "" {
		f.snapshotTargets = append([]pluginsdk.UsageCollectionTargetV1(nil), f.targets...)
		return pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
			SnapshotRetentionApplied: q.SnapshotRetentionRole != "",
		}, nil
	}
	targets := f.targets
	if q.SnapshotID == "engine-snapshot" && f.snapshotTargets != nil {
		targets = f.snapshotTargets
	}
	offset := 0
	if q.Cursor != "" {
		var err error
		offset, err = strconv.Atoi(q.Cursor)
		if err != nil {
			return pluginsdk.UsageCollectionTargetPageV1{}, err
		}
	}
	limit := f.pageSize
	if q.Limit > 0 && int(q.Limit) < limit {
		limit = int(q.Limit)
	}
	end := offset + limit
	if end > len(targets) {
		end = len(targets)
	}
	page := pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Targets: targets[offset:end]}
	if end < len(targets) {
		page.HasMore, page.NextCursor = true, strconv.Itoa(end)
	}
	return page, nil
}

func TestHistoricalImportPreparationAdvancesLargeSnapshotInBoundedPages(t *testing.T) {
	const targetCount = 320
	preparedTargets := 0
	preparingResponses := 0
	var requests []pluginsdk.UsageCollectionTargetQueryV1
	reader := retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		if query.SnapshotRetentionRole != usageSnapshotRoleImportPending || query.SnapshotID != "" || query.Cursor != "" {
			return pluginsdk.UsageCollectionTargetPageV1{}, fmt.Errorf("unexpected import snapshot preparation query")
		}
		requests = append(requests, query)
		if query.Limit != importPageSize {
			return pluginsdk.UsageCollectionTargetPageV1{}, fmt.Errorf("snapshot preparation limit = %d, want %d", query.Limit, importPageSize)
		}
		remaining := targetCount - preparedTargets
		if remaining > int(query.Limit) {
			preparedTargets += int(query.Limit)
			preparingResponses++
			return pluginsdk.UsageCollectionTargetPageV1{Preparing: true}, nil
		}
		preparedTargets = targetCount
		return pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: "large-import-snapshot", SnapshotUpperBound: targetCount,
			SnapshotRetentionApplied: true,
		}, nil
	}}
	p, _ := historyPlugin(t, reader)

	state := p.prepareHistoricalImportStart(context.Background(), "workspace-large", historicalImportState{
		WorkspaceID: "workspace-large", SchemaVersion: importSchemaVersion, Status: importStatusRunning,
	})
	require.Equal(t, importStatusPreparing, state.Status)
	require.Empty(t, state.SnapshotID)
	require.Equal(t, 4*int(importPageSize), preparedTargets,
		"the synchronous start should advance a bounded page batch, not one row per Host call")

	step := p.prepareImportSnapshot(context.Background(), "workspace-large", &state, reader)
	require.False(t, step.done)
	require.Equal(t, "large-import-snapshot", state.SnapshotID)
	require.Equal(t, int64(targetCount), state.SnapshotUpperBound)
	require.Equal(t, importStatusRunning, state.Status)
	require.Equal(t, importPhaseScanning, state.Phase)
	require.Equal(t, targetCount, preparedTargets)
	require.Len(t, requests, 7, "four initial preparation pages and three resumed pages cover the whole target set")
	require.Equal(t, 6, preparingResponses)
	for _, query := range requests {
		require.Equal(t, int32(importPageSize), query.Limit)
		require.Equal(t, usageSnapshotRoleImportPending, query.SnapshotRetentionRole)
	}
}

func TestImportSnapshotPreparationPreservesCancellationWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var calls int
	reader := retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		calls++
		if query.Limit != importPageSize {
			return pluginsdk.UsageCollectionTargetPageV1{}, fmt.Errorf("snapshot preparation limit = %d, want %d", query.Limit, importPageSize)
		}
		return pluginsdk.UsageCollectionTargetPageV1{Preparing: true}, nil
	}}
	p, _ := historyPlugin(t, reader)
	p.importWait = func(waitCtx context.Context) bool {
		cancel()
		<-waitCtx.Done()
		return false
	}
	state := historicalImportState{WorkspaceID: "workspace-cancel", SchemaVersion: importSchemaVersion, Status: importStatusPreparing}
	step := p.prepareImportSnapshot(ctx, "workspace-cancel", &state, reader)
	require.True(t, step.done)
	require.Equal(t, importStatusCancelled, step.status)
	require.Equal(t, maxTargetPreparationSteps, calls, "preparation must stop at the bounded Host-call cap before cancellation")
	require.Empty(t, state.SnapshotID)
}

func (f *importEngineFixture) report(ctx context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	f.batches = append(f.batches, batch)
	if f.write != nil {
		return f.write(ctx, batch)
	}
	return acceptedBatch(batch), nil
}

func (f *importEngineFixture) run(ctx context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) == 1 {
		return f.runSourceReader(ctx, args[0])
	}
	return f.runInteractive(ctx, args...)
}

func (f *importEngineFixture) runInteractive(ctx context.Context, args ...string) ([]byte, error) {
	scope := "lifetime"
	for i, arg := range args {
		switch arg {
		case "--version":
			return []byte("tokscale 4.15.1\n"), nil
		case "--since":
			scope = args[i+1]
		}
	}
	f.reports = append(f.reports, scope)
	if f.reportErr != nil {
		if err := f.reportErr(); err != nil {
			return nil, err
		}
	}
	if f.onReport != nil {
		f.onReport(ctx)
	}
	rows := make([]map[string]any, 0, len(f.targets))
	for i, target := range f.targets {
		if target.ExternalSessionID == nil {
			continue
		}
		rows = append(rows, map[string]any{
			"sessionId": *target.ExternalSessionID, "model": "model-a",
			"input": i + 1, "output": 1, "total": i + 2, "cost": 0.01,
		})
	}
	if f.dedupeRows && len(rows) > 1 {
		rows = rows[:1]
	}
	// Rows for sessions outside the index must never be written.
	rows = append(rows, map[string]any{"sessionId": "foreign-transcript", "model": "model-a", "input": 999, "cost": 9.9})
	return json.Marshal(map[string]any{"entries": rows})
}

func (f *importEngineFixture) runSourceReader(ctx context.Context, requestPath string) ([]byte, error) {
	requestBytes, err := os.ReadFile(requestPath)
	if err != nil {
		return nil, err
	}
	var request sourceReaderRequest
	if err := json.Unmarshal(requestBytes, &request); err != nil {
		return nil, err
	}
	if !request.MetadataOnly {
		f.reports = append(f.reports, "combined")
		if f.reportErr != nil {
			if err := f.reportErr(); err != nil {
				return nil, err
			}
		}
		if f.onReport != nil {
			f.onReport(ctx)
		}
	} else {
		f.metadataReads++
	}
	report := combinedSourceReport{
		Lifetime: []sessionModelEntry{},
		Daily:    []sessionModelEntry{},
		Targets:  make(map[string]sourceTargetResult, len(request.Targets)),
	}
	type transcriptSources struct {
		index int
		dates map[string]bool
	}
	sources := make(map[string]transcriptSources)
	for targetIndex, target := range request.Targets {
		report.Targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "fixture-v1"}
		if request.MetadataOnly {
			continue
		}
		source, found := sources[target.TranscriptID]
		if !found {
			source = transcriptSources{index: targetIndex, dates: make(map[string]bool)}
		}
		for _, current := range f.targets {
			if current.SessionID == nil || *current.SessionID != target.Key || current.ExternalSessionID == nil || *current.ExternalSessionID != target.TranscriptID {
				continue
			}
			today := collectionDate(time.Now())
			if f.today != nil {
				today = f.today()
			}
			dates := importTargetDateRange(current, today)
			if len(dates) == 2 {
				start, err := time.ParseInLocation("2006-01-02", dates[0], sourceLocation())
				if err == nil {
					for day := start; day.Format("2006-01-02") <= dates[1]; day = day.AddDate(0, 0, 1) {
						source.dates[day.Format("2006-01-02")] = true
					}
				}
			} else {
				for _, day := range dates {
					source.dates[day] = true
				}
			}
		}
		sources[target.TranscriptID] = source
	}
	transcripts := make([]string, 0, len(sources))
	for transcript := range sources {
		transcripts = append(transcripts, transcript)
	}
	sort.Strings(transcripts)
	for sourceIndex, transcript := range transcripts {
		source := sources[transcript]
		value := int64(source.index + 1)
		if f.dedupeRows {
			value = int64(sourceIndex + 1)
		}
		if f.sourceInput != 0 {
			value = f.sourceInput
		}
		dates := make([]string, 0, len(source.dates))
		for day := range source.dates {
			dates = append(dates, day)
		}
		sort.Strings(dates)
		if len(dates) == 0 {
			report.Lifetime = append(report.Lifetime, sessionModelEntry{
				SessionID: transcript, Model: "model-a", Input: value, Output: 1, Cost: 0.01,
			})
		}
		for _, day := range dates {
			recordID := "fixture-day-" + transcript + "-" + day
			report.Lifetime = append(report.Lifetime, sessionModelEntry{
				SessionID: transcript, Model: "model-a", Input: value, Output: 1, Cost: 0.01, SourceRecordID: recordID,
			})
			report.Daily = append(report.Daily, sessionModelEntry{
				SessionID: transcript, Model: "model-a", SourceDate: day, Input: value, Output: 1, Cost: 0.01, SourceRecordID: recordID,
			})
		}
	}
	return json.Marshal(report)
}

func expectedImportSourceBatches(targets []pluginsdk.UsageCollectionTargetV1) int {
	transcripts := make(map[string]bool)
	for _, target := range targets {
		if target.ExternalSessionID != nil && *target.ExternalSessionID != "" {
			transcripts[*target.ExternalSessionID] = true
		}
	}
	return len(transcripts)
}

func importSourceReportRunner(t *testing.T, lifetime, daily []sessionModelEntry) runner {
	t.Helper()
	enableCollectorSourceReader(t)
	return collectorSourceRunner(t, func(request sourceReaderRequest, _ int) combinedSourceReport {
		targets := make(map[string]sourceTargetResult, len(request.Targets))
		for _, target := range request.Targets {
			targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "fixture-v1"}
		}
		return combinedSourceReport{Lifetime: lifetime, Daily: daily, Targets: targets}
	})
}

func (f *importEngineFixture) observations() []pluginsdk.UsageObservationV1 {
	var all []pluginsdk.UsageObservationV1
	for _, batch := range f.batches {
		all = append(all, batch.Observations...)
	}
	return all
}

func engineTarget(index int, first, last string) pluginsdk.UsageCollectionTargetV1 {
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: fmt.Sprintf("binding-%d", index),
		TaskID: fmt.Sprintf("task-%d", index), SessionID: optionalString(fmt.Sprintf("session-%d", index)),
		ExternalSessionID: optionalString(fmt.Sprintf("00000000-0000-7000-8000-%012x", index)), SubjectKind: "session",
	}
	if first != "" {
		target.SessionStartedAt = optionalString(first + "T00:00:00Z")
		target.SessionEndedAt = optionalString(last + "T00:00:00Z")
	}
	return target
}

func importEnginePlugin(t *testing.T, fixture *importEngineFixture) *plugin {
	t.Helper()
	enableCollectorSourceReader(t)
	p, _ := historyPlugin(t, fixture.reader())
	fixture.today = func() string { return collectionDate(p.now()) }
	p.lookPath = noLookPath
	p.run = fixture.run
	p.importWait = func(context.Context) bool { return true }
	return p
}

func TestImportEngineOneSourcePassServesLifetimeAndActiveDays(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 4}
	for i := 0; i < 10; i++ {
		switch i % 3 {
		case 0:
			fixture.targets = append(fixture.targets, engineTarget(i, "2026-10-01", "2026-10-01"))
		case 1:
			fixture.targets = append(fixture.targets, engineTarget(i, "2026-10-02", "2026-10-02"))
		default:
			fixture.targets = append(fixture.targets, engineTarget(i, "2026-10-01", "2026-10-03"))
		}
	}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")
	if len(fixture.reports) == 0 {
		state := importStateOf(t, p, "ws")
		t.Logf("import checkpoint: status=%q phase=%q last_error=%q read_attempts=%d", state.Status, state.Phase, state.LastError, state.ReadAttempts)
	}

	require.Len(t, fixture.reports, expectedImportSourceBatches(fixture.targets), "one source pass is split into bounded batches independent of date count")
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, importPhaseCompleted, state.Phase)
	require.Equal(t, 10, state.SessionsFound)
	require.Equal(t, 10, state.SessionsImported)
	require.Zero(t, state.SessionsMissing)
	require.Zero(t, state.SessionsSkipped)
	require.Equal(t, 3, state.DaysTotal)
	require.Equal(t, 3, state.DaysDone)
	require.Len(t, state.Intervals, 1)
	require.Equal(t, "2026-10-01", state.Intervals[0].Start)
	require.Equal(t, "2026-10-03", state.Intervals[0].End)

	observations := fixture.observations()
	for _, item := range observations {
		require.NotContains(t, item.SubjectBinding, "foreign", "rows outside the index are ignored")
	}
	// Dated claims carry both lifetime and daily identity, so covered source
	// rows are never duplicated as separate lifetime summaries.
	lifetime, dated := 0, 0
	for _, item := range observations {
		if item.Coverage == nil {
			lifetime++
			continue
		}
		dated++
	}
	require.Zero(t, lifetime)
	require.Equal(t, 16, dated, "4 one-day, 3 one-day and 3 three-day sessions")
}

func TestImportEngineSkipsIneligibleTargetAndKeepsCounting(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
		{SourceScopeStatus: "mixed", SubjectBinding: "binding-unsafe", TaskID: "task-unsafe", SessionID: optionalString("session-unsafe"), ExternalSessionID: optionalString("transcript-unsafe")},
		engineTarget(1, "2026-10-02", "2026-10-02"),
	}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCompleted, state.Status, "an ineligible session never asks for an upgrade")
	require.Equal(t, 3, state.SessionsFound)
	require.Equal(t, 2, state.SessionsImported)
	require.Equal(t, 1, state.SessionsSkipped)
	for _, item := range fixture.observations() {
		require.NotEqual(t, "binding-unsafe", item.SubjectBinding)
	}
}

func TestImportEngineDoesNotLabelUnknownScopeAsUnsafe(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
		{SourceScopeStatus: "unknown", SubjectBinding: "binding-unverified", TaskID: "task-unverified", SessionID: optionalString("session-unverified"), ExternalSessionID: optionalString("transcript-unverified")},
	}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Zero(t, state.SessionsSkipped, "an unknown scope is not proven unsafe")
	require.Equal(t, 1, importUnverifiedCount(t, state))
	for _, item := range fixture.observations() {
		require.NotEqual(t, "binding-unverified", item.SubjectBinding, "an unverified target never reaches a write")
	}
}

func TestImportEngineCountsEligibleTargetWithoutTranscriptAsMissing(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-01")
	target.ExternalSessionID = nil
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 1, state.SessionsFound)
	require.Equal(t, 1, state.SessionsMissing)
	require.Zero(t, state.SessionsSkipped)
	require.Zero(t, state.SessionsImported)
	require.Empty(t, fixture.batches)
}

func TestImportEngineReclassifiesTargetThatBecomesIneligible(t *testing.T) {
	t.Setenv("TZ", "UTC")
	first := engineTarget(0, "2026-10-01", "2026-10-01")
	second := engineTarget(1, "2026-10-01", "2026-10-01")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{first, second}}
	p := importEnginePlugin(t, fixture)
	revoked := false
	fixture.onReport = func(context.Context) {
		if revoked {
			return
		}
		revoked = true
		fixture.targets[1].SourceScopeStatus = "mixed"
	}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 2, state.SessionsFound)
	require.Equal(t, 1, state.SessionsImported)
	require.Equal(t, 1, state.SessionsSkipped)
	require.Zero(t, importChangedCount(t, state), "only a Host-confirmed ineligible source is skipped as unsafe")
	for _, item := range fixture.observations() {
		require.NotEqual(t, second.SubjectBinding, item.SubjectBinding, "a revoked target never reaches a write")
	}
}

func TestImportEngineKeepsUnknownScopeSeparateFromUnsafeAfterDiscovery(t *testing.T) {
	t.Setenv("TZ", "UTC")
	first := engineTarget(0, "2026-10-01", "2026-10-01")
	second := engineTarget(1, "2026-10-01", "2026-10-01")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{first, second}}
	p := importEnginePlugin(t, fixture)
	revoked := false
	fixture.onReport = func(context.Context) {
		if revoked {
			return
		}
		revoked = true
		fixture.targets[1].SourceScopeStatus = "unknown"
	}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 1, state.SessionsImported)
	require.Zero(t, state.SessionsSkipped)
	require.Equal(t, 1, importUnverifiedCount(t, state))
	for _, item := range fixture.observations() {
		require.NotEqual(t, second.SubjectBinding, item.SubjectBinding)
	}
}

func TestImportEngineReportsBindingChangeSeparately(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-01", "2026-10-01")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	p := importEnginePlugin(t, fixture)
	fixture.onReport = func(context.Context) {
		fixture.targets[0].SubjectBinding = "binding-revoked"
	}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusFailed, state.Status, "a generation cannot transfer claims after its binding changes")
	require.Zero(t, state.SessionsImported)
	require.Zero(t, state.SessionsSkipped, "a binding change is not proven source ineligibility")
	require.Equal(t, 1, importChangedCount(t, state))
	require.Empty(t, fixture.observations(), "a changed binding never receives the old cumulative report")
}

func importChangedCount(t *testing.T, state historicalImportState) int {
	t.Helper()
	encoded, err := json.Marshal(publicImportView(state))
	require.NoError(t, err)
	var view map[string]any
	require.NoError(t, json.Unmarshal(encoded, &view))
	changed, ok := view["sessions_changed"].(float64)
	require.True(t, ok, "the status view exposes changed-access counts")
	return int(changed)
}

func importUnverifiedCount(t *testing.T, state historicalImportState) int {
	t.Helper()
	encoded, err := json.Marshal(publicImportView(state))
	require.NoError(t, err)
	var view map[string]any
	require.NoError(t, json.Unmarshal(encoded, &view))
	count, ok := view["sessions_unverified"].(float64)
	require.True(t, ok, "the status view exposes unverified-source counts")
	return int(count)
}

func TestImportEngineRerunLeavesRevisionsUnchanged(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	p := importEnginePlugin(t, fixture)
	ctx := context.Background()
	require.NoError(t, p.saveHistoricalImportState(ctx, "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(ctx, "ws")
	firstBatches := len(fixture.batches)
	require.NotZero(t, firstBatches)
	firstState := importStateOf(t, p, "ws")
	require.Equal(t, 1, firstState.SessionsImported)
	require.Zero(t, firstState.SessionsSkipped)

	fixture.batches = nil
	fixture.reports = nil
	require.NoError(t, p.writeHistoricalImportState(ctx, "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-2",
	}, true))
	p.runHistoricalImport(ctx, "ws")
	require.Empty(t, fixture.batches, "unchanged transcripts are not resubmitted, so revisions cannot increase")
	require.Empty(t, fixture.reports, "unchanged source payloads are not reopened")
	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 1, state.SessionsImported, "a verified unchanged session is still reported as current")
	require.Zero(t, state.SessionsSkipped, "an unchanged accepted session is not unsafe")
}

func TestImportEngineSingleReportSubmissionCarriesNoForeignRows(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
		engineTarget(1, "2026-10-01", "2026-10-01"),
	}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")
	observations := fixture.observations()
	require.Len(t, observations, 2, "one keyed ownership claim is staged per source event")
	for _, item := range observations {
		require.NotContains(t, item.RawSourceLabels["client"], "foreign")
		require.NotContains(t, item.SubjectBinding, "foreign")
	}
}

func TestImportEngineIndexesSharedTranscriptPerSession(t *testing.T) {
	t.Setenv("TZ", "UTC")
	first := engineTarget(0, "2026-10-01", "2026-10-01")
	second := engineTarget(1, "2026-10-03", "2026-10-03")
	second.ExternalSessionID = first.ExternalSessionID
	fixture := &importEngineFixture{pageSize: 10, dedupeRows: true, targets: []pluginsdk.UsageCollectionTargetV1{first, second}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	require.Equal(t, []string{"combined"}, fixture.reports,
		"both sessions sharing one transcript keep their active days")
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 2, state.SessionsFound)
	require.Equal(t, 2, state.SessionsImported)
	require.Zero(t, state.SessionsMissing)
	require.Zero(t, state.SessionsSkipped)
	require.Equal(t, 2, state.DaysTotal)
	require.Equal(t, 2, state.DaysDone)
	require.Len(t, state.Intervals, 2)

	bindings := map[string]int{}
	for _, item := range fixture.observations() {
		bindings[item.SubjectBinding]++
	}
	require.Equal(t, 2, bindings[first.SubjectBinding])
	require.Equal(t, 2, bindings[second.SubjectBinding])
}

func TestImportEngineOpenSessionRangeExtendsToToday(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-02", "")
	target.SessionEndedAt = nil
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	p := importEnginePlugin(t, fixture)
	p.now = func() time.Time { return time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC) }
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")

	require.Equal(t, []string{"combined"}, fixture.reports)
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 3, state.DaysTotal)
	require.Equal(t, 3, state.DaysDone)
	require.False(t, state.Undated, "an open session with a known start has a daily range")
}

func TestImportEngineMarksOnlyLifetimeTargetUndated(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "", ""),
	}}
	p := importEnginePlugin(t, fixture)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}))
	p.runHistoricalImport(context.Background(), "ws")
	state, _, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.True(t, state.Undated, "a target with no known date range is undated")
	require.Zero(t, state.DaysTotal)
}
