package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

const (
	pendingOwnershipSealVersion       = 1
	maxPendingOwnershipTargets        = 100_000
	maxPendingOwnershipBytes          = 2 << 20
	pendingOwnershipCancelCallTimeout = time.Second
	pendingOwnershipStateID           = "usage-ownership-pending-seal-v1"
	pendingOwnershipStateKey          = "pending"
)

type pendingOwnershipSeal struct {
	Version                      int                            `json:"version"`
	WorkspaceHash                string                         `json:"workspace_hash"`
	GenerationID                 string                         `json:"generation_id"`
	ManifestDigest               string                         `json:"manifest_digest"`
	ManifestPageCount            uint32                         `json:"manifest_page_count"`
	SourceCount                  uint64                         `json:"source_count"`
	BaseScopeGeneration          int64                          `json:"base_scope_generation"`
	SnapshotID                   string                         `json:"snapshot_id"`
	SnapshotUpperBound           int64                          `json:"snapshot_upper_bound"`
	ReconstructionRequired       bool                           `json:"reconstruction_required,omitempty"`
	LegacyReconstructionRequired bool                           `json:"legacy_reconstruction_required,omitempty"`
	Targets                      []pendingOwnershipTargetResult `json:"targets,omitempty"`
}

type pendingOwnershipTargetResult struct {
	Key             string             `json:"key"`
	BindingHash     string             `json:"binding_hash"`
	IntentHash      string             `json:"intent_hash"`
	Status          sourceTargetStatus `json:"status"`
	FingerprintHash string             `json:"fingerprint_hash,omitempty"`
}

func (pending pendingOwnershipSeal) validate(workspaceID string) error {
	if pending.WorkspaceHash != stableUsageID("pending-ownership-workspace-v1", workspaceID) {
		return errors.New("invalid pending usage ownership workspace")
	}
	return pending.validateShape()
}

func (pending pendingOwnershipSeal) validateShape() error {
	if pending.Version != pendingOwnershipSealVersion || !isStableUsageID(pending.WorkspaceHash) ||
		pending.GenerationID == "" || len(pending.GenerationID) > 512 || pending.SnapshotID == "" || len(pending.SnapshotID) > 512 || pending.SnapshotUpperBound < 0 ||
		pending.ManifestPageCount > pluginsdk.UsageOwnershipMaxManifestPagesV1 ||
		pending.SourceCount > pluginsdk.UsageOwnershipMaxSourcesV1 || len(pending.Targets) > maxPendingOwnershipTargets {
		return errors.New("invalid pending usage ownership seal")
	}
	if _, err := pending.manifestDigestBytes(); err != nil {
		return errors.New("invalid pending usage ownership manifest digest")
	}
	seen := make(map[string]struct{}, len(pending.Targets))
	for _, target := range pending.Targets {
		if !isStableUsageID(target.Key) || !isStableUsageID(target.BindingHash) || !isStableUsageID(target.IntentHash) ||
			(target.FingerprintHash != "" && !isStableUsageID(target.FingerprintHash)) {
			return errors.New("invalid pending usage ownership target identity")
		}
		switch target.Status {
		case sourceTargetReady, sourceTargetMissing, sourceTargetUnsupported, sourceTargetReadFailed:
		default:
			return errors.New("invalid pending usage ownership target status")
		}
		if _, ok := seen[target.Key]; ok {
			return errors.New("duplicate pending usage ownership target")
		}
		seen[target.Key] = struct{}{}
	}
	encoded, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if len(encoded) > maxPendingOwnershipBytes {
		return errors.New("pending usage ownership results exceed the bounded checkpoint size")
	}
	return nil
}

func (pending pendingOwnershipSeal) manifestDigestBytes() ([]byte, error) {
	digest, err := hex.DecodeString(pending.ManifestDigest)
	if err != nil || len(digest) != 32 {
		return nil, errors.New("invalid pending usage ownership manifest digest")
	}
	return digest, nil
}

func isStableUsageID(value string) bool {
	if len(value) != len("sha256:")+64 || value[:len("sha256:")] != "sha256:" {
		return false
	}
	_, err := hex.DecodeString(value[len("sha256:"):])
	return err == nil
}

func sourceFingerprintHash(fingerprint string) string {
	if fingerprint == "" {
		return ""
	}
	if isStableUsageID(fingerprint) {
		return fingerprint
	}
	return stableUsageID("codex-file-metadata-v1", fingerprint)
}

