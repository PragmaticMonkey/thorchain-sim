package app

import (
	"encoding/json"
	"os"
	"testing"

	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Measure the full contract query, including host serialization and WASM decoding,
// through the unchanged develop binding. The fixture is explicitly synthetic.
func TestSimulationDirectKVReadGas(t *testing.T) {
	path := os.Getenv("RUJIRA_KV_PROFILE_WASM")
	if path == "" {
		t.Skip("set RUJIRA_KV_PROFILE_WASM to the measured query build")
	}
	t.Setenv("RUJIRA_ARB_WASM", path)
	f := newPreparedNativeFixture(t, "single", 1)
	assets := []string{"BTC.BTC", "ETH.ETH", "BCH.BCH", "LTC.LTC", "DOGE.DOGE", "AVAX.AVAX", "BSC.BNB", "BASE.ETH", "GAIA.ATOM", "TRON.TRX", "SOL.SOL", "XRP.XRP", "ZEC.ZEC", "ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48", "ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7", "AVAX.USDC-0XB97EF9EF8734C71904D8002F8B6BC66DD9C48A6E", "TRON.USDT-TR7NHQJEKQXGTCI8Q8ZY4PL8OTSZGJLJ6T"}
	for _, name := range assets[1:] {
		asset, err := common.NewAsset(name)
		require.NoError(t, err)
		pool := thorchain.NewPool()
		pool.Asset = asset
		pool.Status = thortypes.PoolStatus_Available
		pool.Decimals = 8
		pool.BalanceAsset = cosmos.NewUint(100_000_000_000)
		pool.BalanceRune = cosmos.NewUint(200_000_000_000)
		pool.LPUnits = cosmos.NewUint(100_000_000_000)
		require.NoError(t, f.app.ThorchainKeeper.SetPool(f.parent, pool))
	}
	type probe struct {
		name            string
		pools           []string
		mimirs, backing []string
		address, denom  string
	}
	probes := []probe{
		{name: "pool-one", pools: assets[:1]}, {name: "pools-17", pools: assets},
		{name: "mimir-existing", mimirs: []string{"EnableAdvSwapQueue"}}, {name: "mimir-missing", mimirs: []string{"NoSuchFlag"}},
		{name: "backing", backing: []string{"BTC-BTC"}},
		{name: "balance-existing", address: f.arb.String(), denom: "btc-btc"},
		{name: "balance-missing", address: f.arb.String(), denom: "eth-eth"},
		{name: "balance-module", address: authtypes.NewModuleAddress(thorchain.AsgardName).String(), denom: "rune"},
	}
	before := simulationStateDigest(f.app, f.parent)
	rows := []map[string]any{}
	for _, p := range probes {
		var prior any
		for _, raw := range []bool{false, true} {
			var msg any
			if p.pools != nil {
				msg = map[string]any{"sim_compare_pools": map[string]any{"raw": raw, "assets": p.pools}}
			} else {
				values := map[string]any{"raw": raw, "mimirs": []string{}, "backing": []string{}, "addresses": []string{}, "balance_reads": []any{}}
				if p.mimirs != nil {
					values["mimirs"] = p.mimirs
				}
				if p.backing != nil {
					values["backing"] = p.backing
				}
				if p.address != "" {
					values["balance_reads"] = []any{map[string]string{"address": p.address, "denom": p.denom}}
				}
				msg = map[string]any{"sim_native_load": values}
			}
			wire, err := json.Marshal(msg)
			require.NoError(t, err)
			result, err := f.app.SimulateOnContext(f.parent, false, SimulationRequest{Contract: f.arb.String(), Msg: wire, GasLimit: 1_000_000_000})
			require.NoError(t, err)
			var value any
			require.NoError(t, json.Unmarshal(result.Data, &value))
			if raw {
				require.Equal(t, prior, value, p.name)
			} else {
				prior = value
			}
			require.Len(t, result.WasmCalls, 1)
			if raw && p.address != "" {
				require.Empty(t, result.CustomQueries, "bank balances must use the native bank query")
			}
			t.Logf("%s raw=%v gas=%d", p.name, raw, result.WasmCalls[0].GasUsed)
			rows = append(rows, map[string]any{"probe": p.name, "raw": raw, "result": result})
		}
	}
	require.Equal(t, before, simulationStateDigest(f.app, f.parent))
	savePreparedNative(t, "direct-kv-storage", map[string]any{"synthetic_fixture": true, "parent_unchanged": true, "probes": rows})
}

// Compare the contract policy with actual current-develop pool query outcomes.
func TestSimulationDirectKVHaltParity(t *testing.T) {
	path := os.Getenv("RUJIRA_KV_PROFILE_WASM")
	if path == "" {
		t.Skip("set RUJIRA_KV_PROFILE_WASM to the measured query build")
	}
	t.Setenv("RUJIRA_ARB_WASM", path)
	f := newPreparedNativeFixture(t, "single", 1)
	for _, key := range []string{"HaltTrading", "HaltChainGlobal", "NodePauseChainGlobal", "HaltBTCTrading", "HaltBTCChain", "SolvencyHaltBTCChain", "RAGNAROK-BTC-BTC"} {
		for _, value := range []int64{0, 99, 100, 101} {
			t.Run(key+"/"+cosmos.NewInt(value).String(), func(t *testing.T) {
				child, _ := f.parent.CacheContext()
				f.app.ThorchainKeeper.SetMimir(child, key, value)
				wire, err := json.Marshal(map[string]any{"sim_compare_pools": map[string]any{"raw": true, "assets": []string{"BTC.BTC", "BTC.BTC"}}})
				require.NoError(t, err)
				result, err := f.app.SimulateOnContext(child, false, SimulationRequest{Contract: f.arb.String(), Msg: wire, GasLimit: 1_000_000_000})
				require.NoError(t, err)
				var raw []struct {
					Halted bool `json:"trading_halted"`
				}
				require.NoError(t, json.Unmarshal(result.Data, &raw))
				require.Len(t, raw, 2)
				nativeResult, err := f.app.SimulateOnContext(child, false, SimulationRequest{Contract: f.arb.String(), NativeProbes: []SimulationNativeProbe{{Path: "/types.Query/Pool", Data: mustPoolRequest(t, "BTC.BTC")}}, GasLimit: 1_000_000_000})
				require.NoError(t, err)
				var pool thortypes.QueryPoolResponse
				require.NoError(t, pool.Unmarshal(nativeResult.NativeProbeResults[0].Response))
				require.Equal(t, pool.TradingHalted, raw[0].Halted)
				require.Equal(t, raw[0].Halted, raw[1].Halted)
				seen := map[string]bool{}
				for _, q := range result.CustomQueries {
					if len(q.Key) >= 6 && string(q.Key[:6]) == "pool//" {
						continue
					}
					k := q.Store + string(q.Key)
					require.False(t, seen[k], "duplicate global/chain read: %s", k)
					seen[k] = true
				}
			})
		}
	}
	// Global Ragnarok and pool status are independent of height-based Mimir flags.
	for _, name := range []string{"ragnarok-global", "staged", "suspended", "tcy-halted", "tcy-future"} {
		t.Run(name, func(t *testing.T) {
			child, _ := f.parent.CacheContext()
			asset := common.BTCAsset
			if name == "ragnarok-global" {
				f.app.ThorchainKeeper.SetRagnarokBlockHeight(child, 101)
			}
			pool, err := f.app.ThorchainKeeper.GetPool(child, asset)
			require.NoError(t, err)
			if name == "staged" {
				pool.Status = thortypes.PoolStatus_Staged
			}
			if name == "suspended" {
				pool.Status = thortypes.PoolStatus_Suspended
			}
			if name == "tcy-halted" || name == "tcy-future" {
				asset, err = common.NewAsset("THOR.TCY")
				require.NoError(t, err)
				pool.Asset = asset
				v := int64(100)
				if name == "tcy-future" {
					v = 101
				}
				f.app.ThorchainKeeper.SetMimir(child, "HaltTCYTrading", v)
			}
			require.NoError(t, f.app.ThorchainKeeper.SetPool(child, pool))
			wire, err := json.Marshal(map[string]any{"sim_compare_pools": map[string]any{"raw": true, "assets": []string{asset.String()}}})
			require.NoError(t, err)
			result, err := f.app.SimulateOnContext(child, false, SimulationRequest{Contract: f.arb.String(), Msg: wire, GasLimit: 1_000_000_000})
			require.NoError(t, err)
			var raw []struct {
				Halted bool `json:"trading_halted"`
			}
			require.NoError(t, json.Unmarshal(result.Data, &raw))
			if name == "tcy-halted" || name == "tcy-future" {
				require.Equal(t, f.app.ThorchainKeeper.IsTradingHalt(child, &thortypes.MsgSwap{Tx: common.Tx{Coins: common.Coins{common.NewCoin(asset, cosmos.NewUint(1))}}, TargetAsset: common.RuneAsset()}), raw[0].Halted)
			} else {
				require.True(t, raw[0].Halted)
			}
		})
	}

}

func mustPoolRequest(t *testing.T, asset string) []byte {
	t.Helper()
	raw, err := (&thortypes.QueryPoolRequest{Asset: asset}).Marshal()
	require.NoError(t, err)
	return raw
}
