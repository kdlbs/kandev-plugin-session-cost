package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

func TestRunCombinedSourceReportMarksConfiguredCommandUnsupported(t *testing.T) {
	target := usageCollectionTarget("session-1", "00000000-0000-7000-8000-000000000001")
	runnerCalled := false

	report, err := runCombinedSourceReport(context.Background(), "custom-tokscale", func(context.Context, string, ...string) ([]byte, error) {
		runnerCalled = true
		return nil, nil
	}, []pluginsdk.UsageCollectionTargetV1{target}, []byte("reader"))
	if err != nil {
		t.Fatalf("runCombinedSourceReport returned error: %v", err)
	}
	if runnerCalled {
		t.Fatal("custom Tokscale command was invoked")
	}
	if got := report.Targets["session-1"].Status; got != sourceTargetUnsupported {
		t.Fatalf("target status = %q, want %q", got, sourceTargetUnsupported)
	}
	if report.Lifetime == nil || report.Daily == nil {
		t.Fatal("unsupported report must contain empty aggregate slices")
	}
}

func TestRunCombinedSourceReportStagesRequestAndRemovesScratch(t *testing.T) {
	target := usageCollectionTarget("session-1", "00000000-0000-7000-8000-000000000001")
	var scratchDir string
	var gotRequest sourceReaderRequest
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if len(args) != 1 {
			t.Fatalf("runner args = %v, want request path only", args)
		}
		scratchDir = filepath.Dir(name)
		if got := filepath.Base(name); got != sourceReaderFilename() {
			t.Fatalf("reader name = %q, want %q", got, sourceReaderFilename())
		}
		readerInfo, err := os.Stat(name)
		if err != nil {
			t.Fatalf("stat staged reader: %v", err)
		}
		if readerInfo.Mode().Perm()&0o077 != 0 {
			t.Fatalf("staged reader permissions = %o, want owner-only", readerInfo.Mode().Perm())
		}
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			t.Fatalf("read staged request: %v", err)
		}
		requestInfo, err := os.Stat(args[0])
		if err != nil {
			t.Fatalf("stat staged request: %v", err)
		}
		if requestInfo.Mode().Perm()&0o077 != 0 {
			t.Fatalf("staged request permissions = %o, want owner-only", requestInfo.Mode().Perm())
		}
		if err := json.Unmarshal(requestBytes, &gotRequest); err != nil {
			t.Fatalf("decode staged request: %v", err)
		}
		return []byte(`{"lifetime":[],"daily":[],"targets":{"session-1":{"status":"ready"}}}`), nil
	}

	report, err := runCombinedSourceReport(context.Background(), "", runner, []pluginsdk.UsageCollectionTargetV1{target}, []byte("reader"))
	if err != nil {
		t.Fatalf("runCombinedSourceReport returned error: %v", err)
	}
	if len(gotRequest.Targets) != 1 || gotRequest.Targets[0].Key != "session-1" || gotRequest.Targets[0].TranscriptID != "00000000-0000-7000-8000-000000000001" {
		t.Fatalf("staged request targets = %+v", gotRequest.Targets)
	}
	if got := report.Targets["session-1"].Status; got != sourceTargetReady {
		t.Fatalf("target status = %q, want %q", got, sourceTargetReady)
	}
	if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory stat error = %v, want not-exist", err)
	}
}

func TestRunCombinedSourceReportBatchesTargetsWithoutSplittingSharedTranscripts(t *testing.T) {
	targets := make([]pluginsdk.UsageCollectionTargetV1, 0, sourceReaderBatchSize+2)
	sharedTranscript := "shared-transcript"
	targets = append(targets,
		usageCollectionTarget("session-shared-a", sharedTranscript),
		usageCollectionTarget("session-shared-b", sharedTranscript),
	)
	for index := 0; index < sourceReaderBatchSize; index++ {
		targets = append(targets, usageCollectionTarget(
			fmt.Sprintf("session-%03d", index),
			fmt.Sprintf("transcript-%03d", index),
		))
	}

	calls := 0
	transcriptBatch := make(map[string]int)
	maxBatchSize := 0
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls++
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		if len(request.Targets) > maxBatchSize {
			maxBatchSize = len(request.Targets)
		}
		results := make(map[string]sourceTargetResult, len(request.Targets))
		for _, target := range request.Targets {
			if previousBatch, ok := transcriptBatch[target.TranscriptID]; ok && previousBatch != calls {
				t.Fatalf("transcript %q was split across batches %d and %d", target.TranscriptID, previousBatch, calls)
			}
			transcriptBatch[target.TranscriptID] = calls
			results[target.Key] = sourceTargetResult{Status: sourceTargetReady}
		}
		response, err := json.Marshal(combinedSourceReport{
			Lifetime: []sessionModelEntry{},
			Daily:    []sessionModelEntry{},
			Targets:  results,
		})
		return response, err
	}

	report, err := runCombinedSourceReport(context.Background(), "", runner, targets, []byte("reader"))
	if err != nil {
		t.Fatalf("runCombinedSourceReport returned error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("reader invocations = %d, want 2 bounded batches", calls)
	}
	if maxBatchSize > sourceReaderBatchSize {
		t.Fatalf("largest reader batch = %d, want at most %d", maxBatchSize, sourceReaderBatchSize)
	}
	if len(report.Targets) != len(targets) {
		t.Fatalf("reported target count = %d, want %d", len(report.Targets), len(targets))
	}
	if transcriptBatch["shared-transcript"] != 1 {
		t.Fatalf("shared transcript was processed in batch %d, want one shared batch", transcriptBatch["shared-transcript"])
	}
}

