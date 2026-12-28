package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

// protocolOwnershipFixture gives retained behavior tests the same Host boundary
// as the ownership reader: the runner emits claim chunks, and only a sealed
// generation is projected through the fixture's committed writer.
type protocolOwnershipFixture struct {
	mu                sync.Mutex
	host              *retainedFixtureHost
	key               []byte
	begin             pluginsdk.UsageOwnershipGenerationBeginRequestV1
	pages             []pluginsdk.UsageOwnershipManifestPageV1
	chunks            []pluginsdk.UsageOwnershipClaimChunkV1
	receipt           *pluginsdk.UsageOwnershipGenerationReceiptV1
	previous          map[string]pluginsdk.UsageObservationV1
	priorSources      map[string]pluginsdk.UsageOwnershipPriorSourceV1
	generation        int64
	sealStatus        string
	sealResponseError error
	sealPendingOnce   bool
	sealPendingSent   bool
	lastAbortStatus   string
	beginCalls        int
	sealCalls         int
	publishCalls      int
	abortCalls        int
}

func newProtocolOwnershipFixture(t *testing.T, host *retainedFixtureHost) *protocolOwnershipFixture {
	t.Helper()
	return &protocolOwnershipFixture{
		host:         host,
		key:          bytesOf(0x5d),
		previous:     make(map[string]pluginsdk.UsageObservationV1),
		priorSources: make(map[string]pluginsdk.UsageOwnershipPriorSourceV1),
	}
}

func (a *protocolOwnershipFixture) BeginGeneration(_ context.Context, request pluginsdk.UsageOwnershipGenerationBeginRequestV1) (pluginsdk.UsageOwnershipGenerationV1, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if request.RequestID == "" || a.begin.RequestID != request.RequestID {
		a.begin = request
		a.pages = nil
		a.chunks = nil
		a.generation++
	}
	a.beginCalls++
	return pluginsdk.UsageOwnershipGenerationV1{
		Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		GenerationID: fmt.Sprintf("fixture-generation-%d", a.generation), NamespaceKey: append([]byte(nil), a.key...),
		BaseScopeGeneration: a.generation - 1,
		Limits: pluginsdk.UsageOwnershipGenerationLimitsV1{
			MaxClaimsPerChunk: pluginsdk.UsageOwnershipMaxClaimsPerChunkV1, MaxChunkBytes: pluginsdk.UsageOwnershipMaxChunkBytesV1,
			MaxManifestPageBytes: pluginsdk.UsageOwnershipMaxManifestPageBytesV1, MaxSourcesPerPage: pluginsdk.UsageOwnershipMaxSourcesPerPageV1,
			MaxManifestPages: pluginsdk.UsageOwnershipMaxManifestPagesV1, MaxSources: pluginsdk.UsageOwnershipMaxSourcesV1,
			MaxChunks: pluginsdk.UsageOwnershipMaxChunksV1, MaxGenerationBytes: pluginsdk.UsageOwnershipMaxGenerationBytesV1,
		},
	}, nil
}