func newPendingOwnershipSeal(
	workspaceID string,
	generation pluginsdk.UsageOwnershipGenerationV1,
	snapshot usageOwnershipTargetSnapshot,
	digest []byte,
	pageCount uint32,
	sourceCount uint64,
	stream sourceOwnershipStreamResult,
	targets []sourceOwnershipTarget,
	reconstructLegacy bool,
) (pendingOwnershipSeal, error) {
	pending := pendingOwnershipSeal{
		Version: pendingOwnershipSealVersion, WorkspaceHash: stableUsageID("pending-ownership-workspace-v1", workspaceID),
		GenerationID: generation.GenerationID, ManifestDigest: hex.EncodeToString(digest),
		ManifestPageCount: pageCount, SourceCount: sourceCount, BaseScopeGeneration: generation.BaseScopeGeneration,
		SnapshotID: snapshot.SnapshotID, SnapshotUpperBound: snapshot.SnapshotUpperBound,
		ReconstructionRequired: reconstructLegacy, LegacyReconstructionRequired: stream.LegacyReconstructionRequired,
	}
	if len(stream.Targets) > maxPendingOwnershipTargets {
		return pending, errors.New("pending usage ownership results exceed the bounded checkpoint size")
	}
	intentByKey := make(map[string]pendingOwnershipTargetResult, len(targets))
	for _, target := range targets {
		intentByKey[target.SessionID] = pendingOwnershipTargetResult{
			Key: target.SessionID, BindingHash: stableUsageID("pending-ownership-binding-v1", target.SubjectBinding),
			IntentHash: sourceOwnershipTargetIntentHash(target),
		}
	}
	pending.Targets = make([]pendingOwnershipTargetResult, 0, len(stream.Targets))
	for key, result := range stream.Targets {
		intent, found := intentByKey[key]
		if !found {
			return pendingOwnershipSeal{}, errors.New("usage ownership result cannot be checkpointed safely")
		}
		intent.Status = result.Status
		intent.FingerprintHash = sourceFingerprintHash(result.Fingerprint)
		pending.Targets = append(pending.Targets, intent)
	}
	sort.Slice(pending.Targets, func(i, j int) bool { return pending.Targets[i].Key < pending.Targets[j].Key })
	if err := pending.validate(workspaceID); err != nil {
		return pendingOwnershipSeal{}, err
	}
	return pending, nil
}

func sourceOwnershipTargetIntentHash(target sourceOwnershipTarget) string {
	encoded, _ := json.Marshal(struct {
		Client       string                               `json:"client,omitempty"`
		Admitted     bool                                 `json:"admitted"`
		ForceReplace bool                                 `json:"force_replace"`
		Coverage     []pluginsdk.UsageOwnershipDayRangeV1 `json:"coverage,omitempty"`
	}{Client: target.Client, Admitted: target.Admitted, ForceReplace: target.ForceReplace, Coverage: target.DailyCoverage})
	return stableUsageID("pending-ownership-intent-v1", string(encoded))
}

func pendingOwnershipMatchesTargets(pending pendingOwnershipSeal, targets []sourceOwnershipTarget) bool {
	if len(pending.Targets) != len(targets) {
		return false
	}
	byKey := make(map[string]pendingOwnershipTargetResult, len(pending.Targets))
	for _, target := range pending.Targets {
		byKey[target.Key] = target
	}
	for _, target := range targets {
		previous, found := byKey[target.SessionID]
		if !found || previous.BindingHash != stableUsageID("pending-ownership-binding-v1", target.SubjectBinding) ||
			previous.IntentHash != sourceOwnershipTargetIntentHash(target) {
			return false
		}
	}
	return true
}

func (p *plugin) savePendingOwnershipSeal(ctx context.Context, workspaceID string, pending pendingOwnershipSeal) error {
	if err := pending.validate(workspaceID); err != nil {
		return err
	}
	current, found, err := p.loadPendingOwnershipSeal(ctx, workspaceID)
	if err != nil {
		return err
	}
	if found && current.GenerationID != pending.GenerationID {
		return errUsageOwnershipPending
	}
	return p.writeUsageState(ctx, pendingOwnershipStateID, stableUsageID("pending-ownership-workspace-v1", workspaceID), pending)
}

func (p *plugin) loadPendingOwnershipSeal(ctx context.Context, workspaceID string) (pendingOwnershipSeal, bool, error) {
	var pending pendingOwnershipSeal
	found, err := p.readUsageState(ctx, pendingOwnershipStateID, stableUsageID("pending-ownership-workspace-v1", workspaceID), &pending)
	if err != nil || !found {
		return pendingOwnershipSeal{}, found, err
	}
	if err := pending.validate(workspaceID); err != nil {
		return pendingOwnershipSeal{}, false, err
	}
	return pending, true, nil
}

