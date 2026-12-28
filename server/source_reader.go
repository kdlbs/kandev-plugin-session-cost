package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kdlbs/kandev/pluginsdk"
)

const (
	sourceReaderBatchSize       = 128
	estimateDiscoveryEntryLimit = 200_000
	importSourceReaderBatchSize = 8
	// These identify how claims were parsed, and the Host uses them in claim
	// identity. Change them only when parsed output changes, not on every
	// Tokscale upgrade.
	sourceOwnershipReaderSemantics  = "codex-rollout-claims-v1/tokscale-core-4.23.0+5569a0397b52c6c445e346814747a772fc3c0a11"
	vibeOwnershipReaderSemantics    = "vibe-unified-claims-v1/tokscale-core-4.23.0+5569a0397b52c6c445e346814747a772fc3c0a11"
	sourceOwnershipClaimVersion     = 1
	sourceOwnershipMetadataLimit    = 8_192
	sourceOwnershipMaxSources       = 1_000_000
	sourceOwnershipMaxManifestRows  = 1_000_000
	sourceOwnershipManifestPage     = 100
	sourceOwnershipMaxManifestPages = 10_000
	sourceOwnershipMaxChunks        = 1_000_000
	sourceOwnershipMaxChunkRows     = 200
	sourceOwnershipMaxChunkBytes    = 1 << 20
	sourceOwnershipMaxGeneration    = 512 << 20
)

type sourceTargetStatus string

const (
	sourceTargetReady       sourceTargetStatus = "ready"
	sourceTargetMissing     sourceTargetStatus = "missing"
	sourceTargetUnsupported sourceTargetStatus = "unsupported"
	sourceTargetReadFailed  sourceTargetStatus = "read_failed"
)

type combinedSourceReport struct {
	Lifetime []sessionModelEntry           `json:"lifetime"`
	Daily    []sessionModelEntry           `json:"daily"`
	Targets  map[string]sourceTargetResult `json:"targets"`
}

type sourceTargetResult struct {
	Status                sourceTargetStatus `json:"status"`
	Fingerprint           string             `json:"fingerprint,omitempty"`
	OwnershipSourceHandle []byte             `json:"ownershipSourceHandle,omitempty"`
	SourceOrderRank       *uint64            `json:"sourceOrderRank,omitempty"`
	SourceOrderKey        *sourceOrderKey    `json:"sourceOrderKey,omitempty"`
}

type sourceOrderKey struct {
	RootOrder    uint64 `json:"rootOrder"`
	PathOrderKey string `json:"pathOrderKey"`
}

type sourceOwnershipTarget struct {
	Client                string
	SessionID             string
	TranscriptID          string
	SubjectBinding        string
	OwnershipSourceHandle []byte
	PriorOwnershipSource  *sourceOwnershipPriorSource
	Admitted              bool
	DailyCoverage         []pluginsdk.UsageOwnershipDayRangeV1
	ForceReplace          bool
}

type sourceOwnershipPriorSource struct {
	SourceOrderRank        uint64
	SourceFingerprint      string
	ReaderSemanticsVersion string
	SourceRevision         int64
}

type sourceOwnershipReaderRequest struct {
	MetadataOnly       bool                          `json:"metadataOnly,omitempty"`
	ClaimStreamVersion int                           `json:"claimStreamVersion"`
	NamespaceKey       []int                         `json:"namespaceKey"`
	ClaimOutputPath    string                        `json:"claimOutputPath,omitempty"`
	Targets            []sourceOwnershipReaderTarget `json:"targets"`
}

type sourceOwnershipReaderTarget struct {
	Client                string   `json:"client,omitempty"`
	Key                   string   `json:"key"`
	TranscriptID          string   `json:"transcriptId"`
	SubjectBindings       []string `json:"subjectBindings,omitempty"`
	OwnershipSourceHandle []int    `json:"ownershipSourceHandle,omitempty"`
	SourceOrderRank       *uint64  `json:"sourceOrderRank,omitempty"`
	// VibeStore marks the target as a Vibe unified-store probe: the reader
	// resolves root/<transcriptId> instead of scanning CLI transcripts.
	VibeStore bool `json:"vibeStore,omitempty"`
}

type sourceOwnershipReaderResponse struct {
	ClaimStreamVersion int                                          `json:"claimStreamVersion"`
	ClaimCount         uint64                                       `json:"claimCount"`
	ClaimBytes         uint64                                       `json:"claimBytes"`
	Targets            map[string]sourceOwnershipReaderTargetResult `json:"targets"`
}

type sourceOwnershipReaderTargetResult struct {
	Status                sourceTargetStatus `json:"status"`
	Fingerprint           string             `json:"fingerprint,omitempty"`
	OwnershipSourceHandle []int              `json:"ownershipSourceHandle,omitempty"`
	SourceOrderRank       *uint64            `json:"sourceOrderRank,omitempty"`
	SourceOrderKey        *sourceOrderKey    `json:"sourceOrderKey,omitempty"`
}

type sourceOwnershipClaim struct {
	OwnershipSourceHandle []byte                `json:"ownershipSourceHandle"`
	SubjectBinding        string                `json:"subjectBinding"`
	SourceOrderRank       uint64                `json:"sourceOrderRank"`
	SourceOrdinal         uint64                `json:"sourceOrdinal"`
	KeyPresent            bool                  `json:"keyPresent"`
	KeyDigest             []byte                `json:"keyDigest,omitempty"`
	Model                 string                `json:"model"`
	ModelID               string                `json:"modelId"`
	ProviderID            string                `json:"providerId"`
	Client                string                `json:"client"`
	Timezone              *string               `json:"timezone"`
	Date                  *string               `json:"date"`
	Undated               bool                  `json:"undated"`
	Tokens                sourceOwnershipTokens `json:"tokens"`
	PartialTokenTotal     *int64                `json:"partialTokenTotal,omitempty"`
	MessageCount          int64                 `json:"messageCount"`
	CostContribution      *float64              `json:"costContribution"`
	CostSource            string                `json:"costSource"`
	PriceCoverageComplete bool                  `json:"priceCoverageComplete"`
	ServiceTier           *string               `json:"serviceTier"`
}

type sourceOwnershipClaimJSON struct {
	OwnershipSourceHandle []int                 `json:"ownershipSourceHandle"`
	SubjectBinding        string                `json:"subjectBinding"`
	SourceOrderRank       uint64                `json:"sourceOrderRank"`
	SourceOrdinal         uint64                `json:"sourceOrdinal"`
	KeyPresent            bool                  `json:"keyPresent"`
	KeyDigest             []int                 `json:"keyDigest,omitempty"`
	Model                 string                `json:"model"`
	ModelID               string                `json:"modelId"`
	ProviderID            string                `json:"providerId"`
	Client                string                `json:"client"`
	Timezone              *string               `json:"timezone"`
	Date                  *string               `json:"date"`
	Undated               bool                  `json:"undated"`
	Tokens                sourceOwnershipTokens `json:"tokens"`
	PartialTokenTotal     *int64                `json:"partialTokenTotal,omitempty"`
	MessageCount          int64                 `json:"messageCount"`
	CostContribution      *float64              `json:"costContribution"`
	CostSource            string                `json:"costSource"`
	PriceCoverageComplete bool                  `json:"priceCoverageComplete"`
	ServiceTier           *string               `json:"serviceTier"`
}

func (claim sourceOwnershipClaim) MarshalJSON() ([]byte, error) {
	costSource, err := sourceOwnershipCostSourceToWire(claim.CostSource)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sourceOwnershipClaimJSON{
		OwnershipSourceHandle: sourceOwnershipByteArray(claim.OwnershipSourceHandle),
		SubjectBinding:        claim.SubjectBinding,
		SourceOrderRank:       claim.SourceOrderRank,
		SourceOrdinal:         claim.SourceOrdinal,
		KeyPresent:            claim.KeyPresent,
		KeyDigest:             sourceOwnershipByteArray(claim.KeyDigest),
		Model:                 claim.Model,
		ModelID:               claim.ModelID,
		ProviderID:            claim.ProviderID,
		Client:                claim.Client,
		Timezone:              claim.Timezone,
		Date:                  claim.Date,
		Undated:               claim.Undated,
		Tokens:                claim.Tokens,
		PartialTokenTotal:     claim.PartialTokenTotal,
		MessageCount:          claim.MessageCount,
		CostContribution:      claim.CostContribution,
		CostSource:            costSource,
		PriceCoverageComplete: claim.PriceCoverageComplete,
		ServiceTier:           claim.ServiceTier,
	})
}

