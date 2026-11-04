package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/cosmos/cosmos-sdk/runtime"
	"os"
	"testing"

	storetypes "cosmossdk.io/store/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func TestSimulationCosmosKVIsolationMeteringAndMissing(t *testing.T) {
	app, parent := simulationFixture(t)
	pool, err := app.ThorchainKeeper.GetPool(parent, common.BTCAsset)
	require.NoError(t, err)
	pool.Asset = common.BTCAsset
	require.NoError(t, app.ThorchainKeeper.SetPool(parent, pool))
	raw := json.RawMessage(`{"cosmos_kv":{"store":"thorchain","key":"cG9vbC8vQlRDLkJUQw=="}}`)
	_, err = app.simulationCosmosKVQuery(parent, raw)
	require.ErrorContains(t, err, "custom")
	before := simulationStateDigest(app, parent)
	collector := &simulationKVCollector{}
	ctx, _ := parent.CacheContext()
	ctx = ctx.WithGasMeter(storetypes.NewGasMeter(1_000_000)).WithValue(simulationKVContextKey{}, collector)
	response, err := app.simulationCosmosKVQuery(ctx, raw)
	require.NoError(t, err)
	var decoded struct {
		Value []byte `json:"value"`
	}
	require.NoError(t, json.Unmarshal(response, &decoded))
	require.Equal(t, app.appCodec.MustMarshal(&pool), decoded.Value)
	require.Len(t, collector.entries, 1)
	require.Positive(t, collector.entries[0].GasUsed)
	require.True(t, collector.entries[0].Found)
	_, err = app.simulationCosmosKVQuery(ctx, json.RawMessage(`{"cosmos_kv":{"store":"thorchain","key":"bWlzc2luZw=="}}`))
	require.NoError(t, err)
	require.False(t, collector.entries[1].Found)
	for _, request := range []string{
		`{"cosmos_kv":{"store":"nonexistent","key":"YQ=="}}`,
		`{"cosmos_kv":{"store":"thorchain","key":""}}`,
		`{"cosmos_kv":{"store":"thorchain","key":"YQ==","write":true}}`,
		`{"cosmos_kv":{"store":"thorchain","key":"YQ=="}}{}`,
	} {
		_, err = app.simulationCosmosKVQuery(ctx, json.RawMessage(request))
		require.Error(t, err)
	}
	require.Equal(t, before, simulationStateDigest(app, parent))
}

func TestSimulationCosmosKVHaltParityAndSharedGlobalFlags(t *testing.T) {
	f := newPreparedNativeFixture(t, "kv-halt-parity", 1)
	usdt, err := common.NewAsset("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	require.NoError(t, err)
	assets := []common.Asset{common.BTCAsset, common.ETHAsset, usdt}
	for _, asset := range assets {
		pool := thortypes.NewPool()
		pool.Asset, pool.Status = asset, thortypes.PoolStatus_Available
		require.NoError(t, f.app.ThorchainKeeper.SetPool(f.parent, pool))
	}
	cases := []struct {
		key            string
		value          int64
		globalRagnarok bool
	}{
		{"", 0, false}, {"HaltTrading", 1, false}, {"HaltTrading", 101, false},
		{"HaltChainGlobal", 100, false}, {"NodePauseChainGlobal", 100, false},
		{"NodePauseChainGlobal", 99, false}, {"HaltETHTrading", 100, false},
		{"SolvencyHaltETHChain", 100, false}, {"HaltETHChain", 100, false},
		{"RAGNAROK-ETH-ETH", 1, false}, {"RAGNAROK-ETH-USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7", 1, false},
		{"", 1, true},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s-%d-%t", c.key, c.value, c.globalRagnarok), func(t *testing.T) {
			ctx, _ := f.parent.CacheContext()
			if c.key != "" {
				f.app.ThorchainKeeper.SetMimir(ctx, c.key, c.value)
			}
			if c.globalRagnarok {
				f.app.ThorchainKeeper.SetRagnarokBlockHeight(ctx, c.value)
			}
			before := simulationStateDigest(f.app, ctx)
			msg, err := json.Marshal(map[string]any{"sim_pool_load": map[string]any{"assets": []string{assets[0].String(), assets[1].String(), assets[2].String()}}})
			require.NoError(t, err)
			result, err := f.app.SimulateOnContext(ctx, false, SimulationRequest{Contract: f.arb.String(), Msg: msg, Overrides: []string{f.arb.String() + ":" + os.Getenv("RUJIRA_KV_ARB_WASM")}})
			require.NoError(t, err)
			var observed []struct {
				TradingHalted bool `json:"trading_halted"`
			}
			require.NoError(t, json.Unmarshal(result.Data, &observed))
			require.Len(t, observed, len(assets))
			k := f.app.ThorchainKeeper
			for i, asset := range assets {
				expected := k.IsGlobalTradingHalted(ctx) || k.IsChainTradingHalted(ctx, asset.Chain) || k.IsChainHalted(ctx, asset.Chain) || k.IsRagnarok(ctx, []common.Asset{asset})
				require.Equal(t, expected, observed[i].TradingHalted, asset.String())
			}
			counts := map[string]int{}
			for _, q := range result.CustomQueries {
				counts[string(q.Key)]++
			}
			for key, count := range counts {
				require.Equal(t, 1, count, key)
			}
			require.Equal(t, before, simulationStateDigest(f.app, ctx))
		})
	}
}

