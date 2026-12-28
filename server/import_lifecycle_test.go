package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// importLifecycleHost adds state-write fault injection while delegating every
// other Host surface to the retained usage fixture.
type importLifecycleHost struct {
	*retainedFixtureHost
	mu         sync.Mutex
	failSet    func(scope, id, key string, value map[string]any) error
	failDelete func(scope, id, key string) error
}

func (h *importLifecycleHost) SetState(ctx context.Context, scope, id, key string, value map[string]any) error {
	h.mu.Lock()
	hook := h.failSet
	h.mu.Unlock()
	if hook != nil {
		if err := hook(scope, id, key, value); err != nil {
			return err
		}
	}
	return h.retainedFixtureHost.SetState(ctx, scope, id, key, value)
}

func (h *importLifecycleHost) DeleteState(ctx context.Context, scope, id, key string) error {
	h.mu.Lock()
	hook := h.failDelete
	h.mu.Unlock()
	if hook != nil {
		if err := hook(scope, id, key); err != nil {
			return err
		}
	}
	return h.retainedFixtureHost.DeleteState(ctx, scope, id, key)
}

func (h *importLifecycleHost) failOnce(predicate func(string, map[string]any) bool) {
	var fired atomic.Bool
	h.mu.Lock()
	h.failSet = func(_ string, _ string, key string, value map[string]any) error {
		if fired.Load() || !predicate(key, value) {
			return nil
		}
		fired.Store(true)
		return errors.New("injected state write failure")
	}
	h.mu.Unlock()
}

func newImportLifecycleHost(fixture *importEngineFixture, collect bool) *importLifecycleHost {
	return &importLifecycleHost{retainedFixtureHost: &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{config: map[string]any{configKeyCollect: collect}},
			usage:    &usageRecordingReader{},
		},
		reader: fixture.reader(),
	}}
}

func newImportLifecyclePlugin(t *testing.T, host *importLifecycleHost, fixture *importEngineFixture, start bool) *plugin {
	t.Helper()
	enableCollectorSourceReader(t)
	p := newPlugin()
	p.lookPath = noLookPath
	attachProtocolOwnershipFixture(t, p, host.retainedFixtureHost)
	p.run = fixture.run
	fixture.today = func() string { return collectionDate(p.now()) }
	p.importWait = func(context.Context) bool { return true }
	if start {
		p.SetHost(host)
	} else {
		p.UnimplementedPlugin.SetHost(host)
	}
	t.Cleanup(p.Close)
	return p
}

func importStateOf(t *testing.T, p *plugin, workspace string) historicalImportState {
	t.Helper()
	state, found, err := p.loadHistoricalImportState(context.Background(), workspace)
	require.NoError(t, err)
	require.True(t, found)
	return state
}

func TestImportSnapshotStepKeepsCheckpointForTransientScopeErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
	}{
		{name: "unauthenticated", code: codes.Unauthenticated},
		{name: "invalid argument", code: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &importEngineFixture{pageSize: 10}
			host := newImportLifecycleHost(fixture, true)
			p := newImportLifecyclePlugin(t, host, fixture, false)
			state := historicalImportState{
				SchemaVersion: importSchemaVersion, Status: importStatusRunning,
				RunID: "transient-run", Phase: importPhaseDaily,
			}
			require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", state, true))

			err := status.Error(tc.code, "temporary Host response")
			step := p.importSnapshotStep(context.Background(), "ws", &state, err)
			require.True(t, step.done)
			require.Equal(t, importStatusFailed, step.status)
			require.ErrorIs(t, step.err, err)
			require.Equal(t, "transient-run", importStateOf(t, p, "ws").RunID,
				"transient authorization responses must keep the resumable checkpoint")
		})
	}
}

