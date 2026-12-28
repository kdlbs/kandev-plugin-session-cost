package main

import (
	"encoding/json"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
)

func TestSettingsRefresh(t *testing.T) {
	p, host := historyPlugin(t, retainedProtocolFixture{})
	req := &pluginsdk.PluginActionRequest{ActionKey: actionKeyImportStatus, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "ws"}}
	for _, enabled := range []bool{false, true, false} {
		host.config[configKeyCollect] = enabled
		response, err := p.handleHistoricalImportAction(t.Context(), req)
		require.NoError(t, err)
		var data map[string]any
		require.NoError(t, json.Unmarshal(response.Body, &data))
		require.Equal(t, enabled, data["collection_enabled"])
		require.Equal(t, importStatusNotStarted, data["status"])
	}
}