func (claim *sourceOwnershipClaim) UnmarshalJSON(data []byte) error {
	var wire sourceOwnershipClaimJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	costSource, err := sourceOwnershipCostSourceFromWire(wire.CostSource)
	if err != nil {
		return err
	}
	handle, err := sourceOwnershipBytesFromArray(wire.OwnershipSourceHandle)
	if err != nil {
		return err
	}
	key, err := sourceOwnershipBytesFromArray(wire.KeyDigest)
	if err != nil {
		return err
	}
	*claim = sourceOwnershipClaim{
		OwnershipSourceHandle: handle,
		SubjectBinding:        wire.SubjectBinding,
		SourceOrderRank:       wire.SourceOrderRank,
		SourceOrdinal:         wire.SourceOrdinal,
		KeyPresent:            wire.KeyPresent,
		KeyDigest:             key,
		Model:                 wire.Model,
		ModelID:               wire.ModelID,
		ProviderID:            wire.ProviderID,
		Client:                wire.Client,
		Timezone:              wire.Timezone,
		Date:                  wire.Date,
		Undated:               wire.Undated,
		Tokens:                wire.Tokens,
		PartialTokenTotal:     wire.PartialTokenTotal,
		MessageCount:          wire.MessageCount,
		CostContribution:      wire.CostContribution,
		CostSource:            costSource,
		PriceCoverageComplete: wire.PriceCoverageComplete,
		ServiceTier:           wire.ServiceTier,
	}
	return nil
}

func sourceOwnershipCostSourceToWire(source string) (string, error) {
	switch source {
	case "Unknown":
		return "unknown", nil
	case "ProviderReported":
		return "providerReported", nil
	case "Estimated":
		return "estimated", nil
	default:
		return "", fmt.Errorf("unsupported source ownership cost source %q", source)
	}
}

func sourceOwnershipCostSourceFromWire(source string) (string, error) {
	switch source {
	case "unknown", "Unknown":
		return "Unknown", nil
	case "providerReported", "ProviderReported":
		return "ProviderReported", nil
	case "estimated", "Estimated":
		return "Estimated", nil
	default:
		return "", fmt.Errorf("unsupported source ownership cost source %q", source)
	}
}

type sourceOwnershipTokens struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite   int64 `json:"cache_write"`
	CacheWrite1H int64 `json:"cache_write_1h"`
	Reasoning    int64 `json:"reasoning"`
}

type sourceOwnershipClaimChunk struct {
	OwnershipSourceHandle []byte                 `json:"ownershipSourceHandle"`
	SubjectBinding        string                 `json:"subjectBinding"`
	ChunkIndex            uint64                 `json:"chunkIndex"`
	Claims                []sourceOwnershipClaim `json:"claims"`
}

type sourceOwnershipManifestEntry struct {
	SourceHandle                []byte                               `json:"sourceHandle"`
	SubjectBinding              string                               `json:"subjectBinding"`
	SourceOrderRank             uint64                               `json:"sourceOrderRank"`
	Operation                   string                               `json:"operation"`
	SourceFingerprint           string                               `json:"sourceFingerprint"`
	ReaderSemanticsVersion      string                               `json:"readerSemanticsVersion"`
	ExpectedPriorSourceRevision int64                                `json:"expectedPriorSourceRevision"`
	ExpectedClaimCount          uint64                               `json:"expectedClaimCount"`
	ExpectedChunkCount          uint32                               `json:"expectedChunkCount"`
	DailyCoverage               []pluginsdk.UsageOwnershipDayRangeV1 `json:"dailyCoverage,omitempty"`
}

type sourceOwnershipClaimSink func(context.Context, sourceOwnershipClaimChunk) error
type sourceOwnershipManifestSink func(context.Context, []sourceOwnershipManifestEntry) error

type sourceOwnershipStreamResult struct {
	Targets                      map[string]sourceTargetResult
	PendingSealGenerationID      string `json:"-"`
	SourceCount                  uint64
	ManifestCount                uint64
	ClaimCount                   uint64
	ChunkCount                   uint64
	GenerationSize               uint64
	LegacyReconstructionRequired bool
	FailureStage                 string
	MetadataReaderRequests       uint64
	MetadataReaderElapsed        time.Duration
	ClaimReaderRequests          uint64
	ClaimReaderElapsed           time.Duration
	ClaimSpoolElapsed            time.Duration
	ClaimStageCalls              uint64
	ClaimStageElapsed            time.Duration
	ManifestStageCalls           uint64
	ManifestStageElapsed         time.Duration
}

type sourceReaderRequest struct {
	Provider            string               `json:"provider,omitempty"`
	MetadataOnly        bool                 `json:"metadataOnly,omitempty"`
	DiscoveryEntryLimit int                  `json:"discoveryEntryLimit,omitempty"`
	Targets             []sourceReaderTarget `json:"targets"`
}

type sourceReaderTarget struct {
	Key          string `json:"key"`
	TranscriptID string `json:"transcriptId"`
	// VibeStore marks the target as a Vibe unified-store probe: the reader
	// resolves root/<transcriptId> instead of scanning CLI transcripts.
	VibeStore bool `json:"vibeStore,omitempty"`
}

// readCombinedSourceReport uses the pinned reader embedded in production plugin
// binaries. The custom Tokscale command remains available to interactive
// reports, while retained import uses only the reader whose scope is enforced
// from Host-authorized transcript IDs.
func (p *plugin) readCombinedSourceReport(ctx context.Context, targets []pluginsdk.UsageCollectionTargetV1) (combinedSourceReport, error) {
	return runCombinedSourceReport(ctx, p.configuredCommand(ctx), p.sourceReaderRunner(reportPriorityCollector, reportTimeout), targets, embeddedSourceReader)
}

func (p *plugin) readCombinedImportSourceReport(ctx context.Context, targets []pluginsdk.UsageCollectionTargetV1) (combinedSourceReport, error) {
	return runCombinedSourceReaderWithBatchSize(ctx, p.configuredCommand(ctx), p.sourceReaderRunner(reportPriorityImport, importSourceReadBudget), targets, embeddedSourceReader, false, importSourceReaderBatchSize)
}

func (p *plugin) readSourceMetadata(ctx context.Context, targets []pluginsdk.UsageCollectionTargetV1) (combinedSourceReport, error) {
	return runCombinedSourceMetadata(ctx, p.configuredCommand(ctx), p.sourceReaderRunner(reportPriorityCollector, reportTimeout), targets, embeddedSourceReader)
}

func (p *plugin) readReconcileSourceReport(ctx context.Context, targets []pluginsdk.UsageCollectionTargetV1) (combinedSourceReport, error) {
	return runCombinedSourceReaderWithBatchSize(ctx, p.configuredCommand(ctx), p.sourceReaderRunner(reportPriorityReconcile, reconcileReadBudget), targets, embeddedSourceReader, false, reconcileSourceBatch)
}

func (p *plugin) readReconcileSourceMetadata(ctx context.Context, targets []pluginsdk.UsageCollectionTargetV1) (combinedSourceReport, error) {
	return runCombinedSourceReaderWithBatchSize(ctx, p.configuredCommand(ctx), p.sourceReaderRunner(reportPriorityReconcile, reportTimeout), targets, embeddedSourceReader, true, reconcileSourceBatch)
}

func (p *plugin) sourceReaderRunner(priority reportPriority, timeout time.Duration) runner {
	run := p.run
	if p.ownershipSourceRun != nil {
		run = p.ownershipSourceRun
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return p.reportCoordinator().runProcess(ctx, priority, timeout, run, name, args...)
	}
}

func runCombinedSourceReport(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []pluginsdk.UsageCollectionTargetV1,
	readerBinary []byte,
) (combinedSourceReport, error) {
	return runCombinedSourceReader(ctx, configuredCommand, run, targets, readerBinary, false)
}

func runCombinedSourceMetadata(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []pluginsdk.UsageCollectionTargetV1,
	readerBinary []byte,
) (combinedSourceReport, error) {
	return runCombinedSourceReader(ctx, configuredCommand, run, targets, readerBinary, true)
}

func runCombinedSourceReader(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []pluginsdk.UsageCollectionTargetV1,
	readerBinary []byte,
	metadataOnly bool,
) (combinedSourceReport, error) {
	return runCombinedSourceReaderWithBatchSize(ctx, configuredCommand, run, targets, readerBinary, metadataOnly, sourceReaderBatchSize)
}