func TestImportLifecycleResumesRunningImportAfterRestart(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-03"),
	}}
	host := newImportLifecycleHost(fixture, true)
	seed := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, seed.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "restart-run",
		SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Phase: importPhaseDaily,
		Intervals: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-03"}},
		DaysTotal: 3, DaysDone: 1, NextDay: "2026-10-02", DaySecondsTotal: 30, DayAttempts: 1, SourceTimezone: "UTC",
		SessionsFound: 1, SessionsImported: 1, Undated: true,
	}, true))
	require.NoError(t, seed.writeImportQueue(context.Background(), []string{"ws"}))
	seed.Close()

	restarted := newImportLifecyclePlugin(t, host, fixture, true)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		state := importStateOf(t, restarted, "ws")
		t.Logf("resume state: status=%q phase=%q days_done=%d days_total=%d read_attempts=%d reports=%d batches=%d last_error=%q", state.Status, state.Phase, state.DaysDone, state.DaysTotal, state.ReadAttempts, len(fixture.reports), len(fixture.batches), state.LastError)
	})
	require.Eventually(t, func() bool {
		state, found, err := restarted.loadHistoricalImportState(context.Background(), "ws")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)

	require.Equal(t, []string{"combined"}, fixture.reports, "resume reads one source snapshot for the remaining dates")
	state := importStateOf(t, restarted, "ws")
	require.Equal(t, 3, state.DaysDone)
	require.Equal(t, 3, state.DaysTotal)
	require.Zero(t, state.DayAttempts)
	require.Equal(t, "restart-run", state.RunID, "the interrupted run identity is reused")
}

func TestImportRetriesDurablePendingSealAfterRestartWithoutRereading(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-12", "2026-10-12")
	target.SubjectBinding = "binding-pending-seal"
	target.TaskID = "task-pending-seal"
	target.SessionID = optionalString("session-pending-seal")
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000091")
	target.SessionStartedAt = optionalString("2026-10-12T00:00:00Z")
	target.SessionEndedAt = optionalString("2026-10-12T23:59:59Z")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	host := newImportLifecycleHost(fixture, true)
	first := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.sealPendingOnce = true
	fullReads := 0
	first.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	state := historicalImportState{
		WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "pending-seal-run",
		Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
		Intervals: []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}},
		DaysTotal: 1, SourceTimezone: "UTC",
	}
	index := newImportIndex()
	require.True(t, index.add(target, "2026-10-12"))

	firstStep := first.runImportOwnershipGeneration(context.Background(), "ws", &state, index)

	require.False(t, firstStep.done, "a sealed but uncommitted generation stays resumable")
	require.Zero(t, state.ReadAttempts, "publication recovery is not a source-read failure")
	require.Equal(t, 1, fullReads)
	stored, found, err := host.GetState(context.Background(), importStateScope, "ws", importStateKey)
	require.NoError(t, err)
	require.True(t, found)
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), *target.ExternalSessionID)
	require.NotContains(t, string(encoded), *target.SessionID)
	require.NotContains(t, string(encoded), target.SubjectBinding)
	first.Close()

	restarted := newImportLifecyclePlugin(t, host, fixture, false)
	restarted.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	state = importStateOf(t, restarted, "ws")
	index = newImportIndex()
	require.True(t, index.add(target, "2026-10-12"))
	secondStep := restarted.runImportOwnershipGeneration(context.Background(), "ws", &state, index)

	require.True(t, secondStep.done)
	require.NoError(t, secondStep.err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.Zero(t, state.SessionsChanged, "a pending publication is not a source binding change")
	require.Equal(t, 1, state.SessionsImported)
	require.Equal(t, 1, fullReads, "restart seals the saved generation without reopening transcript payloads")
	require.Equal(t, 1, api.beginCalls, "recovery reuses the original generation")
	require.Equal(t, 2, api.sealCalls, "recovery retries the exact seal")
	require.Equal(t, 1, api.publishCalls, "the generation publishes once")
	api.mu.Lock()
	require.NotNil(t, api.receipt)
	require.Equal(t, pluginsdk.UsageOwnershipReceiptStateCommittedV1, api.receipt.State)
	require.Len(t, api.previous, 1, "the claim is not credited twice")
	api.mu.Unlock()
}

