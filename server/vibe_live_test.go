package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

// vibeSessionUUID is the ACP session id the checkpoint proved identical to the
// Vibe unified-store UUID, so reader entries keyed by it match the session.
const vibeSessionUUID = "b6700971-f1f5-9467-0874-c4e231ccc993"

const sampleVibeReaderJSON = `{"lifetime":[` +
	`{"sessionId":"` + vibeSessionUUID + `","model":"mistral-5-0-flash","input":14116,"output":33,"cacheRead":2048,"cacheWrite":0,"reasoning":0,"messageCount":1,"provider":"mistral","client":"mistral-vibe","total":16197,"cost":0.000123,"priceCoverageComplete":true}` +
	`],"daily":[],"targets":{"live":{"status":"ready"}}}`

// sampleVibeReaderUnpricedJSON reports zero cost with incomplete price
// coverage: the model has no price coverage, so cost must stay unknown rather
// than become a measured zero (upstream #24 wire semantics).
const sampleVibeReaderUnpricedJSON = `{"lifetime":[` +
	`{"sessionId":"` + vibeSessionUUID + `","model":"mistral-unpriced","input":100,"output":10,"cacheRead":0,"cacheWrite":0,"reasoning":0,"messageCount":1,"provider":"mistral","client":"mistral-vibe","total":110,"cost":0,"priceCoverageComplete":false}` +
	`],"daily":[],"targets":{"live":{"status":"ready"}}}`

const sampleVibeReaderUnsupportedJSON = `{"lifetime":[],"daily":[],"targets":{"live":{"status":"unsupported"}}}`

// swapEmbeddedReader installs a fixture reader binary for the test.
func swapEmbeddedReader(t *testing.T, binary []byte) {
	t.Helper()
	original := embeddedSourceReader
	embeddedSourceReader = binary
	t.Cleanup(func() { embeddedSourceReader = original })
}

// setupVibeStore points VIBE_HOME at a temp dir and creates the unified-store
// directory for the session, which is what makes the probe eligible.
func setupVibeStore(t *testing.T, transcriptID string) {
	t.Helper()
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "logs", "session", "unified", transcriptID), 0o755))
	t.Setenv("VIBE_HOME", home)
}

// vibeRunner answers embedded-reader invocations by inspecting the staged
// request. Vibe-store probes (a target with vibeStore set) get vibeOut and
// vibeErr; ordinary scoped reads get a ready report carrying scopedEntries
// under the request's own target key. Any other process — the broad tokscale
// CLI — fails, because the scoped estimate flow must never invoke it.
func vibeRunner(vibeOut []byte, vibeErr error, scopedEntries []sessionModelEntry, probeCalls, scopedCalls *atomic.Int32) runner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		if !strings.HasSuffix(name, sourceReaderFilename()) {
			return nil, errors.New("the scoped estimate flow must not invoke the broad CLI command")
		}
		var request sourceReaderRequest
		if len(args) == 1 {
			if body, err := os.ReadFile(args[0]); err == nil {
				_ = json.Unmarshal(body, &request)
			}
		}
		for _, target := range request.Targets {
			if target.VibeStore {
				if probeCalls != nil {
					probeCalls.Add(1)
				}
				return vibeOut, vibeErr
			}
		}
		if scopedCalls != nil {
			scopedCalls.Add(1)
		}
		targets := map[string]sourceTargetResult{}
		for _, target := range request.Targets {
			targets[target.Key] = sourceTargetResult{Status: sourceTargetReady}
		}
		report, err := json.Marshal(combinedSourceReport{
			Lifetime: append([]sessionModelEntry{}, scopedEntries...),
			Daily:    []sessionModelEntry{},
			Targets:  targets,
		})
		if err != nil {
			return nil, err
		}
		return report, nil
	}
}

