package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
	"github.com/stretchr/testify/require"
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

func TestScopedPartialCostWithinModel(t *testing.T) {
	var row sessionModelEntry
	require.NoError(t, json.Unmarshal([]byte(`{"sessionId":"transcript","model":"same-model","input":15,"cost":0,"priceCoverageComplete":false,"pricedUsd":0.25}`), &row))
	response := responseForEntries("session", "transcript", []sessionModelEntry{row}, 1, 10, time.Now())
	require.False(t, response.CostKnown)
	require.Equal(t, int64(15), response.Input)
	require.Equal(t, 0.25, *response.Subtotal)
	require.Equal(t, 0.25, *response.Models[0].Subtotal)
}
