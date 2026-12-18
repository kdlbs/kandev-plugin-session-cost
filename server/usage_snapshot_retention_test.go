package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type snapshotRetentionHistory struct {
	queries []pluginsdk.UsageCollectionTargetQueryV1
}

func (r *snapshotRetentionHistory) ListTargets(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	r.queries = append(r.queries, query)
	if query.SnapshotID != "" {
		return pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: query.SnapshotID, SnapshotUpperBound: 17,
			SnapshotRetentionApplied: query.SnapshotRetentionRole != "",
		}, nil
	}
	return pluginsdk.UsageCollectionTargetPageV1{
		SnapshotID: "fresh-import-snapshot", SnapshotUpperBound: 17,
		SnapshotRetentionApplied: query.SnapshotRetentionRole != "",
	}, nil
}

func (*snapshotRetentionHistory) Report(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	return pluginsdk.UsageObservationBatchResultV1{}, nil
}

func TestHistoricalImportSnapshotStartsAsPendingDurableSnapshot(t *testing.T) {
	reader := &snapshotRetentionHistory{}
	p, _ := historyPlugin(t, reader)
	state := p.prepareHistoricalImportStart(context.Background(), "workspace-test", historicalImportState{
		WorkspaceID: "workspace-test", SchemaVersion: importSchemaVersion, Status: importStatusRunning,
	})
	require.Equal(t, "fresh-import-snapshot", state.SnapshotID)
	require.Equal(t, "import_pending", reader.queries[0].SnapshotRetentionRole,
		"the import snapshot must survive ordinary reconciliation and toolbar snapshots until publication")
	require.False(t, reader.queries[0].ReleaseSnapshotRetention)
}

func TestQueuedHistoricalImportPinsItsSnapshotBeforeScanning(t *testing.T) {
	reader := &snapshotRetentionHistory{}
	p, _ := historyPlugin(t, reader)
	state := historicalImportState{
		WorkspaceID: "workspace-test", SchemaVersion: importSchemaVersion,
		Status: importStatusRunning, Phase: importPhaseScanning,
	}
	step := p.prepareImportSnapshot(context.Background(), "workspace-test", &state, reader)
	require.False(t, step.done)
	require.Equal(t, "fresh-import-snapshot", state.SnapshotID)
	require.Len(t, reader.queries, 1)
	require.Equal(t, "import_pending", reader.queries[0].SnapshotRetentionRole)
}

func TestPersistedSnapshotsAreRetainedBeforeWorkersResume(t *testing.T) {
	reader := &snapshotRetentionHistory{}
	p, _ := historyPlugin(t, reader)
	imported := historicalImportState{
		WorkspaceID: "workspace-test", SchemaVersion: importSchemaVersion, Status: importStatusCompleted,
		Phase: importPhaseCompleted, SnapshotID: "prior-import-snapshot", SnapshotUpperBound: 17,
	}
	require.NoError(t, p.writeHistoricalImportState(context.Background(), "workspace-test", imported, true))
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "workspace-test", Mode: reconcileModeDaily,
		SnapshotID: "prior-reconciliation-snapshot", SnapshotUpperBound: 17,
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))

	require.NoError(t, p.retainWorkspaceUsageSnapshots(context.Background(), "workspace-test"))
	require.Len(t, reader.queries, 3, "validate import auth, retain import, then retain resumable reconciliation")
	require.True(t, reader.queries[0].ValidateSnapshotOnly, "migration validates before pinning")
	require.Equal(t, "import_current", reader.queries[1].SnapshotRetentionRole)
	require.Equal(t, "prior-import-snapshot", reader.queries[1].SnapshotID)
	require.Equal(t, "reconciliation", reader.queries[2].SnapshotRetentionRole)
	require.Equal(t, "prior-reconciliation-snapshot", reader.queries[2].SnapshotID)
}

func TestStartupDoesNotResumeWorkersUntilSnapshotPinsAreRestored(t *testing.T) {
	encode := func(value any) map[string]any {
		t.Helper()
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		var result map[string]any
		require.NoError(t, json.Unmarshal(encoded, &result))
		return result
	}
	base := &usageRecordingHost{fakeHost: &fakeHost{
		config: map[string]any{configKeyCollect: true},
		state: map[string]map[string]any{
			"plugin\x00usage-state-privacy-v3\x00completed": {"json": `{"Version":3,"Complete":true}`},
		},
	}, usage: &usageRecordingReader{}}
	state := historicalImportState{
		SchemaVersion: importSchemaVersion, WorkspaceID: "workspace-test", Status: importStatusCompleted,
		SnapshotID: "prior-import-snapshot", SnapshotUpperBound: 17,
	}
	require.NoError(t, base.SetState(context.Background(), importStateScope, "workspace-test", importStateKey, encode(state)))
	require.NoError(t, base.SetState(context.Background(), "plugin", reconcileWorkspaceIndex, reconcileWorkspaceKey,
		encode(reconciliationWorkspaceIndex{Workspaces: []string{"workspace-test"}})))
	host := &retainedFixtureHost{
		usageRecordingHost: base,
		reader: retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			if query.ValidateSnapshotOnly {
				return pluginsdk.UsageCollectionTargetPageV1{SnapshotID: query.SnapshotID, SnapshotUpperBound: 17}, nil
			}
			if query.SnapshotRetentionRole != "" {
				return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.Unavailable, "retention service unavailable")
			}
			return pluginsdk.UsageCollectionTargetPageV1{}, nil
		}},
	}
	p := newPlugin()
	p.hostRead = 50 * time.Millisecond
	p.SetHost(host)
	t.Cleanup(p.Close)

	p.collectorMu.Lock()
	collectorStarted := p.collectorStarted
	p.collectorMu.Unlock()
	require.False(t, collectorStarted, "collection must wait until saved snapshots are pinned")
	p.importMu.Lock()
	importStarted := p.importActive != nil
	p.importMu.Unlock()
	require.False(t, importStarted, "saved imports must not resume before their snapshots are pinned")
	p.reconcileMu.Lock()
	reconcileStarted := len(p.reconcileWorkers) != 0
	p.reconcileMu.Unlock()
	require.False(t, reconcileStarted, "reconciliation must not resume before saved snapshots are pinned")
}
