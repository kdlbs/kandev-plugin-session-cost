package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// isolationFixtures returns one eligible and one ineligible target for the two
// live sessions the isolation tests collect.
func isolationFixtures() []pluginsdk.UsageCollectionTargetV1 {
	eligible := testTarget()
	eligible.SessionStartedAt = optionalString("2026-11-01T00:00:00Z")
	eligible.SessionEndedAt = optionalString("2026-11-01T12:00:00Z")
	ineligible := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "unknown", SubjectBinding: "binding:session-2", TaskID: "task-2",
		SessionID: optionalString("session-2"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000002"), SubjectKind: "session",
	}
	return []pluginsdk.UsageCollectionTargetV1{eligible, ineligible}
}

func isolationSessions() []pluginsdk.Session {
	return []pluginsdk.Session{
		{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "RUNNING"},
		{ID: "session-2", TaskID: "task-2", ACPSessionID: "00000000-0000-7000-8000-000000000002", State: "RUNNING"},
	}
}

type isolationObserver struct {
	writes  []pluginsdk.UsageObservationV1
	reports atomic.Int32
	date    string
}

func (o *isolationObserver) reader(targets *[]pluginsdk.UsageCollectionTargetV1) pluginsdk.UsageHistoryReader {
	return retainedProtocolFixture{
		list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "isolation", SnapshotUpperBound: 1, Targets: *targets}, nil
		},
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			o.writes = append(o.writes, batch.Observations...)
			return acceptedBatch(batch), nil
		},
	}
}

func (o *isolationObserver) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	requestBytes, err := os.ReadFile(args[0])
	if err != nil {
		return nil, err
	}
	var request sourceReaderRequest
	if err := json.Unmarshal(requestBytes, &request); err != nil {
		return nil, err
	}
	targets := make(map[string]sourceTargetResult, len(request.Targets))
	lifetime := make([]sessionModelEntry, 0, len(request.Targets))
	daily := make([]sessionModelEntry, 0, len(request.Targets))
	for _, target := range request.Targets {
		targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "stable-source"}
		if request.MetadataOnly {
			continue
		}
		lifetime = append(lifetime, sessionModelEntry{SessionID: target.TranscriptID, Model: "model-a", Input: 4, Cost: 0.1, SourceRecordID: "record-" + target.Key})
		daily = append(daily, sessionModelEntry{SessionID: target.TranscriptID, Model: "model-a", Input: 4, Cost: 0.1, SourceDate: o.date, SourceRecordID: "record-" + target.Key})
	}
	if !request.MetadataOnly {
		o.reports.Add(1)
	}
	return json.Marshal(combinedSourceReport{Lifetime: lifetime, Daily: daily, Targets: targets})
}

type collectorSourceObserver struct {
	transcriptID string
	fingerprint  string
	input        int64
	date         string
	metadataRuns int
	parseRuns    int
	legacyRuns   int
	targetKeys   []string
}

func (o *collectorSourceObserver) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) == 1 {
		requestBytes, err := os.ReadFile(args[0])
		if err == nil {
			var request struct {
				MetadataOnly bool                 `json:"metadataOnly"`
				Targets      []sourceReaderTarget `json:"targets"`
			}
			if json.Unmarshal(requestBytes, &request) == nil && request.Targets != nil {
				targets := make(map[string]map[string]string, len(request.Targets))
				for _, target := range request.Targets {
					o.targetKeys = append(o.targetKeys, target.Key)
					targets[target.Key] = map[string]string{"status": "ready", "fingerprint": o.fingerprint}
				}
				lifetime := []sessionModelEntry{}
				daily := []sessionModelEntry{}
				if request.MetadataOnly {
					o.metadataRuns++
				} else {
					o.parseRuns++
					currentInput := o.input - 4
					lifetime = append(lifetime,
						sessionModelEntry{SessionID: o.transcriptID, Model: "model-a", Input: 4, Output: 1, SourceRecordID: "record-prior", Cost: 0.01},
						sessionModelEntry{SessionID: o.transcriptID, Model: "model-a", Input: currentInput, Output: 1, SourceRecordID: "record-active", Cost: 0.01},
					)
					daily = append(daily,
						sessionModelEntry{SessionID: o.transcriptID, Model: "model-a", Input: 4, Output: 1, SourceRecordID: "record-prior", SourceDate: "2026-10-25", Cost: 0.01},
						sessionModelEntry{SessionID: o.transcriptID, Model: "model-a", Input: currentInput, Output: 1, SourceRecordID: "record-active", SourceDate: o.date, Cost: 0.01},
					)
				}
				return json.Marshal(map[string]any{"lifetime": lifetime, "daily": daily, "targets": targets})
			}
		}
	}
	o.legacyRuns++
	return []byte(`{"entries":[{"sessionId":"` + o.transcriptID + `","model":"model-a","input":1,"output":1,"total":2,"cost":0.01}]}`), nil
}

