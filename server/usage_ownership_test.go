package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestOwnershipSnapshotPreparationResumesAcrossMoreThanFourPages(t *testing.T) {
	const targetCount = 251
	targets := make([]pluginsdk.UsageCollectionTargetV1, targetCount)
	for index := range targets {
		targets[index] = pluginsdk.UsageCollectionTargetV1{SubjectBinding: fmt.Sprintf("binding-%03d", index)}
	}
	var preparingCalls int
	var preparationWaits int
	reader := retainedProtocolFixture{list: func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		if query.SnapshotID == "" {
			if preparingCalls < 5 {
				preparingCalls++
				return pluginsdk.UsageCollectionTargetPageV1{Preparing: true}, nil
			}
		}
		offset := 0
		if query.Cursor != "" {
			var err error
			offset, err = strconv.Atoi(query.Cursor)
			if err != nil {
				return pluginsdk.UsageCollectionTargetPageV1{}, err
			}
		}
		end := offset + int(query.Limit)
		if end > len(targets) {
			end = len(targets)
		}
		page := pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: "wide-snapshot", SnapshotUpperBound: 71,
			Targets: append([]pluginsdk.UsageCollectionTargetV1(nil), targets[offset:end]...),
		}
		if end < len(targets) {
			page.HasMore, page.NextCursor = true, strconv.Itoa(end)
		}
		return page, nil
	}}
	p, host := historyPlugin(t, reader)
	p.importWait = func(ctx context.Context) bool {
		preparationWaits++
		return ctx.Err() == nil
	}
	usageReader, err := usageHistory(host)
	require.NoError(t, err)

	snapshot, err := p.readOwnershipTargetSnapshot(context.Background(), usageReader, "workspace-wide")
	require.NoError(t, err)
	require.Equal(t, targetCount, len(snapshot.Targets))
	require.Equal(t, 5, preparingCalls, "metadata discovery must continue past the per-call four-query budget")
	require.Equal(t, 1, preparationWaits, "preparation resumes only after a cancellable backoff")
	require.Equal(t, "wide-snapshot", snapshot.SnapshotID)
}

func TestSourceOwnershipClaimToSDKPreservesCostSourceTimezoneAndTokscaleTotal(t *testing.T) {
	date, timezone, cost := "2026-10-29", "Europe/Lisbon", 0.125
	claim, err := sourceOwnershipClaimToSDK(sourceOwnershipClaim{
		SourceOrdinal: 7, KeyPresent: true, KeyDigest: bytesOf(0x17), Model: "grouped-model",
		ModelID: "raw-model", ProviderID: "provider", Client: "codex", Date: &date, Timezone: &timezone,
		Tokens:       sourceOwnershipTokens{Input: 11, Output: 13, CacheRead: 5, CacheWrite: 7, CacheWrite1H: 100, Reasoning: 3},
		MessageCount: 2, CostContribution: &cost, CostSource: "Estimated", PriceCoverageComplete: true,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(7), claim.SourceOrdinal)
	require.Equal(t, uint64(2), claim.MessageCount)
	require.Equal(t, "grouped-model", claim.ModelGroup)
	require.Equal(t, "raw-model", claim.RawModelID)
	require.Equal(t, &date, claim.SourceDay)
	require.Equal(t, timezone, claim.SourceTimezone)
	require.Equal(t, pluginsdk.UsageOwnershipCostEstimatedV1, claim.Cost.Source)
	require.Equal(t, pinnedTokscale, *claim.Cost.PriceVersion)
	require.Equal(t, cost, *claim.Cost.ExactUSD)
	require.EqualValues(t, 39, *claim.Tokens.TotalTokens, "cache_write_1h is a cache_write subset")
	require.EqualValues(t, 7, *claim.Tokens.CacheWriteTokens)
}

func TestSourceOwnershipClaimToSDKMapsEveryCostProvenance(t *testing.T) {
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{name: "unknown", source: "Unknown", want: pluginsdk.UsageOwnershipCostUnknownV1},
		{name: "provider reported", source: "ProviderReported", want: pluginsdk.UsageOwnershipCostProviderReportedV1},
		{name: "estimated", source: "Estimated", want: pluginsdk.UsageOwnershipCostEstimatedV1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claim, err := sourceOwnershipClaimToSDK(sourceOwnershipClaim{
				MessageCount: 1, Undated: true, CostSource: test.source,
			})
			require.NoError(t, err)
			require.Equal(t, test.want, claim.Cost.Source)
			require.Empty(t, claim.SourceTimezone)
		})
	}
}

func TestSourceOwnershipClaimToSDKKeepsUnavailableCostSeparateFromKnownZero(t *testing.T) {
	zero := float64(0)
	tests := []struct {
		name             string
		amount           *float64
		coverageComplete bool
		wantAmount       *float64
	}{
		{name: "unavailable", coverageComplete: false},
		{name: "known zero", amount: &zero, coverageComplete: true, wantAmount: &zero},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claim, err := sourceOwnershipClaimToSDK(sourceOwnershipClaim{
				MessageCount: 1, Undated: true, CostSource: "Estimated",
				CostContribution: test.amount, PriceCoverageComplete: test.coverageComplete,
			})
			require.NoError(t, err)
			require.Equal(t, pluginsdk.UsageOwnershipCostEstimatedV1, claim.Cost.Source)
			require.Equal(t, test.coverageComplete, claim.Cost.PriceCoverageComplete)
			if test.wantAmount == nil {
				require.Nil(t, claim.Cost.ExactUSD)
				return
			}
			require.NotNil(t, claim.Cost.ExactUSD)
			require.Zero(t, *claim.Cost.ExactUSD)
		})
	}
}

func TestSourceOwnershipClaimCostSourceWireMatchesPinnedReader(t *testing.T) {
	tests := []struct {
		internal string
		wire     string
	}{
		{internal: "Unknown", wire: "unknown"},
		{internal: "ProviderReported", wire: "providerReported"},
		{internal: "Estimated", wire: "estimated"},
	}
	for _, test := range tests {
		t.Run(test.wire, func(t *testing.T) {
			claim := sourceOwnershipClaim{CostSource: test.internal, Undated: true, MessageCount: 1}
			encoded, err := json.Marshal(claim)
			require.NoError(t, err)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(encoded, &wire))
			require.Equal(t, test.wire, wire["costSource"])

			var decoded sourceOwnershipClaim
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			require.Equal(t, test.internal, decoded.CostSource)
			require.NoError(t, validateSourceOwnershipClaim(decoded))
		})
	}
	var unsupported sourceOwnershipClaim
	require.Error(t, json.Unmarshal([]byte(`{"costSource":"futureSource","undated":true,"messageCount":1}`), &unsupported))
	_, err := sourceOwnershipCostSourceToWire("futureSource")
	require.Error(t, err)
}

func TestCommittedOwnershipReceiptRecoveryRequiresExactCommit(t *testing.T) {
	published := int64(9)
	generation := pluginsdk.UsageOwnershipGenerationV1{
		GenerationID: "generation-1", BaseScopeGeneration: 8,
	}
	digest := bytesOf(0x24)
	valid := pluginsdk.UsageOwnershipReceiptResultV1{
		Status: pluginsdk.UsageOwnershipStatusFoundV1,
		Receipt: &pluginsdk.UsageOwnershipGenerationReceiptV1{
			GenerationID: "generation-1", ReceiptID: "receipt-1",
			State:               pluginsdk.UsageOwnershipReceiptStateCommittedV1,
			BaseScopeGeneration: 8, PublishedScopeGeneration: &published,
			ManifestDigest: append([]byte(nil), digest...),
		},
	}
	require.True(t, committedOwnershipReceiptMatches(valid, nil, generation, digest))
	require.True(t, committedOwnershipSealMatches(pluginsdk.UsageOwnershipSealResultV1{
		Status: pluginsdk.UsageOwnershipStatusCommittedV1, Receipt: valid.Receipt,
	}, generation, digest))
	require.False(t, committedOwnershipSealMatches(pluginsdk.UsageOwnershipSealResultV1{
		Status: pluginsdk.UsageOwnershipStatusSealedV1, Receipt: valid.Receipt,
	}, generation, digest), "the seal status must report a committed generation")
	sealed := valid
	sealedReceipt := *valid.Receipt
	sealedReceipt.State = pluginsdk.UsageOwnershipReceiptStateSealedV1
	sealedReceipt.PublishedScopeGeneration = nil
	sealed.Receipt = &sealedReceipt
	require.True(t, sealedOwnershipReceiptMatches(sealed, nil, generation, digest))
	require.False(t, committedOwnershipReceiptMatches(sealed, nil, generation, digest))

	tests := []struct {
		name   string
		result pluginsdk.UsageOwnershipReceiptResultV1
		err    error
	}{
		{name: "lookup error", result: valid, err: context.Canceled},
		{name: "not found", result: pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusNotFoundV1}},
		{name: "missing receipt", result: pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusFoundV1}},
		{name: "wrong generation", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.GenerationID = "other"
			result.Receipt = &copy
			return result
		}()},
		{name: "empty receipt id", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.ReceiptID = ""
			result.Receipt = &copy
			return result
		}()},
		{name: "not committed", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.State = pluginsdk.UsageOwnershipReceiptStateSealedV1
			result.Receipt = &copy
			return result
		}()},
		{name: "wrong base generation", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.BaseScopeGeneration++
			result.Receipt = &copy
			return result
		}()},
		{name: "missing published generation", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.PublishedScopeGeneration = nil
			result.Receipt = &copy
			return result
		}()},
		{name: "wrong manifest", result: func() pluginsdk.UsageOwnershipReceiptResultV1 {
			result := valid
			copy := *valid.Receipt
			copy.ManifestDigest = bytesOf(0x25)
			result.Receipt = &copy
			return result
		}()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.False(t, committedOwnershipReceiptMatches(test.result, test.err, generation, digest))
		})
	}
}