func runCombinedSourceReaderWithBatchSize(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []pluginsdk.UsageCollectionTargetV1,
	readerBinary []byte,
	metadataOnly bool,
	batchSize int,
) (combinedSourceReport, error) {
	return runCombinedSourceReaderWithOptions(ctx, configuredCommand, run, targets, readerBinary, metadataOnly, batchSize, 0)
}

// runCombinedSourceReaderWithOptions optionally caps directory discovery for
// interactive toolbar estimates. Retained import and ownership reads keep the
// default unbounded traversal so large histories are not silently truncated.
func runCombinedSourceReaderWithOptions(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []pluginsdk.UsageCollectionTargetV1,
	readerBinary []byte,
	metadataOnly bool,
	batchSize int,
	discoveryEntryLimit int,
	provider ...string,
) (combinedSourceReport, error) {
	if len(targets) == 0 {
		return combinedSourceReport{Targets: map[string]sourceTargetResult{}}, nil
	}
	if configuredCommand != "" {
		return unsupportedCombinedReport(targets), nil
	}
	if len(readerBinary) == 0 {
		return unsupportedCombinedReport(targets), nil
	}
	if run == nil {
		return combinedSourceReport{}, errors.New("source reader runner is unavailable")
	}

	batches, err := sourceReaderBatches(targets, batchSize)
	if err != nil {
		return combinedSourceReport{}, err
	}
	if len(batches) == 0 {
		return unsupportedCombinedReport(targets), nil
	}

	tempDir, err := os.MkdirTemp("", "session-cost-source-")
	if err != nil {
		return combinedSourceReport{}, fmt.Errorf("creating source-reader scratch directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	readerPath := filepath.Join(tempDir, sourceReaderFilename())
	if err := os.WriteFile(readerPath, readerBinary, 0o700); err != nil {
		return combinedSourceReport{}, fmt.Errorf("staging source reader: %w", err)
	}

	combined := combinedSourceReport{
		Lifetime: []sessionModelEntry{},
		Daily:    []sessionModelEntry{},
		Targets:  make(map[string]sourceTargetResult),
	}
	for index, batch := range batches {
		request := sourceReaderRequest{
			MetadataOnly:        metadataOnly,
			DiscoveryEntryLimit: discoveryEntryLimit,
			Targets:             batch,
		}
		if len(provider) > 0 {
			request.Provider = provider[0]
		}
		encodedRequest, err := json.Marshal(request)
		if err != nil {
			return combinedSourceReport{}, fmt.Errorf("encoding source-reader request: %w", err)
		}
		if len(encodedRequest) > 8*1024*1024 {
			return combinedSourceReport{}, errors.New("source-reader request exceeds its size limit")
		}
		requestPath := filepath.Join(tempDir, fmt.Sprintf("request-%03d.json", index))
		if err := os.WriteFile(requestPath, encodedRequest, 0o600); err != nil {
			return combinedSourceReport{}, fmt.Errorf("staging source-reader request: %w", err)
		}

		output, err := run(ctx, readerPath, requestPath)
		if err != nil {
			if ctx.Err() != nil {
				return combinedSourceReport{}, ctx.Err()
			}
			return combinedSourceReport{}, fmt.Errorf("running pinned source reader: %w", err)
		}
		var report combinedSourceReport
		if err := json.Unmarshal(output, &report); err != nil {
			return combinedSourceReport{}, fmt.Errorf("parsing pinned source-reader output: %w", err)
		}
		if report.Lifetime == nil || report.Daily == nil || report.Targets == nil {
			return combinedSourceReport{}, errors.New("pinned source reader returned an incomplete report")
		}
		combined.Lifetime = append(combined.Lifetime, report.Lifetime...)
		combined.Daily = append(combined.Daily, report.Daily...)
		for key, result := range report.Targets {
			combined.Targets[key] = result
		}
	}
	return combined, nil
}

func sourceReaderBatches(targets []pluginsdk.UsageCollectionTargetV1, batchSize int) ([][]sourceReaderTarget, error) {
	if batchSize < 1 {
		return nil, errors.New("source reader batch size must be positive")
	}
	byTranscript := make(map[string][]sourceReaderTarget)
	order := make([]string, 0, len(targets))
	for _, target := range targets {
		if target.SessionID == nil || *target.SessionID == "" {
			continue
		}
		transcriptID := ""
		if target.ExternalSessionID != nil {
			transcriptID = *target.ExternalSessionID
		}
		if _, ok := byTranscript[transcriptID]; !ok {
			order = append(order, transcriptID)
		}
		byTranscript[transcriptID] = append(byTranscript[transcriptID], sourceReaderTarget{
			Key:          *target.SessionID,
			TranscriptID: transcriptID,
		})
	}

	batches := make([][]sourceReaderTarget, 0, (len(order)+batchSize-1)/batchSize)
	current := make([]sourceReaderTarget, 0, batchSize)
	for _, transcriptID := range order {
		group := byTranscript[transcriptID]
		if len(group) > batchSize {
			return nil, errors.New("source reader transcript has too many Host targets")
		}
		if len(current)+len(group) > batchSize {
			batches = append(batches, current)
			current = make([]sourceReaderTarget, 0, batchSize)
		}
		current = append(current, group...)
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches, nil
}

func unsupportedCombinedReport(targets []pluginsdk.UsageCollectionTargetV1) combinedSourceReport {
	results := make(map[string]sourceTargetResult, len(targets))
	for _, target := range targets {
		if target.SessionID == nil || *target.SessionID == "" {
			continue
		}
		results[*target.SessionID] = sourceTargetResult{Status: sourceTargetUnsupported}
	}
	return combinedSourceReport{
		Lifetime: []sessionModelEntry{},
		Daily:    []sessionModelEntry{},
		Targets:  results,
	}
}

func sourceReaderFilename() string {
	if runtime.GOOS == "windows" {
		return "session-cost-source-reader.exe"
	}
	return "session-cost-source-reader"
}

// vibeLiveStatus classifies the per-session Vibe reader probe.
type vibeLiveStatus string

const (
	// vibeLiveNotASession means no unified store exists for the transcript, so
	// the target is not a Vibe session and the CLI path applies unchanged.
	vibeLiveNotASession vibeLiveStatus = "not_a_vibe_session"
	// vibeLiveReady means the reader returned normalized entries for the store.
	vibeLiveReady vibeLiveStatus = "ready"
	// vibeLiveUnsupported means a store exists but its format is unknown; the
	// design fails closed as explicitly unavailable rather than guessing.
	vibeLiveUnsupported vibeLiveStatus = "unsupported"
	// vibeLiveReadFailed means a store exists but its records are incomplete
	// (rotated journal, unreadable records); it fails closed as explicitly
	// unavailable instead of falling back to a CLI that cannot read it.
	vibeLiveReadFailed vibeLiveStatus = "read_failed"
)

// probeVibeSession asks the embedded reader about one ACP session id. The
// store directory is root/<transcriptID> and the reader's entries key on the
// same id, so sessionMatches attributes them unchanged. Sessions without a
// store never spawn the reader process, so non-Vibe targets keep their
// existing CLI behavior and cost nothing extra.
func probeVibeSession(ctx context.Context, run runner, readerBinary []byte, transcriptID string) ([]sessionModelEntry, vibeLiveStatus, error) {
	if _, err := uuid.Parse(transcriptID); err != nil {
		return nil, vibeLiveNotASession, nil
	}
	root, err := vibeUnifiedRoot()
	if err != nil {
		return nil, vibeLiveNotASession, err
	}
	if info, statErr := os.Stat(filepath.Join(root, transcriptID)); statErr != nil || !info.IsDir() {
		return nil, vibeLiveNotASession, nil
	}
	if len(readerBinary) == 0 {
		return nil, vibeLiveUnsupported, errors.New("embedded source reader is unavailable")
	}
	if run == nil {
		return nil, vibeLiveUnsupported, errors.New("source reader runner is unavailable")
	}
	tempDir, err := os.MkdirTemp("", "session-cost-vibe-probe-")
	if err != nil {
		return nil, vibeLiveUnsupported, fmt.Errorf("creating vibe probe scratch directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	readerPath := filepath.Join(tempDir, sourceReaderFilename())
	if err := os.WriteFile(readerPath, readerBinary, 0o700); err != nil {
		return nil, vibeLiveUnsupported, fmt.Errorf("staging source reader: %w", err)
	}
	request := sourceReaderRequest{Targets: []sourceReaderTarget{{Key: "live", TranscriptID: transcriptID, VibeStore: true}}}
	encodedRequest, err := json.Marshal(request)
	if err != nil {
		return nil, vibeLiveUnsupported, fmt.Errorf("encoding vibe probe request: %w", err)
	}
	requestPath := filepath.Join(tempDir, "request.json")
	if err := os.WriteFile(requestPath, encodedRequest, 0o600); err != nil {
		return nil, vibeLiveUnsupported, fmt.Errorf("staging vibe probe request: %w", err)
	}

	output, err := run(ctx, readerPath, requestPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, vibeLiveNotASession, ctx.Err()
		}
		return nil, vibeLiveNotASession, fmt.Errorf("running pinned source reader: %w", err)
	}
	var report combinedSourceReport
	if err := json.Unmarshal(output, &report); err != nil {
		return nil, vibeLiveNotASession, fmt.Errorf("parsing pinned source-reader output: %w", err)
	}
	if report.Lifetime == nil || report.Targets == nil {
		return nil, vibeLiveNotASession, errors.New("pinned source reader returned an incomplete report")
	}
	switch result, ok := report.Targets["live"]; {
	case !ok:
		return nil, vibeLiveNotASession, errors.New("pinned source reader returned no target result")
	case result.Status == sourceTargetReady:
		return report.Lifetime, vibeLiveReady, nil
	case result.Status == sourceTargetUnsupported:
		return nil, vibeLiveUnsupported, nil
	case result.Status == sourceTargetReadFailed:
		return nil, vibeLiveReadFailed, nil
	default:
		return nil, vibeLiveNotASession, nil
	}
}

// vibeUnifiedRoot resolves the Vibe unified-store root the same way the
// reader does: $VIBE_HOME when set, otherwise ~/.vibe, plus
// logs/session/unified.
func vibeUnifiedRoot() (string, error) {
	home := os.Getenv("VIBE_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving home directory: %w", err)
		}
		home = filepath.Join(userHome, ".vibe")
	}
	return filepath.Join(home, "logs", "session", "unified"), nil
}

// isVibeStoreDir reports whether the transcript resolves to a Vibe
// unified-store directory. Probe failures read as "not a Vibe store" so the
// codex scanning path is unchanged on machines without a Vibe home.
func isVibeStoreDir(transcriptID string) bool {
	root, err := vibeUnifiedRoot()
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(root, transcriptID))
	return err == nil && info.IsDir()
}

type sourceOwnershipSource struct {
	client                string
	key                   string
	transcriptID          string
	handle                []byte
	bindings              []string
	bindingSet            map[string]struct{}
	admittedByBinding     map[string]bool
	priorByBinding        map[string]sourceOwnershipPriorSource
	coverageByBinding     map[string][]pluginsdk.UsageOwnershipDayRangeV1
	forceReplaceByBinding map[string]bool
	members               []sourceOwnershipTarget
	metadata              sourceTargetResult
	rank                  uint64
	readable              bool
	preserveOnly          bool
	omitUnverified        bool
	// vibeStore marks a transcript that resolves to a Vibe unified-store
	// directory; the reader reads it as a Vibe store instead of scanning
	// codex transcript roots.
	vibeStore bool
}

type sourceOwnershipClaimCounts struct {
	claims uint64
	chunks uint64
}

func streamCombinedSourceOwnershipClaims(
	ctx context.Context,
	configuredCommand string,
	run runner,
	targets []sourceOwnershipTarget,
	readerBinary []byte,
	namespaceKey []byte,
	metadataBatchSize int,
	onClaims sourceOwnershipClaimSink,
	onManifest sourceOwnershipManifestSink,
	batches ...*importBatch,
) (result sourceOwnershipStreamResult, returnErr error) {
	result = sourceOwnershipStreamResult{Targets: make(map[string]sourceTargetResult, len(targets))}
	var batch *importBatch
	if len(batches) > 0 {
		batch = batches[0]
	}
	stage := "source_inventory"
	failureStage := ""
	defer func() {
		if returnErr != nil {
			if failureStage != "" {
				stage = failureStage
			}
			result.FailureStage = stage
		}
	}()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(namespaceKey) != 32 {
		return result, errors.New("source ownership namespace key must be 32 bytes")
	}
	if metadataBatchSize < 1 || metadataBatchSize > sourceOwnershipMetadataLimit {
		return result, errors.New("source ownership metadata batch size is outside its limit")
	}
	if len(targets) == 0 {
		return result, nil
	}
	readerUnavailable := configuredCommand != "" || len(readerBinary) == 0
	if !readerUnavailable && run == nil {
		return result, errors.New("source reader runner is unavailable")
	}
	if onClaims == nil || onManifest == nil {
		return result, errors.New("source ownership stream callbacks are required")
	}

	sources, err := sourceOwnershipSources(targets, result.Targets)
	if err != nil {
		return result, err
	}
	if len(sources) == 0 {
		return result, nil
	}
	if len(sources) > sourceOwnershipMaxSources {
		return result, errors.New("source ownership inventory exceeds its source limit")
	}
	if readerUnavailable {
		for _, source := range sources {
			source.metadata.Status = sourceTargetUnsupported
		}
	}
	manifestRows := 0
	for _, source := range sources {
		manifestRows += len(source.bindings)
		if manifestRows > sourceOwnershipMaxManifestRows {
			return result, errors.New("source ownership inventory exceeds its manifest limit")
		}
	}
	manifestPages := (manifestRows + sourceOwnershipManifestPage - 1) / sourceOwnershipManifestPage
	if manifestPages > sourceOwnershipMaxManifestPages {
		return result, errors.New("source ownership inventory exceeds its manifest page limit")
	}

	tempDir, err := os.MkdirTemp("", "session-cost-ownership-")
	if err != nil {
		return result, fmt.Errorf("creating ownership reader scratch directory: %w", err)
	}
	defer os.RemoveAll(tempDir)
	stage = "reader_scratch"
	readerPath := filepath.Join(tempDir, sourceReaderFilename())
	if !readerUnavailable {
		if err := os.WriteFile(readerPath, readerBinary, 0o700); err != nil {
			return result, fmt.Errorf("staging ownership source reader: %w", err)
		}
	}

	readableSources := make([]*sourceOwnershipSource, 0, len(sources))
	for _, source := range sources {
		if !readerUnavailable && !source.preserveOnly {
			readableSources = append(readableSources, source)
		}
	}
	for start, requestIndex := 0, 0; start < len(readableSources); requestIndex++ {
		stage = "reader_metadata"
		if err := ctx.Err(); err != nil {
			return result, err
		}
		end := start + metadataBatchSize
		if end > len(readableSources) {
			end = len(readableSources)
		}
		targetsBatch := make([]sourceOwnershipReaderTarget, 0, end-start)
		for _, source := range readableSources[start:end] {
			targetsBatch = append(targetsBatch, sourceOwnershipReaderTarget{
				Client:                source.client,
				Key:                   source.key,
				TranscriptID:          source.transcriptID,
				OwnershipSourceHandle: sourceOwnershipByteArray(source.handle),
				VibeStore:             source.vibeStore,
			})
		}
		request := sourceOwnershipReaderRequest{
			MetadataOnly:       true,
			ClaimStreamVersion: sourceOwnershipClaimVersion,
			NamespaceKey:       sourceOwnershipByteArray(namespaceKey),
			Targets:            targetsBatch,
		}
		requestStarted := time.Now()
		response, err := runSourceOwnershipReaderRequest(ctx, run, readerPath, tempDir, requestIndex, request, 8<<20)
		result.MetadataReaderRequests++
		result.MetadataReaderElapsed += time.Since(requestStarted)
		if err != nil {
			return result, err
		}
		for _, source := range readableSources[start:end] {
			metadataWire, ok := response.Targets[source.key]
			if !ok {
				return result, errors.New("source reader omitted an inventory target")
			}
			metadataHandle, err := sourceOwnershipBytesFromArray(metadataWire.OwnershipSourceHandle)
			if err != nil {
				return result, err
			}
			if len(metadataHandle) != 32 {
				return result, errors.New("source reader returned an invalid source handle")
			}
			if len(source.handle) != 0 && !bytesEqual(source.handle, metadataHandle) {
				return result, errors.New("source reader source handle differs from Host metadata")
			}
			source.handle = append(source.handle[:0], metadataHandle...)
			source.metadata = sourceTargetResult{
				Status:         metadataWire.Status,
				Fingerprint:    metadataWire.Fingerprint,
				SourceOrderKey: metadataWire.SourceOrderKey,
			}
		}
		start = end
		if err := batch.progress(ctx, "inventory", end, len(readableSources), result); err != nil {
			return result, err
		}
	}
	stage = "source_order"
	if err := assignSourceOwnershipRanks(sources); err != nil {
		return result, err
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].rank != sources[j].rank {
			return sources[i].rank < sources[j].rank
		}
		return bytesCompare(sources[i].handle, sources[j].handle) < 0
	})
	seenHandles := make(map[string]string, len(sources))
	for _, source := range sources {
		if source.metadata.Status != sourceTargetReady && len(source.priorByBinding) == 0 {
			for _, member := range source.members {
				result.Targets[member.SessionID] = sourceTargetResult{Status: source.metadata.Status}
			}
			continue
		}
		if len(source.handle) != 32 {
			return result, errors.New("source ownership inventory contains an invalid source handle")
		}
		handleKey := string(source.handle)
		if previous, ok := seenHandles[handleKey]; ok && previous != source.transcriptID {
			return result, errors.New("source ownership handle collision in authorized inventory")
		}
		seenHandles[handleKey] = source.transcriptID
	}

	manifestBatch := make([]sourceOwnershipManifestEntry, 0, sourceOwnershipManifestPage)
	manifestPageCount := uint64(0)
	flushManifests := func() error {
		if len(manifestBatch) == 0 {
			return nil
		}
		stage = "manifest_stage"
		if err := ctx.Err(); err != nil {
			return err
		}
		encoded, err := json.Marshal(manifestBatch)
		if err != nil {
			return fmt.Errorf("encoding source ownership manifest page: %w", err)
		}
		if len(encoded) > sourceOwnershipMaxChunkBytes {
			return errors.New("source ownership manifest page exceeds its size limit")
		}
		if manifestPageCount >= sourceOwnershipMaxManifestPages {
			return errors.New("source ownership manifest page limit exceeded")
		}
		if err := addSourceOwnershipGenerationBytes(&result, uint64(len(encoded))); err != nil {
			return err
		}
		manifestStarted := time.Now()
		result.ManifestStageCalls++
		if err := onManifest(ctx, manifestBatch); err != nil {
			result.ManifestStageElapsed += time.Since(manifestStarted)
			failureStage = "manifest_stage"
			return err
		}
		result.ManifestStageElapsed += time.Since(manifestStarted)
		manifestPageCount++
		result.ManifestCount += uint64(len(manifestBatch))
		manifestBatch = make([]sourceOwnershipManifestEntry, 0, sourceOwnershipManifestPage)
		return nil
	}

	if batch != nil && len(batch.cursor.Rows) > len(sources) {
		return result, errInventoryChanged
	}
	for sourceIndex, source := range sources {
		stage = "reader_claims"
		if err := ctx.Err(); err != nil {
			return result, err
		}
		counts := make(map[string]sourceOwnershipClaimCounts, len(source.bindings))
		metadata := source.metadata
		replaceBindings := make(map[string]struct{}, len(source.bindings))
		for _, binding := range source.bindings {
			if !source.canPreserveBinding(binding) {
				replaceBindings[binding] = struct{}{}
			}
		}
		before := result.GenerationSize
		replay := batch != nil && sourceIndex < len(batch.cursor.Rows)
		if replay {
			var restoreErr error
			counts, restoreErr = batch.cursor.restore(sourceIndex, source, &result)
			if restoreErr != nil {
				return result, restoreErr
			}
		} else if !source.preserveOnly && metadata.Status == sourceTargetReady && len(replaceBindings) > 0 {
			spoolPath := filepath.Join(tempDir, fmt.Sprintf("claims-%08d.ndjson", sourceIndex))
			rank := source.rank
			request := sourceOwnershipReaderRequest{
				ClaimStreamVersion: sourceOwnershipClaimVersion,
				NamespaceKey:       sourceOwnershipByteArray(namespaceKey),
				ClaimOutputPath:    spoolPath,
				Targets: []sourceOwnershipReaderTarget{{
					Client:                source.client,
					Key:                   source.key,
					TranscriptID:          source.transcriptID,
					SubjectBindings:       sourceOwnershipBindings(replaceBindings, source.bindings),
					OwnershipSourceHandle: sourceOwnershipByteArray(source.handle),
					SourceOrderRank:       &rank,
					VibeStore:             source.vibeStore,
				}},
			}
			requestStarted := time.Now()
			response, err := runSourceOwnershipReaderRequest(ctx, run, readerPath, tempDir, len(sources)+sourceIndex, request, 1<<20)
			result.ClaimReaderRequests++
			result.ClaimReaderElapsed += time.Since(requestStarted)
			if err != nil {
				return result, err
			}
			fullWire, ok := response.Targets[source.key]
			if !ok {
				return result, errors.New("source reader omitted a claim target")
			}
			fullHandle, err := sourceOwnershipBytesFromArray(fullWire.OwnershipSourceHandle)
			if err != nil {
				return result, err
			}
			if len(fullHandle) != 32 || !bytesEqual(fullHandle, source.handle) {
				return result, errors.New("source reader claim handle differs from inventory")
			}
			full := sourceTargetResult{
				Status:      fullWire.Status,
				Fingerprint: fullWire.Fingerprint,
			}
			if full.Status == sourceTargetReady && metadata.Fingerprint != "" && full.Fingerprint != metadata.Fingerprint {
				return result, errors.New("source changed between inventory and claim reads")
			}
			if full.Status != sourceTargetReady {
				if len(source.priorByBinding) == 0 {
					source.omitUnverified = true
					if err := compactRanksAfterOmittedOwnershipSource(sources, sourceIndex, source.rank); err != nil {
						return result, err
					}
				} else {
					for _, prior := range source.priorByBinding {
						if prior.SourceOrderRank != source.rank {
							return result, errors.New("source became unreadable and its prior rank cannot be preserved")
						}
					}
				}
			}
			metadata = full
			if full.Status == sourceTargetReady {
				stage = "claim_spool"
				info, err := os.Stat(spoolPath)
				if err != nil {
					return result, fmt.Errorf("reading source claim spool: %w", err)
				}
				if info.Size() < 0 || uint64(info.Size()) != response.ClaimBytes {
					return result, errors.New("source reader claim spool size does not match its response")
				}
				if response.ClaimBytes > sourceOwnershipMaxGeneration {
					return result, errors.New("source claim spool exceeds its 512 MiB limit")
				}
				spoolStarted := time.Now()
				counts, err = streamSourceOwnershipClaimSpool(ctx, spoolPath, source, replaceBindings, response.ClaimCount, response.ClaimBytes, &result, func(stageCtx context.Context, chunk sourceOwnershipClaimChunk) error {
					started := time.Now()
					result.ClaimStageCalls++
					sinkErr := onClaims(stageCtx, chunk)
					result.ClaimStageElapsed += time.Since(started)
					if sinkErr != nil {
						failureStage = "claim_stage"
					}
					return sinkErr
				})
				result.ClaimSpoolElapsed += time.Since(spoolStarted)
				if err != nil {
					return result, err
				}
				if err := os.Remove(spoolPath); err != nil {
					return result, fmt.Errorf("removing source ownership claim spool: %w", err)
				}
			} else if response.ClaimCount != 0 || response.ClaimBytes != 0 {
				return result, errors.New("source reader returned claims for an unreadable source")
			}
		}
		if batch != nil && !replay && len(batch.cursor.Rows) == sourceIndex && metadata.Status == source.metadata.Status {
			batch.cursor.record(source, counts, result.GenerationSize-before)
		}
		if !replay {
			if err := batch.progress(ctx, "reading", sourceIndex+1, len(sources), result); err != nil {
				return result, err
			}
		}
		for _, member := range source.members {
			result.Targets[member.SessionID] = sourceTargetResult{
				Status:                metadata.Status,
				Fingerprint:           metadata.Fingerprint,
				OwnershipSourceHandle: append([]byte(nil), source.handle...),
				SourceOrderRank:       uint64Pointer(source.rank),
			}
		}
		for _, binding := range source.bindings {
			stage = "manifest_stage"
			if source.omitUnverified {
				continue
			}
			prior, hasPrior := source.priorByBinding[binding]
			operation := "replace"
			fingerprint := metadata.Fingerprint
			rank := source.rank
			expectedPriorRevision := int64(0)
			count := counts[binding]
			if hasPrior {
				expectedPriorRevision = prior.SourceRevision
			}
			semantics := source.readerSemantics()
			dailyCoverage := append([]pluginsdk.UsageOwnershipDayRangeV1(nil), source.coverageByBinding[binding]...)
			if source.canPreserveBinding(binding) {
				operation = "preserve"
				fingerprint = prior.SourceFingerprint
				semantics = prior.ReaderSemanticsVersion
				count = sourceOwnershipClaimCounts{}
			} else if source.preserveOnly || metadata.Status != sourceTargetReady {
				if !hasPrior {
					continue
				}
				operation = "preserve"
				fingerprint = prior.SourceFingerprint
				semantics = prior.ReaderSemanticsVersion
				rank = prior.SourceOrderRank
				count = sourceOwnershipClaimCounts{}
				dailyCoverage = nil
			} else if fingerprint == "" {
				return result, errors.New("ready source ownership target has no fingerprint")
			}
			if operation == "preserve" && (source.preserveOnly || metadata.Status != sourceTargetReady) {
				rank = prior.SourceOrderRank
			}
			if count.chunks > math.MaxUint32 {
				return result, errors.New("source ownership chunk count exceeds its manifest field")
			}
			entry := sourceOwnershipManifestEntry{
				SourceHandle:                append([]byte(nil), source.handle...),
				SubjectBinding:              binding,
				SourceOrderRank:             rank,
				Operation:                   operation,
				SourceFingerprint:           fingerprint,
				ReaderSemanticsVersion:      semantics,
				ExpectedPriorSourceRevision: expectedPriorRevision,
				ExpectedClaimCount:          count.claims,
				ExpectedChunkCount:          uint32(count.chunks),
				DailyCoverage:               dailyCoverage,
			}
			manifestBatch = append(manifestBatch, entry)
			if len(manifestBatch) == sourceOwnershipManifestPage {
				if err := flushManifests(); err != nil {
					return result, err
				}
			}
			if _, ok := seenHandles[string(source.handle)]; ok {
				result.SourceCount++
				delete(seenHandles, string(source.handle))
			}
		}
	}
	if err := flushManifests(); err != nil {
		return result, err
	}
	return result, nil
}