// @covers AC-COSTS-USAGE-HISTORY-004.7
func TestCodexReplayOwnership(t *testing.T) {
	type fixtureSource struct {
		binding      string
		transcriptID string
		pathOrder    string
		claims       []sourceOwnershipClaim
	}
	sharedKey := bytesOf(1)
	fixture := []fixtureSource{
		{binding: "sibling-a", transcriptID: "00000000-0000-7000-8000-000000000001", pathOrder: "/fixtures/a-sibling.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(1201, sharedKey, true, 1, 0.012),
			replayClaim(75, bytesOf(9), true, 1, 0.001),
		}},
		{binding: "sibling-b", transcriptID: "00000000-0000-7000-8000-000000000002", pathOrder: "/fixtures/b-sibling.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(1201, sharedKey, true, 1, 0.012),
		}},
		{binding: "control", transcriptID: "00000000-0000-7000-8000-000000000003", pathOrder: "/fixtures/control.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(2402, bytesOf(2), true, 1, 0.024),
		}},
		{binding: "equal-a", transcriptID: "00000000-0000-7000-8000-000000000004", pathOrder: "/fixtures/equal-a.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(777, bytesOf(3), true, 1, 0.00777),
		}},
		{binding: "equal-b", transcriptID: "00000000-0000-7000-8000-000000000005", pathOrder: "/fixtures/equal-b.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(777, bytesOf(4), true, 1, 0.00777),
		}},
		{binding: "keyless", transcriptID: "00000000-0000-7000-8000-000000000006", pathOrder: "/fixtures/keyless.jsonl", claims: []sourceOwnershipClaim{
			replayClaim(50, nil, false, 2, 0.0005),
		}},
	}
	byTranscript := make(map[string]fixtureSource, len(fixture))
	targets := make([]sourceOwnershipTarget, 0, len(fixture))
	for _, item := range fixture {
		byTranscript[item.transcriptID] = item
		targets = append(targets, sourceOwnershipTarget{
			SessionID:      item.binding,
			TranscriptID:   item.transcriptID,
			SubjectBinding: item.binding,
		})
	}

	var baseline []byte
	for _, batchSize := range []int{1, 8, 128} {
		for _, reverse := range []bool{false, true} {
			orderedTargets := append([]sourceOwnershipTarget(nil), targets...)
			if reverse {
				for left, right := 0, len(orderedTargets)-1; left < right; left, right = left+1, right-1 {
					orderedTargets[left], orderedTargets[right] = orderedTargets[right], orderedTargets[left]
				}
			}
			namespaceKey := make([]byte, 32)
			for index := range namespaceKey {
				namespaceKey[index] = byte(index)
			}
			parentID := "00000000-0000-7000-8000-000000000099"
			parentOpens := 0
			var scratchDir string
			runner := func(_ context.Context, readerPath string, args ...string) ([]byte, error) {
				if len(args) != 1 {
					return nil, fmt.Errorf("reader args = %v, want one request path", args)
				}
				if scratchDir == "" {
					scratchDir = filepath.Dir(readerPath)
				}
				requestBytes, err := os.ReadFile(args[0])
				if err != nil {
					return nil, err
				}
				var request sourceOwnershipReaderRequest
				if err := json.Unmarshal(requestBytes, &request); err != nil {
					return nil, err
				}
				results := make(map[string]sourceOwnershipReaderTargetResult, len(request.Targets))
				var claimCount, claimBytes uint64
				for _, target := range request.Targets {
					if target.TranscriptID == parentID {
						parentOpens++
						return nil, errors.New("out-of-scope parent was sent to the reader")
					}
					item, ok := byTranscript[target.TranscriptID]
					if !ok {
						return nil, fmt.Errorf("unexpected transcript %q", target.TranscriptID)
					}
					namespace, err := sourceOwnershipBytesFromArray(request.NamespaceKey)
					if err != nil {
						return nil, err
					}
					handle := ownershipSourceHandleForTest(namespace, target.TranscriptID)
					result := sourceOwnershipReaderTargetResult{
						Status:                sourceTargetReady,
						Fingerprint:           "fixture:" + target.TranscriptID,
						OwnershipSourceHandle: sourceOwnershipByteArray(handle),
					}
					if request.MetadataOnly {
						result.SourceOrderKey = &sourceOrderKey{RootOrder: 0, PathOrderKey: item.pathOrder}
					} else {
						if len(request.Targets) != 1 || request.ClaimOutputPath == "" {
							return nil, errors.New("claim pass was not one source with a private spool")
						}
						if len(target.SubjectBindings) != 1 || target.SubjectBindings[0] != item.binding {
							return nil, errors.New("claim pass did not preserve its Host binding")
						}
						rows := make([]byte, 0)
						for ordinal, row := range item.claims {
							row.OwnershipSourceHandle = handle
							row.SubjectBinding = item.binding
							row.SourceOrderRank = *target.SourceOrderRank
							row.SourceOrdinal = uint64(ordinal)
							encoded, err := json.Marshal(row)
							if err != nil {
								return nil, err
							}
							rows = append(rows, encoded...)
							rows = append(rows, '\n')
						}
						if err := os.WriteFile(request.ClaimOutputPath, rows, 0o600); err != nil {
							return nil, err
						}
						claimCount = uint64(len(item.claims))
						claimBytes = uint64(len(rows))
					}
					results[target.Key] = result
				}
				return json.Marshal(sourceOwnershipReaderResponse{
					ClaimStreamVersion: sourceOwnershipClaimVersion,
					ClaimCount:         claimCount,
					ClaimBytes:         claimBytes,
					Targets:            results,
				})
			}

			var claims []sourceOwnershipClaimChunk
			var manifests []sourceOwnershipManifestEntry
			var events []string
			stream, err := streamCombinedSourceOwnershipClaims(
				context.Background(), "", runner, orderedTargets, []byte("reader"), namespaceKey, batchSize,
				func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
					claims = append(claims, chunk)
					events = append(events, "claim")
					if len(chunk.Claims) > sourceOwnershipMaxChunkRows {
						return errors.New("claim chunk exceeds row bound")
					}
					return nil
				},
				func(_ context.Context, page []sourceOwnershipManifestEntry) error {
					manifests = append(manifests, page...)
					events = append(events, "manifest")
					if len(page) > sourceOwnershipManifestPage {
						return errors.New("manifest page exceeds row bound")
					}
					return nil
				},
			)
			if err != nil {
				t.Fatalf("batch size %d reverse %v: stream ownership claims: %v", batchSize, reverse, err)
			}
			if parentOpens != 0 {
				t.Fatalf("batch size %d reverse %v: parent file opens = %d, want 0", batchSize, reverse, parentOpens)
			}
			if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch directory stat error = %v, want not-exist", err)
			}
			if stream.SourceCount != uint64(len(fixture)) || stream.ManifestCount != uint64(len(fixture)) || stream.ClaimCount != uint64(len(fixture)+1) {
				t.Fatalf("stream counts = sources %d manifests %d claims %d, want %d/%d/%d", stream.SourceCount, stream.ManifestCount, stream.ClaimCount, len(fixture), len(fixture), len(fixture)+1)
			}
			for index, event := range events {
				if event == "manifest" {
					for _, later := range events[index+1:] {
						if later == "claim" {
							t.Fatal("claim data arrived after its manifest callback")
						}
					}
				}
			}

			selected := selectFirstOwnershipClaims(claims)
			got := make(map[string]int64)
			gotMessages := make(map[string]int64)
			gotCost := make(map[string]float64)
			for _, claim := range selected {
				got[claim.SubjectBinding] += claim.Tokens.Input
				gotMessages[claim.SubjectBinding] += claim.MessageCount
				if claim.CostContribution != nil {
					gotCost[claim.SubjectBinding] += *claim.CostContribution
				}
				if claim.Model != "gpt-4o" || claim.ModelID != "gpt-4o" || claim.ProviderID != "openai" || claim.Client != "codex" || claim.Timezone == nil || *claim.Timezone != "UTC" || claim.Date == nil || *claim.Date != "2026-03-08" {
					t.Fatalf("claim dimensions lost: %+v", claim)
				}
			}
			want := map[string]int64{
				"sibling-a": 1276,
				"sibling-b": 0,
				"control":   2402,
				"equal-a":   777,
				"equal-b":   777,
				"keyless":   50,
			}
			for binding, input := range want {
				if got[binding] != input {
					t.Fatalf("batch size %d reverse %v: %s input = %d, want %d (all rows: %v)", batchSize, reverse, binding, got[binding], input, got)
				}
			}
			if gotMessages["keyless"] != 2 {
				t.Fatalf("keyless message count = %d, want 2", gotMessages["keyless"])
			}
			if math.Abs(gotCost["sibling-a"]-0.013) > 1e-12 || gotCost["control"] != 0.024 {
				t.Fatalf("selected exact costs = %v, want sibling-a 0.013 and control 0.024", gotCost)
			}
			for _, claim := range selected {
				if claim.KeyPresent && bytesEqual(claim.KeyDigest, sharedKey) && (claim.CostContribution == nil || *claim.CostContribution != 0.012) {
					t.Fatalf("first replay exact cost = %v, want 0.012", claim.CostContribution)
				}
			}
			if replayUsage(selected, sharedKey) != 1201 {
				t.Fatalf("two-file replay contribution = %d, want 1201", replayUsage(selected, sharedKey))
			}
			var snapshot []byte
			snapshot, err = json.Marshal(selected)
			if err != nil {
				t.Fatalf("encode selected claims: %v", err)
			}
			if baseline == nil {
				baseline = snapshot
			} else if string(snapshot) != string(baseline) {
				t.Fatalf("batch size %d reverse %v changed ordered claims", batchSize, reverse)
			}
		}
	}
}