func collectorSessionMatchesFilter(session pluginsdk.Session, filter pluginsdk.SessionFilter) bool {
	if len(filter.States) > 0 {
		matched := false
		for _, state := range filter.States {
			if session.State == state {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if filter.UpdatedSince != nil && session.UpdatedAt < *filter.UpdatedSince {
		return false
	}
	if len(filter.SessionIDs) > 0 {
		matched := false
		for _, id := range filter.SessionIDs {
			if session.ID == id {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func enableCollectorSourceReader(t *testing.T) {
	t.Helper()
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
}

func collectorSourceRunner(t *testing.T, respond func(sourceReaderRequest, int) combinedSourceReport) runner {
	t.Helper()
	reads := 0
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		if !request.MetadataOnly {
			reads++
		}
		report := respond(request, reads)
		if report.Lifetime == nil {
			report.Lifetime = []sessionModelEntry{}
		}
		if report.Daily == nil {
			report.Daily = []sessionModelEntry{}
		}
		if report.Targets == nil {
			report.Targets = map[string]sourceTargetResult{}
		}
		return json.Marshal(report)
	}
}

func readyCollectorSourceReport(request sourceReaderRequest, fingerprint string, lifetime, daily []sessionModelEntry) combinedSourceReport {
	targets := make(map[string]sourceTargetResult, len(request.Targets))
	for _, target := range request.Targets {
		targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: fingerprint}
	}
	return combinedSourceReport{Lifetime: lifetime, Daily: daily, Targets: targets}
}

func TestCollectorUsesMetadataFingerprintsAndActivationDates(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	t.Setenv("TZ", "UTC")
	enableCollectorSourceReader(t)

	target := testTarget()
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000001")
	transcriptID := *target.ExternalSessionID
	p, host := historyPlugin(t, retainedProtocolFixture{})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	active := pluginsdk.Session{
		ID: "session-1", TaskID: "task-1", ACPSessionID: transcriptID, State: "IDLE",
		StartedAt: "2026-10-24T11:00:00Z", UpdatedAt: "2026-10-24T11:30:00Z",
	}
	oldClosed := pluginsdk.Session{
		ID: "closed-session", TaskID: "closed-task", ACPSessionID: "closed-transcript", State: "COMPLETED",
		StartedAt: "2026-10-20T11:00:00Z", UpdatedAt: "2026-10-20T11:30:00Z",
	}
	host.sessions = []pluginsdk.Session{active, oldClosed}
	host.sessionsFn = func(_ context.Context, filter pluginsdk.SessionFilter, _ pluginsdk.Page) ([]pluginsdk.Session, error) {
		var result []pluginsdk.Session
		for _, session := range host.sessions {
			if collectorSessionMatchesFilter(session, filter) {
				result = append(result, session)
			}
		}
		return result, nil
	}
	host.reader = retainedProtocolFixture{
		list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "collector-snapshot", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}}, nil
		},
		report: func(ctx context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			return (recordingRetainedHistory{host.usageRecordingHost}).Report(ctx, batch)
		},
	}
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	observer := &collectorSourceObserver{transcriptID: transcriptID, fingerprint: "fingerprint-1", input: 10, date: "2026-10-26"}
	p.run = observer.run
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"last_scan_at": now.Add(-time.Hour).Format(time.RFC3339Nano),
		"initialized":  true,
		"pending": map[string]any{
			"session-1": map[string]any{
				"task_id": "task-1", "workspace_id": "ws-1", "acp_session_id": transcriptID,
				"subject_binding": target.SubjectBinding, "state": "IDLE", "updated_at": active.UpdatedAt,
			},
		},
	}))

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 1, observer.parseRuns, "initial activation reads the already-open session lifetime")
	require.Zero(t, observer.legacyRuns, "scheduled collection never runs an unscoped Tokscale command")
	for _, key := range observer.targetKeys {
		require.Equal(t, "session-1", key, "previously closed sessions stay outside automatic collection")
	}
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.Equal(t, "2026-10-26", checkpoint.Pending["session-1"].ActiveDate, "daily coverage begins on activation")
	checkpointBytes, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	var checkpointState map[string]any
	require.NoError(t, json.Unmarshal(checkpointBytes, &checkpointState))
	pendingState := checkpointState["pending"].(map[string]any)["session-1"].(map[string]any)
	require.NotEmpty(t, pendingState["source_fingerprint"])

	api := host.ownershipAPI.(*protocolOwnershipFixture)
	require.Len(t, api.pages, 1)
	require.Len(t, api.pages[0].Sources, 1)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-26", EndDay: "2026-10-26", SourceTimezone: "UTC"}},
		api.pages[0].Sources[0].DailyCoverage, "older source days do not backfill the activation period")

	now = now.Add(time.Minute)
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 1, observer.parseRuns, "an idle session with unchanged file metadata is not parsed again")

	observer.fingerprint = "fingerprint-2"
	observer.input = 20
	now = now.Add(time.Minute)
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 2, observer.parseRuns, "a Codex file-only change is detected without session.updatedAt changing")
	require.Equal(t, active.UpdatedAt, host.sessions[0].UpdatedAt)

	active.State = "COMPLETED"
	active.UpdatedAt = now.Add(time.Minute).Format(time.RFC3339Nano)
	host.sessions[0] = active
	observer.fingerprint = "fingerprint-3"
	observer.input = 30
	now = now.Add(2 * time.Minute)
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 3, observer.parseRuns, "observed completion triggers a final source read")

	observer.input = 31
	observer.fingerprint = "fingerprint-4"
	now = now.Add(defaultCollectionInterval)
	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 4, observer.parseRuns, "the next collection tick retries the final read for late usage")

	host.usage.mu.Lock()
	var lifetimeInput int64
	for _, item := range host.usage.items {
		if item.InputTokens != nil {
			lifetimeInput += *item.InputTokens
		}
	}
	host.usage.mu.Unlock()
	require.Equal(t, int64(31), lifetimeInput, "the final retry captures the late lifetime total")
}