// newVibeActionPlugin wires a plugin whose Host authorizes the session's
// current target, so the responsive action path reaches the scoped estimate
// flow (upstream #24 requires Host target resolution before any live read).
func newVibeActionPlugin(t *testing.T, acpSessionID string, config map[string]any, run runner) *plugin {
	t.Helper()
	swapEmbeddedReader(t, []byte("fixture-reader-binary"))
	host := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{
				config:   config,
				sessions: []pluginsdk.Session{session("kandev-sess", acpSessionID)},
			},
			usage: &usageRecordingReader{},
		},
		reader: retainedProtocolFixture{list: func(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			// The Host registers a current target when the session starts; the
			// responsive path resolves that existing target rather than
			// creating one.
			target := pluginsdk.UsageCollectionTargetV1{
				SourceScopeStatus:      "eligible",
				SubjectBinding:         "vibe-binding",
				TaskID:                 "task-1",
				SessionID:              optionalString("kandev-sess"),
				ExternalSessionID:      optionalString(acpSessionID),
				ActorAttributionStatus: "unknown",
			}
			return fixtureCurrentTargetPage(q, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixed", SnapshotUpperBound: 17, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
		}},
		recordedTargets: make(map[string]pluginsdk.UsageCollectionTargetV1),
	}
	p := newPlugin()
	p.lookPath = noLookPath
	p.run = run
	p.importWait = func(context.Context) bool { return true }
	p.SetHost(host)
	t.Cleanup(p.Close)
	return p
}