func TestSourceOwnershipChunksAreBoundedAndBackpressured(t *testing.T) {
	const transcriptID = "00000000-0000-7000-8000-00000000beef"
	namespace := make([]byte, 32)
	for index := range namespace {
		namespace[index] = byte(index)
	}
	claims := make([]sourceOwnershipClaim, 450)
	for index := range claims {
		key := make([]byte, 32)
		binary.BigEndian.PutUint64(key[24:], uint64(index+1))
		claims[index] = replayClaim(1, key, true, 1, 0.001)
	}
	targets := []sourceOwnershipTarget{{
		SessionID:      "session-chunked",
		TranscriptID:   transcriptID,
		SubjectBinding: "binding-chunked",
	}}
	makeRunner := func(scratchPath *string) runner {
		return func(_ context.Context, readerPath string, args ...string) ([]byte, error) {
			if len(args) != 1 {
				return nil, errors.New("reader request path missing")
			}
			if scratchPath != nil && *scratchPath == "" {
				*scratchPath = filepath.Dir(readerPath)
			}
			requestBytes, err := os.ReadFile(args[0])
			if err != nil {
				return nil, err
			}
			var request sourceOwnershipReaderRequest
			if err := json.Unmarshal(requestBytes, &request); err != nil {
				return nil, err
			}
			if len(request.Targets) != 1 || request.Targets[0].TranscriptID != transcriptID {
				return nil, errors.New("unexpected ownership reader target")
			}
			namespaceBytes, err := sourceOwnershipBytesFromArray(request.NamespaceKey)
			if err != nil {
				return nil, err
			}
			handle := ownershipSourceHandleForTest(namespaceBytes, transcriptID)
			responseTarget := sourceOwnershipReaderTargetResult{
				Status:                sourceTargetReady,
				Fingerprint:           "fixture:chunked",
				OwnershipSourceHandle: sourceOwnershipByteArray(handle),
			}
			if request.MetadataOnly {
				responseTarget.SourceOrderKey = &sourceOrderKey{RootOrder: 0, PathOrderKey: "/fixtures/chunked.jsonl"}
				return json.Marshal(sourceOwnershipReaderResponse{
					ClaimStreamVersion: sourceOwnershipClaimVersion,
					Targets:            map[string]sourceOwnershipReaderTargetResult{request.Targets[0].Key: responseTarget},
				})
			}
			var spool []byte
			for index, claim := range claims {
				claim.OwnershipSourceHandle = handle
				claim.SubjectBinding = request.Targets[0].SubjectBindings[0]
				claim.SourceOrderRank = *request.Targets[0].SourceOrderRank
				claim.SourceOrdinal = uint64(index)
				encoded, err := json.Marshal(claim)
				if err != nil {
					return nil, err
				}
				spool = append(spool, encoded...)
				spool = append(spool, '\n')
			}
			if err := os.WriteFile(request.ClaimOutputPath, spool, 0o600); err != nil {
				return nil, err
			}
			responseTarget.Fingerprint = "fixture:chunked"
			return json.Marshal(sourceOwnershipReaderResponse{
				ClaimStreamVersion: sourceOwnershipClaimVersion,
				ClaimCount:         uint64(len(claims)),
				ClaimBytes:         uint64(len(spool)),
				Targets:            map[string]sourceOwnershipReaderTargetResult{request.Targets[0].Key: responseTarget},
			})
		}
	}

	var scratchDir string
	var chunks []sourceOwnershipClaimChunk
	var manifest []sourceOwnershipManifestEntry
	var checkpoint []byte
	batch := &importBatch{cursor: &importCursor{Request: "restart"}}
	batch.save = func(_ context.Context, progress importProgress) error {
		var err error
		checkpoint, err = json.Marshal(batch.cursor)
		return err
	}
	result, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", makeRunner(&scratchDir), targets, []byte("reader"), namespace, 8,
		func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
			chunks = append(chunks, chunk)
			return nil
		},
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifest = append(manifest, page...)
			return nil
		}, batch,
	)
	if err != nil {
		t.Fatalf("stream bounded claims: %v", err)
	}
	chunkSizes := make([]int, len(chunks))
	for index, chunk := range chunks {
		chunkSizes[index] = len(chunk.Claims)
	}
	if len(chunks) != 3 || chunkSizes[0] != 200 || chunkSizes[1] != 200 || chunkSizes[2] != 50 {
		t.Fatalf("claim chunks = %v, want 200/200/50", chunkSizes)
	}
	for index, chunk := range chunks {
		if chunk.ChunkIndex != uint64(index) || chunk.SubjectBinding != "binding-chunked" {
			t.Fatalf("chunk %d identity = %s/%d", index, chunk.SubjectBinding, chunk.ChunkIndex)
		}
	}
	if len(manifest) != 1 || manifest[0].ExpectedClaimCount != 450 || manifest[0].ExpectedChunkCount != 3 {
		t.Fatalf("manifest = %+v, want 450 claims in 3 chunks", manifest)
	}
	if result.ClaimCount != 450 || result.ChunkCount != 3 {
		t.Fatalf("stream counts = %d claims/%d chunks, want 450/3", result.ClaimCount, result.ChunkCount)
	}
	if result.MetadataReaderRequests != 1 || result.ClaimReaderRequests != 1 || result.ClaimStageCalls != 3 || result.ManifestStageCalls != 1 {
		t.Fatalf("stream diagnostic request/stage counts = metadata %d claims %d staged chunks %d manifests %d, want 1/1/3/1",
			result.MetadataReaderRequests, result.ClaimReaderRequests, result.ClaimStageCalls, result.ManifestStageCalls)
	}
	if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful stream scratch = %v, want removed", err)
	}

	var recovered importCursor
	if err := json.Unmarshal(checkpoint, &recovered); err != nil {
		t.Fatal(err)
	}
	batch.cursor = &recovered
	var replayed []sourceOwnershipManifestEntry
	resumed, err := streamCombinedSourceOwnershipClaims(t.Context(), "", makeRunner(nil), targets, []byte("reader"), namespace, 8,
		func(context.Context, sourceOwnershipClaimChunk) error { return errors.New("already staged") },
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			replayed = append(replayed, page...)
			return nil
		}, batch)
	if err != nil || resumed.ClaimReaderRequests != 0 || !reflect.DeepEqual(replayed, manifest) || resumed.GenerationSize != result.GenerationSize {
		t.Fatalf("resume did not reconstruct the manifest from acknowledged chunks: %v, %#v", err, resumed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scratchDir = ""
	callbacks := 0
	manifestCalled := false
	canceled, err := streamCombinedSourceOwnershipClaims(
		ctx, "", makeRunner(&scratchDir), targets, []byte("reader"), namespace, 8,
		func(_ context.Context, _ sourceOwnershipClaimChunk) error {
			callbacks++
			cancel()
			return nil
		},
		func(_ context.Context, _ []sourceOwnershipManifestEntry) error {
			manifestCalled = true
			return nil
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled claim stream error = %v, want context.Canceled", err)
	}
	if canceled.FailureStage != "claim_spool" || canceled.ClaimStageCalls != 1 {
		t.Fatalf("canceled stream diagnostic = stage %q, callback count %d, want claim_spool/1", canceled.FailureStage, canceled.ClaimStageCalls)
	}
	if callbacks != 1 || manifestCalled {
		t.Fatalf("canceled callbacks = %d claims, manifest called %v, want one claim chunk and no manifest", callbacks, manifestCalled)
	}
	if _, err := os.Stat(scratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled stream scratch = %v, want removed", err)
	}
}

func TestSourceOwnershipSkipsUnreadableNewSourceAndCompactsRanks(t *testing.T) {
	badID := "00000000-0000-7000-8000-000000000011"
	goodID := "00000000-0000-7000-8000-000000000012"
	badHandle, goodHandle := bytesOf(0x11), bytesOf(0x12)
	targets := []sourceOwnershipTarget{
		{SessionID: "good-session", TranscriptID: goodID, SubjectBinding: "binding-good", OwnershipSourceHandle: goodHandle},
		{SessionID: "bad-session", TranscriptID: badID, SubjectBinding: "binding-bad", OwnershipSourceHandle: badHandle},
	}
	var claimRank *uint64
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceOwnershipReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		response := sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets:            make(map[string]sourceOwnershipReaderTargetResult, len(request.Targets)),
		}
		if request.MetadataOnly {
			for _, target := range request.Targets {
				handle, pathOrder := badHandle, "/fixtures/a-malformed.jsonl"
				if target.TranscriptID == goodID {
					handle, pathOrder = goodHandle, "/fixtures/b-valid.jsonl"
				}
				response.Targets[target.Key] = sourceOwnershipReaderTargetResult{
					Status: sourceTargetReady, Fingerprint: "fingerprint:" + target.TranscriptID,
					SourceOrderKey:        &sourceOrderKey{RootOrder: 0, PathOrderKey: pathOrder},
					OwnershipSourceHandle: sourceOwnershipByteArray(handle),
				}
			}
			return json.Marshal(response)
		}
		target := request.Targets[0]
		handle := badHandle
		if target.TranscriptID == goodID {
			handle = goodHandle
		}
		item := sourceOwnershipReaderTargetResult{
			Status: sourceTargetReady, Fingerprint: "fingerprint:" + target.TranscriptID,
			OwnershipSourceHandle: sourceOwnershipByteArray(handle),
		}
		if target.TranscriptID == badID {
			item.Status = sourceTargetReadFailed
			response.Targets[target.Key] = item
			return json.Marshal(response)
		}
		claimRank = target.SourceOrderRank
		claim := replayClaim(19, bytesOf(0x13), true, 1, 0.001)
		claim.OwnershipSourceHandle = handle
		claim.SubjectBinding = target.SubjectBindings[0]
		claim.SourceOrderRank = *target.SourceOrderRank
		claim.SourceOrdinal = 0
		spool, err := json.Marshal(claim)
		if err != nil {
			return nil, err
		}
		spool = append(spool, '\n')
		if err := os.WriteFile(request.ClaimOutputPath, spool, 0o600); err != nil {
			return nil, err
		}
		response.ClaimCount = 1
		response.ClaimBytes = uint64(len(spool))
		response.Targets[target.Key] = item
		return json.Marshal(response)
	}

	var chunks []sourceOwnershipClaimChunk
	var manifests []sourceOwnershipManifestEntry
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", runner, targets, []byte("reader"), make([]byte, 32), 8,
		func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
			chunks = append(chunks, chunk)
			return nil
		},
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifests = append(manifests, page...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stream with one unreadable new source: %v", err)
	}
	if got := stream.Targets["bad-session"].Status; got != sourceTargetReadFailed {
		t.Fatalf("unreadable target status = %q, want %q", got, sourceTargetReadFailed)
	}
	if stream.SourceCount != 1 || stream.ManifestCount != 1 || stream.ClaimCount != 1 || stream.ChunkCount != 1 {
		t.Fatalf("stream counts = %d sources/%d manifests/%d claims/%d chunks, want 1/1/1/1",
			stream.SourceCount, stream.ManifestCount, stream.ClaimCount, stream.ChunkCount)
	}
	if len(manifests) != 1 || manifests[0].SubjectBinding != "binding-good" || manifests[0].SourceOrderRank != 0 {
		t.Fatalf("manifest after unreadable source = %+v, want the valid source at compact rank 0", manifests)
	}
	if len(chunks) != 1 || chunks[0].SubjectBinding != "binding-good" || len(chunks[0].Claims) != 1 || claimRank == nil || *claimRank != 0 {
		t.Fatalf("claim output = %+v at reader rank %v, want one valid claim at rank 0", chunks, claimRank)
	}
}

