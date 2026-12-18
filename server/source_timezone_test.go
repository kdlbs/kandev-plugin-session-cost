package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSourceTimezoneUsesTokscalePinnedBucketCalendar(t *testing.T) {
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(`{"scanner":{"bucketTimezone":"America/Los_Angeles"}}`), 0o600))
	t.Setenv("TOKSCALE_CONFIG_DIR", configDir)
	t.Setenv("TZ", "UTC")

	require.Equal(t, "America/Los_Angeles", sourceTimezone())
	instant, err := time.Parse(time.RFC3339, "2026-03-08T07:30:00Z")
	require.NoError(t, err)
	require.Equal(t, "2026-03-07", collectionDate(instant))
}

func useTokscaleUTCBucketForTest(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(`{"scanner":{"bucketTimezone":"UTC"}}`), 0o600))
	t.Setenv("TOKSCALE_CONFIG_DIR", configDir)
}

func useTokscaleUnpinnedBucketForTest(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(`{"scanner":{}}`), 0o600))
	t.Setenv("TOKSCALE_CONFIG_DIR", configDir)
}

func TestSourceTimezoneUsesLocalCalendarWhenTokscaleBucketIsUnpinned(t *testing.T) {
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(`{"scanner":{}}`), 0o600))
	t.Setenv("TOKSCALE_CONFIG_DIR", configDir)
	t.Setenv("TZ", "America/Los_Angeles")

	require.Equal(t, "America/Los_Angeles", sourceTimezone())
	instant, err := time.Parse(time.RFC3339, "2026-03-08T07:30:00Z")
	require.NoError(t, err)
	require.Equal(t, "2026-03-07", collectionDate(instant))
}
