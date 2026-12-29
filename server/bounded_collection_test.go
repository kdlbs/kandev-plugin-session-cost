package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func rankedSource(id string, prior *uint64, hidden bool) *sourceOwnershipSource {
	source := &sourceOwnershipSource{transcriptID: id, preserveOnly: hidden}
	if prior != nil {
		source.priorByBinding = map[string]sourceOwnershipPriorSource{id: {SourceOrderRank: *prior}}
	}
	if !hidden {
		source.metadata = sourceTargetResult{Status: sourceTargetReady, SourceOrderKey: &sourceOrderKey{PathOrderKey: id}}
	}
	return source
}

func TestAssignSourceOwnershipRanksWithHiddenSources(t *testing.T) {
	at := func(rank uint64) *uint64 { return &rank }
	for _, test := range []struct {
		name    string
		sources []*sourceOwnershipSource
		want    []uint64
		wantErr string
	}{
		{
			name:    "saved order wins over transcript paths",
			sources: []*sourceOwnershipSource{rankedSource("a", at(1), false), rankedSource("b", at(0), true)},
			want:    []uint64{1, 0},
		},
		{
			name:    "an erased source closes its gap",
			sources: []*sourceOwnershipSource{rankedSource("a", at(0), true), rankedSource("b", at(4), true), rankedSource("c", at(2), false)},
			want:    []uint64{0, 2, 1},
		},
		{
			name:    "new sources follow saved sources in transcript order",
			sources: []*sourceOwnershipSource{rankedSource("b", nil, false), rankedSource("a", nil, false), rankedSource("z", at(0), true)},
			want:    []uint64{2, 1, 0},
		},
		{
			name:    "a shared saved rank proves no order",
			sources: []*sourceOwnershipSource{rankedSource("a", at(0), false), rankedSource("b", at(0), true)},
			wantErr: "prior ranks collide",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := assignSourceOwnershipRanks(test.sources)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			got := make([]uint64, 0, len(test.sources))
			for _, source := range test.sources {
				got = append(got, source.rank)
			}
			require.Equal(t, test.want, got)
		})
	}
}

func TestPreserveUnadmittedOwnershipSourcesKeepsAliasesOfAdmittedTranscript(t *testing.T) {
	saved := func(session, transcript string, admitted bool) sourceOwnershipTarget {
		return sourceOwnershipTarget{
			SessionID: session, TranscriptID: transcript, Admitted: admitted,
			OwnershipSourceHandle: bytesOf(0x51), PriorOwnershipSource: &sourceOwnershipPriorSource{},
		}
	}
	targets := []sourceOwnershipTarget{
		saved("active", "Shared", true), saved("alias", "shared", false), saved("closed", "closed", false),
	}
	preserveUnadmittedOwnershipSources(targets)
	require.Equal(t, "Shared", targets[0].TranscriptID)
	require.Equal(t, "shared", targets[1].TranscriptID, "an alias shares the source of the admitted transcript")
	require.Empty(t, targets[2].TranscriptID, "a closed session needs no source read")
}