// @covers AC-COSTS-USAGE-HISTORY-004.7
func TestSourceOwnershipPreservesRedactedSourcesFromHostMetadata(t *testing.T) {
	handle := bytesOf(0x71)
	prior := sourceOwnershipPriorSource{
		SourceOrderRank:        0,
		SourceFingerprint:      "size:42;mtime:1734282000",
		ReaderSemanticsVersion: "reader-v0",
		SourceRevision:         3,
	}
	calledReader := false
	var got []sourceOwnershipManifestEntry
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", func(context.Context, string, ...string) ([]byte, error) {
			calledReader = true
			return nil, errors.New("redacted source must not be opened")
		}, []sourceOwnershipTarget{{
			SessionID:             "hidden",
			SubjectBinding:        "binding-hidden",
			OwnershipSourceHandle: handle,
			PriorOwnershipSource:  &prior,
		}}, []byte("reader"), make([]byte, 32), 8,
		func(context.Context, sourceOwnershipClaimChunk) error {
			t.Fatal("preserved source unexpectedly emitted claim chunks")
			return nil
		}, func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			got = append(got, page...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stream redacted prior source: %v", err)
	}
	if calledReader {
		t.Fatal("reader was called for a redacted source")
	}
	if stream.SourceCount != 1 || stream.ManifestCount != 1 || len(got) != 1 {
		t.Fatalf("stream counts = sources %d manifests %d rows %d, want 1/1/1", stream.SourceCount, stream.ManifestCount, len(got))
	}
	manifest := got[0]
	if !bytesEqual(manifest.SourceHandle, handle) || manifest.SubjectBinding != "binding-hidden" || manifest.SourceOrderRank != prior.SourceOrderRank {
		t.Fatalf("preserved source identity = %+v", manifest)
	}
	if manifest.Operation != "preserve" || manifest.SourceFingerprint != prior.SourceFingerprint || manifest.ReaderSemanticsVersion != prior.ReaderSemanticsVersion || manifest.ExpectedPriorSourceRevision != prior.SourceRevision {
		t.Fatalf("preserved source metadata = %+v", manifest)
	}
	if manifest.ExpectedClaimCount != 0 || manifest.ExpectedChunkCount != 0 {
		t.Fatalf("preserved source claim counts = %d/%d, want 0/0", manifest.ExpectedClaimCount, manifest.ExpectedChunkCount)
	}
}

