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
	Operation  string `json:"operation,omitempty"`
	Records    int    `json:"records,omitempty"`
}

type simulationKVRequest struct {
	CosmosKV *struct {
		Store string `json:"store"`
		Key   []byte `json:"key"`
	} `json:"cosmos_kv"`
	CosmosKVRange *struct {
		Store   string `json:"store"`
		Prefix  []byte `json:"prefix"`
		After   []byte `json:"after"`
		Reverse bool   `json:"reverse"`
		Limit   uint32 `json:"limit"`
	} `json:"cosmos_kv_range"`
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
	if request.CosmosKVRange != nil {
		if request.CosmosKV != nil {
			return nil, fmt.Errorf("select one cosmos_kv operation")
		}
		query := request.CosmosKVRange
		if len(query.Prefix) == 0 || len(query.Prefix) > 4096 || len(query.After) > 4096 || query.Limit == 0 || query.Limit > 128 {
			return nil, fmt.Errorf("cosmos_kv_range requires a prefix and limit 1..128")
		}
		if query.After != nil && !bytes.HasPrefix(query.After, query.Prefix) {
			return nil, fmt.Errorf("cursor outside prefix")
		}
		key, exists := app.keys[query.Store]
		if !exists || key == nil {
			return nil, fmt.Errorf("unknown persistent cosmos store: %s", query.Store)
		}
		end := append([]byte(nil), query.Prefix...)
		for len(end) > 0 && end[len(end)-1] == 255 {
			end = end[:len(end)-1]
		}
		if len(end) > 0 {
			end[len(end)-1]++
		} else {
			end = nil
		}
		start := query.Prefix
		if query.After != nil {
			if query.Reverse {
				end = query.After
			} else {
				start = append(append([]byte(nil), query.After...), 0)
			}
		}
		before := ctx.GasMeter().GasConsumed()
		store := runtime.NewKVStoreService(key).OpenKVStore(ctx)
		iterator, err := store.Iterator(start, end)
		if query.Reverse {
			if err == nil {
				iterator.Close()
			}
			iterator, err = store.ReverseIterator(start, end)
		}
		if err != nil {
			return nil, err
		}
		defer iterator.Close()
		type record struct {
			Key   []byte `json:"key"`
			Value []byte `json:"value"`
		}
		response := struct {
			Records []record `json:"records"`
			Next    []byte   `json:"next"`
		}{Records: []record{}}
		size := 0
		for ; iterator.Valid() && len(response.Records) < int(query.Limit); iterator.Next() {
			k, v := iterator.Key(), iterator.Value()
			size += len(k) + len(v)
			if size > 1<<20 {
				return nil, fmt.Errorf("cosmos_kv_range page exceeds 1 MiB")
			}
			response.Records = append(response.Records, record{append([]byte{}, k...), append([]byte{}, v...)})
		}
		// SDK cacheMergeIterator.Error reports normal exhaustion as invalid.
		// Match native keeper iteration, which terminates on Valid()==false.
		if iterator.Valid() {
			response.Next = response.Records[len(response.Records)-1].Key
		}
		if len(collector.entries) < 4096 {
			collector.entries = append(collector.entries, SimulationKVQueryTrace{
				Store: query.Store, Key: append([]byte(nil), query.Prefix...), GasUsed: ctx.GasMeter().GasConsumed() - before,
				ValueBytes: size, Found: len(response.Records) > 0, Operation: "range", Records: len(response.Records),
			})
		}
		// json.Marshal base64-encodes the byte records, matching the single-read binding.
		return json.Marshal(response)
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
