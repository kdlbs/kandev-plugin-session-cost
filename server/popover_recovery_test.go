package main

import (
	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestPartialSessionCost(t *testing.T) {
	var rows []pluginsdk.SessionUsageMeasurement
	for _, pair := range []struct {
		name     string
		n, total int64
	}{{"luna", 5, 36027}, {"terra", 25, 527712}, {"sol", 12, 351892}, {"astra", 11, 447259}} {
		for i := int64(0); i < pair.n; i++ {
			amount := pair.total / pair.n
			if i == 0 {
				amount += pair.total % pair.n
			}
			rows = append(rows, pluginsdk.SessionUsageMeasurement{Model: pair.name, CostBasis: "estimated", CostSubcents: &amount, Currency: "USD"})
		}
	}
	rows = append(rows, pluginsdk.SessionUsageMeasurement{Model: "astra"})
	r := responseFromSaved(rows, "s", 1, 10)
	require.False(t, r.CostKnown)
	require.Equal(t, 1, r.Unpriced)
	require.Equal(t, 53, r.Priced)
	require.Equal(t, 136.289, r.Cost)
	require.Equal(t, 44.7259, r.Models[3].Cost)
	require.Equal(t, 1, r.Models[3].Unpriced)
}