// @covers AC-COSTS-USAGE-HISTORY-004.7
func TestSourceOwnershipKeepsHiddenRanksAndAppendsNewSource(t *testing.T) {
	readablePrior := sourceOwnershipPriorSource{
		SourceOrderRank:        1,
		SourceFingerprint:      "readable-prior",
		ReaderSemanticsVersion: "reader-v0",
		SourceRevision:         2,
	}
	hiddenPrior := sourceOwnershipPriorSource{
		SourceOrderRank:        0,
		SourceFingerprint:      "hidden-prior",
		ReaderSemanticsVersion: "reader-v0",
		SourceRevision:         4,
	}
	readableHandle := bytesOf(0x21)
	hiddenHandle := bytesOf(0x22)
	readableID := "00000000-0000-7000-8000-00000000cafe"
	readableTarget := sourceOwnershipTarget{
		SessionID:             "readable",
		TranscriptID:          readableID,
		SubjectBinding:        "binding-readable",
		OwnershipSourceHandle: readableHandle,
		PriorOwnershipSource:  &readablePrior,
		Admitted:              true,
	}
	hiddenTarget := sourceOwnershipTarget{
		SessionID:             "hidden",
		SubjectBinding:        "binding-hidden",
		OwnershipSourceHandle: hiddenHandle,
		PriorOwnershipSource:  &hiddenPrior,
	}
	var manifests []sourceOwnershipManifestEntry
	var claims []sourceOwnershipClaimChunk
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceOwnershipReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		result := sourceOwnershipReaderTargetResult{
			Status:                sourceTargetReady,
			Fingerprint:           "readable-current",
			OwnershipSourceHandle: sourceOwnershipByteArray(readableHandle),
		}
		if request.MetadataOnly {
			result.SourceOrderKey = &sourceOrderKey{PathOrderKey: "readable.jsonl"}
		} else if err := os.WriteFile(request.ClaimOutputPath, nil, 0o600); err != nil {
			return nil, err
		}
		return json.Marshal(sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets:            map[string]sourceOwnershipReaderTargetResult{request.Targets[0].Key: result},
		})
	}
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", runner, []sourceOwnershipTarget{readableTarget, hiddenTarget}, []byte("reader"), make([]byte, 32), 8,
		func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
			claims = append(claims, chunk)
			return nil
		},
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifests = append(manifests, page...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stream rank-stable readable and redacted sources: %v", err)
	}
	if stream.SourceCount != 2 || stream.ManifestCount != 2 || len(manifests) != 2 || len(claims) != 0 {
		t.Fatalf("stream counts = sources %d manifests %d claims %d, rows=%+v", stream.SourceCount, stream.ManifestCount, stream.ClaimCount, manifests)
	}
	byBinding := make(map[string]sourceOwnershipManifestEntry, len(manifests))
	for _, manifest := range manifests {
		byBinding[manifest.SubjectBinding] = manifest
	}
	if byBinding["binding-hidden"].Operation != "preserve" || byBinding["binding-hidden"].SourceOrderRank != 0 {
		t.Fatalf("hidden source was not preserved at its prior rank: %+v", byBinding["binding-hidden"])
	}
	if byBinding["binding-readable"].Operation != "replace" || byBinding["binding-readable"].SourceOrderRank != 1 || byBinding["binding-readable"].ExpectedPriorSourceRevision != readablePrior.SourceRevision {
		t.Fatalf("readable source did not retain its proven prior rank/revision: %+v", byBinding["binding-readable"])
	}

	newTarget := readableTarget
	newTarget.PriorOwnershipSource = nil
	manifests = nil
	_, err = streamCombinedSourceOwnershipClaims(
		context.Background(), "", runner, []sourceOwnershipTarget{newTarget, hiddenTarget}, []byte("reader"), make([]byte, 32), 8,
		func(context.Context, sourceOwnershipClaimChunk) error { return nil },
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifests = append(manifests, page...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("append a new source after a hidden source: %v", err)
	}
	ranks := make(map[string]uint64, len(manifests))
	for _, manifest := range manifests {
		ranks[manifest.SubjectBinding] = manifest.SourceOrderRank
	}
	if len(ranks) != 2 || ranks["binding-hidden"] != 0 || ranks["binding-readable"] != 1 {
		t.Fatalf("source ranks = %v, want the hidden source first and the new source after it", ranks)
	}
}