func TestSessionUsageAction_VibeReaderFirstInAutomaticMode(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	var probeCalls atomic.Int32
	p := newVibeActionPlugin(t, vibeSessionUUID, nil,
		vibeRunner([]byte(sampleVibeReaderJSON), nil, nil, &probeCalls, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.Equal(t, vibeSessionUUID, d.ACPSessionID)
	require.Positive(t, probeCalls.Load(), "automatic mode must consult the embedded reader")
	require.True(t, d.Found, "reader-sourced Vibe usage must be found")
	require.True(t, d.CostIsEstimate, "reader-sourced cost must carry the estimate marker")
	require.Equal(t, int64(14116), d.Input)
	require.Equal(t, int64(33), d.Output)
	require.Equal(t, int64(2048), d.CacheRead)
	require.Equal(t, int64(16197), d.Total)
	require.InDelta(t, 0.000123, d.Cost, 1e-12)
	require.Len(t, d.Models, 1)
	require.Equal(t, "mistral-5-0-flash", d.Models[0].Model)
	require.Equal(t, reportStateReady, d.ReportState)
}

// Upstream #24 removed the broad CLI report from the live flow: a configured
// command never runs for scoped estimates and does not disable them, so the
// Vibe store still answers reader-first through the same scoped flow.
func TestSessionUsageAction_ConfiguredCommandKeepsScopedVibeEstimate(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	var probeCalls atomic.Int32
	p := newVibeActionPlugin(t, vibeSessionUUID, map[string]any{configKeyCommand: "my-tokscale"},
		vibeRunner([]byte(sampleVibeReaderJSON), nil, nil, &probeCalls, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.Positive(t, probeCalls.Load(), "a configured broad CLI command must not disable the scoped Vibe estimate")
	require.True(t, d.Found)
	require.True(t, d.CostIsEstimate)
	require.InDelta(t, 0.000123, d.Cost, 1e-12)
}

// A non-UUID transcript is not a Vibe session: the probe never spawns and the
// ordinary scoped reader path serves the session unchanged.
func TestSessionUsageAction_NonVibeTranscriptKeepsScopedReaderPath(t *testing.T) {
	setupVibeStore(t, "abc-123")
	var probeCalls, scopedCalls atomic.Int32
	scopedEntries := []sessionModelEntry{
		{SessionID: "abc-123", Model: "claude-opus-4-8", Input: 1000, Output: 500, CacheRead: 200, MessageCount: 4, Cost: 1.25},
		{SessionID: "abc-123", Model: "claude-haiku-4-5", Input: 50, Output: 20, MessageCount: 1, Cost: 0.05},
	}
	p := newVibeActionPlugin(t, "abc-123", nil,
		vibeRunner(nil, errors.New("reader crashed"), scopedEntries, &probeCalls, &scopedCalls))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.Zero(t, probeCalls.Load(), "a non-UUID transcript never reaches the Vibe probe")
	require.Positive(t, scopedCalls.Load(), "the ordinary scoped reader path still serves the session")
	require.True(t, d.Found, "scoped reader fallback must still serve usage")
	require.InDelta(t, 1.30, d.Cost, 1e-9)
}

// A probe failure on an eligible store falls back to the ordinary scoped
// reader path instead of guessing; that path has no row for the Vibe session.
func TestSessionUsageAction_VibeProbeErrorFallsBackToScopedReader(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	var probeCalls, scopedCalls atomic.Int32
	p := newVibeActionPlugin(t, vibeSessionUUID, nil,
		vibeRunner(nil, errors.New("reader crashed"), nil, &probeCalls, &scopedCalls))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.Positive(t, probeCalls.Load(), "an eligible store must reach the reader")
	require.Positive(t, scopedCalls.Load(), "the probe error falls back to the scoped reader")
	require.False(t, d.Found, "the scoped fixture has no row for the Vibe session; the probe error falls back")
}

func TestSessionUsageAction_VibeUnpricedModelOmitsCost(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	p := newVibeActionPlugin(t, vibeSessionUUID, nil,
		vibeRunner([]byte(sampleVibeReaderUnpricedJSON), nil, nil, nil, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.True(t, d.Found)
	require.Equal(t, int64(110), d.Total)
	require.False(t, d.CostKnown, "an unpriced model must report unknown cost, not a measured zero")
	require.Equal(t, "unknown", d.CostBasis)
	require.Zero(t, d.Cost)
	require.Len(t, d.Models, 1)
	require.NotNil(t, d.Models[0].CostKnown)
	require.False(t, *d.Models[0].CostKnown)
}

func TestSessionUsageAction_VibeShowsPartialCommittedUsage(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	wire := `{"lifetime":[{"sessionId":"` + vibeSessionUUID + `","model":"unknown","cacheRead":200,"client":"mistral-vibe","provider":"mistral","total":1300,"cost":0,"priceCoverageComplete":false,"tokenCoverageComplete":false}],"daily":[],"targets":{"live":{"status":"ready"}}}`
	p := newVibeActionPlugin(t, vibeSessionUUID, nil, vibeRunner([]byte(wire), nil, nil, nil, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.True(t, d.Found)
	require.False(t, d.CostKnown)
	require.Equal(t, "partial", d.Coverage)
	require.EqualValues(t, 1300, d.Total)
	require.EqualValues(t, 200, d.CacheRead)
	require.Nil(t, d.TokenAmounts["input"])
	require.Nil(t, d.TokenAmounts["output"])
	require.Nil(t, d.TokenAmounts["cache_write"])
	require.Nil(t, d.TokenAmounts["reasoning"])
}

func TestSessionUsageAction_VibeUnsupportedStoreIsExplicitlyUnavailable(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	p := newVibeActionPlugin(t, vibeSessionUUID, nil,
		vibeRunner([]byte(sampleVibeReaderUnsupportedJSON), nil, nil, nil, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.False(t, d.Found)
	require.Equal(t, reportStateFailed, d.ReportState)
	require.Equal(t, reportErrorUnavailable, d.ReportError)
	require.Equal(t, "unsupported", d.Coverage)
	require.Contains(t, d.Error, "unsupported")
}

// The history-off toolbar action builds its scoped target inline, so it
// reaches the same Vibe probe without Host target resolution.
func TestLiveToolbarUsage_VibeReaderFirstInAutomaticMode(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	var probeCalls atomic.Int32
	swapEmbeddedReader(t, []byte("fixture-reader-binary"))
	p := newTestPlugin(nil, []pluginsdk.Session{session("kandev-sess", vibeSessionUUID)},
		vibeRunner([]byte(sampleVibeReaderJSON), nil, nil, &probeCalls, nil))

	request := &pluginsdk.PluginActionRequest{ActionKey: actionKeySessionUsage, Context: pluginsdk.VerifiedActionContext{
		ActorID: "viewer", WorkspaceID: "ws-1", TaskID: "task-1", SessionID: "kandev-sess",
		LiveUsageSource: &pluginsdk.LiveUsageSource{Status: pluginsdk.LiveUsageSourceEligible, TranscriptID: vibeSessionUUID},
	}}
	response, err := p.HandleAction(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 200, response.Status)
	d := decode(t, response.Body)
	require.Positive(t, probeCalls.Load(), "the toolbar path must consult the embedded reader")
	require.True(t, d.Found)
	require.True(t, d.CostIsEstimate)
	require.Equal(t, int64(14116), d.Input)
	require.InDelta(t, 0.000123, d.Cost, 1e-12)
}

// --- responsive path: the Vibe reader shortcut is live-only -------------------

func newResponsiveVibePlugin(t *testing.T, collect bool, readerCalls *atomic.Int32) (*plugin, *retainedFixtureHost) {
	t.Helper()
	swapEmbeddedReader(t, []byte("fixture-reader-binary"))
	host := &retainedFixtureHost{
		usageRecordingHost: &usageRecordingHost{
			fakeHost: &fakeHost{
				config:   map[string]any{configKeyCollect: collect},
				sessions: []pluginsdk.Session{session("kandev-sess", vibeSessionUUID)},
			},
			usage: &usageRecordingReader{},
		},
		reader: retainedProtocolFixture{list: func(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
			// The Host registers a current target when the session starts; the
			// responsive path resolves that existing target rather than
			// creating one.
			target := pluginsdk.UsageCollectionTargetV1{
				SourceScopeStatus:      "eligible",
				SubjectBinding:         "vibe-binding",
				TaskID:                 "task-1",
				SessionID:              optionalString("kandev-sess"),
				ExternalSessionID:      optionalString(vibeSessionUUID),
				ActorAttributionStatus: "unknown",
			}
			return fixtureCurrentTargetPage(q, pluginsdk.UsageCollectionTargetPageV1{SnapshotID: "fixed", SnapshotUpperBound: 17, Targets: []pluginsdk.UsageCollectionTargetV1{target}}), nil
		}},
	}
	p := newPlugin()
	p.lookPath = noLookPath
	attachProtocolOwnershipFixture(t, p, host)
	p.run = vibeRunner([]byte(sampleVibeReaderJSON), nil, nil, readerCalls, nil)
	p.importWait = func(context.Context) bool { return true }
	p.SetHost(host)
	t.Cleanup(p.Close)
	return p, host
}

func TestResponsiveSessionUsage_VibeShortcutIsLiveOnly(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)

	t.Run("collection disabled keeps the reader shortcut", func(t *testing.T) {
		var readerCalls atomic.Int32
		p, _ := newResponsiveVibePlugin(t, false, &readerCalls)
		resp, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "kandev-sess", false)
		require.NoError(t, err)
		require.True(t, resp.Found, "live-only mode answers from the embedded reader")
		require.Equal(t, int64(14116), resp.Input)
		require.Positive(t, readerCalls.Load(), "the live-only shortcut consults the embedded reader")
	})

	t.Run("collection enabled saves through the ownership flow", func(t *testing.T) {
		var readerCalls atomic.Int32
		p, host := newResponsiveVibePlugin(t, true, &readerCalls)
		resp, err := p.responsiveSessionUsage(context.Background(), "ws", "task-1", "kandev-sess", false)
		require.NoError(t, err)
		require.Equal(t, reportStatePending, resp.ReportState,
			"with collection enabled the responsive path enqueues the ownership refresh instead of returning an unsaved reader estimate")
		require.False(t, resp.Found)
		host.targetMu.Lock()
		recorded := len(host.recordedTargets)
		host.targetMu.Unlock()
		require.Equal(t, 1, recorded, "the ownership refresh target must be recorded so the reading is retained")
	})
}

const sampleVibeReaderReadFailedJSON = `{"lifetime":[],"daily":[],"targets":{"live":{"status":"read_failed"}}}`

// A store that exists but whose records are incomplete (rotated journal)
// must fail closed as explicitly unavailable, never silently fall back to a
// scoped read that cannot see the store.
func TestSessionUsageAction_VibeReadFailedStoreIsExplicitlyUnavailable(t *testing.T) {
	setupVibeStore(t, vibeSessionUUID)
	p := newVibeActionPlugin(t, vibeSessionUUID, nil,
		vibeRunner([]byte(sampleVibeReaderReadFailedJSON), nil, nil, nil, nil))

	_, d := callReadySessionUsageAction(t, p, "task_id=task-1&active=kandev-sess")
	require.False(t, d.Found)
	require.Equal(t, reportStateFailed, d.ReportState)
	require.Equal(t, reportErrorUnavailable, d.ReportError)
	require.Equal(t, "incomplete", d.Coverage)
}
