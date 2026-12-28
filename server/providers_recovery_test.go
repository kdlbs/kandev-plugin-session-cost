package main

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestProviderEstimate(t *testing.T) {
	for label, want := range map[string]string{"claude-acp": "claude", "codex-app-server": "codex", "opencode-acp": "opencode", "antigravity-acp": "antigravity-cli", "antigravity-cli": "antigravity-cli", "Antigravity": "antigravity-cli", "grok-acp": "grok", "": "unsupported", "Claude Code": "claude", "OpenCode": "opencode", "Codex": "codex", "unknown": "unsupported", "not claude": "unsupported"} {
		require.Equal(t, want, estimateProvider(label))
	}
}

func TestProviderEstimateUsesOnlyTheBoundReader(t *testing.T) {
	for _, tc := range []struct{ agent, provider string }{
		{"codex-acp", "codex"}, {"claude-acp", "claude"}, {"opencode-acp", "opencode"}, {"", ""}, {"other", ""},
		{"copilot-acp", "copilot"}, {"Copilot", "copilot"}, {"kilocode-acp", "kilo"},
		{"devin-acp", "devin-cli"}, {"mistral-vibe-acp", "vibe"}, {"auggie", "augment"}, {"pi-acp", "pi"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			f := newUsageEstimateFixture(t, nil, nil)
			f.host.sessions[0].AgentDisplayName = tc.agent
			f.host.sessions[0].AgentProfileName = "Codex"
			r, err := f.p.HandleAction(t.Context(), liveRequest(estimateTranscript, true))
			require.NoError(t, err)
			require.Zero(t, f.tokscaleRuns.Load())
			if tc.provider == "" {
				require.Zero(t, f.readerCalls.Load())
				require.False(t, decode(t, r.Body).Found)
				return
			}
			require.Len(t, f.requests, 1)
			require.Equal(t, tc.provider, f.requests[0].Provider)
		})
	}
}