type sealedOwnershipGenerationAPI struct {
	*ownershipGenerationAPI
	receipt *pluginsdk.UsageOwnershipGenerationReceiptV1
}

func (a *sealedOwnershipGenerationAPI) SealGeneration(ctx context.Context, request pluginsdk.UsageOwnershipSealRequestV1) (pluginsdk.UsageOwnershipSealResultV1, error) {
	result, err := a.ownershipGenerationAPI.SealGeneration(ctx, request)
	if err != nil {
		return result, err
	}
	receipt := *result.Receipt
	receipt.State = pluginsdk.UsageOwnershipReceiptStateSealedV1
	receipt.PublishedScopeGeneration = nil
	a.receipt = &receipt
	return pluginsdk.UsageOwnershipSealResultV1{
		Status: pluginsdk.UsageOwnershipStatusSealedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		Receipt: &receipt,
	}, nil
}

func (a *sealedOwnershipGenerationAPI) GetGenerationReceipt(context.Context, string) (pluginsdk.UsageOwnershipReceiptResultV1, error) {
	if a.receipt == nil {
		return pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusNotFoundV1}, nil
	}
	receipt := *a.receipt
	return pluginsdk.UsageOwnershipReceiptResultV1{
		Status: pluginsdk.UsageOwnershipStatusFoundV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		Receipt: &receipt,
	}, nil
}

func TestOwnershipGenerationDoesNotAcknowledgeUncommittedSeal(t *testing.T) {
	namespace := bytesOf(0x35)
	transcript := "00000000-0000-7000-8000-000000000035"
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-sealed", TaskID: "task-sealed",
		SessionID: optionalString("session-sealed"), ExternalSessionID: optionalString(transcript),
	}
	targets, err := sourceOwnershipTargetsFromSnapshot([]pluginsdk.UsageCollectionTargetV1{target}, nil, admittedOwnershipBindings(&target), usageCoverage{}, false)
	require.NoError(t, err)
	api := &sealedOwnershipGenerationAPI{ownershipGenerationAPI: &ownershipGenerationAPI{key: namespace}}
	fullReads := 0
	_, err = stageSourceOwnershipGenerationWithResult(
		context.Background(), api, "workspace-sealed",
		usageOwnershipTargetSnapshot{SnapshotID: "snapshot-sealed", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}},
		targets, "", ownershipClaimReaderRunner(t, &fullReads), []byte("reader"),
	)
	require.Error(t, err, "a sealed receipt does not prove that the Host published the generation")
	require.NotNil(t, api.receipt)
	require.Equal(t, pluginsdk.UsageOwnershipReceiptStateSealedV1, api.receipt.State)
	require.Nil(t, api.receipt.PublishedScopeGeneration)
	require.Zero(t, api.aborts, "an uncommitted generation may be pending publication and must not be aborted")
}

func TestSourceOwnershipTotalOverflowIsUnknown(t *testing.T) {
	tokens, err := sourceOwnershipTokenAmounts(sourceOwnershipTokens{Input: math.MaxInt64, Output: 1})
	require.NoError(t, err)
	require.Nil(t, tokens.TotalTokens)
	zero, err := sourceOwnershipTokenAmounts(sourceOwnershipTokens{})
	require.NoError(t, err)
	require.NotNil(t, zero.TotalTokens)
	require.Zero(t, *zero.TotalTokens)
}

func TestMergeOwnershipDayRangesSortsAndCoalescesInclusiveIntervals(t *testing.T) {
	ranges, err := mergeOwnershipDayRanges(nil, []pluginsdk.UsageOwnershipDayRangeV1{
		{StartDay: "2026-10-30", EndDay: "2026-10-31", SourceTimezone: "Europe/Lisbon"},
		{StartDay: "2026-10-28", EndDay: "2026-10-29", SourceTimezone: "Europe/Lisbon"},
		{StartDay: "2026-10-01", EndDay: "2026-10-01", SourceTimezone: "UTC"},
	})
	require.NoError(t, err)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{
		{StartDay: "2026-10-28", EndDay: "2026-10-31", SourceTimezone: "Europe/Lisbon"},
		{StartDay: "2026-10-01", EndDay: "2026-10-01", SourceTimezone: "UTC"},
	}, ranges)
}

func TestMergeOwnershipDayRangesRejectsUnknownTimezone(t *testing.T) {
	_, err := mergeOwnershipDayRanges(nil, []pluginsdk.UsageOwnershipDayRangeV1{{
		StartDay: "2026-10-29", EndDay: "2026-10-29",
	}})
	require.Error(t, err)
}

type ownershipGenerationHistory struct {
	targets []pluginsdk.UsageCollectionTargetV1
	calls   []pluginsdk.UsageCollectionTargetQueryV1
}

func (r *ownershipGenerationHistory) ListTargets(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	r.calls = append(r.calls, query)
	if query.CurrentTarget != nil {
		page := pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true}
		for _, target := range r.targets {
			point := query.CurrentTarget
			if point.TaskID != "" && point.TaskID != target.TaskID ||
				point.SessionID != "" && (target.SessionID == nil || point.SessionID != *target.SessionID) ||
				point.SubjectBinding != "" && point.SubjectBinding != target.SubjectBinding ||
				point.ExternalSessionID != "" && (target.ExternalSessionID == nil || point.ExternalSessionID != *target.ExternalSessionID) {
				continue
			}
			page.Targets = append(page.Targets, target)
		}
		return page, nil
	}
	start := 0
	if query.Cursor == "page-two" {
		start = 2
	}
	limit := 2
	if query.Limit > 0 && int(query.Limit) < limit {
		limit = int(query.Limit)
	}
	end := start + limit
	if end > len(r.targets) {
		end = len(r.targets)
	}
	page := pluginsdk.UsageCollectionTargetPageV1{
		SnapshotID: "full-snapshot", SnapshotUpperBound: 17,
		Targets: append([]pluginsdk.UsageCollectionTargetV1(nil), r.targets[start:end]...),
		HasMore: end < len(r.targets),
	}
	if page.HasMore {
		page.NextCursor = "page-two"
	}
	return page, nil
}

func (r *ownershipGenerationHistory) Report(_ context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	return acceptedBatch(batch), nil
}

type ownershipGenerationAPI struct {
	history              *ownershipGenerationHistory
	requireSnapshotPages bool
	legacyRequired       bool
	begin                pluginsdk.UsageOwnershipGenerationBeginRequestV1
	pages                []pluginsdk.UsageOwnershipManifestPageV1
	chunks               []pluginsdk.UsageOwnershipClaimChunkV1
	sealed               pluginsdk.UsageOwnershipSealRequestV1
	aborts               int
	key                  []byte
	sealStatus           string
}

func (a *ownershipGenerationAPI) BeginGeneration(_ context.Context, request pluginsdk.UsageOwnershipGenerationBeginRequestV1) (pluginsdk.UsageOwnershipGenerationV1, error) {
	a.begin = request
	a.pages = nil
	a.chunks = nil
	a.sealed = pluginsdk.UsageOwnershipSealRequestV1{}
	if a.requireSnapshotPages && a.history != nil && len(a.history.calls) < 2 {
		return pluginsdk.UsageOwnershipGenerationV1{}, context.Canceled
	}
	return pluginsdk.UsageOwnershipGenerationV1{
		Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		GenerationID: "fixture-generation", NamespaceKey: append([]byte(nil), a.key...), BaseScopeGeneration: 1,
		LegacyReconstructionRequired: a.legacyRequired,
		Limits: pluginsdk.UsageOwnershipGenerationLimitsV1{
			MaxClaimsPerChunk: pluginsdk.UsageOwnershipMaxClaimsPerChunkV1, MaxChunkBytes: pluginsdk.UsageOwnershipMaxChunkBytesV1,
			MaxManifestPageBytes: pluginsdk.UsageOwnershipMaxManifestPageBytesV1, MaxSourcesPerPage: pluginsdk.UsageOwnershipMaxSourcesPerPageV1,
			MaxManifestPages: pluginsdk.UsageOwnershipMaxManifestPagesV1, MaxSources: pluginsdk.UsageOwnershipMaxSourcesV1,
			MaxChunks: pluginsdk.UsageOwnershipMaxChunksV1, MaxGenerationBytes: pluginsdk.UsageOwnershipMaxGenerationBytesV1,
		},
	}, nil
}

