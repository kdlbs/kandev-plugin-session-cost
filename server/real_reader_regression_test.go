package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func packagedReaderForToolbarTest(t *testing.T) []byte {
	t.Helper()
	candidates := []string{
		os.Getenv("SESSION_COST_READER_BIN"),
		os.Getenv("READER"),
		filepath.Join("..", ".build", "readers", "source-reader-"+runtime.GOOS+"-"+runtime.GOARCH+".bin"),
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		body, err := os.ReadFile(candidate)
		if err == nil && len(body) > 0 {
			return body
		}
	}
	t.Skip("packaged source reader binary is not available")
	return nil
}

func TestCopilotLiveAndOwnershipImport(t *testing.T) {
	reader := packagedReaderForToolbarTest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("COPILOT_HOME", filepath.Join(home, ".copilot"))
	t.Setenv("TOKSCALE_CONFIG_DIR", filepath.Join(home, "config"))
	t.Setenv("TZ", "UTC")
	for _, id := range []string{estimateTranscript, "00000000-0000-4000-8000-000000000099"} {
		dir := filepath.Join(home, ".copilot", "session-state", id)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		data := `{"type":"session.start","data":{"sessionId":"` + id + `"},"timestamp":"2026-11-02T10:00:00Z"}
{"type":"session.usage_record","data":{"usage":{"model":"gpt-6-luna","inputTokens":100,"outputTokens":20,"cost":12,"copilotUsage":{"totalNanoAiu":2000000000}}},"id":"request","timestamp":"2026-11-02T10:01:00Z"}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(data), 0o600))
	}
	target := testTarget()
	target.ExternalSessionID = optionalString(estimateTranscript)
	report, err := runCombinedSourceReaderWithOptions(t.Context(), "", runCommand, []pluginsdk.UsageCollectionTargetV1{target}, reader, false, 1, 100, "copilot")
	require.NoError(t, err)
	require.Len(t, report.Lifetime, 1)
	require.Equal(t, 0.02, report.Lifetime[0].Cost)
	key := bytesOf(9)
	handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(key, estimateTranscript)
	require.NoError(t, err)
	var claims []sourceOwnershipClaim
	stream, err := streamCombinedSourceOwnershipClaims(t.Context(), "", runCommand, []sourceOwnershipTarget{
		{SessionID: "session", TranscriptID: estimateTranscript, Client: "copilot", SubjectBinding: "binding", OwnershipSourceHandle: handle, Admitted: true},
		{SessionID: "missing", TranscriptID: "00000000-0000-4000-8000-000000000088", Client: "codex", SubjectBinding: "other", Admitted: true},
	}, reader, key, 100, func(_ context.Context, chunk sourceOwnershipClaimChunk) error {
		claims = append(claims, chunk.Claims...)
		return nil
	}, func(context.Context, []sourceOwnershipManifestEntry) error { return nil })
	require.NoError(t, err)
	require.Equal(t, sourceTargetReady, stream.Targets["session"].Status)
	require.Equal(t, sourceTargetMissing, stream.Targets["missing"].Status)
	require.Len(t, claims, 1)
	require.Equal(t, "copilot", claims[0].Client)
	require.Equal(t, "2026-11-02", *claims[0].Date)
	require.Equal(t, int64(100), claims[0].Tokens.Input)
	require.Equal(t, 0.02, *claims[0].CostContribution)

	t.Run("import from registry-aware host", func(t *testing.T) {
		item := engineTarget(1, "2026-11-02", "2026-11-02")
		if _, ok := any(item).(interface{ RegistryID() string }); !ok {
			t.Skip("requires registry-aware SDK")
		}
		require.NoError(t, json.Unmarshal([]byte(`{"AgentRegistryID":"copilot-acp"}`), &item))
		item.ExternalSessionID = optionalString(estimateTranscript)
		fixture := &importEngineFixture{pageSize: 1, targets: []pluginsdk.UsageCollectionTargetV1{item}}
		p := importEnginePlugin(t, fixture)
		embeddedSourceReader = reader
		p.ownershipSourceRun = runCommand
		host := p.Host().(*retainedFixtureHost)
		itemHandle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(host.ownershipAPI.(*protocolOwnershipFixture).key, estimateTranscript)
		require.NoError(t, err)
		fixture.targets[0].OwnershipSourceHandle = itemHandle
		require.NoError(t, p.saveHistoricalImportState(t.Context(), "ws", historicalImportState{
			SchemaVersion: importSchemaVersion, Status: importStatusRunning, RunID: "copilot",
		}))
		p.runHistoricalImport(t.Context(), "ws")
		state := importStateOf(t, p, "ws")
		require.Equal(t, importStatusCompleted, state.Status, state.LastError)
		require.Equal(t, 1, state.SessionsImported)
		require.Len(t, fixture.observations(), 1)
		require.NotNil(t, fixture.observations()[0].Coverage)
	})
}

func TestIndexedToolbarCollectsPiWithoutLiveAdapter(t *testing.T) {
	reader := packagedReaderForToolbarTest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TOKSCALE_CONFIG_DIR", filepath.Join(home, "config"))
	t.Setenv("TZ", "UTC")
	dir := filepath.Join(home, ".pi", "agent", "sessions", "--test--")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	target := testTarget()
	targets := []pluginsdk.UsageCollectionTargetV1{target}
	p, host := historyPlugin(t, retainedProtocolFixture{list: func(_ context.Context, q pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
		return fixtureCurrentTargetPage(q, pluginsdk.UsageCollectionTargetPageV1{
			SnapshotID: "pi-index", SnapshotUpperBound: int64(len(targets)), Targets: targets,
		}), nil
	}})
	embeddedSourceReader = reader
	api := host.ownershipAPI.(*protocolOwnershipFixture)
	p.UnimplementedPlugin.SetHost(sourceContextTestHost{host})
	handle, err := pluginsdk.ComputeUsageOwnershipSourceHandleV1(api.key, *target.ExternalSessionID)
	require.NoError(t, err)
	target.OwnershipSourceHandle = handle
	targets[0] = target
	host.sessions[0].AgentDisplayName = "Pi"
	host.sessions[0].State = "RUNNING"
	data := `{"type":"session","id":"` + *target.ExternalSessionID + `"}
{"type":"message","id":"reply","timestamp":"2026-12-01T12:00:00Z","message":{"role":"assistant","provider":"openai","model":"gpt-5","usage":{"input":42,"output":5}}}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(data), 0o600))
	var runs atomic.Int32
	p.ownershipSourceRun = func(ctx context.Context, cmd string, args ...string) ([]byte, error) {
		runs.Add(1)
		return runCommand(ctx, cmd, args...)
	}
	read := func(id string) *sessionCostResponse {
		result, err := p.responsiveSessionUsage(t.Context(), "ws-1", "task-1", id, false)
		require.NoError(t, err)
		return result
	}
	require.Equal(t, reportStatePending, read("session-1").ReportState)
	require.Eventually(t, func() bool {
		return !p.ownershipCoordinator().hasScope(ownershipRefreshScope("ws-1", target, "pi"))
	}, 20*time.Second, 10*time.Millisecond)
	indexed := read("session-1")
	require.Equal(t, reportStateReady, indexed.ReportState, indexed.ReportError)
	require.True(t, indexed.Saved)
	require.Equal(t, int64(42), indexed.Input)
	require.Equal(t, int32(2), runs.Load(), "one inventory and one authorized claim replay")
	data += `{"type":"message","id":"next","timestamp":"2026-12-01T12:01:00Z","message":{"role":"assistant","provider":"openai","model":"gpt-5","usage":{"input":35,"output":3}}}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(data), 0o600))
	require.NoError(t, p.collectOnce(t.Context()))
	require.Equal(t, int64(77), read("session-1").Input, "scheduled collection updates the same canonical session")
	require.Equal(t, int32(4), runs.Load())

	t.Run("index another session without replacing the prior one", func(t *testing.T) {
		if _, ok := any(target).(interface{ RegistryID() string }); !ok {
			t.Skip("requires registry-aware SDK")
		}
		require.NoError(t, json.Unmarshal([]byte(`{"AgentRegistryID":"pi-acp"}`), &targets[0]))
		second := targets[0]
		second.SessionID = optionalString("session-2")
		second.SubjectBinding = "second-binding"
		second.ExternalSessionID = optionalString("00000000-0000-7000-8000-000000000002")
		second.OwnershipSourceHandle, err = pluginsdk.ComputeUsageOwnershipSourceHandleV1(api.key, *second.ExternalSessionID)
		require.NoError(t, err)
		targets = append(targets, second)
		s := host.sessions[0]
		s.ID, s.ACPSessionID = *second.SessionID, *second.ExternalSessionID
		host.sessions = append(host.sessions, s)
		secondData := `{"type":"session","id":"` + *second.ExternalSessionID + `"}
{"type":"message","id":"other-reply","timestamp":"2026-12-01T12:02:00Z","message":{"role":"assistant","provider":"openai","model":"gpt-5","usage":{"input":23,"output":2}}}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "second.jsonl"), []byte(secondData), 0o600))

		require.Equal(t, reportStatePending, read("session-2").ReportState)
		require.Eventually(t, func() bool {
			return !p.ownershipCoordinator().hasScope(ownershipRefreshScope("ws-1", second, "pi"))
		}, 20*time.Second, 10*time.Millisecond)
		indexed := read("session-2")
		require.Equal(t, reportStateReady, indexed.ReportState, indexed.ReportError)
		require.True(t, indexed.Saved)
		require.Equal(t, int64(23), indexed.Input)
		require.Equal(t, int64(77), read("session-1").Input)
		require.Len(t, api.chunks, 1)
		require.Equal(t, second.SubjectBinding, api.chunks[0].SubjectBinding)
		require.Len(t, api.pages, 1)
		require.Len(t, api.pages[0].Sources, 2)
		operations := make(map[string]string)
		for _, source := range api.pages[0].Sources {
			operations[source.SubjectBinding] = source.Operation
		}
		require.Equal(t, pluginsdk.UsageOwnershipSourcePreserveV1, operations[target.SubjectBinding])
		require.Equal(t, pluginsdk.UsageOwnershipSourceReplaceV1, operations[second.SubjectBinding])
	})
}