func compactRanksAfterOmittedOwnershipSource(sources []*sourceOwnershipSource, sourceIndex int, omittedRank uint64) error {
	for _, source := range sources[sourceIndex+1:] {
		if !source.readable {
			if len(source.priorByBinding) > 0 && priorRankForSource(source) > omittedRank {
				return errors.New("source order cannot be proved while omitting an unreadable source before a preserved source")
			}
			continue
		}
		if source.rank <= omittedRank {
			return errors.New("source ownership ranks are not in deterministic order")
		}
		source.rank--
	}
	return nil
}

func sourceOwnershipSources(targets []sourceOwnershipTarget, results map[string]sourceTargetResult) ([]*sourceOwnershipSource, error) {
	byTranscript := make(map[string]*sourceOwnershipSource)
	byHandle := make(map[string]*sourceOwnershipSource)
	for _, target := range targets {
		if target.SessionID == "" {
			continue
		}
		if len(target.OwnershipSourceHandle) != 0 && len(target.OwnershipSourceHandle) != 32 {
			return nil, errors.New("Host source handle must be 32 bytes")
		}
		if target.PriorOwnershipSource != nil {
			prior := target.PriorOwnershipSource
			if prior.SourceRevision < 1 || prior.SourceFingerprint == "" || prior.ReaderSemanticsVersion == "" {
				return nil, errors.New("Host prior source metadata is incomplete")
			}
		}
		if target.SubjectBinding == "" {
			return nil, errors.New("authorized source target is missing its Host binding")
		}
		lowerID := strings.ToLower(target.TranscriptID)
		parsed, parseErr := uuid.Parse(lowerID)
		readable := parseErr == nil && parsed.String() == lowerID
		transcriptID := parsed.String()
		if target.Client != "" && target.Client != "codex" {
			transcriptID = target.TranscriptID
			readable = target.Client != "unsupported" && len(target.OwnershipSourceHandle) == 32 &&
				transcriptID != "" && len(transcriptID) <= 1024 && strings.TrimSpace(transcriptID) == transcriptID &&
				!strings.ContainsAny(transcriptID, "\x00\r\n")
		}
		if !readable {
			if len(target.OwnershipSourceHandle) != 32 || target.PriorOwnershipSource == nil {
				results[target.SessionID] = sourceTargetResult{Status: sourceTargetUnsupported}
				continue
			}
			source := byHandle[string(target.OwnershipSourceHandle)]
			if source == nil {
				source = &sourceOwnershipSource{
					handle:                append([]byte(nil), target.OwnershipSourceHandle...),
					bindingSet:            make(map[string]struct{}),
					priorByBinding:        make(map[string]sourceOwnershipPriorSource),
					coverageByBinding:     make(map[string][]pluginsdk.UsageOwnershipDayRangeV1),
					forceReplaceByBinding: make(map[string]bool),
					admittedByBinding:     make(map[string]bool),
					preserveOnly:          true,
					metadata:              sourceTargetResult{Status: sourceTargetUnsupported},
				}
				byHandle[string(source.handle)] = source
			}
			if err := addSourceOwnershipMember(source, target); err != nil {
				return nil, err
			}
			continue
		}
		identity := transcriptID
		if target.Client != "" && target.Client != "codex" {
			identity = target.Client + "\x00" + transcriptID
		}
		source := byTranscript[identity]
		if source == nil {
			source = &sourceOwnershipSource{
				client:                target.Client,
				transcriptID:          transcriptID,
				bindingSet:            make(map[string]struct{}),
				priorByBinding:        make(map[string]sourceOwnershipPriorSource),
				coverageByBinding:     make(map[string][]pluginsdk.UsageOwnershipDayRangeV1),
				forceReplaceByBinding: make(map[string]bool),
				admittedByBinding:     make(map[string]bool),
				vibeStore:             isVibeStoreDir(transcriptID),
			}
			byTranscript[identity] = source
		}
		if len(target.OwnershipSourceHandle) != 0 {
			if len(source.handle) != 0 && !bytesEqual(source.handle, target.OwnershipSourceHandle) {
				return nil, errors.New("authorized aliases have conflicting source handles")
			}
			source.handle = append(source.handle[:0], target.OwnershipSourceHandle...)
			if preserveSource := byHandle[string(source.handle)]; preserveSource != nil && preserveSource != source {
				if preserveSource.transcriptID != "" && (preserveSource.transcriptID != transcriptID || preserveSource.client != source.client) {
					return nil, errors.New("source handle maps to multiple transcript identities")
				}
				if err := mergeSourceOwnershipSource(source, preserveSource); err != nil {
					return nil, err
				}
				delete(byHandle, string(source.handle))
			}
			byHandle[string(source.handle)] = source
		}
		if err := addSourceOwnershipMember(source, target); err != nil {
			return nil, err
		}
	}
	sources := make([]*sourceOwnershipSource, 0, len(byTranscript)+len(byHandle))
	seen := make(map[*sourceOwnershipSource]struct{}, len(byTranscript)+len(byHandle))
	for _, source := range byTranscript {
		seen[source] = struct{}{}
		sources = append(sources, source)
	}
	for _, source := range byHandle {
		if _, ok := seen[source]; ok {
			continue
		}
		sources = append(sources, source)
	}
	for _, source := range sources {
		sort.Strings(source.bindings)
		sort.Slice(source.members, func(i, j int) bool {
			if source.members[i].SubjectBinding != source.members[j].SubjectBinding {
				return source.members[i].SubjectBinding < source.members[j].SubjectBinding
			}
			return source.members[i].SessionID < source.members[j].SessionID
		})
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].client != sources[j].client {
			return sources[i].client < sources[j].client
		}
		if sources[i].transcriptID != sources[j].transcriptID {
			return sources[i].transcriptID < sources[j].transcriptID
		}
		if sources[i].preserveOnly != sources[j].preserveOnly {
			return !sources[i].preserveOnly
		}
		left, right := priorRankForSource(sources[i]), priorRankForSource(sources[j])
		if left != right {
			return left < right
		}
		return bytesCompare(sources[i].handle, sources[j].handle) < 0
	})
	for index, source := range sources {
		source.key = fmt.Sprintf("source-%08d", index)
	}
	return sources, nil
}