func TestLegacyReconstructionReplacesOnlyPreviouslyProvenBindingsAndCoverage(t *testing.T) {
	namespace := bytesOf(0x43)
	makeTarget := func(session, binding, transcript string, prior bool) pluginsdk.UsageCollectionTargetV1 {
		target := pluginsdk.UsageCollectionTargetV1{
			SourceScopeStatus: "eligible", SubjectBinding: binding, TaskID: "task-" + session,
			SessionID: optionalString(session), ExternalSessionID: optionalString(transcript),
		}
		if prior {
			handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, transcript)
			require.NoError(t, err)
			target.OwnershipSourceHandle = handle
			target.PriorOwnershipSource = &pluginsdk.UsageOwnershipPriorSourceV1{
				SourceOrderRank: 1, SourceFingerprint: "prior-fingerprint",
				ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 4,
			}
		}
		return target
	}
	proven := makeTarget("session-proven", "binding-proven", "00000000-0000-7000-8000-000000000043", true)
	hiddenPrior := makeTarget("session-hidden", "binding-hidden", "00000000-0000-7000-8000-000000000044", true)
	unproven := makeTarget("session-new", "binding-new", "00000000-0000-7000-8000-000000000045", false)
	snapshot := usageOwnershipTargetSnapshot{
		SnapshotID: "snapshot-legacy", SnapshotUpperBound: 3,
		Targets: []pluginsdk.UsageCollectionTargetV1{proven, hiddenPrior, unproven},
	}
	coverage := map[string][]pluginsdk.UsageOwnershipDayRangeV1{
		reconciliationBindingHash(proven):      {{StartDay: "2026-03-01", EndDay: "2026-03-10", SourceTimezone: "Europe/Lisbon"}},
		reconciliationBindingHash(hiddenPrior): {{StartDay: "2026-02-01", EndDay: "2026-02-05", SourceTimezone: "UTC"}},
		reconciliationBindingHash(unproven):    {{StartDay: "2026-01-01", EndDay: "2026-01-31", SourceTimezone: "UTC"}},
	}
	targets, err := sourceOwnershipTargetsFromSnapshot(
		snapshot.Targets, coverage,
		map[string]struct{}{"binding-proven": {}, "binding-hidden": {}, "binding-new": {}},
		usageCoverage{}, true,
	)
	require.NoError(t, err)
	api := &ownershipGenerationAPI{key: namespace, legacyRequired: true}
	var payloadReads int
	proofRange := pluginsdk.UsageOwnershipDayRangeV1{StartDay: "2026-03-02", EndDay: "2026-03-04", SourceTimezone: "Europe/Lisbon"}
	stream, err := stageSourceOwnershipGenerationWithOptions(
		context.Background(), api, "workspace-legacy", snapshot, targets, "",
		ownershipClaimReaderRunner(t, &payloadReads), []byte("reader"),
		&sourceOwnershipReconstruction{Requested: true, ProvenBindings: map[string]sourceOwnershipLegacyProof{
			reconciliationBindingHash(proven): {
				ExternalSessionIDHash: usageSourceIdentityHash(*proven.ExternalSessionID),
				DailyCoverage:         []pluginsdk.UsageOwnershipDayRangeV1{proofRange},
			},
		}},
	)
	require.NoError(t, err)
	require.True(t, api.begin.ReconstructLegacyObservations)
	require.True(t, stream.LegacyReconstructionRequired)
	require.Equal(t, 1, payloadReads, "only the previously proven readable source may be opened")
	require.Len(t, api.pages, 1)
	manifestByBinding := make(map[string]pluginsdk.UsageOwnershipSourceManifestV1)
	for _, source := range api.pages[0].Sources {
		manifestByBinding[source.SubjectBinding] = source
	}
	require.Len(t, manifestByBinding, 2, "preserve prior membership, omit unproven new membership")
	require.Equal(t, pluginsdk.UsageOwnershipSourceReplaceV1, manifestByBinding["binding-proven"].Operation)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{proofRange}, manifestByBinding["binding-proven"].DailyCoverage)
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, manifestByBinding["binding-hidden"].Operation)
	require.Empty(t, manifestByBinding["binding-hidden"].DailyCoverage, "unverified prior coverage is inherited")
	require.NotContains(t, manifestByBinding, "binding-new")
}

func TestLegacyImportWithoutPreviouslyProvenCoverageStaysIncomplete(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	t.Setenv("TZ", "UTC")
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-unproven", TaskID: "task-unproven",
		SessionID: optionalString("session-unproven"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000046"),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: bytesOf(0x46), legacyRequired: true, sealStatus: pluginsdk.UsageOwnershipStatusIncompleteV1}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
		reader:             history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	t.Cleanup(p.Close)
	fullReads := 0
	p.run = ownershipClaimReaderRunner(t, &fullReads)
	index := newImportIndex()
	require.True(t, index.add(target, "2026-03-10"))
	state := historicalImportState{
		WorkspaceID: "workspace-legacy", SchemaVersion: importSchemaVersion, Status: importStatusRunning,
		Phase: importPhaseDaily, SnapshotID: "full-snapshot", SnapshotUpperBound: 17,
		ReconstructLegacyObservations: true,
	}

	step := p.runImportOwnershipGeneration(context.Background(), "workspace-legacy", &state, index)

	require.True(t, step.done)
	require.NoError(t, step.err)
	require.Equal(t, importStatusIncomplete, step.status)
	require.True(t, api.begin.ReconstructLegacyObservations)
	require.True(t, state.LegacyReconstructionRequired)
	require.Equal(t, 1, state.SessionsUnverified)
	require.False(t, state.LifetimeAccepted)
	require.Empty(t, state.TargetCoverage, "unproven state must not create new coverage")
	require.Zero(t, fullReads, "unproven transcript payloads remain closed")
	require.Empty(t, api.pages, "the incomplete generation must not stage speculative membership")
	require.Empty(t, api.chunks)
	require.NotEmpty(t, api.sealed.GenerationID)
	require.Equal(t, pluginsdk.UsageOwnershipStatusIncompleteV1, api.sealStatus)
}

func TestLegacyImportRebuildDoesNotExpandPreviouslyAcceptedRanges(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	t.Setenv("TZ", "UTC")
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-proven-import", TaskID: "task-proven-import",
		SessionID: optionalString("session-proven-import"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000047"),
		SessionStartedAt: optionalString("2026-03-01T00:00:00Z"), SessionEndedAt: optionalString("2026-03-10T00:00:00Z"),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: bytesOf(0x47), legacyRequired: true}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
		reader:             history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.now = func() time.Time { return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC) }
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	t.Cleanup(p.Close)
	fullReads := 0
	p.run = ownershipClaimReaderRunner(t, &fullReads)
	index := newImportIndex()
	require.True(t, index.add(target, "2026-03-10"))
	accepted := []historicalImportInterval{{Start: "2026-03-02", End: "2026-03-03"}}
	state := historicalImportState{
		WorkspaceID: "workspace-legacy-ranges", SchemaVersion: importSchemaVersion, Status: importStatusRunning,
		Phase: importPhaseDaily, SnapshotID: "full-snapshot", SnapshotUpperBound: 17,
		SourceTimezone: "UTC", ReconstructLegacyObservations: true,
		TargetCoverage: []importTargetCoverage{{
			BindingHash:           reconciliationBindingHash(target),
			ExternalSessionIDHash: usageSourceIdentityHash(*target.ExternalSessionID),
			LifetimeAccepted:      true, AcceptedRanges: append([]historicalImportInterval(nil), accepted...),
		}},
	}

	step := p.runImportOwnershipGeneration(context.Background(), "workspace-legacy-ranges", &state, index)

	require.True(t, step.done)
	require.NoError(t, step.err)
	require.Equal(t, importStatusCompleted, state.Status)
	require.True(t, api.begin.ReconstructLegacyObservations)
	require.Len(t, api.pages, 1)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-03-02", EndDay: "2026-03-03", SourceTimezone: "UTC"}}, api.pages[0].Sources[0].DailyCoverage)
	require.Equal(t, accepted, state.TargetCoverage[0].AcceptedRanges, "newly scanned dates do not become proven during legacy reconstruction")
	require.Equal(t, accepted, state.Intervals)
	require.False(t, state.LegacyReconstructionRequired)
	require.Equal(t, 1, fullReads)
}