func TestCancelFinishesDurablePendingOwnershipSeal(t *testing.T) {
	for _, test := range []struct {
		name         string
		receiptState string
	}{
		{name: "sealed receipt", receiptState: pluginsdk.UsageOwnershipReceiptStateSealedV1},
		{name: "committed receipt", receiptState: pluginsdk.UsageOwnershipReceiptStateCommittedV1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TZ", "UTC")
			target := engineTarget(0, "2026-10-12", "2026-10-12")
			target.SubjectBinding = "binding-cancel-pending-seal"
			target.TaskID = "task-cancel-pending-seal"
			target.SessionID = optionalString("session-cancel-pending-seal")
			target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000092")
			target.SessionStartedAt = optionalString("2026-10-12T00:00:00Z")
			target.SessionEndedAt = optionalString("2026-10-12T23:59:59Z")
			fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
			host := newImportLifecycleHost(fixture, true)
			p := newImportLifecyclePlugin(t, host, fixture, false)
			api := host.ownershipAPI.(*protocolOwnershipFixture)
			api.sealPendingOnce = true
			fullReads := 0
			p.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
			state := historicalImportState{
				WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "cancel-pending-run",
				Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
				Intervals: []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}}, DaysTotal: 1, SourceTimezone: "UTC",
			}
			index := newImportIndex()
			require.True(t, index.add(target, "2026-10-12"))
			step := p.runImportOwnershipGeneration(context.Background(), "ws", &state, index)
			require.False(t, step.done)
			require.NotNil(t, state.PendingOwnershipSeal)
			require.Equal(t, 1, fullReads)

			if test.receiptState == pluginsdk.UsageOwnershipReceiptStateCommittedV1 {
				api.mu.Lock()
				api.receipt.State = pluginsdk.UsageOwnershipReceiptStateCommittedV1
				published := int64(1)
				api.receipt.PublishedScopeGeneration = &published
				api.mu.Unlock()
			}

			response, err := p.cancelHistoricalImport(context.Background(), "ws")
			require.NoError(t, err)
			require.Equal(t, 200, response.Status)
			storedState := importStateOf(t, p, "ws")
			require.Equal(t, importStatusCancelled, storedState.Status)
			require.Nil(t, storedState.PendingOwnershipSeal, "cancellation confirms the exact durable receipt")
			require.Equal(t, 1, fullReads, "cancellation recovery does not reopen transcript payloads")
			require.Equal(t, 1, api.beginCalls)
			expectedSealCalls := 2
			if test.receiptState == pluginsdk.UsageOwnershipReceiptStateCommittedV1 {
				expectedSealCalls = 1
			}
			require.Equal(t, expectedSealCalls, api.sealCalls)
			require.Equal(t, 1, api.abortCalls)
			require.Equal(t, test.receiptState, api.lastAbortStatus)
			if test.receiptState == pluginsdk.UsageOwnershipReceiptStateSealedV1 {
				require.Equal(t, 1, api.publishCalls)
			}
		})
	}
}

func TestCancelAbortsCheckpointedGenerationBeforeHostSeal(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-12", "2026-10-12")
	target.SubjectBinding = "binding-cancel-before-seal"
	target.TaskID = "task-cancel-before-seal"
	target.SessionID = optionalString("session-cancel-before-seal")
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000095")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	targets, err := sourceOwnershipTargetsFromSnapshot(
		[]pluginsdk.UsageCollectionTargetV1{target}, nil, admittedOwnershipBindings(&target), usageCoverage{}, false,
	)
	require.NoError(t, err)
	key := sourceOwnershipTargetKey(target)
	pending, err := newPendingOwnershipSeal(
		"ws",
		pluginsdk.UsageOwnershipGenerationV1{GenerationID: "fixture-generation-1", BaseScopeGeneration: 0},
		usageOwnershipTargetSnapshot{SnapshotID: "engine-snapshot", SnapshotUpperBound: 99},
		bytesOf(0x95), 1, 1,
		sourceOwnershipStreamResult{Targets: map[string]sourceTargetResult{key: {Status: sourceTargetReady, Fingerprint: "fixture-reader-fingerprint"}}},
		targets, false,
	)
	require.NoError(t, err)
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "ws", historicalImportState{
		WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "cancel-before-seal-run",
		Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
		PendingOwnershipSeal: &pending,
	}))

	response, err := p.cancelHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	require.NotContains(t, string(response.Body), "pending_ownership_seal")
	require.NotContains(t, string(response.Body), "fixture-generation-1")
	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCancelled, state.Status)
	require.Nil(t, state.PendingOwnershipSeal, "a generation confirmed aborted before Seal is removed from the checkpoint")
	require.Equal(t, 1, api.abortCalls)
	require.Zero(t, api.sealCalls, "cancellation must never seal a generation that was only checkpointed locally")
}