func addSourceOwnershipMember(source *sourceOwnershipSource, target sourceOwnershipTarget) error {
	source.members = append(source.members, target)
	if _, ok := source.bindingSet[target.SubjectBinding]; !ok {
		source.bindings = append(source.bindings, target.SubjectBinding)
		source.bindingSet[target.SubjectBinding] = struct{}{}
	}
	source.admittedByBinding[target.SubjectBinding] = source.admittedByBinding[target.SubjectBinding] || target.PriorOwnershipSource == nil || target.Admitted
	if target.PriorOwnershipSource != nil {
		prior := *target.PriorOwnershipSource
		if existing, ok := source.priorByBinding[target.SubjectBinding]; ok && existing != prior {
			return errors.New("authorized source membership has conflicting prior metadata")
		}
		source.priorByBinding[target.SubjectBinding] = prior
	}
	coverage, err := mergeOwnershipDayRanges(source.coverageByBinding[target.SubjectBinding], target.DailyCoverage)
	if err != nil {
		return err
	}
	source.coverageByBinding[target.SubjectBinding] = coverage
	source.forceReplaceByBinding[target.SubjectBinding] = source.forceReplaceByBinding[target.SubjectBinding] || target.ForceReplace
	return nil
}

func mergeSourceOwnershipSource(destination, source *sourceOwnershipSource) error {
	if len(destination.handle) != 0 && len(source.handle) != 0 && !bytesEqual(destination.handle, source.handle) {
		return errors.New("authorized source aliases have conflicting source handles")
	}
	if destination.transcriptID != "" && source.transcriptID != "" && destination.transcriptID != source.transcriptID {
		return errors.New("source handle maps to multiple transcript identities")
	}
	if destination.transcriptID == "" {
		destination.transcriptID = source.transcriptID
	}
	if len(destination.handle) == 0 {
		destination.handle = append(destination.handle[:0], source.handle...)
	}
	destination.vibeStore = destination.vibeStore || source.vibeStore
	for _, binding := range source.bindings {
		if _, ok := destination.bindingSet[binding]; !ok {
			destination.bindingSet[binding] = struct{}{}
			destination.bindings = append(destination.bindings, binding)
		}
	}
	for binding, prior := range source.priorByBinding {
		if existing, ok := destination.priorByBinding[binding]; ok && existing != prior {
			return errors.New("authorized source membership has conflicting prior metadata")
		}
		destination.priorByBinding[binding] = prior
	}
	for binding, coverage := range source.coverageByBinding {
		merged, err := mergeOwnershipDayRanges(destination.coverageByBinding[binding], coverage)
		if err != nil {
			return err
		}
		destination.coverageByBinding[binding] = merged
	}
	for binding, force := range source.forceReplaceByBinding {
		destination.forceReplaceByBinding[binding] = destination.forceReplaceByBinding[binding] || force
	}
	for binding, admitted := range source.admittedByBinding {
		destination.admittedByBinding[binding] = destination.admittedByBinding[binding] || admitted
	}
	destination.members = append(destination.members, source.members...)
	return nil
}