func TestLegacyReconstructionProofsUseOnlyPersistedAcceptedCoverage(t *testing.T) {
	ctx := context.Background()
	transcript := "00000000-0000-7000-8000-000000000048"
	target := pluginsdk.UsageCollectionTargetV1{
		SubjectBinding: "binding-proof-source", ExternalSessionID: optionalString(transcript),
	}
	lifetimeOnly := pluginsdk.UsageCollectionTargetV1{
		SubjectBinding: "binding-lifetime-only", ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000049"),
	}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
	}
	p := newPlugin()
	p.UnimplementedPlugin.SetHost(base)
	t.Cleanup(p.Close)
	imported := historicalImportState{
		WorkspaceID: "workspace-proof", SchemaVersion: importSchemaVersion, Status: importStatusCompleted,
		LifetimeAccepted: true, SourceTimezone: "UTC",
		TargetCoverage: []importTargetCoverage{{
			BindingHash:           reconciliationBindingHash(target),
			ExternalSessionIDHash: usageSourceIdentityHash(transcript), LifetimeAccepted: true,
			AcceptedRanges: []historicalImportInterval{{Start: "2026-03-01", End: "2026-03-02"}},
		}, {
			BindingHash:           reconciliationBindingHash(lifetimeOnly),
			ExternalSessionIDHash: usageSourceIdentityHash(*lifetimeOnly.ExternalSessionID), LifetimeAccepted: true,
		}},
	}
	require.NoError(t, p.saveHistoricalImportState(ctx, "workspace-proof", imported))
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "workspace-proof",
		Bindings: []reconciliationBindingState{{
			BindingHash: reconciliationBindingHash(target), ExternalSessionIDHash: usageSourceIdentityHash(transcript),
			SourceTimezone: "Europe/Lisbon", CollectedRanges: []historicalImportInterval{{Start: "2026-03-04", End: "2026-03-05"}},
		}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(ctx, checkpoint))

	proofs, err := p.sourceOwnershipLegacyProofs(ctx, "workspace-proof", imported)

	require.NoError(t, err)
	proof, found := proofs[reconciliationBindingHash(target)]
	require.True(t, found)
	require.Equal(t, usageSourceIdentityHash(transcript), proof.ExternalSessionIDHash)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{
		{StartDay: "2026-03-04", EndDay: "2026-03-05", SourceTimezone: "Europe/Lisbon"},
		{StartDay: "2026-03-01", EndDay: "2026-03-02", SourceTimezone: "UTC"},
	}, proof.DailyCoverage)
	require.NotContains(t, proofs, reconciliationBindingHash(lifetimeOnly),
		"lifetime acceptance without source-day ranges cannot authorize retiring legacy observations")
}

func TestUsageOwnershipLegacyStatusesAreActionable(t *testing.T) {
	require.ErrorIs(t,
		usageOwnershipStatusError(pluginsdk.UsageOwnershipStatusLegacyReconstructionRequiredV1, "unused fallback"),
		errUsageOwnershipLegacyReconstructionRequired,
	)
	require.ErrorIs(t,
		usageOwnershipStatusError(pluginsdk.UsageOwnershipStatusIncompleteV1, "unused fallback"),
		errUsageOwnershipIncomplete,
	)
}

func (a *ownershipGenerationAPI) StageManifestPage(_ context.Context, page pluginsdk.UsageOwnershipManifestPageV1) (pluginsdk.UsageOwnershipManifestPageResultV1, error) {
	if _, err := page.ComputeDigestV1(); err != nil {
		return pluginsdk.UsageOwnershipManifestPageResultV1{}, err
	}
	a.pages = append(a.pages, page)
	return pluginsdk.UsageOwnershipManifestPageResultV1{Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1, AcceptedPageIndex: page.PageIndex}, nil
}

func (a *ownershipGenerationAPI) StageClaimChunk(_ context.Context, chunk pluginsdk.UsageOwnershipClaimChunkV1) (pluginsdk.UsageOwnershipClaimChunkResultV1, error) {
	if _, err := chunk.ComputeDigestV1(); err != nil {
		return pluginsdk.UsageOwnershipClaimChunkResultV1{}, err
	}
	a.chunks = append(a.chunks, chunk)
	return pluginsdk.UsageOwnershipClaimChunkResultV1{
		Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		SourceHandle: append([]byte(nil), chunk.SourceHandle...), SubjectBinding: chunk.SubjectBinding, AcceptedChunkIndex: chunk.ChunkIndex,
	}, nil
}

func (a *ownershipGenerationAPI) SealGeneration(_ context.Context, request pluginsdk.UsageOwnershipSealRequestV1) (pluginsdk.UsageOwnershipSealResultV1, error) {
	a.sealed = request
	digest, err := pluginsdk.ComputeUsageOwnershipManifestDigestV1(a.pages)
	if err != nil {
		return pluginsdk.UsageOwnershipSealResultV1{}, err
	}
	if !bytesEqual(digest, request.ManifestDigest) || request.SourceCount != pluginsdk.CountUsageOwnershipSourceHandlesV1(a.pages) || request.ManifestPageCount != uint32(len(a.pages)) {
		return pluginsdk.UsageOwnershipSealResultV1{}, context.Canceled
	}
	if a.sealStatus != "" {
		return pluginsdk.UsageOwnershipSealResultV1{Status: a.sealStatus, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
	}
	published := int64(2)
	return pluginsdk.UsageOwnershipSealResultV1{
		Status: pluginsdk.UsageOwnershipStatusCommittedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		Receipt: &pluginsdk.UsageOwnershipGenerationReceiptV1{
			GenerationID: request.GenerationID, ReceiptID: "fixture-receipt", State: pluginsdk.UsageOwnershipReceiptStateCommittedV1,
			BaseScopeGeneration: 1, PublishedScopeGeneration: &published, ManifestDigest: append([]byte(nil), request.ManifestDigest...),
		},
	}, nil
}

func (a *ownershipGenerationAPI) GetGenerationReceipt(context.Context, string) (pluginsdk.UsageOwnershipReceiptResultV1, error) {
	return pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusNotFoundV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
}

func (a *ownershipGenerationAPI) AbortGeneration(context.Context, string) (pluginsdk.UsageOwnershipAbortResultV1, error) {
	a.aborts++
	return pluginsdk.UsageOwnershipAbortResultV1{Status: pluginsdk.UsageOwnershipStatusAbortedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
}

type blockingOwnershipAbortAPI struct {
	*ownershipGenerationAPI
	claimStaged  chan struct{}
	abortStarted chan struct{}
	releaseAbort chan struct{}
	hasDeadline  chan bool
}

func (a *blockingOwnershipAbortAPI) StageClaimChunk(ctx context.Context, chunk pluginsdk.UsageOwnershipClaimChunkV1) (pluginsdk.UsageOwnershipClaimChunkResultV1, error) {
	result, err := a.ownershipGenerationAPI.StageClaimChunk(ctx, chunk)
	if err != nil {
		return result, err
	}
	close(a.claimStaged)
	<-ctx.Done()
	return result, ctx.Err()
}

func (a *blockingOwnershipAbortAPI) AbortGeneration(ctx context.Context, _ string) (pluginsdk.UsageOwnershipAbortResultV1, error) {
	_, hasDeadline := ctx.Deadline()
	a.hasDeadline <- hasDeadline
	close(a.abortStarted)
	select {
	case <-a.releaseAbort:
		a.aborts++
		return pluginsdk.UsageOwnershipAbortResultV1{
			Status: pluginsdk.UsageOwnershipStatusAbortedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		}, nil
	case <-ctx.Done():
		return pluginsdk.UsageOwnershipAbortResultV1{}, ctx.Err()
	}
}

func TestOwnershipGenerationCancellationWaitsForAbort(t *testing.T) {
	namespace := bytesOf(0x71)
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-cancel", TaskID: "task-cancel",
		SessionID: optionalString("session-cancel"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000071"),
	}
	targets, err := sourceOwnershipTargetsFromSnapshot(
		[]pluginsdk.UsageCollectionTargetV1{target}, nil, admittedOwnershipBindings(&target), usageCoverage{}, false,
	)
	require.NoError(t, err)
	api := &blockingOwnershipAbortAPI{
		ownershipGenerationAPI: &ownershipGenerationAPI{key: namespace},
		claimStaged:            make(chan struct{}),
		abortStarted:           make(chan struct{}),
		releaseAbort:           make(chan struct{}),
		hasDeadline:            make(chan bool, 1),
	}
	defer func() {
		select {
		case <-api.releaseAbort:
		default:
			close(api.releaseAbort)
		}
	}()
	var fullReads int
	run := ownershipClaimReaderRunner(t, &fullReads)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- stageSourceOwnershipGeneration(
			ctx, api, "workspace-cancel",
			usageOwnershipTargetSnapshot{SnapshotID: "snapshot-cancel", SnapshotUpperBound: 1, Targets: []pluginsdk.UsageCollectionTargetV1{target}},
			targets, "", run, []byte("reader"),
		)
	}()
	select {
	case <-api.claimStaged:
	case <-time.After(time.Second):
		t.Fatal("the Host did not stage a claim chunk")
	}
	cancel()
	select {
	case <-api.abortStarted:
	case <-time.After(time.Second):
		t.Fatal("the canceled generation did not request Host abort")
	}
	require.True(t, <-api.hasDeadline, "Host cleanup must use a bounded context")
	require.Len(t, api.chunks, 1, "the generation had already staged a claim chunk")
	select {
	case err := <-result:
		t.Fatalf("generation returned before Host abort finished: %v", err)
	default:
	}
	close(api.releaseAbort)
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, api.aborts, "the worker returns only after Host confirms the abort")
	case <-time.After(time.Second):
		t.Fatal("generation did not return after Host abort finished")
	}
}