func TestSimulationCosmosKVRangePaginationAndIsolation(t *testing.T) {
	app, parent := simulationFixture(t)
	before := simulationStateDigest(app, parent)
	ctx, _ := parent.CacheContext()
	ctx = ctx.WithGasMeter(storetypes.NewGasMeter(10_000_000)).WithValue(simulationKVContextKey{}, &simulationKVCollector{})
	store := runtime.NewKVStoreService(app.keys["thorchain"]).OpenKVStore(ctx)
	for i := 0; i < 260; i++ {
		require.NoError(t, store.Set([]byte(fmt.Sprintf("test-range/%03d", i)), []byte(fmt.Sprintf("value-%d", i))))
	}
	for _, reverse := range []bool{false, true} {
		var cursor []byte
		var keys [][]byte
		for {
			raw, err := json.Marshal(map[string]any{"cosmos_kv_range": map[string]any{"store": "thorchain", "prefix": []byte("test-range/"), "after": cursor, "reverse": reverse, "limit": 128}})
			require.NoError(t, err)
			_, err = app.simulationCosmosKVQuery(parent, raw)
			require.Error(t, err)
			response, err := app.simulationCosmosKVQuery(ctx, raw)
			require.NoError(t, err)
			var page struct {
				Records []struct{ Key, Value []byte }
				Next    []byte
			}
			require.NoError(t, json.Unmarshal(response, &page))
			for _, row := range page.Records {
				require.True(t, bytes.HasPrefix(row.Key, []byte("test-range/")))
				keys = append(keys, row.Key)
			}
			if page.Next == nil {
				break
			}
			cursor = page.Next
		}
		require.Len(t, keys, 260)
		for i := 1; i < len(keys); i++ {
			if reverse {
				require.True(t, bytes.Compare(keys[i-1], keys[i]) > 0)
			} else {
				require.True(t, bytes.Compare(keys[i-1], keys[i]) < 0)
			}
		}
	}
	for _, extra := range []map[string]any{{"limit": 0}, {"limit": 129}, {"after": base64.StdEncoding.EncodeToString([]byte("outside"))}, {"prefix": ""}} {
		body := map[string]any{"store": "thorchain", "prefix": []byte("test-range/"), "limit": 128}
		for k, v := range extra {
			body[k] = v
		}
		raw, _ := json.Marshal(map[string]any{"cosmos_kv_range": body})
		_, err := app.simulationCosmosKVQuery(ctx, raw)
		require.Error(t, err)
	}
	require.Equal(t, before, simulationStateDigest(app, parent))
}

func TestSimulationCosmosKVNativeStorageParity(t *testing.T) {
	f := newPreparedNativeFixture(t, "kv-storage-parity", 1)
	for _, scenario := range []string{"normal", "zero-mimir", "pool-ragnarok", "advanced-disabled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, _ := f.parent.CacheContext()
			if scenario == "zero-mimir" {
				f.app.ThorchainKeeper.SetMimir(ctx, "KVZero", 0)
			}
			if scenario == "pool-ragnarok" {
				f.app.ThorchainKeeper.SetPoolRagnarokStart(ctx, common.BTCAsset)
			}
			if scenario == "advanced-disabled" {
				f.app.ThorchainKeeper.SetMimir(ctx, "EnableAdvSwapQueue", 0)
			}
			before := simulationStateDigest(f.app, ctx)
			var prior json.RawMessage
			for _, raw := range []bool{false, true} {
				msg, err := json.Marshal(map[string]any{"sim_native_load": map[string]any{
					"raw": raw, "queue": true, "mimirs": []string{"KVZero", "EnableAdvSwapQueue", "HaltTrading"},
					"backing": []string{"btc-btc", "eth-eth"}, "addresses": []string{f.arb.String(), f.owner.String(), f.fins[0].String()}, "aggregate": true,
				}})
				require.NoError(t, err)
				result, err := f.app.SimulateOnContext(ctx, false, SimulationRequest{Contract: f.arb.String(), Msg: msg, Overrides: []string{f.arb.String() + ":" + os.Getenv("RUJIRA_KV_ARB_WASM")}})
				require.NoError(t, err)
				if prior != nil {
					require.JSONEq(t, string(prior), string(result.Data))
				}
				prior = result.Data
			}
			require.Equal(t, before, simulationStateDigest(f.app, ctx))
		})
	}
}

func TestSimulationCosmosKVPreparedNativeSettlement(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("markets-%d", count), func(t *testing.T) {
			f := newPreparedNativeFixture(t, "kv-prepared-settlement", count)
			before := simulationStateDigest(f.app, f.parent)
			for _, objective := range []string{"total_rujira_surplus", "fin_surplus"} {
				first := SimulationRequest{Overrides: []string{f.arb.String() + ":" + os.Getenv("RUJIRA_KV_FINAL_WASM")}, Balances: []string{f.arb.String(), f.fees.String()}}
				for _, fin := range f.fins {
					first.Executions = append(first.Executions, SimulationCall{Contract: fin.String(), Sender: f.owner.String(), Msg: json.RawMessage(fmt.Sprintf(`{"arb":{"objective":%q}}`, objective))})
				}
				results, err := f.app.SimulateSequenceOnContext(f.parent, []SimulationRequest{first, {Overrides: first.Overrides, Balances: first.Balances}})
				require.NoError(t, err)
				jobs, fills := 0, 0
				for _, result := range results {
					for _, job := range result.Scheduled {
						jobs++
						require.Empty(t, job.Error)
						require.Less(t, job.GasUsed, uint64(2_000_000))
					}
					for _, event := range result.Events {
						if event.Type == "wasm-rujira-fin/arb_lot" {
							fills++
						}
					}
				}
				require.Equal(t, 5*count, jobs)
				require.Equal(t, 1, fills, "shared pool executes only once")
				require.Empty(t, results[len(results)-1].QueueAfter)
				require.Equal(t, before, simulationStateDigest(f.app, f.parent))
			}
		})
	}
}