func TestCollectorSkipsOldTerminalSessionWithFreshUpdatedAt(t *testing.T) {
	enableCollectorSourceReader(t)
	activation := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	p, host := historyPlugin(t, retainedProtocolFixture{
		list: targetPage,
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			return acceptedBatch(batch), nil
		},
	})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.config[configKeyInterval] = float64(60)
	oldTerminal := pluginsdk.Session{
		ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED",
		StartedAt: activation.Add(-24 * time.Hour).Format(time.RFC3339Nano),
		EndedAt:   optionalString(activation.Add(-23 * time.Hour).Format(time.RFC3339Nano)),
		UpdatedAt: activation.Add(3 * time.Minute).Format(time.RFC3339Nano),
	}
	host.sessions = []pluginsdk.Session{oldTerminal}
	host.sessionsFn = func(_ context.Context, filter pluginsdk.SessionFilter, _ pluginsdk.Page) ([]pluginsdk.Session, error) {
		var result []pluginsdk.Session
		for _, session := range host.sessions {
			if collectorSessionMatchesFilter(session, filter) {
				result = append(result, session)
			}
		}
		return result, nil
	}
	p.now = func() time.Time { return activation }
	observer := &collectorSourceObserver{transcriptID: "00000000-0000-7000-8000-000000000001", fingerprint: "fingerprint-1", input: 1, date: "2026-11-01"}
	p.run = observer.run
	p.startCollector()
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), p.Host())
	require.NoError(t, err)
	require.Equal(t, activation.Format(time.RFC3339Nano), checkpoint.ActivationAt)
	checkpoint.LastScanAt = activation.Add(2 * time.Minute).Format(time.RFC3339Nano)
	checkpoint.Initialized = true
	require.NoError(t, p.saveCollectorCheckpoint(context.Background(), p.Host(), checkpoint))
	p.now = func() time.Time { return activation.Add(5 * time.Minute) }

	require.NoError(t, p.collectOnce(context.Background()))
	require.Zero(t, observer.metadataRuns, "a revised Kandev timestamp cannot make an old terminal transcript eligible")
	require.Zero(t, observer.parseRuns, "old terminal source remains unread until explicit import")
}

