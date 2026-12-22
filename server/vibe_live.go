package main

import (
	"context"
	"log"
	"time"
)

// readVibeEstimate answers a scoped estimate read from the Vibe unified
// store when the transcript maps to one. It returns through the same
// (entries, tokscale, generatedAt, reason) shape as the scoped reader, so
// the callers' estimate cache, in-flight dedup, and response building apply
// unchanged (server/usage_estimate.go readUsageEstimate).
//
// It declines (handled=false) for non-Vibe transcripts and probe failures so
// the caller falls through to the scoped reader; an existing store with an
// unknown format fails closed as explicitly unavailable rather than guessed
// or zeroed, and stays distinct from a missing transcript.
//
// Reader-sourced monetary values carry the estimate marker through
// sourceDisplay (client "mistral-vibe").
func (p *plugin) readVibeEstimate(ctx context.Context, transcript string) ([]sessionModelEntry, InstallStatus, time.Time, string, bool) {
	budget := p.hostRead
	if budget <= 0 {
		budget = canonicalReadTimeout
	}
	entries, status, err := probeVibeSession(ctx, p.sourceReaderRunner(reportPriorityInteractive, budget), embeddedSourceReader, transcript)
	if err != nil {
		log.Printf("vibe probe failed (using scoped reader fallback): %v", err)
		return nil, InstallStatus{}, time.Time{}, "", false
	}
	tokscale := InstallStatus{Command: "embedded source reader", Source: "reader", Installed: true}
	switch status {
	case vibeLiveReady:
		return entries, tokscale, p.now(), "", true
	case vibeLiveUnsupported:
		return nil, tokscale, time.Time{}, estimateReasonVibeUnsupported, true
	case vibeLiveReadFailed:
		// Records are incomplete (rotated journal, unreadable records): fail
		// closed as explicitly unavailable with incomplete coverage, distinct
		// from an unknown store format.
		return nil, tokscale, time.Time{}, estimateReasonVibeIncomplete, true
	}
	return nil, InstallStatus{}, time.Time{}, "", false
}