type boundedCancelSealAPI struct {
	pluginsdk.UsageOwnershipAPI
	sealCalls int
}

func (a *boundedCancelSealAPI) SealGeneration(ctx context.Context, _ pluginsdk.UsageOwnershipSealRequestV1) (pluginsdk.UsageOwnershipSealResultV1, error) {
	a.sealCalls++
	<-ctx.Done()
	return pluginsdk.UsageOwnershipSealResultV1{}, ctx.Err()
}

func TestCancelBoundsRecoveryOfConfirmedSealedGeneration(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-12", "2026-10-12")
	target.SubjectBinding = "binding-cancel-sealed-bounded"
	target.TaskID = "task-cancel-sealed-bounded"
	target.SessionID = optionalString("session-cancel-sealed-bounded")
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000096")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.sealPendingOnce = true
	fullReads := 0
	p.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	state := historicalImportState{
		WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "cancel-sealed-bounded-run",
		Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
		Intervals: []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}}, DaysTotal: 1, SourceTimezone: "UTC",
	}
	index := newImportIndex()
	require.True(t, index.add(target, "2026-10-12"))
	step := p.runImportOwnershipGeneration(context.Background(), "ws", &state, index)
	require.False(t, step.done)
	require.NotNil(t, state.PendingOwnershipSeal)
	require.Equal(t, 1, fullReads)
	host.retainedFixtureHost.ownershipAPI = &boundedCancelSealAPI{UsageOwnershipAPI: api}

	started := time.Now()
	response, err := p.cancelHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	require.Less(t, time.Since(started), 4*time.Second, "cancel only tries one bounded recovery for a confirmed seal")
	require.Equal(t, importStatusCancelled, importStateOf(t, p, "ws").Status)
	require.NotContains(t, string(response.Body), "pending_ownership_seal")
	require.Equal(t, 1, fullReads, "bounded cancellation recovery never reopens source payloads")
	require.Equal(t, 1, host.ownershipAPI.(*boundedCancelSealAPI).sealCalls)
	require.NotNil(t, importStateOf(t, p, "ws").PendingOwnershipSeal, "unresolved sealed work remains resumable")
}

func TestImportScopeChangeStillInvalidatesAStagedGeneration(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-12", "2026-10-12")
	target.SubjectBinding = "binding-scope-change"
	target.TaskID = "task-scope-change"
	target.SessionID = optionalString("session-scope-change")
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000093")
	target.SessionStartedAt = optionalString("2026-10-12T00:00:00Z")
	target.SessionEndedAt = optionalString("2026-10-12T23:59:59Z")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.sealStatus = pluginsdk.UsageOwnershipStatusScopeChangedV1
	fullReads := 0
	p.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	state := historicalImportState{
		WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "scope-change-run",
		Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
		Intervals: []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}}, DaysTotal: 1, SourceTimezone: "UTC",
	}
	index := newImportIndex()
	require.True(t, index.add(target, "2026-10-12"))

	step := p.runImportOwnershipGeneration(context.Background(), "ws", &state, index)

	require.True(t, step.done)
	require.ErrorIs(t, step.err, errUsageScopeChanged)
	require.Equal(t, importStatusFailed, state.Status)
	require.Equal(t, 1, state.SessionsChanged)
	require.Nil(t, state.PendingOwnershipSeal, "a Host scope change discards the staged seal checkpoint")
	require.Equal(t, 1, fullReads)
	require.Equal(t, 1, api.beginCalls)
	require.Zero(t, api.publishCalls)
}

