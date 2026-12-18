package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUsageOwnershipDiagnosticClassificationIsSafeAndActionable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "deadline", err: context.DeadlineExceeded, want: "deadline"},
		{name: "canceled", err: context.Canceled, want: "canceled"},
		{name: "source overflow", err: errors.New("source ownership inventory exceeds its source limit"), want: "overflow"},
		{name: "unreadable source", err: errors.New("source became unreadable after inventory ranking"), want: "source_unreadable"},
		{name: "legacy incomplete", err: errUsageOwnershipIncomplete, want: "incomplete"},
		{name: "publication pending", err: errUsageOwnershipPublicationPending, want: "publication_pending"},
		{name: "host unknown", err: status.Error(codes.Unknown, "private host details"), want: "grpc_unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := usageOwnershipDiagnosticClass(test.err); got != test.want {
				t.Fatalf("usageOwnershipDiagnosticClass() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUsageOwnershipDiagnosticHostResultAllowlist(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{input: pluginsdk.UsageOwnershipStatusAcceptedV1, want: "accepted"},
		{input: pluginsdk.UsageOwnershipStatusSealedV1, want: "sealed"},
		{input: pluginsdk.UsageOwnershipStatusCommittedV1, want: "committed"},
		{input: "private status with identifier", want: "unknown"},
	} {
		if got := safeUsageOwnershipHostResult(test.input); got != test.want {
			t.Fatalf("safeUsageOwnershipHostResult(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestUsageOwnershipDiagnosticLineContainsOnlyAggregates(t *testing.T) {
	line := formatUsageOwnershipDiagnostic(usageOwnershipDiagnostic{
		Stage:      "seal_publish",
		Outcome:    "failed",
		Err:        context.DeadlineExceeded,
		HostResult: pluginsdk.UsageOwnershipStatusSealedV1,
		Elapsed:    5 * time.Minute,
		Stream: sourceOwnershipStreamResult{
			SourceCount: 325, ManifestCount: 200, ClaimCount: 101_561, ChunkCount: 679,
			MetadataReaderRequests: 1, ClaimReaderRequests: 7,
		},
	})
	for _, fragment := range []string{
		"stage=seal_publish", "outcome=failed", "class=deadline", "grpc=DeadlineExceeded", "host_result=sealed",
		"elapsed_ms=300000", "sources=325", "manifests=200", "claims=101561", "chunks=679",
		"metadata_reader_requests=1", "claim_reader_requests=7",
	} {
		if !strings.Contains(line, fragment) {
			t.Fatalf("diagnostic line %q missing %q", line, fragment)
		}
	}
	for _, forbidden := range []string{"private host details", "source_id", "transcript", "generation_id", "/home/"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("diagnostic line contains sensitive text %q: %s", forbidden, line)
		}
	}
}
