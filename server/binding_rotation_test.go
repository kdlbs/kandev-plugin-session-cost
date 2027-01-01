package main

import (
	"context"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	rotationTranscript = "00000000-0000-7000-8000-000000000001"
	nextTranscript     = "00000000-0000-7000-8000-000000000002"
)

// bindingHistory mirrors the Host point lookup: a binding ID returns that exact
// binding however old it is, and a lookup without one returns the latest.
type bindingHistory struct {
	bindings []pluginsdk.UsageCollectionTargetV1
	revoked  map[string]bool
}

func (h *bindingHistory) add(binding, transcript, started string) {
	target := eligibleTestTarget()
	target.SubjectBinding = binding
	target.ExternalSessionID = optionalString(transcript)
	target.SessionStartedAt = optionalString(started)
	h.bindings = append(h.bindings, target)
}

func (h *bindingHistory) list(_ context.Context, query pluginsdk.UsageCollectionTargetQueryV1) (pluginsdk.UsageCollectionTargetPageV1, error) {
	selector := query.CurrentTarget
	var found pluginsdk.UsageCollectionTargetV1
	if selector.SubjectBinding == "" {
		found = h.bindings[len(h.bindings)-1]
	} else {
		if h.revoked[selector.SubjectBinding] {
			return pluginsdk.UsageCollectionTargetPageV1{}, status.Error(codes.NotFound, "revoked")
		}
		for _, target := range h.bindings {
			if target.SubjectBinding == selector.SubjectBinding {
				found = target
			}
		}
		if found.SubjectBinding == "" {
			return pluginsdk.UsageCollectionTargetPageV1{CurrentTarget: true}, nil
		}
	}
	page := pointTargetPage(found)
	if selector.ExternalSessionID != "" && stringValue(found.ExternalSessionID) != selector.ExternalSessionID {
		page.Targets = nil
	}
	return page, nil
}

func rotationPlugin(t *testing.T) (*plugin, *bindingHistory) {
	t.Helper()
	history := &bindingHistory{revoked: map[string]bool{}}
	history.add("first", rotationTranscript, "2027-01-01T10:00:00Z")
	p, _ := historyPlugin(t, exactHistoryFixture{list: history.list})
	target, err := p.resolveUsageTarget(context.Background(), "ws", "task-1", "session-1", rotationTranscript)
	require.NoError(t, err)
	require.Equal(t, "first", target.SubjectBinding)
	return p, history
}

func resolveRotation(p *plugin, transcript string, binding ...string) (string, error) {
	target, err := p.currentSourceTarget(context.Background(), "ws", "task-1", "session-1", transcript, binding...)
	return target.SubjectBinding, err
}

func TestUsageTargetFollowsNewerBindingOfSameTranscript(t *testing.T) {
	p, history := rotationPlugin(t)
	history.add("second", rotationTranscript, "2027-01-01T10:00:00Z")

	// Nothing cached is newer yet, so the collector's earlier binding is proved
	// and replaced.
	binding, err := resolveRotation(p, rotationTranscript, "first")
	require.NoError(t, err)
	require.Equal(t, "second", binding)

	// The cache now holds the newer binding, which outranks the remembered one
	// even after that one is revoked.
	history.revoked["first"] = true
	binding, err = resolveRotation(p, rotationTranscript, "first")
	require.NoError(t, err)
	require.Equal(t, "second", binding)
}

func TestUsageTargetRefusesUnknownRememberedBinding(t *testing.T) {
	history := &bindingHistory{revoked: map[string]bool{}}
	history.add("first", rotationTranscript, "2027-01-01T10:00:00Z")
	p, _ := historyPlugin(t, exactHistoryFixture{list: history.list})

	_, err := resolveRotation(p, rotationTranscript, "never-issued")
	require.ErrorIs(t, err, errUsageScopeChanged)
}

func TestUsageTargetSurvivesTranscriptChangeWithRememberedBinding(t *testing.T) {
	p, history := rotationPlugin(t)
	history.add("second", nextTranscript, "2027-01-01T10:00:00Z")

	binding, err := resolveRotation(p, nextTranscript, "first")
	require.NoError(t, err)
	require.Equal(t, "second", binding)
	binding, err = resolveRotation(p, nextTranscript)
	require.NoError(t, err, "the new transcript must not be left quarantined")
	require.Equal(t, "second", binding)
}

func TestUsageTargetStaleTranscriptDoesNotQuarantine(t *testing.T) {
	p, history := rotationPlugin(t)
	history.add("second", nextTranscript, "2027-01-01T10:00:00Z")

	// A read that started before the transcript changed.
	binding, err := resolveRotation(p, rotationTranscript, "first")
	require.NoError(t, err)
	require.Equal(t, "first", binding, "the old transcript keeps its own binding")
	var cached retainedUsageTarget
	found, err := p.readUsageState(context.Background(), "usage-target-v1", targetCacheKey("ws", "task-1", "session-1"), &cached)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, cached.Quarantined)
	binding, err = resolveRotation(p, nextTranscript)
	require.NoError(t, err)
	require.Equal(t, "second", binding)
}

func TestUsageTargetRefusesRotationWithoutContinuity(t *testing.T) {
	for name, change := range map[string]func(*bindingHistory){
		"revoked": func(h *bindingHistory) {
			h.add("second", rotationTranscript, "2027-01-01T10:00:00Z")
			h.revoked["first"] = true
		},
		"restarted session": func(h *bindingHistory) {
			h.add("second", rotationTranscript, "2027-01-02T10:00:00Z")
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, history := rotationPlugin(t)
			change(history)
			for range 2 {
				_, err := resolveRotation(p, rotationTranscript)
				require.ErrorIs(t, err, errUsageScopeChanged)
			}
		})
	}
}
