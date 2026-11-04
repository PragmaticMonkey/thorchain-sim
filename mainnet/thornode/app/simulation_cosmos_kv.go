package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// This binding exists only in discarded simulation contexts. Registering it
// must not change how any committed mainnet transaction or ordinary query runs.
type simulationKVContextKey struct{}
type simulationKVCollector struct{ entries []SimulationKVQueryTrace }

type SimulationKVQueryTrace struct {
	Store      string `json:"store"`
	Key        []byte `json:"key"`
	GasUsed    uint64 `json:"gas_used"`
	ValueBytes int    `json:"value_bytes"`
	Found      bool   `json:"found"`
}

type simulationKVRequest struct {
	CosmosKV *struct {
		Store string `json:"store"`
		Key   []byte `json:"key"`
	} `json:"cosmos_kv"`
}

func (app *THORChainApp) simulationCosmosKVQuery(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
	collector, enabled := ctx.Value(simulationKVContextKey{}).(*simulationKVCollector)
	if !enabled {
		return wasmkeeper.NoCustomQuerier(ctx, raw)
	}
	if len(raw) > 8192 {
		return nil, fmt.Errorf("cosmos_kv request exceeds 8192 bytes")
	}
	var request simulationKVRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("trailing cosmos_kv query data")
	}
	if request.CosmosKV == nil || len(request.CosmosKV.Key) == 0 || len(request.CosmosKV.Key) > 4096 {
		return nil, fmt.Errorf("cosmos_kv requires a 1..4096 byte key")
	}
	query := request.CosmosKV
	key, exists := app.keys[query.Store]
	if !exists || key == nil {
		return nil, fmt.Errorf("unknown persistent cosmos store: %s", query.Store)
	}
	before := ctx.GasMeter().GasConsumed()
	value, err := runtime.NewKVStoreService(key).OpenKVStore(ctx).Get(query.Key)
	if err != nil {
		return nil, err
	}
	if len(value) > 1<<20 {
		return nil, fmt.Errorf("cosmos_kv value exceeds 1 MiB")
	}
	response, err := json.Marshal(struct {
		Value []byte `json:"value"`
	}{Value: value})
	if len(collector.entries) < 4096 {
		collector.entries = append(collector.entries, SimulationKVQueryTrace{
			Store: query.Store, Key: append([]byte(nil), query.Key...),
			GasUsed: ctx.GasMeter().GasConsumed() - before, ValueBytes: len(value), Found: value != nil,
		})
	}
	return response, err
}
