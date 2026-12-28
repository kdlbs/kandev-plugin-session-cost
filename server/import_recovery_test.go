package main

import (
	"context"
	"encoding/json"
	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestImportCheckpoint(t *testing.T) {
	s := &sourceOwnershipSource{bindings: []string{"a", "b"}, handle: make([]byte, 32), rank: 9, metadata: sourceTargetResult{Status: sourceTargetReady, Fingerprint: "v1"}}
	c := &importCursor{Request: "x"}
	counts := map[string]sourceOwnershipClaimCounts{"b": {claims: 23, chunks: 2}}
	c.record(s, counts, 512)
	b, err := json.Marshal(c)
	require.NoError(t, err)
	var recovered importCursor
	require.NoError(t, json.Unmarshal(b, &recovered))
	r := sourceOwnershipStreamResult{}
	got, err := recovered.restore(0, s, &r)
	require.NoError(t, err)
	require.Equal(t, counts["b"], got["b"])
	require.Equal(t, uint64(23), r.ClaimCount)
	require.Equal(t, uint64(2), r.ChunkCount)
	require.Equal(t, uint64(512), r.GenerationSize)
	s.metadata.Fingerprint = "changed"
	_, err = recovered.restore(0, s, &r)
	require.Error(t, err)
}

func TestImportCheckpointIdleBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &importBatch{save: func(context.Context, importProgress) error { return nil }}
		ctx, stop := b.watch(t.Context(), importSourceReadBudget)
		defer stop()
		for i := 1; i <= 4; i++ {
			time.Sleep(2 * time.Minute)
			require.NoError(t, ctx.Err())
			require.NoError(t, b.progress(ctx, "reading", i, 5, sourceOwnershipStreamResult{}))
		}
		time.Sleep(importSourceReadBudget + time.Second)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	})
}

func TestImportCheckpointScale(t *testing.T) {
	const total = 3248
	c := &importCursor{Snapshot: "fixture", Request: "run"}
	saves := 0
	b := &importBatch{cursor: c, save: func(_ context.Context, progress importProgress) error {
		saves++
		require.Equal(t, len(c.Rows), progress.Done)
		return nil
	}}
	counts := map[string]sourceOwnershipClaimCounts{"binding": {claims: 201, chunks: 2}}
	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < total; i++ {
			s := &sourceOwnershipSource{bindings: []string{"binding"}, rank: uint64(i), metadata: sourceTargetResult{Status: sourceTargetReady, Fingerprint: "private"}}
			c.record(s, counts, 2048)
			time.Sleep(time.Second / 8)
			require.NoError(t, b.progress(t.Context(), "reading", i+1, total, sourceOwnershipStreamResult{}))
		}
	})
	encoded, err := json.Marshal(c)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private")
	require.Less(t, len(encoded), 256<<10)
	require.Less(t, saves, 110)
	t.Logf("%d receipts, %d bytes, %d checkpoint writes", total, len(encoded), saves)
}

func TestImportCheckpointRestartAfterTimeout(t *testing.T) {
	t.Setenv("TZ", "UTC")
	const day = "2026-10-12"
	fixture := &importEngineFixture{pageSize: 10, targets: []pluginsdk.UsageCollectionTargetV1{engineTarget(1, day, day), engineTarget(2, day, day)}}
	host := newImportLifecycleHost(fixture, true)
	first := newImportLifecyclePlugin(t, host, fixture, false)
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	reads := 0
	reader := ownershipClaimReaderRunner(t, &reads)
	first.ownershipSourceRun = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		data, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(data, &request))
		if !request.MetadataOnly && reads == 1 {
			return nil, context.DeadlineExceeded
		}
		return reader(ctx, name, args...)
	}
	state := historicalImportState{WorkspaceID: "ws", SchemaVersion: importSchemaVersion, RunID: "restart", Status: importStatusRunning, Phase: importPhaseDaily, SnapshotID: "engine-snapshot", SnapshotUpperBound: 99, Intervals: []historicalImportInterval{{Start: day, End: day}}, DaysTotal: 1, SourceTimezone: "UTC"}
	index := newImportIndex()
	for _, target := range fixture.targets {
		require.True(t, index.add(target, day))
	}
	for attempt := 1; attempt <= 3; attempt++ {
		step := first.runImportOwnershipGeneration(t.Context(), "ws", &state, index)
		require.Equal(t, attempt == 3, step.done)
		require.Equal(t, attempt, state.ReadAttempts)
		require.Equal(t, 1, reads)
		require.Len(t, state.Cursor.Rows, 1)
	}
	first.Close()
	resumed := newImportLifecyclePlugin(t, host, fixture, false)
	resumed.ownershipSourceRun = reader
	state = importStateOf(t, resumed, "ws")
	state.ReadAttempts = 0
	idx := newImportIndex()
	for _, target := range fixture.targets {
		require.True(t, idx.add(target, day))
	}
	step := resumed.runImportOwnershipGeneration(t.Context(), "ws", &state, idx)
	require.True(t, step.done)
	require.NoError(t, step.err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 2, reads)
	require.Equal(t, 1, api.publishCalls)
	require.Len(t, api.previous, 2)
}