func (source *sourceOwnershipSource) canPreserveBinding(binding string) bool {
	prior, ok := source.priorByBinding[binding]
	if ok && !source.admittedByBinding[binding] {
		return true
	}
	return ok && source.metadata.Status == sourceTargetReady && !source.forceReplaceByBinding[binding] &&
		source.metadata.Fingerprint != "" && source.metadata.Fingerprint == prior.SourceFingerprint &&
		source.readerSemantics() == prior.ReaderSemanticsVersion
}

func (source *sourceOwnershipSource) readerSemantics() string {
	if source.vibeStore {
		return vibeOwnershipReaderSemantics
	}
	return sourceOwnershipReaderSemantics
}

func sourceOwnershipBindings(selected map[string]struct{}, ordered []string) []string {
	bindings := make([]string, 0, len(selected))
	for _, binding := range ordered {
		if _, ok := selected[binding]; ok {
			bindings = append(bindings, binding)
		}
	}
	return bindings
}

func priorRankForSource(source *sourceOwnershipSource) uint64 {
	for _, prior := range source.priorByBinding {
		return prior.SourceOrderRank
	}
	return math.MaxUint64
}

func assignSourceOwnershipRanks(sources []*sourceOwnershipSource) error {
	readable := make([]*sourceOwnershipSource, 0, len(sources))
	reserved := make([]*sourceOwnershipSource, 0, len(sources))
	for _, source := range sources {
		if source.preserveOnly {
			reserved = append(reserved, source)
			continue
		}
		if source.metadata.Status == "" {
			return errors.New("source reader returned an empty target status")
		}
		if source.metadata.Status == sourceTargetReady {
			if source.metadata.SourceOrderKey == nil || source.metadata.SourceOrderKey.PathOrderKey == "" {
				return errors.New("ready source ownership target has no deterministic source order key")
			}
			readable = append(readable, source)
			continue
		}
		if len(source.priorByBinding) > 0 {
			reserved = append(reserved, source)
		}
	}
	orderReadable := func() {
		sort.Slice(readable, func(i, j int) bool {
			left, right := readable[i].metadata.SourceOrderKey, readable[j].metadata.SourceOrderKey
			if left != nil && right != nil {
				if left.RootOrder != right.RootOrder {
					return left.RootOrder < right.RootOrder
				}
				if left.PathOrderKey != right.PathOrderKey {
					return left.PathOrderKey < right.PathOrderKey
				}
			}
			return readable[i].transcriptID < readable[j].transcriptID
		})
	}
	orderReadable()
	for index := 1; index < len(readable); index++ {
		left, right := readable[index-1].metadata.SourceOrderKey, readable[index].metadata.SourceOrderKey
		if left.RootOrder == right.RootOrder && left.PathOrderKey == right.PathOrderKey {
			return errors.New("distinct source ownership handles share a source order key")
		}
	}
	if len(reserved) == 0 {
		for index, source := range readable {
			source.rank = uint64(index)
			source.readable = true
		}
		return nil
	}

	all := append(append([]*sourceOwnershipSource(nil), readable...), reserved...)
	priorRanks := make(map[uint64]string, len(all))
	for _, source := range all {
		if len(source.priorByBinding) == 0 {
			return errors.New("source ownership order cannot be proved while preserving a hidden prior source")
		}
		rank := priorRankForSource(source)
		for _, prior := range source.priorByBinding {
			if prior.SourceOrderRank != rank {
				return errors.New("source ownership aliases disagree on their prior rank")
			}
		}
		if rank >= uint64(len(all)) {
			return errors.New("source ownership prior ranks are not contiguous")
		}
		if previous, ok := priorRanks[rank]; ok && previous != string(source.handle) {
			return errors.New("source ownership prior ranks collide")
		}
		priorRanks[rank] = string(source.handle)
	}
	for rank := uint64(0); rank < uint64(len(all)); rank++ {
		if _, ok := priorRanks[rank]; !ok {
			return errors.New("source ownership prior ranks are not contiguous")
		}
	}
	var previous uint64
	for index, source := range readable {
		rank := priorRankForSource(source)
		if index > 0 && rank <= previous {
			return errors.New("current readable order conflicts with hidden prior source ranks")
		}
		previous = rank
		source.rank = rank
		source.readable = true
	}
	for _, source := range reserved {
		source.rank = priorRankForSource(source)
	}
	return nil
}

