package app

import (
	"encoding/json"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

type simulationKVContextKey struct{}
type simulationKVCollector struct{ entries []SimulationKVQueryTrace }
type SimulationKVQueryTrace struct {
	Store      string `json:"store"`
	Key        []byte `json:"key"`
	GasUsed    uint64 `json:"gas_used"`
	ValueBytes int    `json:"value_bytes"`
	Found      bool   `json:"found"`
}

// Observe the upstream binding without replacing its validation, storage read,
// error handling, or gas accounting. Ordinary contexts do not collect traces.
func (app *THORChainApp) tracedCosmosKVQuery(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
	collector, enabled := ctx.Value(simulationKVContextKey{}).(*simulationKVCollector)
	if !enabled {
		return app.cosmosKVQuery(ctx, raw)
	}
	before := ctx.GasMeter().GasConsumed()
	response, err := app.cosmosKVQuery(ctx, raw)
	if err == nil && len(collector.entries) < 4096 {
		var request struct {
			CosmosKV cosmosKVRequest `json:"cosmos_kv"`
		}
		var result struct {
			Value []byte `json:"value"`
		}
		if json.Unmarshal(raw, &request) == nil && json.Unmarshal(response, &result) == nil {
			collector.entries = append(collector.entries, SimulationKVQueryTrace{Store: request.CosmosKV.Store, Key: request.CosmosKV.Key, GasUsed: ctx.GasMeter().GasConsumed() - before, ValueBytes: len(result.Value), Found: result.Value != nil})
		}
	}
	return response, err
}