func TestGenericCollectionRetriesPendingSealWithoutRereading(t *testing.T) {
	t.Setenv("TZ", "UTC")
	target := engineTarget(0, "2026-10-12", "2026-10-12")
	target.SubjectBinding = "binding-generic-pending-seal"
	target.TaskID = "task-generic-pending-seal"
	target.SessionID = optionalString("session-generic-pending-seal")
	target.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000094")
	target.SessionStartedAt = optionalString("2026-10-12T00:00:00Z")
	target.SessionEndedAt = optionalString("2026-10-12T23:59:59Z")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{target}}
	host := newImportLifecycleHost(fixture, true)
	first := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	api.sealPendingOnce = true
	fullReads := 0
	first.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	admitted := map[string]struct{}{target.SubjectBinding: {}}
	_, err := first.collectOwnershipUsage(context.Background(), "ws", nil, admitted, usageCoverage{}, nil, false, reportPriorityInteractive, reportTimeout)
	require.ErrorIs(t, err, errUsageOwnershipPublicationPending)
	require.Equal(t, 1, fullReads)

	restarted := newImportLifecyclePlugin(t, host, fixture, false)
	restarted.ownershipSourceRun = ownershipClaimReaderRunner(t, &fullReads)
	stream, err := restarted.collectOwnershipUsage(context.Background(), "ws", nil, admitted, usageCoverage{}, nil, false, reportPriorityInteractive, reportTimeout)
	require.NoError(t, err)
	require.NotEmpty(t, stream.PendingSealGenerationID)
	require.Equal(t, 1, fullReads, "the generic recovery path reuses its sealed claim spool results")
	require.Equal(t, 1, api.beginCalls)
	require.Equal(t, 2, api.sealCalls)
	require.Equal(t, 1, api.publishCalls)
	_, found, err := host.GetState(context.Background(), "plugin", pendingOwnershipStateID, stableUsageID("pending-ownership-workspace-v1", "ws"))
	require.NoError(t, err)
	require.False(t, found, "the caller clears the private checkpoint after the committed stream is accepted")
}

func TestImportLifecycleSecondWorkspaceQueuesWithoutCancellingFirst(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	fixture.onReport = func(ctx context.Context) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)

	first, err := p.startHistoricalImport(context.Background(), "ws-1")
	require.NoError(t, err)
	require.Equal(t, 202, first.Status)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the first import never started its report")
	}
	running := importStateOf(t, p, "ws-1")
	require.Equal(t, importStatusRunning, running.Status)
	require.True(t, running.ReconstructLegacyObservations, "the explicit Import history action persists its reconstruction request")

	second, err := p.startHistoricalImport(context.Background(), "ws-2")
	require.NoError(t, err)
	require.Equal(t, 202, second.Status)
	require.NotContains(t, string(second.Body), "ws-1", "a queued status never reveals the workspace ahead")
	require.Equal(t, importStatusQueued, importStateOf(t, p, "ws-2").Status)
	require.True(t, importStateOf(t, p, "ws-2").ReconstructLegacyObservations, "queued explicit imports retain their reconstruction request")

	stillRunning := importStateOf(t, p, "ws-1")
	require.Equal(t, importStatusRunning, stillRunning.Status, "starting another workspace leaves the active run alone")

	close(release)
	require.Eventually(t, func() bool {
		state, found, err := p.loadHistoricalImportState(context.Background(), "ws-1")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		state, found, err := p.loadHistoricalImportState(context.Background(), "ws-2")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	firstState := importStateOf(t, p, "ws-1")
	require.Equal(t, firstState.DaysTotal, firstState.DaysDone, "the first import finished every active day")
	require.False(t, firstState.ReconstructLegacyObservations, "completed imports clear the one-shot operation signal")
}

func TestImportLifecycleShutdownDoesNotWriteTerminalStatus(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	started := make(chan struct{})
	var once sync.Once
	fixture.onReport = func(ctx context.Context) {
		once.Do(func() { close(started) })
		<-ctx.Done()
	}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	_, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the import never started its report")
	}
	p.Close()

	state := importStateOf(t, p, "ws")
	require.NotEqual(t, importStatusCancelled, state.Status, "shutdown is not a user cancellation")
	require.NotEqual(t, importStatusFailed, state.Status)
	require.NotEqual(t, importStatusCompleted, state.Status)
}

