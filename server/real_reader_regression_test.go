package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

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