func TestCollectorReadsSessionCompletedBetweenActivationAndFirstTick(t *testing.T) {
	enableCollectorSourceReader(t)
	activation := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	p, host := historyPlugin(t, retainedProtocolFixture{
		list: targetPage,
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			return acceptedBatch(batch), nil
		},
	})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.config[configKeyInterval] = float64(60)
	completedAt := activation.Add(3 * time.Minute)
	host.sessions = []pluginsdk.Session{{
		ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED",
		StartedAt: activation.Add(time.Minute).Format(time.RFC3339Nano),
		EndedAt:   optionalString(completedAt.Format(time.RFC3339Nano)),
		UpdatedAt: completedAt.Format(time.RFC3339Nano),
	}}
	host.sessionsFn = func(_ context.Context, filter pluginsdk.SessionFilter, _ pluginsdk.Page) ([]pluginsdk.Session, error) {
		var result []pluginsdk.Session
		for _, session := range host.sessions {
			if collectorSessionMatchesFilter(session, filter) {
				result = append(result, session)
			}
		}
		return result, nil
	}
	p.now = func() time.Time { return activation }
	observer := &collectorSourceObserver{transcriptID: "00000000-0000-7000-8000-000000000001", fingerprint: "fingerprint-1", input: 5, date: "2026-11-01"}
	p.run = observer.run
	p.startCollector()
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), p.Host())
	require.NoError(t, err)
	require.Equal(t, activation.Format(time.RFC3339Nano), checkpoint.ActivationAt, "enablement time is saved before the first tick")
	p.now = func() time.Time { return activation.Add(5 * time.Minute) }

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 1, observer.parseRuns, "a session that completed after activation is collected even before the first scheduled scan")
}

func TestCollectorReactivationExcludesTerminalsCompletedDuringDisabledGap(t *testing.T) {
	enableCollectorSourceReader(t)
	activation := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	reenabledAt := activation.Add(time.Hour)
	p, host := historyPlugin(t, retainedProtocolFixture{list: targetPage})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	enabled := &atomic.Bool{}
	enabled.Store(true)
	var disabledConfigReads atomic.Int32
	var sessionReads atomic.Int32
	host.configFn = func(context.Context) (map[string]any, error) {
		isEnabled := enabled.Load()
		if !isEnabled {
			disabledConfigReads.Add(1)
		}
		return map[string]any{configKeyCollect: isEnabled}, nil
	}
	host.sessionsFn = func(_ context.Context, filter pluginsdk.SessionFilter, _ pluginsdk.Page) ([]pluginsdk.Session, error) {
		sessionReads.Add(1)
		var result []pluginsdk.Session
		for _, session := range host.sessions {
			if collectorSessionMatchesFilter(session, filter) {
				result = append(result, session)
			}
		}
		return result, nil
	}
	host.sessions = nil
	p.now = func() time.Time { return activation }
	require.NoError(t, p.recordCollectorActivation(context.Background()))
	observer := &collectorSourceObserver{transcriptID: "00000000-0000-7000-8000-000000000001", fingerprint: "fingerprint-1", input: 1, date: "2026-11-01"}
	p.run = observer.run

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.collectorLoop(ctx, time.Millisecond, true)
	require.Eventually(t, func() bool { return sessionReads.Load() > 0 }, time.Second, time.Millisecond, "initial enabled tick runs")
	enabled.Store(false)
	require.Eventually(t, func() bool { return disabledConfigReads.Load() > 0 }, time.Second, time.Millisecond, "collector observes disablement")

	endedAt := activation.Add(30 * time.Minute)
	host.sessions = []pluginsdk.Session{{
		ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "COMPLETED",
		StartedAt: activation.Add(10 * time.Minute).Format(time.RFC3339Nano),
		EndedAt:   optionalString(endedAt.Format(time.RFC3339Nano)),
		UpdatedAt: reenabledAt.Add(time.Minute).Format(time.RFC3339Nano),
	}}
	p.now = func() time.Time { return reenabledAt }
	enabled.Store(true)
	recorded := assert.Eventually(t, func() bool {
		checkpoint, err := p.loadCollectorCheckpoint(context.Background(), p.Host())
		return err == nil && checkpoint.ActivationAt == reenabledAt.Format(time.RFC3339Nano) && checkpoint.LastScanAt == reenabledAt.Format(time.RFC3339Nano)
	}, time.Second, time.Millisecond, "reenablement records a new boundary before scanning")
	if !recorded {
		checkpoint, err := p.loadCollectorCheckpoint(context.Background(), p.Host())
		require.NoError(t, err)
		t.Fatalf("activation boundary checkpoint: activation=%q last_scan=%q", checkpoint.ActivationAt, checkpoint.LastScanAt)
	}
	cancel()
	require.Zero(t, observer.metadataRuns)
	require.Zero(t, observer.parseRuns, "a terminal session from the disabled gap stays unread")
}