type ownershipGenerationHost struct {
	*retainedFixtureHost
	api pluginsdk.UsageOwnershipAPI
}

func (h *ownershipGenerationHost) UsageOwnership() pluginsdk.UsageOwnershipAPI { return h.api }
func (h *ownershipGenerationHost) Tasks() pluginsdk.TaskReader                 { return collectorTaskReader{} }

func TestOwnershipGenerationUsesCompletePagedRosterAndPreservesUnchangedAliases(t *testing.T) {
	namespace := bytesOf(0x42)
	unchangedID, changedID := "00000000-0000-7000-8000-000000000001", "00000000-0000-7000-8000-000000000002"
	unchangedHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, unchangedID)
	require.NoError(t, err)
	prior := &pluginsdk.UsageOwnershipPriorSourceV1{
		SourceOrderRank: 0, SourceFingerprint: "fingerprint-a", ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 4,
	}
	mainTarget := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-a", TaskID: "task-a", SessionID: optionalString("session-a"),
		ExternalSessionID: optionalString(unchangedID), OwnershipSourceHandle: unchangedHandle, PriorOwnershipSource: prior,
	}
	changedTarget := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-b", TaskID: "task-b", SessionID: optionalString("session-b"),
		ExternalSessionID: optionalString(changedID),
	}
	aliasTarget := mainTarget
	aliasTarget.TaskID, aliasTarget.SessionID = "task-alias", optionalString("session-alias")
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{mainTarget, changedTarget, aliasTarget}}
	api := &ownershipGenerationAPI{history: history, requireSnapshotPages: true, key: namespace}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
		reader:             history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	t.Cleanup(p.Close)

	payloadReads := make([]string, 0)
	changedFingerprint := "fingerprint-b"
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		require.Len(t, args, 1)
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		result := sourceOwnershipReaderResponse{ClaimStreamVersion: sourceOwnershipClaimVersion, Targets: make(map[string]sourceOwnershipReaderTargetResult)}
		if request.MetadataOnly {
			for _, target := range request.Targets {
				handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, target.TranscriptID)
				require.NoError(t, err)
				fingerprint, order := changedFingerprint, "b"
				if target.TranscriptID == unchangedID {
					fingerprint, order = "fingerprint-a", "a"
				}
				result.Targets[target.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: fingerprint, OwnershipSourceHandle: sourceOwnershipByteArray(handle),
					SourceOrderKey: &sourceOrderKey{PathOrderKey: order},
				}
			}
			return json.Marshal(result)
		}
		target := request.Targets[0]
		payloadReads = append(payloadReads, target.TranscriptID)
		handle, err := sourceOwnershipBytesFromArray(target.OwnershipSourceHandle)
		require.NoError(t, err)
		cost := 0.25
		claim := sourceOwnershipClaim{
			OwnershipSourceHandle: handle, SubjectBinding: target.SubjectBindings[0], SourceOrderRank: *target.SourceOrderRank,
			SourceOrdinal: 1, KeyPresent: true, KeyDigest: bytesOf(0x11), Model: "grouped", ModelID: "raw", ProviderID: "provider",
			Tokens: sourceOwnershipTokens{Input: 7}, Undated: true, MessageCount: 1, CostContribution: &cost,
			CostSource: "Estimated", PriceCoverageComplete: true,
		}
		line, err := json.Marshal(claim)
		require.NoError(t, err)
		line = append(line, '\n')
		require.NoError(t, os.WriteFile(request.ClaimOutputPath, line, 0o600))
		result.ClaimCount, result.ClaimBytes = 1, uint64(len(line))
		result.Targets[target.Key] = sourceOwnershipReaderTargetResult{
			Status: sourceTargetReady, Fingerprint: changedFingerprint, OwnershipSourceHandle: sourceOwnershipByteArray(handle),
		}
		return json.Marshal(result)
	}
	err = p.persistOwnershipUsageWithReader(context.Background(), "workspace-a", &mainTarget,
		usageCoverage{Date: "2026-10-29", Timezone: "Europe/Lisbon"}, false,
		reportPriorityImport, time.Minute, []byte("reader"), run)
	require.NoError(t, err)
	require.Len(t, history.calls, 2, "the ownership generation walks the complete paged snapshot")
	require.Equal(t, "full-snapshot", api.begin.TargetSnapshotID)
	require.EqualValues(t, 17, api.begin.TargetSnapshotUpperBound)
	require.Equal(t, "page-two", history.calls[1].Cursor)
	require.Empty(t, payloadReads, "the active target is unchanged and the unselected target stays unopened")
	require.Len(t, api.pages, 1)
	require.Len(t, api.pages[0].Sources, 1, "aliases share one prior source manifest")
	require.Empty(t, api.chunks, "the unselected source contributes no new claims")
	require.Len(t, api.pages[0].Sources[0].DailyCoverage, 1)
	require.Equal(t, "2026-10-29", api.pages[0].Sources[0].DailyCoverage[0].StartDay)
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, api.pages[0].Sources[0].Operation)
	require.Equal(t, uint64(0), api.pages[0].Sources[0].SourceOrderRank)
	require.Equal(t, uint64(1), api.sealed.SourceCount)
	require.Zero(t, api.aborts)

	readsAfterFirstGeneration := len(payloadReads)
	err = p.persistOwnershipUsageWithReader(context.Background(), "workspace-a", &mainTarget,
		usageCoverage{}, false, reportPriorityImport, time.Minute, []byte("reader"), run)
	require.NoError(t, err)
	require.Len(t, payloadReads, readsAfterFirstGeneration, "routine checks do not reopen unchanged source payloads")
	require.Len(t, api.pages[0].Sources, 1)
	for _, source := range api.pages[0].Sources {
		require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, source.Operation)
		require.Zero(t, source.ExpectedClaimCount)
	}

	changedFingerprint = "fingerprint-b2"
	err = p.persistOwnershipUsageWithReader(context.Background(), "workspace-a", &mainTarget,
		usageCoverage{}, false, reportPriorityImport, time.Minute, []byte("reader"), run)
	require.NoError(t, err)
	require.Equal(t, readsAfterFirstGeneration, len(payloadReads), "an unrelated changed source remains outside the admitted set")
}