func (p *plugin) deletePendingOwnershipSeal(ctx context.Context, workspaceID string, expected pendingOwnershipSeal) error {
	current, found, err := p.loadPendingOwnershipSeal(ctx, workspaceID)
	if err != nil || !found {
		return err
	}
	if current.GenerationID != expected.GenerationID || current.ManifestDigest != expected.ManifestDigest {
		return errUsageOwnershipPending
	}
	return p.Host().DeleteState(ctx, "plugin", pendingOwnershipStateID, stableUsageID("pending-ownership-workspace-v1", workspaceID))
}

func pendingOwnershipStream(pending pendingOwnershipSeal) sourceOwnershipStreamResult {
	stream := sourceOwnershipStreamResult{
		Targets:                      make(map[string]sourceTargetResult, len(pending.Targets)),
		PendingSealGenerationID:      pending.GenerationID,
		LegacyReconstructionRequired: pending.LegacyReconstructionRequired,
	}
	for _, target := range pending.Targets {
		stream.Targets[target.Key] = sourceTargetResult{Status: target.Status, Fingerprint: target.FingerprintHash}
	}
	return stream
}

func retryPendingOwnershipSeal(
	ctx context.Context,
	api pluginsdk.UsageOwnershipAPI,
	pending pendingOwnershipSeal,
) (sourceOwnershipStreamResult, error) {
	return retryPendingOwnershipSealWithReceiptTimeout(ctx, api, pending, 3*time.Second)
}

func retryPendingOwnershipSealWithReceiptTimeout(
	ctx context.Context,
	api pluginsdk.UsageOwnershipAPI,
	pending pendingOwnershipSeal,
	receiptTimeout time.Duration,
) (sourceOwnershipStreamResult, error) {
	stream := pendingOwnershipStream(pending)
	digest, err := pending.manifestDigestBytes()
	if err != nil {
		return stream, err
	}
	generation := pluginsdk.UsageOwnershipGenerationV1{
		GenerationID: pending.GenerationID, BaseScopeGeneration: pending.BaseScopeGeneration,
	}
	started := time.Now()
	seal, sealErr := api.SealGeneration(ctx, pluginsdk.UsageOwnershipSealRequestV1{
		GenerationID: pending.GenerationID, ManifestPageCount: pending.ManifestPageCount,
		SourceCount: pending.SourceCount, ManifestDigest: digest,
	})
	if sealErr != nil {
		receiptCtx, cancel := context.WithTimeout(context.Background(), receiptTimeout)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, pending.GenerationID)
		cancel()
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "completed", HostResult: pluginsdk.UsageOwnershipStatusCommittedV1, Elapsed: time.Since(started), Stream: stream})
			return stream, nil
		}
		if sealedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "pending", Err: errUsageOwnershipPublicationPending, HostResult: pluginsdk.UsageOwnershipStatusSealedV1, Elapsed: time.Since(started), Stream: stream})
			return stream, errUsageOwnershipPublicationPending
		}
		if discardPendingOwnershipSeal(sealErr) {
			return stream, sealErr
		}
		return stream, errUsageOwnershipPublicationPending
	}
	switch seal.Status {
	case pluginsdk.UsageOwnershipStatusCommittedV1:
		if committedOwnershipSealMatches(seal, generation, digest) {
			logUsageOwnershipDiagnostic(usageOwnershipDiagnostic{Stage: "seal_publish", Outcome: "completed", HostResult: seal.Status, Elapsed: time.Since(started), Stream: stream})
			return stream, nil
		}
		receiptCtx, cancel := context.WithTimeout(context.Background(), receiptTimeout)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, pending.GenerationID)
		cancel()
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, nil
		}
		return stream, errUsageOwnershipPublicationPending
	case pluginsdk.UsageOwnershipStatusSealedV1:
		receiptCtx, cancel := context.WithTimeout(context.Background(), receiptTimeout)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, pending.GenerationID)
		cancel()
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, nil
		}
		return stream, errUsageOwnershipPublicationPending
	case pluginsdk.UsageOwnershipStatusScopeChangedV1:
		receiptCtx, cancel := context.WithTimeout(context.Background(), receiptTimeout)
		receipt, receiptErr := api.GetGenerationReceipt(receiptCtx, pending.GenerationID)
		cancel()
		if committedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, nil
		}
		if sealedOwnershipReceiptMatches(receipt, receiptErr, generation, digest) {
			return stream, errUsageOwnershipPublicationPending
		}
		return stream, errUsageScopeChanged
	case pluginsdk.UsageOwnershipStatusAuthorizationChangedV1:
		return stream, errUsageOwnershipAuthorizationChanged
	case pluginsdk.UsageOwnershipStatusIncompleteV1:
		return stream, errUsageOwnershipIncomplete
	default:
		return stream, usageOwnershipStatusError(seal.Status, "Host did not commit the pending usage ownership generation")
	}
}