func TestCollectorActivationRefreshPreservesPendingWork(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	p.now = func() time.Time { return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) }
	checkpoint := collectorCheckpoint{
		Initialized: true,
		LastScanAt:  "2026-11-01T11:00:00Z",
		Pending: map[string]collectorPending{
			"session-1": {
				TaskID: "task-1", WorkspaceID: "ws-1", SubjectBinding: "binding:session-1",
				State: "RUNNING", ActiveDate: "2026-11-01", Dates: []string{"2026-11-01"}, SourceFingerprint: "accepted-fingerprint",
			},
		},
	}
	require.NoError(t, p.saveCollectorCheckpoint(context.Background(), host, checkpoint))

	require.NoError(t, p.recordCollectorActivation(context.Background()))
	updated, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.Equal(t, checkpoint.Pending, updated.Pending)
	require.Equal(t, checkpoint.LastScanAt, updated.LastScanAt)
	require.Equal(t, "2026-11-01T12:00:00Z", updated.ActivationAt)
}

func TestCollectorDisabledTickDoesNoWorkOrResetPendingState(t *testing.T) {
	enableCollectorSourceReader(t)
	p, host := historyPlugin(t, retainedProtocolFixture{})
	host.config[configKeyCollect] = false
	var sessionReads, sourceReads atomic.Int32
	host.sessionsFn = func(context.Context, pluginsdk.SessionFilter, pluginsdk.Page) ([]pluginsdk.Session, error) {
		sessionReads.Add(1)
		return nil, nil
	}
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		sourceReads.Add(1)
		return nil, errors.New("disabled collector invoked the source reader")
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	checkpoint := collectorCheckpoint{
		Initialized: true,
		LastScanAt:  now.Add(-time.Hour).Format(time.RFC3339Nano),
		Pending: map[string]collectorPending{
			"session-1": {
				TaskID: "task-1", WorkspaceID: "ws-1", SubjectBinding: "binding:session-1",
				State: "RUNNING", ActiveDate: "2026-11-01", Dates: []string{"2026-11-01"},
				SourceFingerprint: "acknowledged-fingerprint",
			},
		},
	}
	require.NoError(t, p.saveCollectorCheckpoint(context.Background(), host, checkpoint))

	require.NoError(t, p.collectOnce(context.Background()))
	require.Zero(t, sessionReads.Load())
	require.Zero(t, sourceReads.Load())
	after, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.Equal(t, checkpoint.Pending["session-1"], after.Pending["session-1"], "a disabled tick preserves released collection state and its acknowledged fingerprint")
	require.Equal(t, checkpoint.LastScanAt, after.LastScanAt)
}

func TestCollectorIsolationIneligibleSessionDoesNotBlockEligibleSession(t *testing.T) {
	t.Setenv("TZ", "UTC")
	enableCollectorSourceReader(t)
	targets := isolationFixtures()
	observer := &isolationObserver{}
	p, host := historyPlugin(t, observer.reader(&targets))
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	p.now = func() time.Time { return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) }
	observer.date = collectionDate(p.now())
	host.sessions = isolationSessions()
	host.config[configKeyCollect] = true
	p.run = observer.run

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, int32(1), observer.reports.Load(), "one scoped read returns both lifetime and daily usage for the eligible session")
	require.NotEmpty(t, observer.writes)
	for _, item := range observer.writes {
		require.Equal(t, testTarget().SubjectBinding, item.SubjectBinding, "an ineligible transcript is never written")
	}

	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.False(t, checkpoint.Pending["session-1"].Skipped)
	require.True(t, checkpoint.Pending["session-2"].Skipped, "the ineligible session stays queued for a later pass")
}