func TestOwnershipGenerationPreservesHiddenSourceRankAndCoverage(t *testing.T) {
	namespace := bytesOf(0x53)
	visibleID, hiddenHandle := "00000000-0000-7000-8000-000000000010", bytesOf(0x55)
	visibleHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, visibleID)
	require.NoError(t, err)
	visiblePrior := &pluginsdk.UsageOwnershipPriorSourceV1{SourceOrderRank: 0, SourceFingerprint: "visible-fingerprint", ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 2}
	hiddenPrior := &pluginsdk.UsageOwnershipPriorSourceV1{SourceOrderRank: 1, SourceFingerprint: "hidden-fingerprint", ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 3}
	visible := pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "eligible", SubjectBinding: "visible-binding", TaskID: "task-visible", SessionID: optionalString("visible"), ExternalSessionID: optionalString(visibleID), OwnershipSourceHandle: visibleHandle, PriorOwnershipSource: visiblePrior}
	hidden := pluginsdk.UsageCollectionTargetV1{SourceScopeStatus: "unknown", SubjectBinding: "hidden-binding", OwnershipSourceHandle: hiddenHandle, PriorOwnershipSource: hiddenPrior}
	inputs, err := sourceOwnershipTargetsFromSnapshot([]pluginsdk.UsageCollectionTargetV1{visible, hidden}, nil, admittedOwnershipBindings(&visible), usageCoverage{Date: "2026-10-30", Timezone: "UTC"}, false)
	require.NoError(t, err)
	payloadReads := 0
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		if !request.MetadataOnly {
			payloadReads++
			return nil, context.Canceled
		}
		target := request.Targets[0]
		return json.Marshal(sourceOwnershipReaderResponse{ClaimStreamVersion: sourceOwnershipClaimVersion, Targets: map[string]sourceOwnershipReaderTargetResult{
			target.Key: {Status: sourceTargetReady, Fingerprint: visiblePrior.SourceFingerprint, OwnershipSourceHandle: sourceOwnershipByteArray(visibleHandle), SourceOrderKey: &sourceOrderKey{PathOrderKey: "visible"}},
		}})
	}
	api := &ownershipGenerationAPI{key: namespace}
	apiResult := stageSourceOwnershipGeneration(context.Background(), api, "workspace-a", usageOwnershipTargetSnapshot{SnapshotID: "snapshot-hidden"}, inputs, "", run, []byte("reader"))
	require.NoError(t, apiResult)
	require.Zero(t, payloadReads)
	require.Len(t, api.pages, 1)
	require.Equal(t, []uint64{0, 1}, []uint64{api.pages[0].Sources[0].SourceOrderRank, api.pages[0].Sources[1].SourceOrderRank})
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, api.pages[0].Sources[0].Operation)
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, api.pages[0].Sources[1].Operation)
	require.Len(t, api.pages[0].Sources[0].DailyCoverage, 1)
	require.Empty(t, api.pages[0].Sources[1].DailyCoverage, "hidden preserve inherits prior coverage")
}

func TestOwnershipTargetsSkipNeverCoveredSourcesWithoutTranscriptIdentity(t *testing.T) {
	missing := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "never-covered", TaskID: "task-a",
		SessionID: optionalString("session-a"),
	}
	hiddenPrior := &pluginsdk.UsageOwnershipPriorSourceV1{
		SourceOrderRank: 3, SourceFingerprint: "prior-fingerprint",
		ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 2,
	}
	hidden := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "unknown", SubjectBinding: "previously-covered", OwnershipSourceHandle: bytesOf(0x56),
		PriorOwnershipSource: hiddenPrior,
	}
	targets, err := sourceOwnershipTargetsFromSnapshot([]pluginsdk.UsageCollectionTargetV1{missing, hidden}, nil, nil, usageCoverage{}, false)
	require.NoError(t, err)
	require.Len(t, targets, 1, "never-covered targets without a transcript identity cannot enter the source roster")
	require.Equal(t, hidden.SubjectBinding, targets[0].SubjectBinding)
	require.Empty(t, targets[0].TranscriptID)
	require.Equal(t, hiddenPrior.SourceOrderRank, targets[0].PriorOwnershipSource.SourceOrderRank)
}

func TestOwnershipTargetsAdmitRequestedAndPreserveCoveredRosterOnly(t *testing.T) {
	requested := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "active-binding", TaskID: "task-active",
		SessionID: optionalString("session-active"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000101"),
	}
	closed := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "closed-binding", TaskID: "task-closed",
		SessionID: optionalString("session-closed"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000102"),
	}
	prior := pluginsdk.UsageOwnershipPriorSourceV1{
		SourceOrderRank: 0, SourceFingerprint: "covered-fingerprint",
		ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 7,
	}
	covered := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "covered-binding", TaskID: "task-covered",
		SessionID: optionalString("session-covered"), ExternalSessionID: optionalString("00000000-0000-7000-8000-000000000103"),
		OwnershipSourceHandle: bytesOf(0x71), PriorOwnershipSource: &prior,
	}
	targets, err := sourceOwnershipTargetsFromSnapshot(
		[]pluginsdk.UsageCollectionTargetV1{closed, covered, requested}, nil, admittedOwnershipBindings(&requested), usageCoverage{}, false,
	)
	require.NoError(t, err)
	require.Len(t, targets, 2, "an active write admits its requested binding and retains the complete prior roster")
	bindings := []string{targets[0].SubjectBinding, targets[1].SubjectBinding}
	require.Contains(t, bindings, requested.SubjectBinding)
	require.Contains(t, bindings, covered.SubjectBinding)
	require.NotContains(t, bindings, closed.SubjectBinding, "an unrelated eligible transcript is never admitted implicitly")
}

func TestOwnershipWriteReadsActiveTargetAcrossPagesAndPreservesClosedPriorSources(t *testing.T) {
	namespace := bytesOf(0x74)
	closedID := "00000000-0000-7000-8000-000000000111"
	priorID := "00000000-0000-7000-8000-000000000112"
	activeID := "00000000-0000-7000-8000-000000000113"
	priorHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, priorID)
	require.NoError(t, err)
	activeHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, activeID)
	require.NoError(t, err)
	priorSource := &pluginsdk.UsageOwnershipPriorSourceV1{
		SourceOrderRank: 0, SourceFingerprint: "prior-fingerprint",
		ReaderSemanticsVersion: sourceOwnershipReaderSemantics, SourceRevision: 3,
	}
	closed := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "closed-binding", TaskID: "task-closed",
		SessionID: optionalString("session-closed"), ExternalSessionID: optionalString(closedID),
	}
	prior := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "prior-binding", TaskID: "task-prior",
		SessionID: optionalString("session-prior"), ExternalSessionID: optionalString(priorID),
		OwnershipSourceHandle: priorHandle, PriorOwnershipSource: priorSource,
	}
	active := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "active-binding", TaskID: "task-active",
		SessionID: optionalString("session-active"), ExternalSessionID: optionalString(activeID), OwnershipSourceHandle: activeHandle,
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{closed, prior, active}}
	api := &ownershipGenerationAPI{history: history, requireSnapshotPages: true, key: namespace}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{},
		},
		reader: history,
	}
	p := newPlugin()
	p.UnimplementedPlugin.SetHost(&ownershipGenerationHost{retainedFixtureHost: base, api: api})
	p.usageStateReady = true
	t.Cleanup(p.Close)

	var metadataIDs []string
	var payloadIDs []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		require.Len(t, args, 1)
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		result := sourceOwnershipReaderResponse{ClaimStreamVersion: sourceOwnershipClaimVersion, Targets: make(map[string]sourceOwnershipReaderTargetResult)}
		for _, source := range request.Targets {
			handle, err := sourceOwnershipBytesFromArray(source.OwnershipSourceHandle)
			require.NoError(t, err)
			if request.MetadataOnly {
				metadataIDs = append(metadataIDs, source.TranscriptID)
				fingerprint, order := "active-fingerprint", "b"
				if source.TranscriptID == priorID {
					fingerprint, order = priorSource.SourceFingerprint, "a"
				}
				result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: fingerprint,
					OwnershipSourceHandle: sourceOwnershipByteArray(handle),
					SourceOrderKey:        &sourceOrderKey{PathOrderKey: order},
				}
				continue
			}
			payloadIDs = append(payloadIDs, source.TranscriptID)
			require.Equal(t, []string{"active-binding"}, source.SubjectBindings)
			cost := 0.125
			claim := sourceOwnershipClaim{
				OwnershipSourceHandle: handle, SubjectBinding: source.SubjectBindings[0], SourceOrderRank: *source.SourceOrderRank,
				SourceOrdinal: 1, KeyPresent: true, KeyDigest: bytesOf(0x75), Model: "fixture-model", ModelID: "raw-fixture",
				ProviderID: "provider", Tokens: sourceOwnershipTokens{Input: 9}, Undated: true, MessageCount: 1,
				CostContribution: &cost, CostSource: "Estimated", PriceCoverageComplete: true,
			}
			line, err := json.Marshal(claim)
			require.NoError(t, err)
			line = append(line, '\n')
			require.NoError(t, os.WriteFile(request.ClaimOutputPath, line, 0o600))
			result.ClaimCount, result.ClaimBytes = 1, uint64(len(line))
			result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
				Status: sourceTargetReady, Fingerprint: "active-fingerprint", OwnershipSourceHandle: sourceOwnershipByteArray(handle),
			}
		}
		return json.Marshal(result)
	}

	err = p.persistOwnershipUsageWithReader(context.Background(), "workspace-a", &active,
		usageCoverage{Date: "2026-10-29", Timezone: "Europe/Lisbon"}, false,
		reportPriorityInteractive, time.Minute, []byte("reader"), run)
	require.NoError(t, err)
	require.Len(t, history.calls, 2, "the active target can be admitted from a later Host page")
	require.ElementsMatch(t, []string{priorID, activeID}, metadataIDs, "never-covered closed targets are omitted from reader inventory")
	require.Equal(t, []string{activeID}, payloadIDs, "only the explicitly admitted changed target payload is opened")
	require.Len(t, api.pages, 1)
	require.Len(t, api.pages[0].Sources, 2, "the committed roster contains the prior source and the active addition")
	require.Empty(t, api.pages[0].Sources[0].DailyCoverage, "unselected prior coverage is inherited")
	require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, api.pages[0].Sources[0].Operation)
	require.Equal(t, pluginsdk.UsageOwnershipSourceReplaceV1, api.pages[0].Sources[1].Operation)
	require.Len(t, api.chunks, 1)
	require.Equal(t, "active-binding", api.chunks[0].SubjectBinding)
	require.Len(t, api.chunks[0].Claims, 1, "the closed target produces no credit")
}