func TestImportLifecycleReportFailureStopsAfterThreeAttemptsAndResumeKeepsPosition(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-02"),
	}}
	var failures atomic.Int32
	fixture.reportErr = func() error {
		if failures.Add(1) <= maxImportDayAttempts {
			return errors.New("tokscale timed out")
		}
		return nil
	}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
		SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Phase: importPhaseDaily,
		Intervals: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-02"}},
		DaysTotal: 2, DaysDone: 1, NextDay: "2026-10-02", SessionsFound: 1, SessionsImported: 1, Undated: true, SourceTimezone: "UTC",
	}, true))
	p.runHistoricalImport(context.Background(), "ws")
	failed := importStateOf(t, p, "ws")
	require.Equal(t, importStatusFailed, failed.Status)
	require.Equal(t, 3, failed.ReadAttempts)
	require.Equal(t, "2026-10-02", failed.NextDay, "the failed day is kept for Resume")
	require.Equal(t, 1, failed.DaysDone)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-01"}}, failed.TargetCoverage[0].AcceptedRanges)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-02", End: "2026-10-02"}}, failed.TargetCoverage[0].Gaps)

	response, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 202, response.Status)
	require.Eventually(t, func() bool {
		state, found, err := p.loadHistoricalImportState(context.Background(), "ws")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	resumed := importStateOf(t, p, "ws")
	require.Equal(t, 2, resumed.DaysDone, "Resume continues from the failed day")
	require.Zero(t, resumed.DayAttempts, "a successful day resets the failure counter")
	require.Empty(t, resumed.TargetCoverage[0].Gaps, "an acknowledged day closes its prior retry gap")
}

func TestImportLifecycleDisabledKeepsPositionAndResumes(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-02"),
	}}
	host := newImportLifecycleHost(fixture, true)
	var once sync.Once
	fixture.onReport = func(context.Context) {
		once.Do(func() { host.config[configKeyCollect] = false })
	}
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
		SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Phase: importPhaseDaily,
		Intervals: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-02"}},
		DaysTotal: 2, NextDay: "2026-10-01", SessionsFound: 1,
	}, true))
	p.runHistoricalImport(context.Background(), "ws")
	disabled := importStateOf(t, p, "ws")
	require.Equal(t, importStatusDisabled, disabled.Status)
	require.Equal(t, "2026-10-01", disabled.NextDay, "the disabled run keeps its position")
	require.Zero(t, disabled.DaysDone)

	statusResponse, err := p.handleHistoricalImportAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStatus, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"},
	})
	require.NoError(t, err)
	var statusView map[string]any
	require.NoError(t, json.Unmarshal(statusResponse.Body, &statusView))
	require.Equal(t, false, statusView["collection_enabled"])
	require.Equal(t, true, statusView["collection_setting_known"])

	blocked, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 200, blocked.Status, "a known disabled setting is returned as actionable status")
	var blockedView map[string]any
	require.NoError(t, json.Unmarshal(blocked.Body, &blockedView))
	require.Equal(t, false, blockedView["collection_enabled"])
	require.Equal(t, importStatusDisabled, blockedView["status"])
	require.Equal(t, importStatusDisabled, importStateOf(t, p, "ws").Status)

	host.config[configKeyCollect] = true
	response, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 202, response.Status)
	require.Eventually(t, func() bool {
		state, found, err := p.loadHistoricalImportState(context.Background(), "ws")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, 2, importStateOf(t, p, "ws").DaysDone)
}

func TestImportLifecycleStateFailureSettlesFailed(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	host := newImportLifecycleHost(fixture, true)
	host.failOnce(func(key string, value map[string]any) bool {
		return key == importStateKey && value["phase"] == importPhaseDaily && value["status"] == importStatusRunning
	})
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-1",
	}, true))
	p.runHistoricalImport(context.Background(), "ws")
	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusFailed, state.Status, "an interrupted checkpoint write settles instead of staying running")
	require.NotEqual(t, importStatusRunning, state.Status)
}