// @covers AC-COSTS-USAGE-HISTORY-004.7
func TestSourceOwnershipReplacementAdvancesRankAfterTranscriptAppend(t *testing.T) {
	const existingID = "00000000-0000-7000-8000-00000000cafe"
	const newID = "00000000-0000-7000-8000-00000000beef"
	namespace := make([]byte, 32)
	existingHandle := ownershipSourceHandleForTest(namespace, existingID)
	newHandle := ownershipSourceHandleForTest(namespace, newID)
	prior := sourceOwnershipPriorSource{
		SourceOrderRank:        0,
		SourceFingerprint:      "size:before-append;mtime:1",
		ReaderSemanticsVersion: "reader-v0",
		SourceRevision:         5,
	}
	targets := []sourceOwnershipTarget{
		{
			SessionID:             "existing",
			TranscriptID:          existingID,
			SubjectBinding:        "binding-existing",
			OwnershipSourceHandle: existingHandle,
			PriorOwnershipSource:  &prior,
			Admitted:              true,
		},
		{
			SessionID:             "new",
			TranscriptID:          newID,
			SubjectBinding:        "binding-new",
			OwnershipSourceHandle: newHandle,
		},
	}
	runner := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		requestBytes, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceOwnershipReaderRequest
		if err := json.Unmarshal(requestBytes, &request); err != nil {
			return nil, err
		}
		if !request.MetadataOnly && len(request.Targets) != 1 {
			return nil, errors.New("claim reader request must contain one source")
		}
		results := make(map[string]sourceOwnershipReaderTargetResult, len(request.Targets))
		for _, target := range request.Targets {
			fingerprint := "size:new-source;mtime:2"
			orderKey := "a/new.jsonl"
			handle, err := sourceOwnershipBytesFromArray(target.OwnershipSourceHandle)
			if err != nil {
				return nil, err
			}
			if target.TranscriptID == existingID {
				fingerprint = "size:after-append;mtime:3"
				orderKey = "b/existing.jsonl"
				if !bytesEqual(handle, existingHandle) {
					return nil, errors.New("appended transcript changed its opaque source handle")
				}
			} else if target.TranscriptID != newID || !bytesEqual(handle, newHandle) {
				return nil, errors.New("unexpected transcript in append ranking fixture")
			}
			result := sourceOwnershipReaderTargetResult{
				Status:                sourceTargetReady,
				Fingerprint:           fingerprint,
				OwnershipSourceHandle: sourceOwnershipByteArray(handle),
			}
			if request.MetadataOnly {
				result.SourceOrderKey = &sourceOrderKey{PathOrderKey: orderKey}
			}
			results[target.Key] = result
		}
		if !request.MetadataOnly {
			if err := os.WriteFile(request.ClaimOutputPath, nil, 0o600); err != nil {
				return nil, err
			}
		}
		return json.Marshal(sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets:            results,
		})
	}
	var manifests []sourceOwnershipManifestEntry
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", runner, targets, []byte("reader"), namespace, 8,
		func(context.Context, sourceOwnershipClaimChunk) error {
			t.Fatal("append metadata fixture unexpectedly emitted claims")
			return nil
		}, func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifests = append(manifests, page...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stream appended transcript replacement: %v", err)
	}
	if stream.SourceCount != 2 || len(manifests) != 2 {
		t.Fatalf("stream sources/manifests = %d/%d, want 2/2", stream.SourceCount, len(manifests))
	}
	byBinding := make(map[string]sourceOwnershipManifestEntry, len(manifests))
	for _, manifest := range manifests {
		byBinding[manifest.SubjectBinding] = manifest
	}
	appended := byBinding["binding-existing"]
	if appended.Operation != "replace" || appended.SourceOrderRank != 1 || appended.ExpectedPriorSourceRevision != prior.SourceRevision {
		t.Fatalf("appended source replacement = %+v, want replace at rank 1 with prior revision %d", appended, prior.SourceRevision)
	}
	if appended.SourceFingerprint != "size:after-append;mtime:3" || !bytesEqual(appended.SourceHandle, existingHandle) {
		t.Fatalf("append did not retain transcript identity and refresh fingerprint: %+v", appended)
	}
	if byBinding["binding-new"].SourceOrderRank != 0 {
		t.Fatalf("new earlier source rank = %d, want 0", byBinding["binding-new"].SourceOrderRank)
	}
}

