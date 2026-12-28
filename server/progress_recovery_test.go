package main

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestImportProgress(t *testing.T) {
	v := publicImportView(historicalImportState{Status: importStatusRunning, ReadAttempts: 1, LastError: "context deadline exceeded", Progress: importProgress{Stage: "reading", Done: 11, Total: 99, ETA: 92}, Cursor: &importCursor{Generation: "PRIVATE"}})
	b, _ := json.Marshal(v)
	require.NotContains(t, string(b), "PRIVATE")
	require.Equal(t, 2, v.Attempt)
	require.True(t, v.TimedOut)
	require.Zero(t, v.ETASeconds)
}