func (a *protocolOwnershipFixture) StageManifestPage(_ context.Context, page pluginsdk.UsageOwnershipManifestPageV1) (pluginsdk.UsageOwnershipManifestPageResultV1, error) {
	if _, err := page.ComputeDigestV1(); err != nil {
		return pluginsdk.UsageOwnershipManifestPageResultV1{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if page.GenerationID != fmt.Sprintf("fixture-generation-%d", a.generation) || page.PageIndex != uint32(len(a.pages)) {
		return pluginsdk.UsageOwnershipManifestPageResultV1{}, errors.New("fixture received an out-of-order ownership manifest page")
	}
	a.pages = append(a.pages, page)
	return pluginsdk.UsageOwnershipManifestPageResultV1{
		Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		AcceptedPageIndex: page.PageIndex,
	}, nil
}

func (a *protocolOwnershipFixture) StageClaimChunk(_ context.Context, chunk pluginsdk.UsageOwnershipClaimChunkV1) (pluginsdk.UsageOwnershipClaimChunkResultV1, error) {
	if _, err := chunk.ComputeDigestV1(); err != nil {
		return pluginsdk.UsageOwnershipClaimChunkResultV1{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if chunk.GenerationID != fmt.Sprintf("fixture-generation-%d", a.generation) {
		return pluginsdk.UsageOwnershipClaimChunkResultV1{}, errors.New("fixture received a claim chunk for another generation")
	}
	a.chunks = append(a.chunks, chunk)
	return pluginsdk.UsageOwnershipClaimChunkResultV1{
		Status: pluginsdk.UsageOwnershipStatusAcceptedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		SourceHandle: append([]byte(nil), chunk.SourceHandle...), SubjectBinding: chunk.SubjectBinding, AcceptedChunkIndex: chunk.ChunkIndex,
	}, nil
}

func (a *protocolOwnershipFixture) SealGeneration(ctx context.Context, request pluginsdk.UsageOwnershipSealRequestV1) (pluginsdk.UsageOwnershipSealResultV1, error) {
	a.mu.Lock()
	a.sealCalls++
	pages := append([]pluginsdk.UsageOwnershipManifestPageV1(nil), a.pages...)
	chunks := append([]pluginsdk.UsageOwnershipClaimChunkV1(nil), a.chunks...)
	generation := a.generation
	begin := a.begin
	sealStatus := a.sealStatus
	sealResponseError := a.sealResponseError
	sealPendingOnce := a.sealPendingOnce && !a.sealPendingSent
	if sealPendingOnce {
		a.sealPendingSent = true
	}
	priorReceipt := a.receipt
	previous := make(map[string]pluginsdk.UsageObservationV1, len(a.previous))
	for key, item := range a.previous {
		previous[key] = item
	}
	a.mu.Unlock()

	digest, err := pluginsdk.ComputeUsageOwnershipManifestDigestV1(pages)
	if err != nil {
		return pluginsdk.UsageOwnershipSealResultV1{}, err
	}
	if request.GenerationID != fmt.Sprintf("fixture-generation-%d", generation) || !bytesEqual(digest, request.ManifestDigest) ||
		request.ManifestPageCount != uint32(len(pages)) || request.SourceCount != pluginsdk.CountUsageOwnershipSourceHandlesV1(pages) {
		return pluginsdk.UsageOwnershipSealResultV1{}, errors.New("fixture received an incomplete ownership seal")
	}
	if priorReceipt != nil && priorReceipt.State == pluginsdk.UsageOwnershipReceiptStateSealedV1 && priorReceipt.GenerationID != request.GenerationID {
		return pluginsdk.UsageOwnershipSealResultV1{Status: pluginsdk.UsageOwnershipStatusScopeChangedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
	}
	if priorReceipt != nil && priorReceipt.State == pluginsdk.UsageOwnershipReceiptStateCommittedV1 && priorReceipt.GenerationID == request.GenerationID {
		receipt := *priorReceipt
		return pluginsdk.UsageOwnershipSealResultV1{Status: pluginsdk.UsageOwnershipStatusCommittedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1, Receipt: &receipt}, nil
	}
	if status := a.currentManifestStatus(ctx, begin.WorkspaceID, pages); status != "" {
		return pluginsdk.UsageOwnershipSealResultV1{Status: status, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
	}
	if sealPendingOnce {
		receipt := &pluginsdk.UsageOwnershipGenerationReceiptV1{
			GenerationID: request.GenerationID, ReceiptID: fmt.Sprintf("fixture-receipt-%d", generation),
			State: pluginsdk.UsageOwnershipReceiptStateSealedV1, BaseScopeGeneration: generation - 1,
			ManifestDigest: append([]byte(nil), digest...),
		}
		a.mu.Lock()
		a.receipt = receipt
		a.mu.Unlock()
		return pluginsdk.UsageOwnershipSealResultV1{Status: pluginsdk.UsageOwnershipStatusSealedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1, Receipt: receipt}, nil
	}
	if sealStatus != "" {
		return pluginsdk.UsageOwnershipSealResultV1{Status: sealStatus, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
	}

	claims := make(map[string][]pluginsdk.UsageOwnershipClaimV1)
	for _, chunk := range chunks {
		key := fixtureMembershipKey(chunk.SourceHandle, chunk.SubjectBinding)
		claims[key] = append(claims[key], chunk.Claims...)
	}
	updated := make(map[string]pluginsdk.UsageObservationV1, len(previous))
	for key, item := range previous {
		updated[key] = item
	}
	var drafts []pluginsdk.UsageObservationV1
	for _, page := range pages {
		for _, source := range page.Sources {
			key := fixtureMembershipKey(source.SourceHandle, source.SubjectBinding)
			switch source.Operation {
			case pluginsdk.UsageOwnershipSourcePreserveV1:
				continue
			case pluginsdk.UsageOwnershipSourceRetireV1:
				for itemKey, item := range updated {
					if item.SubjectBinding == source.SubjectBinding && strings.HasPrefix(item.SourceRecordID, fixtureHandlePrefix(source.SourceHandle)) {
						delete(updated, itemKey)
					}
				}
			case pluginsdk.UsageOwnershipSourceReplaceV1:
				for itemKey, item := range updated {
					if item.SubjectBinding == source.SubjectBinding && strings.HasPrefix(item.SourceRecordID, fixtureHandlePrefix(source.SourceHandle)) {
						delete(updated, itemKey)
					}
				}
				for ordinal, claim := range claims[key] {
					observation, convertErr := fixtureOwnershipClaimObservation(source, claim, ordinal)
					if convertErr != nil {
						return pluginsdk.UsageOwnershipSealResultV1{}, convertErr
					}
					observationKey := fixtureObservationKey(observation)
					if old, ok := previous[observationKey]; ok {
						oldContent := old
						oldContent.Revision, oldContent.PayloadDigest = 0, ""
						newContent := observation
						newContent.Revision, newContent.PayloadDigest = 0, ""
						oldDigest, oldErr := oldContent.ComputePayloadDigestV1()
						newDigest, newErr := newContent.ComputePayloadDigestV1()
						if oldErr == nil && newErr == nil && oldDigest == newDigest {
							observation = old
							updated[observationKey] = old
							continue
						}
						observation.Revision = old.Revision + 1
					} else {
						observation.Revision = 1
					}
					observation.PayloadDigest, err = observation.ComputePayloadDigestV1()
					if err != nil {
						return pluginsdk.UsageOwnershipSealResultV1{}, err
					}
					updated[observationKey] = observation
					drafts = append(drafts, observation)
				}
			}
		}
	}
	if len(drafts) > 0 {
		if _, ok := pluginsdk.HostUsageHistory(a.host); !ok {
			return pluginsdk.UsageOwnershipSealResultV1{}, errors.New("fixture has no retained publication reader")
		}
		result, reportErr := a.host.reportOwnershipObservations(ctx, drafts)
		if reportErr != nil {
			return pluginsdk.UsageOwnershipSealResultV1{}, reportErr
		}
		if result.Status == pluginsdk.UsageReportStatusUnsupportedVersion {
			return pluginsdk.UsageOwnershipSealResultV1{Status: pluginsdk.UsageOwnershipStatusUnsupportedVersionV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
		}
		if result.Status != pluginsdk.UsageReportStatusAccepted && result.Status != pluginsdk.UsageReportStatusPartial {
			return pluginsdk.UsageOwnershipSealResultV1{}, fmt.Errorf("fixture retained publication returned status %q", result.Status)
		}
		if len(result.Results) != len(drafts) {
			return pluginsdk.UsageOwnershipSealResultV1{}, errors.New("fixture retained publication returned an incomplete receipt")
		}
		for _, receipt := range result.Results {
			if receipt.Status == pluginsdk.UsageObservationStatusConflict {
				return pluginsdk.UsageOwnershipSealResultV1{
					Status: pluginsdk.UsageOwnershipStatusConflictV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
				}, nil
			}
			if receipt.Status == pluginsdk.UsageObservationStatusUnsupportedVersion {
				return pluginsdk.UsageOwnershipSealResultV1{Status: pluginsdk.UsageOwnershipStatusUnsupportedVersionV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
			}
			if receipt.Status != pluginsdk.UsageObservationStatusAccepted && receipt.Status != pluginsdk.UsageObservationStatusUnchanged {
				return pluginsdk.UsageOwnershipSealResultV1{}, fmt.Errorf("fixture retained publication rejected an observation with status %q", receipt.Status)
			}
		}
		a.mu.Lock()
		a.publishCalls++
		a.mu.Unlock()
	}

	a.mu.Lock()
	a.previous = updated
	for _, page := range pages {
		for _, source := range page.Sources {
			key := fixtureMembershipKey(source.SourceHandle, source.SubjectBinding)
			switch source.Operation {
			case pluginsdk.UsageOwnershipSourceRetireV1:
				delete(a.priorSources, key)
			case pluginsdk.UsageOwnershipSourceReplaceV1, pluginsdk.UsageOwnershipSourcePreserveV1:
				revision := source.ExpectedPriorSourceRevision
				if source.Operation == pluginsdk.UsageOwnershipSourceReplaceV1 {
					revision++
				}
				if revision < 1 {
					revision = 1
				}
				a.priorSources[key] = pluginsdk.UsageOwnershipPriorSourceV1{
					SourceOrderRank: source.SourceOrderRank, SourceFingerprint: source.SourceFingerprint,
					ReaderSemanticsVersion: source.ReaderSemanticsVersion, SourceRevision: revision,
				}
			}
		}
	}
	published := generation
	a.receipt = &pluginsdk.UsageOwnershipGenerationReceiptV1{
		GenerationID: request.GenerationID, ReceiptID: fmt.Sprintf("fixture-receipt-%d", generation),
		State: pluginsdk.UsageOwnershipReceiptStateCommittedV1, BaseScopeGeneration: generation - 1,
		PublishedScopeGeneration: &published, ManifestDigest: append([]byte(nil), digest...),
	}
	receipt := *a.receipt
	a.sealResponseError = nil
	a.mu.Unlock()
	if sealResponseError != nil {
		return pluginsdk.UsageOwnershipSealResultV1{}, sealResponseError
	}
	return pluginsdk.UsageOwnershipSealResultV1{
		Status: pluginsdk.UsageOwnershipStatusCommittedV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1,
		Receipt: &receipt,
	}, nil
}

func (a *protocolOwnershipFixture) currentManifestStatus(ctx context.Context, workspaceID string, pages []pluginsdk.UsageOwnershipManifestPageV1) string {
	config, err := a.host.GetConfig(ctx)
	if err != nil || config[configKeyCollect] != true {
		return pluginsdk.UsageOwnershipStatusAuthorizationChangedV1
	}
	for _, page := range pages {
		for _, source := range page.Sources {
			var captured pluginsdk.UsageCollectionTargetV1
			found := false
			a.host.targetMu.Lock()
			for _, target := range a.host.recordedTargets {
				if target.SubjectBinding != source.SubjectBinding {
					continue
				}
				transcriptID := fixtureTargetTranscriptID(target)
				handle := append([]byte(nil), target.OwnershipSourceHandle...)
				if len(handle) == 0 && transcriptID != "" {
					var err error
					handle, err = pluginsdk.ComputeUsageOwnershipSourceHandleV1(a.key, transcriptID)
					if err != nil {
						continue
					}
				}
				if !bytesEqual(handle, source.SourceHandle) {
					continue
				}
				captured, found = target, true
				break
			}
			a.host.targetMu.Unlock()
			if !found {
				return pluginsdk.UsageOwnershipStatusScopeChangedV1
			}
			query := pluginsdk.UsageCollectionCurrentTargetQueryV1{
				TaskID: captured.TaskID, SessionID: fixtureTargetSessionID(captured),
				ExternalSessionID: fixtureTargetTranscriptID(captured), SubjectBinding: source.SubjectBinding,
			}
			current, err := (trackingRetainedFixtureHistory{host: a.host}).ListTargets(ctx, pluginsdk.UsageCollectionTargetQueryV1{
				WorkspaceID: workspaceID, CurrentTarget: &query,
			})
			if err != nil {
				return pluginsdk.UsageOwnershipStatusAuthorizationChangedV1
			}
			if len(current.Targets) != 1 || current.Targets[0].SubjectBinding != source.SubjectBinding ||
				fixtureTargetTranscriptID(current.Targets[0]) != fixtureTargetTranscriptID(captured) {
				return pluginsdk.UsageOwnershipStatusScopeChangedV1
			}
			if !eligibleUsageSource(current.Targets[0]) {
				if source.Operation == pluginsdk.UsageOwnershipSourcePreserveV1 && source.ExpectedPriorSourceRevision > 0 {
					continue
				}
				return pluginsdk.UsageOwnershipStatusAuthorizationChangedV1
			}
		}
	}
	return ""
}

func (a *protocolOwnershipFixture) GetGenerationReceipt(_ context.Context, generationID string) (pluginsdk.UsageOwnershipReceiptResultV1, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.receipt == nil || a.receipt.GenerationID != generationID {
		return pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusNotFoundV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
	}
	copy := *a.receipt
	return pluginsdk.UsageOwnershipReceiptResultV1{Status: pluginsdk.UsageOwnershipStatusFoundV1, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1, Receipt: &copy}, nil
}

func (a *protocolOwnershipFixture) AbortGeneration(_ context.Context, _ string) (pluginsdk.UsageOwnershipAbortResultV1, error) {
	a.mu.Lock()
	a.abortCalls++
	receipt := a.receipt
	status := pluginsdk.UsageOwnershipStatusAbortedV1
	if receipt != nil {
		switch receipt.State {
		case pluginsdk.UsageOwnershipReceiptStateSealedV1:
			status = pluginsdk.UsageOwnershipStatusSealedV1
		case pluginsdk.UsageOwnershipReceiptStateCommittedV1:
			status = pluginsdk.UsageOwnershipStatusCommittedV1
		}
	}
	a.lastAbortStatus = status
	a.mu.Unlock()
	return pluginsdk.UsageOwnershipAbortResultV1{Status: status, SupportedSchemaVersion: pluginsdk.UsageOwnershipSchemaVersionV1}, nil
}

func (h *retainedFixtureHost) reportOwnershipObservations(ctx context.Context, observations []pluginsdk.UsageObservationV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	return trackingRetainedFixtureHistory{host: h}.Report(ctx, pluginsdk.UsageObservationBatchV1{SchemaVersion: pluginsdk.UsageObservationSchemaVersionV2, Observations: observations})
}

type trackingRetainedFixtureHistory struct{ host *retainedFixtureHost }

func (r trackingRetainedFixtureHistory) ListTargets(ctx context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	page, err := r.host.reader.ListTargets(ctx, query)
	if err == nil {
		page.Targets = append([]pluginsdk.UsageCollectionTargetV1(nil), page.Targets...)
		r.host.targetMu.Lock()
		for index, target := range page.Targets {
			if fixture, ok := r.host.ownershipAPI.(*protocolOwnershipFixture); ok {
				target = fixture.targetWithPrior(target)
				page.Targets[index] = target
			}
			key := target.SubjectBinding + "\x00" + fixtureTargetSessionID(target)
			r.host.recordedTargets[key] = target
		}
		r.host.targetMu.Unlock()
	}
	return page, err
}

func (a *protocolOwnershipFixture) targetWithPrior(target pluginsdk.UsageCollectionTargetV1) pluginsdk.UsageCollectionTargetV1 {
	if target.SubjectBinding == "" {
		return target
	}
	var handle []byte
	a.mu.Lock()
	defer a.mu.Unlock()
	if transcriptID := fixtureTargetTranscriptID(target); transcriptID != "" {
		handle, _ = pluginsdk.ComputeUsageOwnershipSourceHandleV1(a.key, transcriptID)
	}
	prior, ok := a.priorSources[fixtureMembershipKey(handle, target.SubjectBinding)]
	if !ok {
		for key, candidate := range a.priorSources {
			parts := strings.SplitN(key, "\x00", 2)
			if len(parts) != 2 || parts[1] != target.SubjectBinding {
				continue
			}
			decoded, err := hex.DecodeString(parts[0])
			if err != nil {
				continue
			}
			handle, prior, ok = decoded, candidate, true
			break
		}
	}
	if !ok {
		return target
	}
	target.OwnershipSourceHandle = append([]byte(nil), handle...)
	target.PriorOwnershipSource = &prior
	return target
}

func (r trackingRetainedFixtureHistory) Report(ctx context.Context, batch pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error) {
	var result pluginsdk.UsageObservationBatchResultV1
	var err error
	if reporter, ok := r.host.reader.(interface {
		Report(context.Context, pluginsdk.UsageObservationBatchV1) (pluginsdk.UsageObservationBatchResultV1, error)
	}); ok {
		result, err = reporter.Report(ctx, batch)
	} else {
		result = acceptedBatch(batch)
	}
	if err != nil || result.Status != pluginsdk.UsageReportStatusAccepted {
		return result, err
	}
	r.host.applyFixtureObservations(batch.Observations)
	return result, nil
}

func (h *retainedFixtureHost) applyFixtureObservations(observations []pluginsdk.UsageObservationV1) {
	if h.usage == nil {
		return
	}
	h.targetMu.Lock()
	targets := make(map[string]pluginsdk.UsageCollectionTargetV1, len(h.recordedTargets))
	for key, target := range h.recordedTargets {
		targets[key] = target
	}
	h.targetMu.Unlock()
	usage := h.usage
	usage.mu.Lock()
	defer usage.mu.Unlock()
	for _, item := range observations {
		var target pluginsdk.UsageCollectionTargetV1
		for _, candidate := range targets {
			if candidate.SubjectBinding == item.SubjectBinding {
				target = candidate
				break
			}
		}
		sessionID, taskID, transcriptID := fixtureTargetSessionID(target), target.TaskID, fixtureTargetTranscriptID(target)
		if sessionID == "" {
			sessionID, taskID, transcriptID = "session-1", "task-1", "00000000-0000-7000-8000-000000000001"
		}
		measurement := pluginsdk.SessionUsageMeasurement{
			ID: item.ItemID, WorkspaceID: "ws", TaskID: taskID, SessionID: sessionID, TranscriptID: transcriptID,
			SourceRecordID: item.SourceRecordID, SourceVersion: item.SourceVersion, Revision: item.Revision,
			PayloadDigest: item.PayloadDigest, Coverage: "complete", CollectedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if item.ModelID != nil {
			measurement.Model = *item.ModelID
		}
		if item.ModelProvider != nil {
			measurement.Provider = *item.ModelProvider
		}
		if item.Tokens != nil {
			measurement.InputTokens, measurement.OutputTokens = item.Tokens.InputTokens, item.Tokens.OutputTokens
			measurement.CacheReadTokens, measurement.CacheWriteTokens = item.Tokens.CacheReadTokens, item.Tokens.CacheWriteTokens
			measurement.ReasoningTokens, measurement.TotalTokens = item.Tokens.ReasoningTokens, item.Tokens.TotalTokens
		}
		if item.Cost != nil {
			measurement.CostSubcents, measurement.Currency, measurement.CostBasis = item.Cost.Amount, "USD", string(item.Cost.Basis)
			measurement.CostCoverage = "complete"
			if item.Cost.Amount == nil {
				measurement.CostCoverage = "missing"
			}
		}
		measurement.UsageIdentity = "lifetime:" + transcriptID
		if item.Coverage != nil && item.Coverage.SourceDate != nil {
			measurement.SourceDate = *item.Coverage.SourceDate
			measurement.CoverageKey = measurement.SourceDate
			measurement.UsageIdentity = "date:" + transcriptID + ":" + measurement.SourceDate
			if item.Coverage.SourceTimezone != nil {
				measurement.SourceTimezone = *item.Coverage.SourceTimezone
			}
		}
		replaced := false
		for index, old := range usage.items {
			if old.ID == measurement.ID {
				usage.items[index] = measurement
				replaced = true
				break
			}
		}
		if !replaced {
			usage.items = append(usage.items, measurement)
		}
	}
}

func (a *protocolOwnershipFixture) sourceReaderRunner(p *plugin) runner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) != 1 {
			return p.run(ctx, name, args...)
		}
		encoded, err := os.ReadFile(args[0])
		if err != nil {
			return nil, err
		}
		var request sourceOwnershipReaderRequest
		if err := json.Unmarshal(encoded, &request); err != nil || request.ClaimStreamVersion != sourceOwnershipClaimVersion || request.Targets == nil {
			return p.run(ctx, name, args...)
		}
		return a.runOwnershipFixtureReader(ctx, p.run, name, request)
	}
}

func (a *protocolOwnershipFixture) runOwnershipFixtureReader(ctx context.Context, run runner, name string, request sourceOwnershipReaderRequest) ([]byte, error) {
	if len(request.NamespaceKey) != pluginsdk.UsageOwnershipNamespaceKeySizeV1 || len(request.Targets) == 0 {
		return nil, errors.New("fixture received an incomplete ownership reader request")
	}
	legacyRequest := sourceReaderRequest{MetadataOnly: request.MetadataOnly}
	for _, source := range request.Targets {
		legacyTargets := a.legacyTargetsForSource(source)
		legacyRequest.Targets = append(legacyRequest.Targets, legacyTargets...)
	}
	if len(legacyRequest.Targets) == 0 {
		for _, source := range request.Targets {
			legacyRequest.Targets = append(legacyRequest.Targets, sourceReaderTarget{Key: source.Key, TranscriptID: source.TranscriptID})
		}
	}
	tempDir, err := os.MkdirTemp("", "ownership-fixture-reader-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)
	legacyPath := filepath.Join(tempDir, "legacy-request.json")
	legacyBytes, err := json.Marshal(legacyRequest)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(legacyPath, legacyBytes, 0o600); err != nil {
		return nil, err
	}
	output, runErr := run(ctx, name, legacyPath)
	if runErr != nil {
		if string(embeddedSourceReader) != "fixture reader" || !strings.Contains(runErr.Error(), "exec format error") {
			return nil, runErr
		}
		report := combinedSourceReport{
			Lifetime: []sessionModelEntry{}, Daily: []sessionModelEntry{}, Targets: make(map[string]sourceTargetResult),
		}
		for _, target := range legacyRequest.Targets {
			report.Targets[target.Key] = sourceTargetResult{Status: sourceTargetReady, Fingerprint: "fixture-empty-source"}
			if !request.MetadataOnly {
				report.Lifetime = append(report.Lifetime, sessionModelEntry{
					SessionID: target.TranscriptID, Model: "fixture-model", Input: 1,
					MessageCount: 1, Cost: 0.01, SourceRecordID: "fixture-record-" + target.TranscriptID,
				})
			}
		}
		output, err = json.Marshal(report)
		if err != nil {
			return nil, err
		}
	}
	report, err := decodeFixtureSourceReport(output)
	if err != nil {
		return nil, err
	}
	if report.Lifetime == nil {
		report.Lifetime = []sessionModelEntry{}
	}
	if report.Daily == nil {
		report.Daily = []sessionModelEntry{}
	}
	response := sourceOwnershipReaderResponse{ClaimStreamVersion: sourceOwnershipClaimVersion, Targets: make(map[string]sourceOwnershipReaderTargetResult, len(request.Targets))}
	var claims []sourceOwnershipClaim
	for _, source := range request.Targets {
		namespace, err := sourceOwnershipBytesFromArray(request.NamespaceKey)
		if err != nil {
			return nil, err
		}
		handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(namespace, source.TranscriptID)
		if err != nil {
			return nil, err
		}
		legacyResult := fixtureSourceTargetResult(report.Targets, a.legacyTargetsForSource(source), source)
		if legacyResult.Status == "" {
			legacyResult.Status = sourceTargetReady
		}
		if legacyResult.Fingerprint == "" && legacyResult.Status == sourceTargetReady {
			legacyResult.Fingerprint = "fixture-source-fingerprint"
		}
		order := &sourceOrderKey{PathOrderKey: source.TranscriptID}
		result := sourceOwnershipReaderTargetResult{
			Status: legacyResult.Status, Fingerprint: legacyResult.Fingerprint,
			OwnershipSourceHandle: sourceOwnershipByteArray(handle), SourceOrderKey: order,
		}
		if source.SourceOrderRank != nil {
			result.SourceOrderRank = source.SourceOrderRank
		}
		response.Targets[source.Key] = result
		if !request.MetadataOnly && result.Status == sourceTargetReady {
			ranks := uint64(0)
			if source.SourceOrderRank != nil {
				ranks = *source.SourceOrderRank
			}
			claims = append(claims, fixtureClaimsForSource(report, source, handle, ranks)...)
		}
	}
	if !request.MetadataOnly {
		var spool []byte
		for _, claim := range claims {
			line, err := json.Marshal(claim)
			if err != nil {
				return nil, err
			}
			spool = append(spool, line...)
			spool = append(spool, '\n')
		}
		if request.ClaimOutputPath == "" {
			return nil, errors.New("fixture claim reader request omitted its spool path")
		}
		if err := os.WriteFile(request.ClaimOutputPath, spool, 0o600); err != nil {
			return nil, err
		}
		response.ClaimCount, response.ClaimBytes = uint64(len(claims)), uint64(len(spool))
	}
	return json.Marshal(response)
}

func (a *protocolOwnershipFixture) legacyTargetsForSource(source sourceOwnershipReaderTarget) []sourceReaderTarget {
	bindings := append([]string(nil), source.SubjectBindings...)
	a.host.targetMu.Lock()
	defer a.host.targetMu.Unlock()
	var result []sourceReaderTarget
	if len(bindings) == 0 {
		for _, target := range a.host.recordedTargets {
			if fixtureTargetTranscriptID(target) == source.TranscriptID {
				if sessionID := fixtureTargetSessionID(target); sessionID != "" {
					result = append(result, sourceReaderTarget{Key: sessionID, TranscriptID: source.TranscriptID})
				}
			}
		}
	} else {
		sort.Strings(bindings)
		for _, binding := range bindings {
			for _, target := range a.host.recordedTargets {
				if target.SubjectBinding != binding || fixtureTargetTranscriptID(target) != source.TranscriptID {
					continue
				}
				if sessionID := fixtureTargetSessionID(target); sessionID != "" {
					result = append(result, sourceReaderTarget{Key: sessionID, TranscriptID: source.TranscriptID})
				}
			}
		}
	}
	return result
}

func decodeFixtureSourceReport(output []byte) (combinedSourceReport, error) {
	var report combinedSourceReport
	if err := json.Unmarshal(output, &report); err != nil {
		return report, fmt.Errorf("decoding fixture source response: %w", err)
	}
	if report.Targets != nil || report.Lifetime != nil || report.Daily != nil {
		return report, nil
	}
	var legacy struct {
		Entries []sessionModelEntry `json:"entries"`
	}
	if err := json.Unmarshal(output, &legacy); err != nil {
		return report, err
	}
	report.Lifetime, report.Daily = legacy.Entries, []sessionModelEntry{}
	report.Targets = map[string]sourceTargetResult{}
	return report, nil
}

func fixtureSourceTargetResult(results map[string]sourceTargetResult, targets []sourceReaderTarget, source sourceOwnershipReaderTarget) sourceTargetResult {
	for _, target := range targets {
		if result, ok := results[target.Key]; ok {
			return result
		}
	}
	if result, ok := results[source.Key]; ok {
		return result
	}
	return sourceTargetResult{}
}

func fixtureClaimsForSource(report combinedSourceReport, source sourceOwnershipReaderTarget, handle []byte, rank uint64) []sourceOwnershipClaim {
	rows := make([]sessionModelEntry, 0, len(report.Lifetime)+len(report.Daily))
	usedDaily := make([]bool, len(report.Daily))
	for _, lifetime := range report.Lifetime {
		if !fixtureEntryMatchesTranscript(lifetime.SessionID, source.TranscriptID) {
			continue
		}
		matched := false
		for index, daily := range report.Daily {
			if usedDaily[index] || !fixtureEntryMatchesTranscript(daily.SessionID, source.TranscriptID) || !fixtureSameSourceEntry(lifetime, daily) {
				continue
			}
			rows = append(rows, daily)
			usedDaily[index] = true
			matched = true
		}
		if !matched {
			lifetime.SourceDate = ""
			rows = append(rows, lifetime)
		}
	}
	for index, daily := range report.Daily {
		if !usedDaily[index] && fixtureEntryMatchesTranscript(daily.SessionID, source.TranscriptID) {
			rows = append(rows, daily)
		}
	}
	var claims []sourceOwnershipClaim
	for _, binding := range source.SubjectBindings {
		for ordinal, row := range rows {
			claim := sourceOwnershipClaim{
				OwnershipSourceHandle: append([]byte(nil), handle...), SubjectBinding: binding,
				SourceOrderRank: rank, SourceOrdinal: uint64(ordinal), Model: row.Model, ModelID: row.Model,
				ProviderID: row.ModelProvider,
				Client:     row.AgentClient, Tokens: sourceOwnershipTokens{
					Input: row.Input, Output: row.Output, CacheRead: row.CacheRead,
					CacheWrite: row.CacheWrite, Reasoning: row.Reasoning,
				},
				MessageCount: row.MessageCount, CostSource: "Unknown", Undated: row.SourceDate == "",
			}
			if claim.MessageCount <= 0 {
				claim.MessageCount = 1
			}
			if row.SourceRecordID != "" {
				claim.KeyPresent = true
				digest := sha256.Sum256([]byte(row.SourceRecordID))
				claim.KeyDigest = digest[:]
			}
			if row.SourceDate != "" {
				date, timezone := row.SourceDate, fixtureSourceTimezone()
				claim.Date, claim.Timezone, claim.Undated = &date, &timezone, false
			}
			if row.costPresent || row.Cost != 0 {
				cost := row.Cost
				if row.costValue != nil {
					cost = float64(*row.costValue) / 10000
				}
				claim.CostContribution, claim.CostSource = &cost, "Estimated"
				claim.PriceCoverageComplete = true
			}
			claims = append(claims, claim)
		}
	}
	return claims
}

func fixtureSameSourceEntry(left, right sessionModelEntry) bool {
	if left.SourceRecordID != "" || right.SourceRecordID != "" {
		return left.SourceRecordID != "" && left.SourceRecordID == right.SourceRecordID && left.Model == right.Model
	}
	return left.Model == right.Model && left.Input == right.Input && left.Output == right.Output &&
		left.CacheRead == right.CacheRead && left.CacheWrite == right.CacheWrite && left.Reasoning == right.Reasoning
}

func fixtureEntryMatchesTranscript(sessionID, transcriptID string) bool {
	return sessionID == transcriptID || sessionMatches(sessionID, transcriptID)
}

func fixtureSourceTimezone() string {
	if timezone := os.Getenv("TZ"); timezone != "" {
		if _, err := time.LoadLocation(timezone); err == nil {
			return timezone
		}
	}
	return "UTC"
}

func fixtureMembershipKey(handle []byte, binding string) string {
	return hex.EncodeToString(handle) + "\x00" + binding
}
func fixtureHandlePrefix(handle []byte) string {
	return "ownership:" + hex.EncodeToString(handle) + ":"
}
func fixtureObservationKey(item pluginsdk.UsageObservationV1) string {
	return item.SubjectBinding + "\x00" + item.ItemID
}

func fixtureOwnershipClaimInDailyCoverage(source pluginsdk.UsageOwnershipSourceManifestV1, claim pluginsdk.UsageOwnershipClaimV1) bool {
	if claim.SourceDay == nil {
		return true
	}
	if claim.SourceTimezone == "" {
		return false
	}
	for _, dayRange := range source.DailyCoverage {
		if dayRange.SourceTimezone == claim.SourceTimezone && *claim.SourceDay >= dayRange.StartDay && *claim.SourceDay <= dayRange.EndDay {
			return true
		}
	}
	return false
}

func fixtureOwnershipClaimObservation(source pluginsdk.UsageOwnershipSourceManifestV1, claim pluginsdk.UsageOwnershipClaimV1, ordinal int) (pluginsdk.UsageObservationV1, error) {
	identity := fmt.Sprintf("ordinal:%d", ordinal)
	if claim.KeyPresent {
		identity = "digest:" + hex.EncodeToString(claim.KeyDigest)
	}
	itemID := stableUsageID("ownership-claim-fixture-v1", fixtureMembershipKey(source.SourceHandle, source.SubjectBinding), identity)
	sourceRecord := fixtureHandlePrefix(source.SourceHandle) + identity
	observation := pluginsdk.UsageObservationV1{
		SubjectBinding: source.SubjectBinding, ItemID: itemID, SourceRecordID: sourceRecord,
		SourceVersion: source.ReaderSemanticsVersion, ModelID: optionalString(claim.RawModelID),
		ModelProvider: optionalString(claim.ModelProvider), AgentClient: optionalString(claim.Client), Tokens: claim.Tokens,
		Quality: &pluginsdk.UsageObservationQualityV1{
			TokenCoverageComplete: claim.Tokens != nil && claim.Tokens.InputTokens != nil && claim.Tokens.OutputTokens != nil &&
				claim.Tokens.CacheReadTokens != nil && claim.Tokens.CacheWriteTokens != nil && claim.Tokens.ReasoningTokens != nil,
			CostCoverageComplete: claim.Cost != nil && claim.Cost.PriceCoverageComplete,
		},
	}
	if claim.Cost == nil || claim.Cost.Source == pluginsdk.UsageOwnershipCostUnknownV1 {
		observation.Cost = &pluginsdk.UsageCostV1{Basis: pluginsdk.UsageCostBasisUnknown}
	} else {
		basis := pluginsdk.UsageCostBasisEstimated
		if claim.Cost.Source == pluginsdk.UsageOwnershipCostProviderReportedV1 {
			basis = pluginsdk.UsageCostBasisReported
		}
		amount, err := parseUSDAmount(fmt.Sprintf("%.8f", valueOrZeroFloat(claim.Cost.ExactUSD)))
		if err != nil {
			return pluginsdk.UsageObservationV1{}, err
		}
		observation.Cost = &pluginsdk.UsageCostV1{Amount: amount, Currency: optionalString("USD"), Basis: basis}
	}
	if claim.SourceDay != nil {
		location, err := time.LoadLocation(claim.SourceTimezone)
		if err != nil {
			return pluginsdk.UsageObservationV1{}, err
		}
		day, err := time.ParseInLocation(time.DateOnly, *claim.SourceDay, location)
		if err != nil {
			return pluginsdk.UsageObservationV1{}, err
		}
		start, end := day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339)
		observation.Coverage = &pluginsdk.UsageCoverageV1{
			SourceDate: claim.SourceDay, SourceTimezone: optionalString(claim.SourceTimezone), CoverageStart: &start, CoverageEnd: &end,
		}
	}
	return observation, nil
}

func valueOrZeroFloat(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func fixtureTargetSessionID(target pluginsdk.UsageCollectionTargetV1) string {
	if target.SessionID != nil {
		return *target.SessionID
	}
	return ""
}

func fixtureTargetTranscriptID(target pluginsdk.UsageCollectionTargetV1) string {
	if target.ExternalSessionID != nil {
		return *target.ExternalSessionID
	}
	return ""
}