func replayClaim(input int64, keyDigest []byte, keyPresent bool, messageCount int64, cost float64) sourceOwnershipClaim {
	return sourceOwnershipClaim{
		KeyPresent:            keyPresent,
		KeyDigest:             keyDigest,
		Model:                 "gpt-4o",
		ModelID:               "gpt-4o",
		ProviderID:            "openai",
		Client:                "codex",
		Timezone:              stringPointer("UTC"),
		Date:                  stringPointer("2026-03-08"),
		Tokens:                sourceOwnershipTokens{Input: input},
		MessageCount:          messageCount,
		CostContribution:      &cost,
		CostSource:            "ProviderReported",
		PriceCoverageComplete: true,
	}
}

func bytesOf(value byte) []byte {
	return []byte{value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value, value}
}

func stringPointer(value string) *string { return &value }

func ownershipSourceHandleForTest(namespace []byte, transcriptID string) []byte {
	mac := hmac.New(sha256.New, namespace)
	for _, field := range [][]byte{[]byte("kandev.session_cost.source_handle.v1"), []byte(transcriptID)} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		_, _ = mac.Write(size[:])
		_, _ = mac.Write(field)
	}
	return mac.Sum(nil)
}

func selectFirstOwnershipClaims(chunks []sourceOwnershipClaimChunk) []sourceOwnershipClaim {
	var claims []sourceOwnershipClaim
	for _, chunk := range chunks {
		claims = append(claims, chunk.Claims...)
	}
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].SourceOrderRank != claims[j].SourceOrderRank {
			return claims[i].SourceOrderRank < claims[j].SourceOrderRank
		}
		return claims[i].SourceOrdinal < claims[j].SourceOrdinal
	})
	seen := make(map[string]struct{})
	selected := make([]sourceOwnershipClaim, 0, len(claims))
	for _, claim := range claims {
		if claim.KeyPresent {
			key := string(claim.KeyDigest)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		selected = append(selected, claim)
	}
	return selected
}