func runSourceOwnershipReaderRequest(
	ctx context.Context,
	run runner,
	readerPath string,
	tempDir string,
	requestIndex int,
	request sourceOwnershipReaderRequest,
	maxResponseBytes int,
) (sourceOwnershipReaderResponse, error) {
	if err := ctx.Err(); err != nil {
		return sourceOwnershipReaderResponse{}, err
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return sourceOwnershipReaderResponse{}, fmt.Errorf("encoding source ownership reader request: %w", err)
	}
	if len(encoded) > 8<<20 {
		return sourceOwnershipReaderResponse{}, errors.New("source ownership reader request exceeds its size limit")
	}
	requestPath := filepath.Join(tempDir, fmt.Sprintf("ownership-request-%08d.json", requestIndex))
	if err := os.WriteFile(requestPath, encoded, 0o600); err != nil {
		return sourceOwnershipReaderResponse{}, fmt.Errorf("staging source ownership reader request: %w", err)
	}
	defer os.Remove(requestPath)
	output, err := run(ctx, readerPath, requestPath)
	if err != nil {
		if ctx.Err() != nil {
			return sourceOwnershipReaderResponse{}, ctx.Err()
		}
		return sourceOwnershipReaderResponse{}, fmt.Errorf("running pinned source ownership reader: %w", err)
	}
	if len(output) > maxResponseBytes {
		return sourceOwnershipReaderResponse{}, errors.New("source ownership reader response exceeds its size limit")
	}
	var response sourceOwnershipReaderResponse
	if err := json.Unmarshal(output, &response); err != nil {
		return sourceOwnershipReaderResponse{}, fmt.Errorf("parsing pinned source ownership reader response: %w", err)
	}
	if response.ClaimStreamVersion != sourceOwnershipClaimVersion || response.Targets == nil {
		return sourceOwnershipReaderResponse{}, errors.New("pinned source ownership reader returned an incomplete response")
	}
	return response, nil
}

