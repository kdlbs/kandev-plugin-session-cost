package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	pluginv1 "github.com/kdlbs/kandev/pluginsdk/proto/kandev/plugin/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPendingOwnershipSealFitsHostStateTransportBudget(t *testing.T) {
	pending := pendingOwnershipSeal{
		Version:       pendingOwnershipSealVersion,
		WorkspaceHash: stableUsageID("pending-ownership-workspace-v1", "workspace-transport-test"),
		GenerationID:  "generation-transport-test", ManifestDigest: hex.EncodeToString(bytesOf(0x71)),
		ManifestPageCount: 1, SourceCount: 6_000, BaseScopeGeneration: 4,
		SnapshotID: "snapshot-transport-test", SnapshotUpperBound: 6_000,
		Targets: make([]pendingOwnershipTargetResult, 6_000),
	}
	bindingHash := stableUsageID("pending-ownership-binding-v1", "binding")
	intentHash := stableUsageID("pending-ownership-intent-v1", "intent")
	fingerprintHash := stableUsageID("codex-file-metadata-v1", "fingerprint")
	for index := range pending.Targets {
		pending.Targets[index] = pendingOwnershipTargetResult{
			Key:         stableUsageID("source-ownership-target-v1", fmt.Sprint(index)),
			BindingHash: bindingHash, IntentHash: intentHash,
			Status: sourceTargetReady, FingerprintHash: fingerprintHash,
		}
	}

	err := pending.validate("workspace-transport-test")
	require.ErrorContains(t, err, "bounded checkpoint size")
}

func TestHistoricalImportPendingCheckpointIncludesEnvelopeInTransportLimit(t *testing.T) {
	state := historicalImportState{
		SchemaVersion: importSchemaVersion,
		LastError:     strings.Repeat("x", maxPendingOwnershipBytes),
		PendingOwnershipSeal: &pendingOwnershipSeal{
			Version: pendingOwnershipSealVersion,
		},
	}
	require.ErrorContains(t, validatePendingHistoricalImportStateSize(state), "Host state transport budget")

	state.PendingOwnershipSeal = nil
	require.NoError(t, validatePendingHistoricalImportStateSize(state), "the bound applies to recovery data only")
}

func TestPendingImportCheckpointWireSizeStaysBelowHostGRPCLimit(t *testing.T) {
	pending := pendingOwnershipSeal{
		Version:       pendingOwnershipSealVersion,
		WorkspaceHash: stableUsageID("pending-ownership-workspace-v1", "workspace-wire-test"),
		GenerationID:  "generation-wire-test", ManifestDigest: hex.EncodeToString(bytesOf(0x72)),
		ManifestPageCount: 1, BaseScopeGeneration: 4, SnapshotID: "snapshot-wire-test", SnapshotUpperBound: 99,
	}
	bindingHash := stableUsageID("pending-ownership-binding-v1", "binding")
	intentHash := stableUsageID("pending-ownership-intent-v1", "intent")
	fingerprintHash := stableUsageID("codex-file-metadata-v1", "fingerprint")
	state := historicalImportState{SchemaVersion: importSchemaVersion, PendingOwnershipSeal: &pending}
	var checkpointJSON []byte
	for index := 0; index < 10_000; index += 250 {
		for next := index; next < index+250; next++ {
			pending.Targets = append(pending.Targets, pendingOwnershipTargetResult{
				Key:         stableUsageID("source-ownership-target-v1", fmt.Sprint(next)),
				BindingHash: bindingHash, IntentHash: intentHash,
				Status: sourceTargetReady, FingerprintHash: fingerprintHash,
			})
		}
		pending.SourceCount = uint64(len(pending.Targets))
		checkpointJSON, _ = json.Marshal(state)
		if len(checkpointJSON) > maxPendingOwnershipBytes {
			pending.Targets = pending.Targets[:index]
			pending.SourceCount = uint64(len(pending.Targets))
			checkpointJSON, _ = json.Marshal(state)
			break
		}
	}
	require.NotEmpty(t, pending.Targets)
	require.LessOrEqual(t, len(checkpointJSON), maxPendingOwnershipBytes)
	require.NoError(t, validatePendingHistoricalImportStateSize(state))

	var stateValue map[string]any
	require.NoError(t, json.Unmarshal(checkpointJSON, &stateValue))
	protoValue, err := structpb.NewStruct(stateValue)
	require.NoError(t, err)
	request := &pluginv1.SetStateRequest{Scope: importStateScope, ScopeId: "workspace-wire-test", Key: importStateKey, Value: protoValue}
	require.Less(t, proto.Size(request), 4<<20, "the State RPC uses the default 4 MiB gRPC receive limit")
}
