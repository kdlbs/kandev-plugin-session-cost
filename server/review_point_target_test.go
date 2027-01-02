package main

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Deliberately bypass the ordinary supported-Host fixture's page helpers:
// these tests exercise missing acknowledgement and invalid transport replies.
type exactHistoryFixture struct {
	list   func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error)
	report func(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error)
}

func (f exactHistoryFixture) ListTargets(ctx context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	return f.list(ctx, query)
}

func (f exactHistoryFixture) Report(ctx context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	if f.report != nil {
		return f.report(ctx, batch)
	}
	return acceptedBatch(batch), nil
}

func pointTargetPage(target pluginsdk.UsageCollectionTargetV1) pluginsdk.UsageCollectionTargetPageV1 {
	return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true, Targets: []pluginsdk.UsageCollectionTargetV1{target}}
}

func ownershipTargetSnapshotPage(query pluginsdk.UsageCollectionTargetQueryV1, target pluginsdk.UsageCollectionTargetV1) pluginsdk.UsageCollectionTargetPageV1 {
	if query.CurrentTarget != nil {
		return pointTargetPage(target)
	}
	snapshotID := query.SnapshotID
	if snapshotID == "" {
		snapshotID = "ownership-snapshot"
	}
	return pluginsdk.UsageCollectionTargetPageV1{
		SnapshotID: snapshotID, SnapshotUpperBound: 1,
		Targets: []pluginsdk.UsageCollectionTargetV1{target},
	}
}

func TestReviewPointLookupNeverEnumeratesYearsOfTargets(t *testing.T) {
	var mu sync.Mutex
	var queries []pluginsdk.UsageCollectionTargetQueryV1
	p, host := historyPlugin(t, exactHistoryFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		mu.Lock()
		queries = append(queries, query)
		mu.Unlock()
		if query.CurrentTarget == nil {
			return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.ResourceExhausted, "a million-target years archive must not be enumerated for current eligibility")
		}
		return pointTargetPage(eligibleTestTarget()), nil
	}})
	bridge := sdkBrokerHost(t, host)
	p.UnimplementedPlugin.SetHost(bridge)
	for process := 0; process < 3; process++ {
		_, err := p.resolveUsageTarget(context.Background(), "ws", "task-1", "session-1", "00000000-0000-7000-8000-000000000001")
		require.NoError(t, err)
		p.Close()
		p = migrationPlugin(t, bridge)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, queries, 3, "one bounded lookup per request, independent of archive size and restart")
	for _, query := range queries {
		require.Equal(t, "ws", query.WorkspaceID)
		require.Empty(t, query.SnapshotID)
		require.Empty(t, query.Cursor)
		require.NotNil(t, query.CurrentTarget)
		require.Equal(t, "task-1", query.CurrentTarget.TaskID)
		require.Equal(t, "session-1", query.CurrentTarget.SessionID)
		require.Equal(t, "00000000-0000-7000-8000-000000000001", query.CurrentTarget.ExternalSessionID)
		require.Empty(t, query.CurrentTarget.SubjectBinding, "a remembered binding must not pin the current lookup")
	}
}

func TestReviewPointLookupRejectsOldHostUnknownDeniedAndWrongIdentity(t *testing.T) {
	for _, mode := range []string{"old", "empty", "unknown", "mixed", "denied", "wrong-task", "wrong-session", "wrong-transcript", "wrong-binding", "enumeration", "preparing"} {
		for _, broker := range []bool{false, true} {
			name := mode + "/local"
			if broker {
				name = mode + "/broker"
			}
			t.Run(name, func(t *testing.T) {
				var calls atomic.Int32
				var pointCalls atomic.Int32
				p, host := historyPlugin(t, exactHistoryFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
					calls.Add(1)
					if query.CurrentTarget == nil {
						return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.ResourceExhausted, "enumeration fallback is forbidden")
					}
					pointCalls.Add(1)
					target := eligibleTestTarget()
					page := pointTargetPage(target)
					switch mode {
					case "old":
						page.CurrentTarget = false
					case "empty":
						page.Targets = nil
					case "unknown", "mixed":
						page.Targets[0].SourceScopeStatus = mode
						page.Targets[0].ExternalSessionID = nil
					case "denied":
						return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.PermissionDenied, "denied")
					case "wrong-task":
						page.Targets[0].TaskID = "another-task"
					case "wrong-session":
						page.Targets[0].SessionID = optionalString("another-session")
					case "wrong-transcript":
						page.Targets[0].ExternalSessionID = optionalString("another-transcript")
					case "wrong-binding":
						page.Targets[0].SubjectBinding = "new-incarnation"
					case "enumeration":
						page.SnapshotID, page.NextCursor, page.HasMore = "archive", "next", true
					case "preparing":
						page.Targets, page.Preparing = nil, true
					}
					return page, nil
				}})
				if broker {
					p.UnimplementedPlugin.SetHost(sdkBrokerHost(t, host))
				}
				var expected []string
				if mode == "wrong-binding" {
					expected = []string{eligibleTestTarget().SubjectBinding}
				}
				_, err := p.resolveCurrentUsageTarget(context.Background(), "ws", "task-1", "session-1", "00000000-0000-7000-8000-000000000001", expected...)
				require.Error(t, err)
				if mode == "old" {
					require.ErrorIs(t, err, errUsageHistoryUnsupported)
				}
				if mode == "wrong-binding" {
					require.ErrorIs(t, err, errUsageScopeChanged)
				}
				expectedCalls := int32(1)
				if mode == "wrong-binding" {
					expectedCalls = 2 // the current lookup, then proof of the remembered binding
				}
				require.Equal(t, expectedCalls, calls.Load(), "every refusal stops without retrying archive enumeration")
				require.Equal(t, expectedCalls, pointCalls.Load())
			})
		}
	}
}