func streamSourceOwnershipClaimSpool(
	ctx context.Context,
	path string,
	source *sourceOwnershipSource,
	replaceBindings map[string]struct{},
	expectedClaims uint64,
	expectedBytes uint64,
	result *sourceOwnershipStreamResult,
	onClaims sourceOwnershipClaimSink,
) (map[string]sourceOwnershipClaimCounts, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening source ownership claim spool: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), sourceOwnershipMaxChunkBytes)
	allowedBindings := replaceBindings
	counts := make(map[string]sourceOwnershipClaimCounts, len(source.bindings))
	chunk := sourceOwnershipClaimChunk{
		OwnershipSourceHandle: append([]byte(nil), source.handle...),
		Claims:                make([]sourceOwnershipClaim, 0, sourceOwnershipMaxChunkRows),
	}
	lastBinding := ""
	var claimCount uint64
	flush := func() error {
		if len(chunk.Claims) == 0 {
			return nil
		}
		chunk.ChunkIndex = counts[chunk.SubjectBinding].chunks
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return fmt.Errorf("encoding source ownership claim chunk: %w", err)
		}
		if len(encoded) > sourceOwnershipMaxChunkBytes {
			return errors.New("source ownership claim chunk exceeds its 1 MiB limit")
		}
		if result.ChunkCount >= sourceOwnershipMaxChunks {
			return errors.New("source ownership generation exceeds its chunk limit")
		}
		if err := addSourceOwnershipGenerationBytes(result, uint64(len(encoded))); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := onClaims(ctx, chunk); err != nil {
			return err
		}
		counts[chunk.SubjectBinding] = sourceOwnershipClaimCounts{
			claims: counts[chunk.SubjectBinding].claims + uint64(len(chunk.Claims)),
			chunks: counts[chunk.SubjectBinding].chunks + 1,
		}
		result.ClaimCount += uint64(len(chunk.Claims))
		result.ChunkCount++
		chunk = sourceOwnershipClaimChunk{
			OwnershipSourceHandle: append([]byte(nil), source.handle...),
			SubjectBinding:        chunk.SubjectBinding,
			ChunkIndex:            counts[chunk.SubjectBinding].chunks,
			Claims:                make([]sourceOwnershipClaim, 0, sourceOwnershipMaxChunkRows),
		}
		return nil
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			return nil, errors.New("source ownership claim spool contains an empty row")
		}
		var claim sourceOwnershipClaim
		if err := json.Unmarshal(line, &claim); err != nil {
			return nil, fmt.Errorf("decoding source ownership claim row: %w", err)
		}
		if !bytesEqual(claim.OwnershipSourceHandle, source.handle) || claim.SourceOrderRank != source.rank {
			return nil, errors.New("source ownership claim identity does not match its manifest")
		}
		if _, ok := allowedBindings[claim.SubjectBinding]; !ok {
			return nil, errors.New("source ownership claim contains an unknown Host binding")
		}
		if lastBinding != "" && claim.SubjectBinding < lastBinding {
			return nil, errors.New("source ownership claim bindings are not in deterministic order")
		}
		if claim.SubjectBinding != lastBinding {
			if err := flush(); err != nil {
				return nil, err
			}
			lastBinding = claim.SubjectBinding
			chunk.SubjectBinding = claim.SubjectBinding
		}
		if err := validateSourceOwnershipClaim(claim); err != nil {
			return nil, err
		}
		claimCount++
		if _, replace := replaceBindings[claim.SubjectBinding]; !replace {
			continue
		}
		chunk.Claims = append(chunk.Claims, claim)
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return nil, fmt.Errorf("encoding source ownership claim chunk: %w", err)
		}
		if len(chunk.Claims) > sourceOwnershipMaxChunkRows || len(encoded) > sourceOwnershipMaxChunkBytes {
			last := chunk.Claims[len(chunk.Claims)-1]
			chunk.Claims = chunk.Claims[:len(chunk.Claims)-1]
			if err := flush(); err != nil {
				return nil, err
			}
			chunk.SubjectBinding = last.SubjectBinding
			chunk.Claims = append(chunk.Claims, last)
			encoded, err = json.Marshal(chunk)
			if err != nil || len(encoded) > sourceOwnershipMaxChunkBytes {
				return nil, errors.New("single source ownership claim exceeds its chunk size limit")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading source ownership claim spool: %w", err)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if claimCount != expectedClaims || uint64(info.Size()) != expectedBytes {
		return nil, errors.New("source ownership claim spool count does not match its response")
	}
	for _, binding := range source.bindings {
		_ = counts[binding]
	}
	return counts, nil
}

func validateSourceOwnershipClaim(claim sourceOwnershipClaim) error {
	if claim.MessageCount <= 0 {
		return errors.New("source ownership claim has an invalid message count")
	}
	if claim.KeyPresent && len(claim.KeyDigest) != 32 {
		return errors.New("source ownership claim has an invalid key digest")
	}
	if !claim.KeyPresent && len(claim.KeyDigest) != 0 {
		return errors.New("keyless source ownership claim includes a key digest")
	}
	if claim.Undated != (claim.Date == nil) {
		return errors.New("source ownership claim date and undated flag disagree")
	}
	if claim.Date != nil && (claim.Timezone == nil || *claim.Timezone == "") {
		return errors.New("dated source ownership claim is missing its source timezone")
	}
	for _, value := range []int64{claim.Tokens.Input, claim.Tokens.Output, claim.Tokens.CacheRead, claim.Tokens.CacheWrite, claim.Tokens.Reasoning, claim.Tokens.CacheWrite1H} {
		if value < 0 {
			return errors.New("source ownership claim contains a negative token amount")
		}
	}
	if claim.PartialTokenTotal != nil {
		tokens := claim.Tokens
		if *claim.PartialTokenTotal < tokens.CacheRead ||
			tokens.Input != 0 || tokens.Output != 0 || tokens.CacheWrite != 0 || tokens.CacheWrite1H != 0 || tokens.Reasoning != 0 ||
			claim.KeyPresent || !claim.Undated || claim.CostSource != "Unknown" {
			return errors.New("source ownership claim contains an invalid partial token total")
		}
	}
	if claim.CostSource != "Unknown" && claim.CostSource != "ProviderReported" && claim.CostSource != "Estimated" {
		return errors.New("source ownership claim contains an unsupported cost source")
	}
	if claim.CostSource == "Unknown" && claim.CostContribution != nil {
		return errors.New("unknown source ownership cost includes an amount")
	}
	if claim.CostContribution != nil && (math.IsNaN(*claim.CostContribution) || math.IsInf(*claim.CostContribution, 0)) {
		return errors.New("source ownership claim contains an invalid cost contribution")
	}
	return nil
}

func addSourceOwnershipGenerationBytes(result *sourceOwnershipStreamResult, added uint64) error {
	if math.MaxUint64-result.GenerationSize < added || result.GenerationSize+added > sourceOwnershipMaxGeneration {
		return errors.New("source ownership generation exceeds its 512 MiB limit")
	}
	result.GenerationSize += added
	return nil
}

func bytesEqual(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func sourceOwnershipByteArray(value []byte) []int {
	converted := make([]int, len(value))
	for index, octet := range value {
		converted[index] = int(octet)
	}
	return converted
}

func sourceOwnershipBytesFromArray(value []int) ([]byte, error) {
	converted := make([]byte, len(value))
	for index, octet := range value {
		if octet < 0 || octet > 255 {
			return nil, errors.New("source reader returned a byte value outside its range")
		}
		converted[index] = byte(octet)
	}
	return converted, nil
}

func bytesCompare(left, right []byte) int {
	for index := 0; index < len(left) && index < len(right); index++ {
		if left[index] < right[index] {
			return -1
		}
		if left[index] > right[index] {
			return 1
		}
	}
	if len(left) < len(right) {
		return -1
	}
	if len(left) > len(right) {
		return 1
	}
	return 0
}

func uint64Pointer(value uint64) *uint64 {
	return &value
}
