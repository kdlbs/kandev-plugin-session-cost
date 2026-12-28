package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// @covers AC-COSTS-MISTRAL-VIBE-002.1
// The retained ownership stream must mark Vibe unified-store targets in both
// the metadata and claim reader requests, and leave other transcripts
// unmarked so their codex scanning behavior is unchanged.
func TestSourceOwnershipMarksVibeStoresInReaderRequests(t *testing.T) {
	vibeHome := t.TempDir()
	t.Setenv("VIBE_HOME", vibeHome)
	vibeID := "11111111-2222-3333-4444-555555555571"
	codexID := "11111111-2222-3333-4444-555555555572"
	if err := os.MkdirAll(filepath.Join(vibeHome, "logs", "session", "unified", vibeID), 0o700); err != nil {
		t.Fatalf("create vibe store dir: %v", err)
	}
	vibeHandle := bytesOf(0x31)
	codexHandle := bytesOf(0x32)
	targets := []sourceOwnershipTarget{
		{SessionID: "vibe-session", TranscriptID: vibeID, SubjectBinding: "binding-vibe", OwnershipSourceHandle: vibeHandle},
		{SessionID: "codex-session", TranscriptID: codexID, SubjectBinding: "binding-codex", OwnershipSourceHandle: codexHandle},
	}
	metadataVibe := make(map[string]bool)
	claimVibe := make(map[string]bool)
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
		handleFor := func(transcriptID string) []byte {
			if transcriptID == vibeID {
				return vibeHandle
			}
			return codexHandle
		}
		if request.MetadataOnly {
			for _, target := range request.Targets {
				metadataVibe[target.TranscriptID] = target.VibeStore
				response.Targets[target.Key] = sourceOwnershipReaderTargetResult{
					Status:                sourceTargetReady,
					Fingerprint:           "fingerprint:" + target.TranscriptID,
					SourceOrderKey:        &sourceOrderKey{RootOrder: 0, PathOrderKey: "/fixtures/" + target.TranscriptID + ".jsonl"},
					OwnershipSourceHandle: sourceOwnershipByteArray(handleFor(target.TranscriptID)),
				}
			}
			return json.Marshal(response)
		}
		target := request.Targets[0]
		claimVibe[target.TranscriptID] = target.VibeStore
		handle := handleFor(target.TranscriptID)
		claim := replayClaim(19, bytesOf(0x33), true, 1, 0.001)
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
		response.Targets[target.Key] = sourceOwnershipReaderTargetResult{
			Status:                sourceTargetReady,
			Fingerprint:           "fingerprint:" + target.TranscriptID,
			OwnershipSourceHandle: sourceOwnershipByteArray(handle),
		}
		return json.Marshal(response)
	}

	var chunks []sourceOwnershipClaimChunk
	semantics := make(map[string]string)
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", runner, targets, []byte("reader"), make([]byte, 32), 8,
		func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
			chunks = append(chunks, chunk)
			return nil
		},
		func(_ context.Context, manifest []sourceOwnershipManifestEntry) error {
			for _, entry := range manifest {
				semantics[entry.SubjectBinding] = entry.ReaderSemanticsVersion
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stream with one vibe and one codex target: %v", err)
	}
	if !metadataVibe[vibeID] {
		t.Errorf("vibe target was not marked vibeStore in the metadata request")
	}
	if metadataVibe[codexID] {
		t.Errorf("codex target was wrongly marked vibeStore in the metadata request")
	}
	if !claimVibe[vibeID] {
		t.Errorf("vibe target was not marked vibeStore in the claim request")
	}
	if claimVibe[codexID] {
		t.Errorf("codex target was wrongly marked vibeStore in the claim request")
	}
	if stream.SourceCount != 2 || stream.ClaimCount != 2 {
		t.Fatalf("stream counts = %d sources/%d claims, want 2/2", stream.SourceCount, stream.ClaimCount)
	}
	if len(chunks) != 2 {
		t.Fatalf("claim chunks = %d, want 2", len(chunks))
	}
	if semantics["binding-vibe"] != vibeOwnershipReaderSemantics ||
		semantics["binding-codex"] != sourceOwnershipReaderSemantics ||
		semantics["binding-vibe"] == semantics["binding-codex"] {
		t.Fatalf("reader semantics did not follow source type: %v", semantics)
	}
}

func TestVibeCommittedClaimKeepsUnknownAmountsAbsent(t *testing.T) {
	reported := sourceOwnershipClaim{
		Model: "unknown", ModelID: "unknown", ProviderID: "mistral", Client: "mistral-vibe",
		Undated: true, MessageCount: 1, CostSource: "Unknown",
		Tokens: sourceOwnershipTokens{CacheRead: 200}, PartialTokenTotal: ptr(int64(1300)),
	}
	wire, err := json.Marshal(reported)
	if err != nil {
		t.Fatal(err)
	}
	var decoded sourceOwnershipClaim
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	claim, err := sourceOwnershipClaimToSDK(decoded)
	if err != nil {
		t.Fatal(err)
	}
	tokens := claim.Tokens
	if tokens.TotalTokens == nil || *tokens.TotalTokens != 1300 ||
		tokens.CacheReadTokens == nil || *tokens.CacheReadTokens != 200 {
		t.Fatalf("committed counters missing from the claim: %+v", tokens)
	}
	if tokens.InputTokens != nil || tokens.OutputTokens != nil ||
		tokens.CacheWriteTokens != nil || tokens.ReasoningTokens != nil || claim.Cost.ExactUSD != nil {
		t.Fatalf("the claim inferred unsupported usage details: %+v", claim)
	}
}
