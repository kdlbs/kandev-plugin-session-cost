package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnverifiedPriceReachesTheResponse(t *testing.T) {
	var entries []sessionModelEntry
	require.NoError(t, json.Unmarshal([]byte(`[
		{"sessionId":"s","model":"a","input":1,"cost":0.5,"priceCoverageComplete":true,"priceUnverified":true},
		{"sessionId":"s","model":"b","input":1,"cost":0.5,"priceCoverageComplete":true}
	]`), &entries))
	response := responseForEntries("k", "s", entries, 1, 10, time.Unix(0, 0))
	require.True(t, response.CostKnown)
	require.True(t, response.PriceUnverified)
	require.True(t, response.Models[0].PriceUnverified)
	require.False(t, response.Models[1].PriceUnverified)
}
