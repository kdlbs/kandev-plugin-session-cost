package main

import (
	"context"
	"errors"
	"strings"

	"github.com/kdlbs/kandev/pluginsdk"
)

func (p *plugin) liveUsageAction(ctx context.Context, verified pluginsdk.VerifiedActionContext, refresh bool) (*pluginsdk.PluginActionResponse, error) {
	if verified.ActorID == "" || verified.WorkspaceID == "" || verified.TaskID == "" || verified.SessionID == "" {
		return &pluginsdk.PluginActionResponse{Status: 403, Headers: jsonHeaders(), Body: []byte(`{"error":"live usage is no longer accessible"}`)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.hostRead)
	defer cancel()
	host := p.Host()
	if host == nil {
		return nil, errors.New("host unavailable")
	}
	cfg, err := host.GetConfig(ctx)
	if err != nil {
		return nil, errors.New("host unavailable")
	}
	source := *verified.LiveUsageSource
	warn, high := usageThresholds(cfg)
	switch {
	case source.Status == pluginsdk.LiveUsageSourceNoTranscript && source.TranscriptID == "":
		response := responseForEntries(verified.SessionID, "", nil, warn, high, p.now())
		response.GeneratedAt = ""
		response.ReportState = reportStateReady
		return sessionCostActionResponse(&response)
	case source.Status == pluginsdk.LiveUsageSourceEligible && source.TranscriptID != "" && strings.TrimSpace(source.TranscriptID) == source.TranscriptID:
		return sessionCostActionResponse(p.readLiveToolbarUsage(ctx, cfg, verified.SessionID, source.TranscriptID, refresh, warn, high))
	default:
		response := p.canonicalReadFailure(verified.SessionID, warn, high)
		response.ReportError = "source_ineligible"
		return sessionCostActionResponse(response)
	}
}

func (p *plugin) readLiveToolbarUsage(ctx context.Context, cfg map[string]any, session, transcript string, refresh bool, warn, high float64) *sessionCostResponse {
	command, _ := cfg[configKeyCommand].(string)
	cmd := resolveCommand(strings.TrimSpace(command), p.lookPath)
	view := p.toolbar.Request(cmd, refresh)
	response := responseForEntries(session, transcript, nil, warn, high, p.now())
	if view.snapshot != nil {
		response = responseForEntries(session, transcript, view.snapshot.entries, warn, high, view.snapshot.generatedAt)
		response.Tokscale = view.snapshot.tokscale
		if err := p.checkTokscaleMembership(ctx, &response, usageCoverage{}, inspectLiveMembership); err != nil {
			failure := p.canonicalReadFailure(session, warn, high)
			failure.ReportError = "failed"
			if errors.Is(err, errTokscaleMembership) {
				failure.Compatibility = "source_membership_ambiguous"
			}
			return failure
		}
	}
	response.ReportState, response.ReportError, response.Stale = view.state, view.errCode, view.stale
	response.Tokscale.Command = commandDisplay(cmd)
	response.Tokscale.Source = cmd.Source
	response.Tokscale.Installed = view.errCode != reportErrorUnavailable
	if response.Found {
		response.LiveEstimate = true
		response.Saved = false
	}
	return &response
}
