package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestUnchangedOwnershipSourcePreservesClaimsWithoutPayloadRead(t *testing.T) {
	handle := make([]byte, 32)
	for index := range handle {
		handle[index] = byte(index + 1)
	}
	prior := sourceOwnershipPriorSource{
		SourceOrderRank:        0,
		SourceFingerprint:      "fixture-fingerprint",
		ReaderSemanticsVersion: "codex-rollout-claims-v1/tokscale-core-4.23.0+5569a0397b52c6c445e346814747a772fc3c0a11",
		SourceRevision:         4,
	}
	target := sourceOwnershipTarget{
		SessionID:             "session-fixture",
		TranscriptID:          "00000000-0000-7000-8000-000000000001",
		SubjectBinding:        "binding-fixture",
		OwnershipSourceHandle: handle,
		PriorOwnershipSource:  &prior,
		Admitted:              true,
		DailyCoverage: []pluginsdk.UsageOwnershipDayRangeV1{{
			StartDay: "2026-10-28", EndDay: "2026-10-29", SourceTimezone: "Europe/Lisbon",
		}},
	}
	payloadReads := 0
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) != 1 {
			return nil, errors.New("reader request was malformed")
		}
		encoded, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceOwnershipReaderRequest
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		if !request.MetadataOnly {
			payloadReads++
			return nil, errors.New("unchanged source payload was opened")
		}
		readerHandle, err := sourceOwnershipBytesFromArray(request.Targets[0].OwnershipSourceHandle)
		if err != nil {
			return nil, err
		}
		result := sourceOwnershipReaderResponse{
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			Targets: map[string]sourceOwnershipReaderTargetResult{
				request.Targets[0].Key: {
					Status:                sourceTargetReady,
					Fingerprint:           prior.SourceFingerprint,
					OwnershipSourceHandle: sourceOwnershipByteArray(readerHandle),
					SourceOrderKey:        &sourceOrderKey{PathOrderKey: "fixture-order"},
				},
			},
		}
		return json.Marshal(result)
	}
	var manifests []sourceOwnershipManifestEntry
	stream, err := streamCombinedSourceOwnershipClaims(
		context.Background(), "", run, []sourceOwnershipTarget{target}, []byte("reader"),
		bytesOf(0x42), 1,
		func(context.Context, sourceOwnershipClaimChunk) error { return nil },
		func(_ context.Context, page []sourceOwnershipManifestEntry) error {
			manifests = append(manifests, page...)
			return nil
		},
	)

	require.NoError(t, err)
	require.Zero(t, payloadReads, "an unchanged source payload stays closed")
	require.Equal(t, uint64(1), stream.ManifestCount)
	require.Len(t, manifests, 1)
	require.Equal(t, "preserve", manifests[0].Operation)
	require.Equal(t, handle, manifests[0].SourceHandle)
	require.Equal(t, target.SubjectBinding, manifests[0].SubjectBinding)
	require.Equal(t, prior.SourceOrderRank, manifests[0].SourceOrderRank)
	require.Equal(t, prior.SourceFingerprint, manifests[0].SourceFingerprint)
	require.Equal(t, prior.ReaderSemanticsVersion, manifests[0].ReaderSemanticsVersion)
	require.Equal(t, prior.SourceRevision, manifests[0].ExpectedPriorSourceRevision)
	require.Zero(t, manifests[0].ExpectedClaimCount)
	require.Zero(t, manifests[0].ExpectedChunkCount)
	require.Equal(t, target.DailyCoverage, manifests[0].DailyCoverage)
}
