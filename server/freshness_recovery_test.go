package main

import (
	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSessionFreshness(t *testing.T) {
	r := responseFromSaved([]pluginsdk.SessionUsageMeasurement{{CollectedAt: "2026-12-16T10:19:16.123Z"}, {CollectedAt: "2026-12-16T10:19:16Z"}}, "s", 1, 10)
	require.Equal(t, "2026-12-16T10:19:16.123Z", r.LastRefresh)
}