func TestCollectorIsolationSkippedActiveSessionIsRechecked(t *testing.T) {
	t.Setenv("TZ", "UTC")
	enableCollectorSourceReader(t)
	targets := isolationFixtures()
	observer := &isolationObserver{}
	p, host := historyPlugin(t, observer.reader(&targets))
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	p.now = func() time.Time { return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) }
	observer.date = collectionDate(p.now())
	host.sessions = isolationSessions()
	host.config[configKeyCollect] = true
	p.run = observer.run

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, int32(1), observer.reports.Load())
	targets[1].SourceScopeStatus = "eligible"
	require.NoError(t, p.collectOnce(context.Background()))

	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.False(t, checkpoint.Pending["session-2"].Skipped, "a now-eligible session is collected by a later pass")
	require.Equal(t, "binding:session-2", checkpoint.Pending["session-2"].SubjectBinding)
	var wroteSecond bool
	for _, item := range observer.writes {
		if item.SubjectBinding == "binding:session-2" {
			wroteSecond = true
		}
	}
	require.True(t, wroteSecond)
}

func TestCollectorIsolationOnlySkippedSessionsRunNoReport(t *testing.T) {
	targets := isolationFixtures()[1:]
	observer := &isolationObserver{}
	p, host := historyPlugin(t, observer.reader(&targets))
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.sessions = isolationSessions()[1:]
	host.config[configKeyCollect] = true
	p.run = observer.run

	require.NoError(t, p.collectOnce(context.Background()))
	require.Zero(t, observer.reports.Load(), "a pass with no eligible session never starts tokscale")
	require.Empty(t, observer.writes)
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.True(t, checkpoint.Pending["session-2"].Skipped)
}

func TestCollectorIsolationRemovesUnboundPendingWithoutLiveSession(t *testing.T) {
	targets := isolationFixtures()
	observer := &isolationObserver{}
	p, host := historyPlugin(t, observer.reader(&targets))
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.sessions = nil
	host.config[configKeyCollect] = true
	p.run = observer.run
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"initialized": true,
		"pending": map[string]any{
			"deleted": map[string]any{"task_id": "task-gone", "acp_session_id": "transcript-gone", "state": "RUNNING"},
		},
	}))

	require.NoError(t, p.collectOnce(context.Background()))
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.NotContains(t, checkpoint.Pending, "deleted", "an entry with no binding and no live session cannot be collected")
	require.Zero(t, observer.reports.Load())
}

func TestCollectorIsolationRemovesTerminalSkippedSession(t *testing.T) {
	targets := isolationFixtures()
	observer := &isolationObserver{}
	p, host := historyPlugin(t, observer.reader(&targets))
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	host.sessions = nil
	host.config[configKeyCollect] = true
	p.run = observer.run
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"initialized": true,
		"pending": map[string]any{
			"session-2": map[string]any{
				"task_id": "task-2", "workspace_id": "ws", "acp_session_id": "00000000-0000-7000-8000-000000000002",
				"subject_binding": "binding:session-2", "state": "COMPLETED", "skipped": true,
			},
		},
	}))

	require.NoError(t, p.collectOnce(context.Background()))
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.NotContains(t, checkpoint.Pending, "session-2", "a terminal skipped session cannot become eligible again")
	require.Zero(t, observer.reports.Load())
}

func TestCollectorIsolationTransientHostErrorAbortsAndKeepsSavedWork(t *testing.T) {
	observer := &isolationObserver{}
	p, host := historyPlugin(t, retainedProtocolFixture{
		list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.Unavailable, "host read timed out")
		},
		report: func(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			return pluginsdk.UsageObservationBatchResultV1{}, errors.New("no write expected")
		},
	})
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	p.now = func() time.Time { return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC) }
	host.sessions = isolationSessions()[:1]
	host.config[configKeyCollect] = true
	p.run = observer.run
	require.NoError(t, host.SetState(context.Background(), collectorStateScope, collectorStateID, collectorStateKey, map[string]any{
		"initialized": true,
		"pending": map[string]any{
			"session-1": map[string]any{
				"task_id": "task-1", "workspace_id": "ws", "acp_session_id": "00000000-0000-7000-8000-000000000001",
				"subject_binding": testTarget().SubjectBinding, "state": "RUNNING",
				"dates": []string{"2026-11-01"},
			},
		},
	}))

	err := p.collectOnce(context.Background())
	require.Equal(t, codes.Unavailable, status.Code(err), "only per-session errors are isolated")
	checkpoint, loadErr := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, loadErr)
	require.False(t, checkpoint.Pending["session-1"].Skipped)
	require.Equal(t, []string{"2026-11-01"}, checkpoint.Pending["session-1"].Dates)
	require.Zero(t, observer.reports.Load())
}