func TestToolbarRealReaderMissingAndUnsupportedNeverRunBroadCommand(t *testing.T) {
	readerBinary := packagedReaderForToolbarTest(t)
	for _, tc := range []struct {
		name        string
		transcript  string
		reportError string
		compat      string
	}{
		{name: "missing_codex_transcript", transcript: estimateTranscript, reportError: "source_missing", compat: "source_missing"},
		{name: "non_codex_transcript", transcript: "claude-session-00000000-1111-7000-8000-000000000001", reportError: "source_unsupported", compat: "source_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			codexHome := filepath.Join(home, ".codex")
			configDir := filepath.Join(home, "config")
			for _, dir := range []string{filepath.Join(codexHome, "sessions"), filepath.Join(codexHome, "archived_sessions"), configDir} {
				require.NoError(t, os.MkdirAll(dir, 0o700))
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("CODEX_HOME", codexHome)
			t.Setenv("TOKSCALE_CONFIG_DIR", configDir)
			t.Setenv("TOKSCALE_PRICING_CACHE_ONLY", "true")
			t.Setenv("TZ", "UTC")

			list := func(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
				target := testTarget()
				target.ExternalSessionID = optionalString(tc.transcript)
				return fixtureCurrentTargetPage(query, pluginsdk.UsageCollectionTargetPageV1{
					SnapshotID: "real-reader-scope", SnapshotUpperBound: 1,
					Targets: []pluginsdk.UsageCollectionTargetV1{target},
				}), nil
			}
			f := newUsageEstimateFixture(t, list, nil)
			embeddedSourceReader = readerBinary
			f.host.sessions = []pluginsdk.Session{session("session-1", tc.transcript)}
			f.host.usage.canonicalFn = func(context.Context, pluginsdk.SessionUsageFilter, pluginsdk.Page) ([]pluginsdk.SessionUsageMeasurement, *pluginsdk.PageInfo, error) {
				return nil, &pluginsdk.PageInfo{ProjectionStatus: "ready", ProjectionGeneration: "empty"}, nil
			}
			f.p.ownershipSourceRun = nil
			var scopedReads, broadCommands atomic.Int32
			f.p.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if len(args) != 1 || filepath.Ext(args[0]) != ".json" || strings.Contains(strings.Join(args, " "), "models") {
					broadCommands.Add(1)
					return nil, errors.New("unscoped CLI command must not run")
				}
				scopedReads.Add(1)
				return runCommand(ctx, name, args...)
			}

			for _, refresh := range []bool{false, true} {
				response, err := f.p.HandleAction(t.Context(), liveRequest(tc.transcript, refresh))
				require.NoError(t, err)
				decoded := decode(t, response.Body)
				require.Equal(t, reportStateFailed, decoded.ReportState)
				require.Equal(t, tc.reportError, decoded.ReportError)
				require.Equal(t, tc.compat, decoded.Compatibility)
				require.False(t, decoded.Found)
				require.False(t, decoded.CostKnown)
				require.Zero(t, decoded.Cost)
				require.Zero(t, decoded.Total)
				require.Zero(t, decoded.Input)
				require.Zero(t, decoded.Output)
			}
			require.Equal(t, int32(2), scopedReads.Load(), "live cold and refresh each use one target-scoped reader call")
			require.Zero(t, broadCommands.Load(), "live missing and unsupported sources never start a broad command")

			scopedReads.Store(0)
			broadCommands.Store(0)
			f.host.config[configKeyCollect] = false
			for _, refresh := range []bool{false, true} {
				decoded, err := f.p.responsiveSessionUsage(t.Context(), "ws-1", "task-1", "session-1", refresh)
				require.NoError(t, err)
				require.Equal(t, reportStateFailed, decoded.ReportState)
				require.Equal(t, tc.reportError, decoded.ReportError)
				require.Equal(t, tc.compat, decoded.Compatibility)
				require.False(t, decoded.Found)
				require.False(t, decoded.CostKnown)
				require.Zero(t, decoded.Cost)
			}
			require.Equal(t, int32(2), scopedReads.Load(), "manual cold and refresh each use one target-scoped reader call")
			require.Zero(t, broadCommands.Load(), "manual missing and unsupported sources never start a broad command")
		})
	}
}