func TestOwnershipGenerationSkipsUnreadableNeverCoveredSourceAndPublishesReadableSource(t *testing.T) {
	namespace := bytesOf(0x76)
	badID, goodID := "00000000-0000-7000-8000-000000000121", "00000000-0000-7000-8000-000000000122"
	badHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, badID)
	require.NoError(t, err)
	bad := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "unreadable-binding", TaskID: "task-unreadable",
		SessionID: optionalString("session-unreadable"), ExternalSessionID: optionalString(badID), OwnershipSourceHandle: badHandle,
	}
	goodHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, goodID)
	require.NoError(t, err)
	good := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "readable-binding", TaskID: "task-readable",
		SessionID: optionalString("session-readable"), ExternalSessionID: optionalString(goodID), OwnershipSourceHandle: goodHandle,
	}
	snapshot := usageOwnershipTargetSnapshot{SnapshotID: "partial-admission", SnapshotUpperBound: 2, Targets: []pluginsdk.UsageCollectionTargetV1{bad, good}}
	api := &ownershipGenerationAPI{key: namespace}
	var claimReads []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		require.Len(t, args, 1)
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		result := sourceOwnershipReaderResponse{ClaimStreamVersion: sourceOwnershipClaimVersion, Targets: make(map[string]sourceOwnershipReaderTargetResult)}
		for _, source := range request.Targets {
			if request.MetadataOnly {
				if source.TranscriptID == badID {
					result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
						Status: sourceTargetReady, Fingerprint: "malformed-fingerprint",
						SourceOrderKey:        &sourceOrderKey{PathOrderKey: "a-malformed.jsonl"},
						OwnershipSourceHandle: sourceOwnershipByteArray(badHandle),
					}
					continue
				}
				result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: "readable-fingerprint",
					OwnershipSourceHandle: sourceOwnershipByteArray(goodHandle),
					SourceOrderKey:        &sourceOrderKey{PathOrderKey: "b-readable.jsonl"},
				}
				continue
			}
			claimReads = append(claimReads, source.TranscriptID)
			if source.TranscriptID == badID {
				result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReadFailed, OwnershipSourceHandle: sourceOwnershipByteArray(badHandle),
				}
				continue
			}
			require.Equal(t, []string{"readable-binding"}, source.SubjectBindings)
			cost := 0.125
			claim := sourceOwnershipClaim{
				OwnershipSourceHandle: goodHandle, SubjectBinding: "readable-binding", SourceOrderRank: *source.SourceOrderRank,
				SourceOrdinal: 1, KeyPresent: true, KeyDigest: bytesOf(0x77), Model: "fixture-model", ModelID: "raw-fixture",
				ProviderID: "provider", Tokens: sourceOwnershipTokens{Input: 4}, Undated: true, MessageCount: 1,
				CostContribution: &cost, CostSource: "Estimated", PriceCoverageComplete: true,
			}
			line, err := json.Marshal(claim)
			require.NoError(t, err)
			line = append(line, '\n')
			require.NoError(t, os.WriteFile(request.ClaimOutputPath, line, 0o600))
			result.ClaimCount, result.ClaimBytes = 1, uint64(len(line))
			result.Targets[source.Key] = sourceOwnershipReaderTargetResult{
				Status: sourceTargetReady, Fingerprint: "readable-fingerprint", OwnershipSourceHandle: sourceOwnershipByteArray(goodHandle),
			}
		}
		return json.Marshal(result)
	}
	stream, err := stageSourceOwnershipGenerationWithResult(
		context.Background(), api, "workspace-a", snapshot,
		[]sourceOwnershipTarget{
			{SessionID: "bad-key", TranscriptID: badID, SubjectBinding: bad.SubjectBinding},
			{SessionID: "good-key", TranscriptID: goodID, SubjectBinding: good.SubjectBinding, OwnershipSourceHandle: goodHandle},
		}, "", run, []byte("reader"),
	)
	require.NoError(t, err, "an unreadable never-covered source must not block an independent admitted source")
	require.Equal(t, sourceTargetReadFailed, stream.Targets["bad-key"].Status)
	require.Equal(t, sourceTargetReady, stream.Targets["good-key"].Status)
	require.Equal(t, []string{badID, goodID}, claimReads)
	require.Len(t, api.pages, 1)
	require.Len(t, api.pages[0].Sources, 1)
	require.Equal(t, "readable-binding", api.pages[0].Sources[0].SubjectBinding)
	require.Equal(t, uint64(0), api.pages[0].Sources[0].SourceOrderRank, "an unreadable new source does not leave a rank gap")
	require.Len(t, api.chunks, 1)
	require.Equal(t, "readable-binding", api.chunks[0].SubjectBinding)
}

func TestResponsiveRefreshUsesOneOwnershipReadWithoutLegacyReportPass(t *testing.T) {
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	namespace := bytesOf(0x61)
	transcript := "00000000-0000-7000-8000-000000000061"
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-toolbar", TaskID: "task-1",
		SessionID: optionalString("session-1"), ExternalSessionID: optionalString(transcript),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: namespace}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{
				config:   map[string]any{configKeyCollect: true},
				sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", AgentDisplayName: "codex-acp", ACPSessionID: transcript}},
			},
			usage: &usageRecordingReader{},
		},
		reader: history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.now = func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	t.Cleanup(p.Close)
	fullReads := 0
	legacyReports := 0
	p.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) != 1 {
			legacyReports++
			return nil, context.Canceled
		}
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		key, err := sourceOwnershipBytesFromArray(request.NamespaceKey)
		require.NoError(t, err)
		response := sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets:            make(map[string]sourceOwnershipReaderTargetResult),
		}
		for _, source := range request.Targets {
			handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(key, source.TranscriptID)
			require.NoError(t, err)
			if request.MetadataOnly {
				response.Targets[source.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: "toolbar-fingerprint",
					OwnershipSourceHandle: sourceOwnershipByteArray(handle),
					SourceOrderKey:        &sourceOrderKey{PathOrderKey: source.TranscriptID},
				}
				continue
			}
			fullReads++
			claim := sourceOwnershipClaim{
				OwnershipSourceHandle: handle, SubjectBinding: source.SubjectBindings[0], SourceOrdinal: 1,
				Model: "grouped", ModelID: "raw", ProviderID: "provider", CostSource: "Unknown",
				Undated: true, MessageCount: 1, Tokens: sourceOwnershipTokens{Input: 42},
			}
			line, err := json.Marshal(claim)
			require.NoError(t, err)
			line = append(line, '\n')
			require.NoError(t, os.WriteFile(request.ClaimOutputPath, line, 0o600))
			response.ClaimCount, response.ClaimBytes = 1, uint64(len(line))
			response.Targets[source.Key] = sourceOwnershipReaderTargetResult{
				Status: sourceTargetReady, Fingerprint: "toolbar-fingerprint",
				OwnershipSourceHandle: sourceOwnershipByteArray(handle),
			}
		}
		return json.Marshal(response)
	}

	response, err := p.responsiveSessionUsage(context.Background(), "workspace-a", "task-1", "session-1", true)
	require.NoError(t, err)
	require.NotNil(t, response)
	waitForReport(t, p)
	require.Equal(t, 1, fullReads)
	require.Zero(t, legacyReports, "toolbar refresh must not parse through the legacy report before ownership")
	require.False(t, api.begin.ReconstructLegacyObservations, "ordinary toolbar writes cannot authorize legacy reconstruction")
	require.Len(t, api.pages, 1)
	require.Equal(t, pluginsdk.UsageOwnershipSourceReplaceV1, api.pages[0].Sources[0].Operation)
}

