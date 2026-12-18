package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type usageOwnershipDiagnostic struct {
	Stage      string
	Outcome    string
	Err        error
	HostResult string
	Elapsed    time.Duration
	Stream     sourceOwnershipStreamResult
}

func logUsageOwnershipDiagnostic(diagnostic usageOwnershipDiagnostic) {
	if diagnostic.Err == nil && diagnostic.Elapsed < 5*time.Second {
		return
	}
	log.Print(formatUsageOwnershipDiagnostic(diagnostic))
}

func formatUsageOwnershipDiagnostic(diagnostic usageOwnershipDiagnostic) string {
	stage := safeOwnershipDiagnosticStage(diagnostic.Stage)
	outcome := safeOwnershipDiagnosticOutcome(diagnostic.Outcome)
	class := usageOwnershipDiagnosticClass(diagnostic.Err)
	grpcCode := "OK"
	if diagnostic.Err != nil {
		grpcCode = usageOwnershipDiagnosticGRPCCode(diagnostic.Err)
	}
	elapsed := diagnostic.Elapsed.Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	stream := diagnostic.Stream
	return fmt.Sprintf(
		"session-cost usage ownership stage=%s outcome=%s class=%s grpc=%s host_result=%s elapsed_ms=%d sources=%d manifests=%d claims=%d chunks=%d generation_bytes=%d metadata_reader_requests=%d metadata_reader_ms=%d claim_reader_requests=%d claim_reader_ms=%d claim_spool_ms=%d claim_stage_calls=%d claim_stage_ms=%d manifest_stage_calls=%d manifest_stage_ms=%d",
		stage, outcome, class, grpcCode, safeUsageOwnershipHostResult(diagnostic.HostResult), elapsed,
		stream.SourceCount, stream.ManifestCount, stream.ClaimCount, stream.ChunkCount, stream.GenerationSize,
		stream.MetadataReaderRequests, stream.MetadataReaderElapsed.Milliseconds(),
		stream.ClaimReaderRequests, stream.ClaimReaderElapsed.Milliseconds(), stream.ClaimSpoolElapsed.Milliseconds(),
		stream.ClaimStageCalls, stream.ClaimStageElapsed.Milliseconds(),
		stream.ManifestStageCalls, stream.ManifestStageElapsed.Milliseconds(),
	)
}

func usageOwnershipDiagnosticGRPCCode(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return codes.DeadlineExceeded.String()
	case errors.Is(err, context.Canceled):
		return codes.Canceled.String()
	default:
		return status.Code(err).String()
	}
}

func safeOwnershipDiagnosticStage(stage string) string {
	switch stage {
	case "begin", "source_inventory", "reader_scratch", "reader_metadata", "source_order", "reader_claims", "claim_spool", "claim_stage", "manifest_stage", "snapshot_coverage", "seal_publish", "receipt_recovery":
		return stage
	default:
		return "other"
	}
}

func safeOwnershipDiagnosticOutcome(outcome string) string {
	switch outcome {
	case "started", "completed", "failed", "pending":
		return outcome
	default:
		return "other"
	}
}

func safeUsageOwnershipHostResult(result string) string {
	switch result {
	case "":
		return "none"
	case pluginsdk.UsageOwnershipStatusAcceptedV1:
		return "accepted"
	case pluginsdk.UsageOwnershipStatusSealedV1:
		return "sealed"
	case pluginsdk.UsageOwnershipStatusCommittedV1:
		return "committed"
	case pluginsdk.UsageOwnershipStatusFoundV1:
		return "found"
	case pluginsdk.UsageOwnershipStatusNotFoundV1:
		return "not_found"
	case pluginsdk.UsageOwnershipStatusAbortedV1:
		return "aborted"
	case pluginsdk.UsageOwnershipStatusUnsupportedVersionV1:
		return "unsupported_version"
	case pluginsdk.UsageOwnershipStatusScopeChangedV1:
		return "scope_changed"
	case pluginsdk.UsageOwnershipStatusAuthorizationChangedV1:
		return "authorization_changed"
	case pluginsdk.UsageOwnershipStatusLegacyReconstructionRequiredV1:
		return "legacy_reconstruction_required"
	case pluginsdk.UsageOwnershipStatusIncompleteV1:
		return "incomplete"
	case pluginsdk.UsageOwnershipStatusConflictV1:
		return "conflict"
	default:
		return "unknown"
	}
}

