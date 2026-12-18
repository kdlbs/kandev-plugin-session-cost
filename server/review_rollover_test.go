package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

type collectorOwnershipHost struct {
	*collectorHost
	retained *retainedFixtureHost
}

func (h *collectorOwnershipHost) UsageHistory() pluginsdk.UsageHistoryReader {
	return h.retained.UsageHistory()
}

func (h *collectorOwnershipHost) UsageOwnership() pluginsdk.UsageOwnershipAPI {
	return h.retained.UsageOwnership()
}

func TestReviewCollectorRolloverStabilizesObservedDayAcrossRestart(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal=%v", terminal), func(t *testing.T) {
			t.Setenv("TZ", "UTC")
			enableCollectorSourceReader(t)
			now := time.Date(2026, 12, 31, 23, 58, 0, 0, time.UTC)
			usage := &usageRecordingReader{}
			baseHost := &usageRecordingHost{fakeHost: &fakeHost{config: map[string]any{configKeyCollect: true}, sessions: []pluginsdk.Session{{ID: "session-1", TaskID: "task-1", ACPSessionID: "00000000-0000-7000-8000-000000000001", State: "RUNNING", UpdatedAt: now.Format(time.RFC3339)}}}, usage: usage}
			host := &collectorHost{baseHost}
			retained := &retainedFixtureHost{usageRecordingHost: baseHost, reader: retainedProtocolFixture{list: targetPage}}
			ownershipHost := &collectorOwnershipHost{collectorHost: host, retained: retained}
			var oldCalls int
			current := 5
			sourceRevision := 0
			makePlugin := func() *plugin {
				p := newPlugin()
				attachProtocolOwnershipFixture(t, p, retained)
				p.UnimplementedPlugin.SetHost(ownershipHost)
				p.lookPath = noLookPath
				p.now = func() time.Time { return now }
				p.run = collectorSourceRunner(t, func(request sourceReaderRequest, _ int) combinedSourceReport {
					checkpoint, err := p.loadCollectorCheckpoint(context.Background(), host)
					require.NoError(t, err)
					if !request.MetadataOnly && containsDate(checkpoint.Pending["session-1"].Dates, "2026-12-31") {
						oldCalls++
					}
					lifetime, daily := []sessionModelEntry{}, []sessionModelEntry{}
					if !request.MetadataOnly {
						lifetimeInput := int64(10)
						previousDateInput := int64(10)
						todayInput := int64(current)
						if now.Year() == 2027 {
							lifetimeInput = int64(20 + current)
							previousDateInput = 20
						}
						for _, target := range request.Targets {
							lifetime = append(lifetime, sessionModelEntry{SessionID: target.TranscriptID, Model: "m", Input: lifetimeInput, SourceRecordID: "lifetime-record"})
							daily = append(daily,
								sessionModelEntry{SessionID: target.TranscriptID, Model: "m", Input: previousDateInput, SourceDate: "2026-12-31", SourceRecordID: "record-2026-12-31"},
								sessionModelEntry{SessionID: target.TranscriptID, Model: "m", Input: todayInput, SourceDate: "2027-01-01", SourceRecordID: "record-2027-01-01"},
							)
						}
					}
					return readyCollectorSourceReport(request, fmt.Sprintf("stable-file-%d", sourceRevision), lifetime, daily)
				})
				t.Cleanup(p.Close)
				return p
			}
			p := makePlugin()
			require.NoError(t, p.collectOnce(context.Background()))
			now = time.Date(2027, 1, 1, 0, 3, 0, 0, time.UTC)
			sourceRevision++
			if terminal {
				host.sessions[0].State = "COMPLETED"
			}
			host.sessions[0].UpdatedAt = now.Format(time.RFC3339)
			require.NoError(t, p.collectOnce(context.Background()))
			p.Close()
			p = makePlugin()
			if terminal {
				host.sessions = nil
			}
			for tick := 0; tick < 6; tick++ {
				now = now.Add(5 * time.Minute)
				if !terminal {
					current++
					host.sessions[0].UpdatedAt = now.Format(time.RFC3339)
				}
				sourceRevision++
				require.NoError(t, p.collectOnce(context.Background()))
			}
			usage.mu.Lock()
			defer usage.mu.Unlock()
			require.Equal(t, 1+maxFinalCollectionAttempts, oldCalls, "observed rollover work must finish after bounded stabilization")
			var previous, today *pluginsdk.SessionUsageMeasurement
			for i := range usage.items {
				item := &usage.items[i]
				if item.SourceDate == "2026-12-31" {
					previous = item
				}
				if item.SourceDate == "2027-01-01" {
					today = item
				}
			}
			require.NotNil(t, previous)
			require.Equal(t, int64(20), *previous.InputTokens, "late pre-midnight usage must correct the dated bucket, not only lifetime")
			require.Equal(t, int64(2), previous.Revision)
			require.NotNil(t, today)
			if !terminal {
				require.Greater(t, *today.InputTokens, int64(5), "current-day amounts must progress while the previous day finalizes")
			}
		})
	}
}