func TestHistoricalImportStagesBackfillCoverageInOneOwnershipPass(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	t.Setenv("TZ", "UTC")
	namespace := bytesOf(0x71)
	transcript := "00000000-0000-7000-8000-000000000071"
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-import", TaskID: "task-import",
		SessionID: optionalString("session-import"), ExternalSessionID: optionalString(transcript),
		SessionStartedAt: optionalString("2026-10-10T00:00:00Z"), SessionEndedAt: optionalString("2026-10-12T00:00:00Z"),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: namespace}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
		reader:             history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.now = func() time.Time { return time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC) }
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	p.importWait = func(context.Context) bool { return true }
	t.Cleanup(p.Close)
	fullReads := 0
	p.run = ownershipClaimReaderRunner(t, &fullReads)
	index := newImportIndex()
	require.True(t, index.add(target, "2026-10-12"))
	state := historicalImportState{
		WorkspaceID: "workspace-a", SchemaVersion: importSchemaVersion, Status: importStatusRunning,
		Phase: importPhaseScanning, SnapshotID: "full-snapshot", SnapshotUpperBound: 17,
		ReconstructLegacyObservations: true,
	}
	step := p.runImportOwnershipGeneration(context.Background(), "workspace-a", &state, index)
	require.True(t, step.done)
	require.NoError(t, step.err)
	require.True(t, api.begin.ReconstructLegacyObservations, "explicit Import history is the only reconstruction action")
	require.Equal(t, importStatusCompleted, state.Status)
	require.Equal(t, 1, fullReads)
	require.Equal(t, 3, state.DaysTotal)
	require.Equal(t, state.DaysTotal, state.DaysDone)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}, state.TargetCoverage[0].AcceptedRanges)
	require.Len(t, api.pages, 1)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-10", EndDay: "2026-10-12", SourceTimezone: "UTC"}}, api.pages[0].Sources[0].DailyCoverage)
}

func TestCollectorStagesActiveCoverageInOneOwnershipPass(t *testing.T) {
	useTokscaleUTCBucketForTest(t)
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	t.Setenv("TZ", "UTC")
	namespace := bytesOf(0x72)
	transcript := "00000000-0000-7000-8000-000000000072"
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-collector", TaskID: "task-1",
		SessionID: optionalString("session-1"), ExternalSessionID: optionalString(transcript),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: namespace}
	active := pluginsdk.Session{
		ID: "session-1", TaskID: "task-1", ACPSessionID: transcript, State: "RUNNING",
		StartedAt: "2026-10-12T10:00:00Z", UpdatedAt: "2026-10-12T11:00:00Z",
	}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}, sessions: []pluginsdk.Session{active}},
			usage:    &usageRecordingReader{},
		},
		reader: history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.now = func() time.Time { return time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC) }
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	t.Cleanup(p.Close)
	fullReads := 0
	p.run = ownershipClaimReaderRunner(t, &fullReads)

	require.NoError(t, p.collectOnce(context.Background()))
	require.Equal(t, 1, fullReads)
	require.Len(t, api.pages, 1)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-12", EndDay: "2026-10-12", SourceTimezone: "UTC"}}, api.pages[0].Sources[0].DailyCoverage)
	checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
	require.NoError(t, err)
	require.Equal(t, "2026-10-12", checkpoint.Pending["session-1"].ActiveDate)
	require.NotEmpty(t, checkpoint.Pending["session-1"].SourceFingerprint)
	require.Empty(t, checkpoint.Pending["session-1"].Dates, "the active day is acknowledged after the generation commits")
	reconcile, _, err := p.loadReconciliationCheckpoint(context.Background(), "ws-1")
	require.NoError(t, err)
	require.Equal(t, []historicalImportInterval{{Start: "2026-10-12", End: "2026-10-12"}}, reconcile.Bindings[0].CollectedRanges)
}

func TestReconciliationUsesOneOwnershipGenerationForCoveredSources(t *testing.T) {
	originalReader := embeddedSourceReader
	embeddedSourceReader = []byte("fixture reader")
	t.Cleanup(func() { embeddedSourceReader = originalReader })
	t.Setenv("TZ", "UTC")
	namespace := bytesOf(0x73)
	transcript := "00000000-0000-7000-8000-000000000073"
	target := pluginsdk.UsageCollectionTargetV1{
		SourceScopeStatus: "eligible", SubjectBinding: "binding-reconcile", TaskID: "task-reconcile",
		SessionID: optionalString("session-reconcile"), ExternalSessionID: optionalString(transcript),
	}
	history := &ownershipGenerationHistory{targets: []pluginsdk.UsageCollectionTargetV1{target}}
	api := &ownershipGenerationAPI{key: namespace}
	base := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}}, usage: &usageRecordingReader{}},
		reader:             history,
	}
	host := &ownershipGenerationHost{retainedFixtureHost: base, api: api}
	p := newPlugin()
	p.now = func() time.Time { return time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC) }
	p.UnimplementedPlugin.SetHost(host)
	p.usageStateReady = true
	p.importWait = func(context.Context) bool { return true }
	t.Cleanup(p.Close)
	fullReads := 0
	p.run = ownershipClaimReaderRunner(t, &fullReads)
	imported := historicalImportState{WorkspaceID: "workspace-a", SchemaVersion: importSchemaVersion, Status: importStatusCompleted, SourceTimezone: "UTC"}
	imported.targetCoverage(target).AcceptedRanges = []historicalImportInterval{{Start: "2026-10-10", End: "2026-10-12"}}
	require.NoError(t, p.saveHistoricalImportState(context.Background(), "workspace-a", imported))
	checkpoint := reconciliationCheckpoint{
		Version: reconcileSchemaVersion, WorkspaceID: "workspace-a", Status: reconcileStatusQueued,
		Mode: reconcileModeDaily, Bindings: []reconciliationBindingState{{
			BindingHash: reconciliationBindingHash(target), SourceTimezone: "UTC",
			CollectedRanges: []historicalImportInterval{{Start: "2026-10-08", End: "2026-10-09"}},
		}},
	}
	require.NoError(t, p.saveReconciliationCheckpoint(context.Background(), checkpoint))

	p.runUsageReconciliation(context.Background(), "workspace-a")
	updated, _, err := p.loadReconciliationCheckpoint(context.Background(), "workspace-a")
	require.NoError(t, err)
	require.Equal(t, reconcileStatusCompleted, updated.Status)
	require.Equal(t, 1, fullReads)
	require.Len(t, api.pages, 1)
	require.Equal(t, []pluginsdk.UsageOwnershipDayRangeV1{{StartDay: "2026-10-08", EndDay: "2026-10-12", SourceTimezone: "UTC"}}, api.pages[0].Sources[0].DailyCoverage)
	require.NotEmpty(t, updated.Bindings[0].RecentFingerprint)
}

func ownershipClaimReaderRunner(t *testing.T, fullReads *int) runner {
	t.Helper()
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		require.Len(t, args, 1)
		encoded, err := os.ReadFile(args[0])
		require.NoError(t, err)
		var request sourceOwnershipReaderRequest
		require.NoError(t, json.Unmarshal(encoded, &request))
		namespace, err := sourceOwnershipBytesFromArray(request.NamespaceKey)
		require.NoError(t, err)
		response := sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets:            make(map[string]sourceOwnershipReaderTargetResult),
		}
		for _, source := range request.Targets {
			handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, source.TranscriptID)
			require.NoError(t, err)
			if request.MetadataOnly {
				response.Targets[source.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: "fixture-fingerprint",
					OwnershipSourceHandle: sourceOwnershipByteArray(handle),
					SourceOrderKey:        &sourceOrderKey{PathOrderKey: source.TranscriptID},
				}
				continue
			}
			*fullReads++
			claims := make([]sourceOwnershipClaim, 0, len(source.SubjectBindings))
			for _, binding := range source.SubjectBindings {
				claims = append(claims, sourceOwnershipClaim{
					OwnershipSourceHandle: handle, SourceOrderRank: *source.SourceOrderRank, SubjectBinding: binding, SourceOrdinal: 1,
					Model: "grouped", ModelID: "raw", ProviderID: "provider", CostSource: "Unknown",
					Undated: true, MessageCount: 1, Tokens: sourceOwnershipTokens{Input: 42},
				})
			}
			spool := make([]byte, 0)
			for _, claim := range claims {
				line, err := json.Marshal(claim)
				require.NoError(t, err)
				spool = append(spool, line...)
				spool = append(spool, '\n')
			}
			require.NoError(t, os.WriteFile(request.ClaimOutputPath, spool, 0o600))
			response.ClaimCount += uint64(len(claims))
			response.ClaimBytes += uint64(len(spool))
			response.Targets[source.Key] = sourceOwnershipReaderTargetResult{
				Status: sourceTargetReady, Fingerprint: "fixture-fingerprint",
				OwnershipSourceHandle: sourceOwnershipByteArray(handle),
			}
		}
		return json.Marshal(response)
	}
}