func TestReviewPointLookupRequiresCompleteScopedSourceContext(t *testing.T) {
	var calls atomic.Int32
	p, _ := historyPlugin(t, exactHistoryFixture{list: func(context.Context, pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		calls.Add(1)
		return pointTargetPage(eligibleTestTarget()), nil
	}})
	for _, identity := range [][4]string{{"", "task-1", "session-1", "00000000-0000-7000-8000-000000000001"}, {"ws", "", "session-1", "00000000-0000-7000-8000-000000000001"}, {"ws", "task-1", "", "00000000-0000-7000-8000-000000000001"}, {"ws", "task-1", "session-1", ""}} {
		_, err := p.resolveUsageTarget(context.Background(), identity[0], identity[1], identity[2], identity[3])
		require.ErrorIs(t, err, errUsageSourceUnavailable)
	}
	require.Zero(t, calls.Load(), "an incomplete identity cannot broaden a point lookup")
}

func TestReviewPointLookupRevokedBindingQuarantinesIDReuseAcrossRestart(t *testing.T) {
	var revoked atomic.Bool
	var mu sync.Mutex
	var queries []pluginsdk.UsageCollectionTargetQueryV1
	var reports atomic.Int32
	p, host := historyPlugin(t, exactHistoryFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		mu.Lock()
		queries = append(queries, query)
		mu.Unlock()
		target := eligibleTestTarget()
		if revoked.Load() {
			target.SubjectBinding = "new-org-incarnation"
		}
		return ownershipTargetSnapshotPage(query, target), nil
	}, report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		reports.Add(1)
		return acceptedBatch(batch), nil
	}})
	bridge := sdkBrokerHost(t, host)
	p.UnimplementedPlugin.SetHost(bridge)
	response := parsedUsage(t, `{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"m","input":7}]}`)
	require.NoError(t, p.persistSessionUsage(context.Background(), "ws", "task-1", "session-1", response))
	revoked.Store(true)
	require.ErrorIs(t, p.persistSessionUsage(context.Background(), "ws", "task-1", "session-1", response), errUsageScopeChanged)
	p.Close()
	restarted := migrationPluginWithOwnershipFixture(t, bridge, host)
	require.ErrorIs(t, restarted.persistSessionUsage(context.Background(), "ws", "task-1", "session-1", response), errUsageScopeChanged)
	require.Equal(t, int32(1), reports.Load())
	var cached retainedUsageTarget
	found, err := restarted.readUsageState(context.Background(), "usage-target-v1", targetCacheKey("ws", "task-1", "session-1"), &cached)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, cached.Quarantined, "a replacement binding for a reused task/session ID stays quarantined across restart")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, queries, 5, "a revoked binding is rechecked and cannot start another ownership generation")
	require.NotNil(t, queries[0].CurrentTarget)
	require.Nil(t, queries[1].CurrentTarget, "a retained write snapshots the complete current roster")
	require.NotNil(t, queries[2].CurrentTarget, "publication revalidates the target grant")
	require.Empty(t, queries[3].CurrentTarget.SubjectBinding)
	require.Equal(t, eligibleTestTarget().SubjectBinding, queries[4].CurrentTarget.SubjectBinding)
}