func replayUsage(claims []sourceOwnershipClaim, key []byte) int64 {
	var input int64
	for _, claim := range claims {
		if claim.KeyPresent && bytesEqual(claim.KeyDigest, key) {
			input += claim.Tokens.Input
		}
	}
	return input
}

func TestSourceReaderCancellationChild(t *testing.T) {
	if os.Getenv("SESSION_COST_SOURCE_READER_CHILD") != "1" {
		return
	}
	signalPath := os.Getenv("SESSION_COST_SOURCE_READER_SIGNAL")
	if signalPath == "" {
		os.Exit(2)
	}
	if err := os.WriteFile(signalPath, []byte("started"), 0o600); err != nil {
		os.Exit(3)
	}
	select {}
}

func TestRunCombinedSourceReportRemovesScratchAfterCancellation(t *testing.T) {
	target := usageCollectionTarget("session-1", "00000000-0000-7000-8000-000000000001")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var stagedDir string
	runner := func(ctx context.Context, name string, _ ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSourceReaderCancellationChild$")
		signalPath := name + ".started"
		cmd.Env = append(os.Environ(), "SESSION_COST_SOURCE_READER_CHILD=1", "SESSION_COST_SOURCE_READER_SIGNAL="+signalPath)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		stagedDir = filepath.Dir(name)
		waited := make(chan error, 1)
		go func() { waited <- cmd.Wait() }()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		timeout := time.NewTimer(5 * time.Second)
		defer timeout.Stop()
		for {
			select {
			case err := <-waited:
				return nil, err
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timeout.C:
				return nil, errors.New("test child did not start")
			case <-ticker.C:
				if _, err := os.Stat(signalPath); err == nil {
					close(started)
					return nil, <-waited
				}
			}
		}
	}
	result := make(chan error, 1)
	go func() {
		_, err := runCombinedSourceReport(ctx, "", runner, []pluginsdk.UsageCollectionTargetV1{target}, []byte("reader"))
		result <- err
	}()
	<-started
	cancel()
	err := <-result
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runCombinedSourceReport error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(stagedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory stat error = %v, want not-exist", err)
	}
}

func usageCollectionTarget(sessionID, externalSessionID string) pluginsdk.UsageCollectionTargetV1 {
	return pluginsdk.UsageCollectionTargetV1{
		SessionID:         &sessionID,
		ExternalSessionID: &externalSessionID,
	}
}