func TestImportLifecycleComposerWaiterSurvivesImportCancellation(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	started := make(chan struct{})
	cancelObserved := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	fixture.onReport = func(ctx context.Context) {
		if calls.Add(1) != 1 {
			return
		}
		close(started)
		<-ctx.Done()
		close(cancelObserved)
		<-release
	}
	host := newImportLifecycleHost(fixture, true)
	host.sessions = []pluginsdk.Session{{ID: "session-0", TaskID: "task-0", AgentDisplayName: "codex-acp", ACPSessionID: "00000000-0000-7000-8000-000000000000"}}
	p := newImportLifecyclePlugin(t, host, fixture, false)

	_, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the import never started its lifetime report")
	}

	// The composer queues its interactive report ahead of the next import batch.
	pending, err := p.responsiveSessionUsage(context.Background(), "ws", "task-0", "session-0", true)
	require.NoError(t, err)
	require.Equal(t, reportStatePending, pending.ReportState)
	require.Equal(t, int32(1), calls.Load(), "the composer joined the shared report")
	require.Eventually(t, func() bool {
		p.ownershipMu.Lock()
		coordinator := p.ownershipReports
		p.ownershipMu.Unlock()
		if coordinator == nil {
			return false
		}
		coordinator.mu.Lock()
		defer coordinator.mu.Unlock()
		return len(coordinator.queued) == 1 && coordinator.queued[0].priority == reportPriorityInteractive
	}, time.Second, time.Millisecond, "the interactive ownership refresh must queue while the import generation is active")

	// Cancelling the import stops its bounded source batch and leaves the
	// interactive report available to complete independently.
	_, err = p.cancelHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	select {
	case <-cancelObserved:
	case <-time.After(time.Second):
		t.Fatal("the import reader did not observe cancellation")
	}
	close(release)
	waitForReport(t, p)
	require.Eventually(t, func() bool {
		p.ownershipMu.Lock()
		coordinator := p.ownershipReports
		p.ownershipMu.Unlock()
		if coordinator == nil {
			return true
		}
		coordinator.mu.Lock()
		defer coordinator.mu.Unlock()
		return coordinator.inFlight == nil && len(coordinator.queued) == 0
	}, time.Second, time.Millisecond, "the queued refresh completes after the import is cancelled")

	response, err := p.responsiveSessionUsage(context.Background(), "ws", "task-0", "session-0", false)
	require.NoError(t, err)
	require.NotNil(t, response, "the composer reads the committed retained projection")
	require.True(t, response.Found)
	require.Equal(t, int32(2), calls.Load(), "the composer receives its own interactive report")
	require.Equal(t, 2, fixture.metadataReads, "each report starts with a metadata inventory read")
	require.Equal(t, []string{"combined", "combined"}, fixture.reports)

	require.NotEqual(t, reportStateFailed, response.ReportState)
	require.NotEqual(t, reportErrorTimeout, response.ReportError)
}

func TestImportLifecycleRefusedStartKeepsFinishedState(t *testing.T) {
	for _, status := range []string{importStatusCompleted, importStatusCancelled} {
		t.Run(status, func(t *testing.T) {
			fixture := &importEngineFixture{pageSize: 10}
			host := newImportLifecycleHost(fixture, false)
			p := newImportLifecyclePlugin(t, host, fixture, false)
			require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
				SchemaVersion: importSchemaVersion, Status: status, RunID: "finished-run",
				Phase: importPhaseCompleted, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
			}, true))
			response, err := p.startHistoricalImport(context.Background(), "ws")
			require.NoError(t, err)
			require.Equal(t, 200, response.Status)
			state := importStateOf(t, p, "ws")
			require.Equal(t, status, state.Status, "a refused start must not replace a finished checkpoint")
			require.Equal(t, "finished-run", state.RunID)
			require.Equal(t, importPhaseCompleted, state.Phase)
		})
	}
}