func TestReviewPointLookupCorrectsPrunedTargetFromOwnershipSnapshotWithoutLiveSessionReads(t *testing.T) {
	var queries []pluginsdk.UsageCollectionTargetQueryV1
	var batches []pluginsdk.UsageObservationBatchV1
	p, host := historyPlugin(t, exactHistoryFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		queries = append(queries, query)
		return ownershipTargetSnapshotPage(query, eligibleTestTarget()), nil
	}, report: func(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
		batches = append(batches, batch)
		return acceptedBatch(batch), nil
	}})
	// Tasks() is unimplemented and Sessions() must not be consulted after prune.
	var sessionReads atomic.Int32
	host.sessionsFn = func(context.Context, pluginsdk.SessionFilter, pluginsdk.Page) ([]pluginsdk.Session, error) {
		sessionReads.Add(1)
		return nil, status.Error(codes.FailedPrecondition, "deleted-target correction cannot read live sessions")
	}
	var metadataPass atomic.Int32
	var parsedPass atomic.Int32
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		fingerprint := "first-source"
		if request.MetadataOnly {
			if metadataPass.Add(1) > 1 {
				fingerprint = "corrected-source"
			}
			return json.Marshal(combinedSourceReport{Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: map[string]sourceTargetResult{
				"session-1": {Status: sourceTargetReady, Fingerprint: fingerprint},
			}})
		}
		parsedPass.Add(1)
		if metadataPass.Load() > 1 {
			fingerprint = "corrected-source"
		}
		input, model, provider := int64(7), "old", ""
		if metadataPass.Load() > 1 {
			input, model, provider = 3, "corrected", "new-provider"
		}
		return json.Marshal(combinedSourceReport{
			Lifetime: []sessionModelEntry{{SessionID: "00000000-0000-7000-8000-000000000001", Model: model, ModelProvider: provider, Input: input, SourceRecordID: "stable"}},
			Daily:    []sessionModelEntry{}, Targets: map[string]sourceTargetResult{"session-1": {Status: sourceTargetReady, Fingerprint: fingerprint}},
		})
	}
	pending := collectorPending{WorkspaceID: "ws", SubjectBinding: eligibleTestTarget().SubjectBinding, TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001"}
	row := session("session-1", "00000000-0000-7000-8000-000000000001")
	first := parsedUsage(t, `{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"old","sourceRecordId":"stable","input":7}]}`)
	var err error
	pending, err = p.persistCollectorUsage(context.Background(), pending, row, first, usageCoverage{})
	require.NoError(t, err)
	p.Close()
	restarted := migrationPluginWithOwnershipFixture(t, host, host)
	restarted.run = p.run
	corrected := parsedUsage(t, `{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"corrected","modelProvider":"new-provider","sourceRecordId":"stable","input":3}]}`)
	pending, err = restarted.persistCollectorUsage(context.Background(), pending, row, corrected, usageCoverage{})
	require.NoError(t, err)
	_, err = restarted.persistCollectorUsage(context.Background(), pending, row, corrected, usageCoverage{})
	require.NoError(t, err)
	require.Equal(t, 3, countTargetSnapshotQueries(queries))
	require.Equal(t, 6, countCurrentTargetQueries(queries))
	require.Len(t, batches, 2)
	require.Zero(t, sessionReads.Load(), "a pruned target correction uses the retained owner snapshot")
	require.Equal(t, int32(2), parsedPass.Load(), "each changed source generation parses its transcript once")
	before, after := batches[0].Observations[0], batches[1].Observations[0]
	require.Equal(t, before.ItemID, after.ItemID)
	require.Equal(t, int64(2), after.Revision)
	require.Equal(t, int64(3), *after.Tokens.InputTokens)
	require.Equal(t, "corrected", *after.ModelID)
	require.Equal(t, "new-provider", *after.ModelProvider)
}

func countTargetSnapshotQueries(queries []pluginsdk.UsageCollectionTargetQueryV1) int {
	count := 0
	for _, query := range queries {
		if query.CurrentTarget == nil {
			count++
		}
	}
	return count
}

func countCurrentTargetQueries(queries []pluginsdk.UsageCollectionTargetQueryV1) int {
	count := 0
	for _, query := range queries {
		if query.CurrentTarget != nil {
			count++
		}
	}
	return count
}

func TestReviewPointLookupRawPreAndPostChecksNeverEnumerate(t *testing.T) {
	var queries []pluginsdk.UsageCollectionTargetQueryV1
	var revoked bool
	p, host := historyPlugin(t, exactHistoryFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		require.NotNil(t, query.CurrentTarget)
		require.Empty(t, query.SnapshotID)
		require.Empty(t, query.Cursor)
		queries = append(queries, query)
		if revoked {
			return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true}, nil
		}
		return pointTargetPage(eligibleTestTarget()), nil
	}})
	host.config[configKeyCollect] = false
	host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
		return nil, canonicalReadyPage("current-empty", ""), nil
	}
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		revoked = true
		return []byte(`{"entries":[{"sessionId":"00000000-0000-7000-8000-000000000001","model":"m","input":999}]}`), nil
	}
	response, err := p.sessionUsage(context.Background(), "ws", "task-1", "session-1", true)
	require.NoError(t, err)
	require.False(t, response.Found)
	require.False(t, response.CostKnown)
	require.Empty(t, response.Models)
	require.Len(t, queries, 3)
	require.Empty(t, queries[0].CurrentTarget.SubjectBinding)
	require.Empty(t, queries[1].CurrentTarget.SubjectBinding)
	require.Equal(t, eligibleTestTarget().SubjectBinding, queries[2].CurrentTarget.SubjectBinding)
}