func usageOwnershipDiagnosticClass(err error) string {
	if err == nil {
		return "none"
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errUsageOwnershipIncomplete):
		return "incomplete"
	case errors.Is(err, errUsageOwnershipLegacyReconstructionRequired):
		return "legacy_reconstruction_required"
	case errors.Is(err, errUsageOwnershipPublicationPending):
		return "publication_pending"
	case errors.Is(err, errUsageOwnershipAuthorizationChanged):
		return "authorization_changed"
	case errors.Is(err, errUsageScopeChanged):
		return "scope_changed"
	case errors.Is(err, errUsageHistoryUnsupported):
		return "unsupported"
	}
	switch err.Error() {
	case "source ownership inventory exceeds its source limit",
		"source ownership inventory exceeds its manifest limit",
		"source ownership inventory exceeds its manifest page limit",
		"source ownership manifest page exceeds its size limit",
		"source ownership manifest page limit exceeded",
		"source ownership chunk count exceeds its manifest field",
		"source ownership claim chunk index exceeds the Host limit",
		"source ownership claim chunk exceeds Host limits",
		"source ownership generation exceeds Host limits",
		"source claim spool exceeds its 512 MiB limit",
		"source ownership target inventory exceeds its source limit":
		return "overflow"
	case "source changed between inventory and claim reads":
		return "source_changed"
	case "source became unreadable after inventory ranking",
		"source became unreadable and its prior rank cannot be preserved":
		return "source_unreadable"
	case "source order cannot be proved while omitting an unreadable source before a preserved source",
		"source ownership ranks are not in deterministic order":
		return "source_order_conflict"
	case "Host did not acknowledge the usage ownership manifest page",
		"Host did not acknowledge the usage ownership claim chunk",
		"Host did not seal the complete usage ownership generation":
		return "host_rejected"
	case "Host returned an invalid usage ownership namespace key",
		"source reader omitted an inventory target",
		"source reader omitted a claim target",
		"source reader returned an invalid source handle",
		"source reader source handle differs from Host metadata",
		"source reader claim handle differs from inventory",
		"source ownership handle collision in authorized inventory",
		"source ownership inventory contains an invalid source handle":
		return "reader_protocol"
	}
	var rejected *usageWriteRejectedError
	if errors.As(err, &rejected) {
		return "host_rejected"
	}
	if _, ok := status.FromError(err); !ok {
		return "validation"
	}
	code := status.Code(err)
	if code != codes.Unknown {
		return "grpc_" + safeGRPCCode(code)
	}
	return "grpc_unknown"
}

func safeGRPCCode(code codes.Code) string {
	switch code {
	case codes.OK:
		return "ok"
	case codes.Canceled:
		return "canceled"
	case codes.InvalidArgument:
		return "invalid_argument"
	case codes.DeadlineExceeded:
		return "deadline_exceeded"
	case codes.NotFound:
		return "not_found"
	case codes.AlreadyExists:
		return "already_exists"
	case codes.PermissionDenied:
		return "permission_denied"
	case codes.ResourceExhausted:
		return "resource_exhausted"
	case codes.FailedPrecondition:
		return "failed_precondition"
	case codes.Aborted:
		return "aborted"
	case codes.OutOfRange:
		return "out_of_range"
	case codes.Unimplemented:
		return "unimplemented"
	case codes.Internal:
		return "internal"
	case codes.Unavailable:
		return "unavailable"
	case codes.DataLoss:
		return "data_loss"
	case codes.Unauthenticated:
		return "unauthenticated"
	default:
		return "unknown"
	}
}