func TestImportLifecycleDisabledCompletedPhaseStartsNewRun(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusDisabled, RunID: "stale-run",
		Phase: importPhaseCompleted, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99,
	}, true))
	response, err := p.startHistoricalImport(context.Background(), "ws")
	require.NoError(t, err)
	require.Equal(t, 202, response.Status)
	require.Eventually(t, func() bool {
		state, found, err := p.loadHistoricalImportState(context.Background(), "ws")
		return err == nil && found && state.Status == importStatusCompleted
	}, 2*time.Second, 5*time.Millisecond)
	state := importStateOf(t, p, "ws")
	require.NotEqual(t, "stale-run", state.RunID)
	require.Equal(t, importPhaseCompleted, state.Phase)
}

func TestImportStatusDoesNotCreateSnapshotBeforeWorker(t *testing.T) {
	calls := 0
	p, _ := historyPlugin(t, retainedProtocolFixture{
		list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			calls++
			return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "created-by-poll", SnapshotUpperBound: 1}, nil
		},
		report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
			return acceptedBatch(batch), nil
		},
	})
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusPreparing, Phase: importPhaseScanning,
	}, true))
	require.NoError(t, p.writeImportQueue(context.Background(), []string{"ws"}))
	response, err := p.handleHistoricalImportAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStatus, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"},
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	require.Zero(t, calls, "a status poll must not create a discovery snapshot")
	state := importStateOf(t, p, "ws")
	require.Empty(t, state.SnapshotID)
	require.Nil(t, p.importActive, "a status poll must not resume queued import work")
}

func TestImportStatusDoesNotWriteHostState(t *testing.T) {
	fixture := &importEngineFixture{pageSize: 10}
	host := newImportLifecycleHost(fixture, true)
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusCompleted,
		TargetCoverage: []importTargetCoverage{{
			BindingHash: "binding", AcceptedRanges: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-02"}},
		}},
	}, true))
	host.mu.Lock()
	host.failSet = func(string, string, string, map[string]any) error {
		return errors.New("injected state write failure")
	}
	host.mu.Unlock()

	response, err := p.handleHistoricalImportAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStatus, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"},
	})
	require.NoError(t, err, "status reads must not wait on or attempt a Host state write")
	require.Equal(t, 200, response.Status)
}

func TestImportStatusDoesNotDeleteInvalidatedCheckpoint(t *testing.T) {
	fixture := &importEngineFixture{pageSize: 10}
	host := newImportLifecycleHost(fixture, true)
	host.reader = retainedProtocolFixture{list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.FailedPrecondition, "snapshot is invalid")
	}}
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusCompleted,
		SnapshotID: "snapshot", SnapshotUpperBound: 99,
	}, true))
	var deleteCalls atomic.Int32
	host.mu.Lock()
	host.failDelete = func(string, string, string) error {
		deleteCalls.Add(1)
		return errors.New("injected state delete failure")
	}
	host.mu.Unlock()

	response, err := p.handleHistoricalImportAction(context.Background(), &pluginsdk.PluginActionRequest{
		ActionKey: actionKeyImportStatus, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"},
	})
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	require.Zero(t, deleteCalls.Load(), "status must leave checkpoint cleanup to a lifecycle action")
	state, found, err := p.loadHistoricalImportState(context.Background(), "ws")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "snapshot", state.SnapshotID)
}

func TestImportLifecycleTransientConfigFailureRetries(t *testing.T) {
	t.Setenv("TZ", "UTC")
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{
		engineTarget(0, "2026-10-01", "2026-10-01"),
	}}
	host := newImportLifecycleHost(fixture, true)
	calls := 0
	host.fakeHost.configFn = func(context.Context) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("config read unavailable")
		}
		return map[string]any{configKeyCollect: true}, nil
	}
	p := newImportLifecyclePlugin(t, host, fixture, false)
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "ws", historicalImportState{
		SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "run-config",
		SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Phase: importPhaseDaily,
		Intervals: []historicalImportInterval{{Start: "2026-10-01", End: "2026-10-01"}},
		DaysTotal: 1, NextDay: "2026-10-01", SessionsFound: 1,
	}, true))
	p.runHistoricalImport(context.Background(), "ws")
	state := importStateOf(t, p, "ws")
	require.Equal(t, importStatusCompleted, state.Status, "a transient config read must not stop the import as disabled")
	require.Greater(t, calls, 1)
}
