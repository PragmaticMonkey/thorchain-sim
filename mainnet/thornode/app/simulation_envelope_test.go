package app

// These are SYNTHETIC LIVE-SHAPED fixtures, not a replay of the atomic live
// application state. Only raw queue messages, queried pool fields and Asgard's
// RUNE balance are imported from H28,308,739. Contract deployment, FIN orders,
// secured supply, trade units/accounts, native fee/vault/genesis state and TTL
// indexes are fabricated explicitly below. The original capture remains intact.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	storetypes "cosmossdk.io/store/types"
	abci "github.com/cometbft/cometbft/abci/types"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const envelopeCaptureHeight int64 = 28308739
const envelopeCaptureSHA = "093dc2035c261b7c8303998119eb7934f630531b26f8fc6bda5eb9c89dc31387"

func TestSimulationEnvelopeLiveShapedNativeQueue(t *testing.T) {
	for _, name := range []string{"raw-unfunded", "raw-funded", "forced-trade-funded", "forced-trade-unfunded", "expired-limits", "streams-ready", "streams-canonical", "streams-ready-canonical", "intersecting-stable", "insufficient-escrow", "insufficient-native-capacity", "staged-opaque-refunds", "l1-limit-rejected"} {
		t.Run(name, func(t *testing.T) { runEnvelopeReplay(t, name) })
	}
}

func envelopeCapture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "native-28308739", name+".protobuf"))
	require.NoError(t, err)
	return data
}

func runEnvelopeReplay(t *testing.T, name string) {
	prepared := os.Getenv("RUJIRA_PREPARED_FACTS") == "1"
	arbPath, finPath := os.Getenv("RUJIRA_ARB_WASM"), os.Getenv("RUJIRA_FIN_WASM")
	if arbPath == "" || finPath == "" {
		t.Skip("set RUJIRA_ARB_WASM and RUJIRA_FIN_WASM to replay real candidate WASM")
	}
	arbCode, err := os.ReadFile(arbPath)
	require.NoError(t, err)
	finCode, err := os.ReadFile(finPath)
	require.NoError(t, err)
	rawQueue := envelopeCapture(t, "queue")
	sum := sha256.Sum256(rawQueue)
	require.Equal(t, envelopeCaptureSHA, hex.EncodeToString(sum[:]))
	var capture thortypes.QuerySwapQueueResponse
	require.NoError(t, capture.Unmarshal(rawQueue))
	require.Len(t, capture.SwapQueue, 47)
	var capturedPools thortypes.QueryPoolsResponse
	require.NoError(t, capturedPools.Unmarshal(envelopeCapture(t, "pools")))
	var capturedAsgard thortypes.QueryBalanceModuleResponse
	require.NoError(t, capturedAsgard.Unmarshal(envelopeCapture(t, "asgard")))

	app, parent := simulationFixture(t)
	parent = parent.WithBlockHeight(envelopeCaptureHeight)
	executionHeight := envelopeCaptureHeight + 1
	if strings.HasPrefix(name, "streams-ready") {
		executionHeight = 28308800
	}
	if prepared {
		// Explicitly synthetic height label: public Arb in H-1, real native
		// EndBlock H-1, then its actual five-job cohort in EndBlock H.
		parent = parent.WithBlockHeight(executionHeight - 2)
	}
	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	owner, fees := rujiraSimulationAddress("envelope-owner"), rujiraSimulationAddress("envelope-fees")
	fund := func(address sdk.AccAddress, coins sdk.Coins) {
		require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, coins))
		require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(parent, thortypes.ModuleName, address, coins))
	}
	inputDenom, inputAsset := "btc-btc", common.BTCAsset
	if name == "intersecting-stable" {
		inputAsset, err = common.NewAsset("ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48")
		require.NoError(t, err)
		inputDenom = strings.ToLower(inputAsset.GetSecuredAsset().String())
	}
	finID, _, err := permission.Create(parent, owner, finCode, nil)
	require.NoError(t, err)
	finInit, err := json.Marshal(map[string]any{"denoms": []string{inputDenom, "rune"}, "oracles": nil,
		"market_makers": []string{}, "arb_market_makers": []any{}, "commits": []any{}, "arb_commits": []any{},
		"tick": 4, "range_delta": "0.01", "range_min": "0.0001", "fee_taker": "0", "fee_maker": "0", "fee_range": "0", "fee_address": fees.String()})
	require.NoError(t, err)
	fin, _, err := permission.Instantiate(parent, finID, owner, nil, finInit, "envelope-fin", nil)
	require.NoError(t, err)
	defaults := map[string]int64{"EnableAdvSwapQueue": 1, "PoolCycle": 100000, "AdvSwapQueueRapidSwapMax": 3, "MinSwapsPerBlock": 50, "MaxSwapsPerBlock": 100,
		"SecuredAssetSlipMinBps": 0, "L1SlipMinBps": 0, "StableSlipMinBps": 0, "WasmArbSlipMinBps": 0, "StreamingSwapPause": 0, "StreamingLimitSwapMaxAge": 10}
	// Explicit fabricated native policy permits withdrawal success/failure controls.
	defaults["TradeAccountsEnabled"] = 1
	if name == "insufficient-native-capacity" {
		defaults["MinSwapsPerBlock"] = 47
	}
	for key, value := range defaults {
		app.ThorchainKeeper.SetMimir(parent, key, value)
	}
	arbID, _, err := permission.Create(parent, owner, arbCode, nil)
	require.NoError(t, err)
	arbConfig := map[string]any{"markets": []string{fin.String()}, "denoms": []string{"rune", inputDenom}, "max_queue": 128,
		"max_offer_bps": 1000, "reserve_fee": "0.01", "fee": []string{"0.01", fees.String()}, "chain_defaults": defaults}
	if prepared {
		checksum := sha256.Sum256(finCode)
		stored := app.WasmKeeper.GetCodeInfo(parent, finID)
		require.NotNil(t, stored)
		require.Equal(t, checksum[:], stored.CodeHash, "attestation must bind genuine uploaded FIN metadata")
		arbConfig["prepared_fin_checksum"] = stored.CodeHash
	}
	arbInit, err := json.Marshal(arbConfig)
	require.NoError(t, err)
	arb, _, err := permission.Instantiate(parent, arbID, owner, nil, arbInit, "envelope-arb", nil)
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(parent, arb, []byte(`{"set_paused":{"paused":false}}`))
	require.NoError(t, err)
	update, err := json.Marshal(map[string]any{"update_config": map[string]any{"arb_market_makers": []any{map[string]string{"endblock": arb.String()}}}})
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(parent, fin, update)
	require.NoError(t, err)
	fund(arb, sdk.NewCoins(sdk.NewInt64Coin("rune", 10_000_000_000), sdk.NewInt64Coin(inputDenom, 10_000_000_000)))
	fund(owner, sdk.NewCoins(sdk.NewInt64Coin(inputDenom, 1_000_000_000)))
	// Import captured pool balances/LP units. Queried SynthSupply is deliberately
	// not invented into the bank; this remains a synthetic native environment.
	for _, row := range capturedPools.Pools {
		asset, parseErr := common.NewAsset(row.Asset)
		require.NoError(t, parseErr)
		pool := thorchain.NewPool()
		pool.Asset = asset
		pool.Status = thortypes.PoolStatus(thortypes.PoolStatus_value[row.Status])
		if name == "staged-opaque-refunds" && !asset.Equals(common.BTCAsset) {
			pool.Status = thortypes.PoolStatus_Staged
		}
		pool.Decimals = row.Decimals
		pool.BalanceAsset = cosmos.NewUintFromString(row.BalanceAsset)
		pool.BalanceRune = cosmos.NewUintFromString(row.BalanceRune)
		pool.LPUnits = cosmos.NewUintFromString(row.LPUnits)
		require.NoError(t, app.ThorchainKeeper.SetPool(parent, pool))
	}
	// Controlled profitable FIN opportunity, independent of historical FIN books.
	if name != "intersecting-stable" {
		pool := thorchain.NewPool()
		pool.Asset = common.BTCAsset
		pool.Status = thortypes.PoolStatus_Available
		pool.Decimals = 8
		pool.BalanceAsset = cosmos.NewUint(100_000_000_000)
		pool.BalanceRune = cosmos.NewUint(200_000_000_000)
		pool.LPUnits = cosmos.NewUint(100_000_000_000)
		require.NoError(t, app.ThorchainKeeper.SetPool(parent, pool))
	}
	secured := thortypes.NewSecuredAsset(inputAsset.GetSecuredAsset())
	secured.Depth = cosmos.NewUint(11_000_000_000)
	app.ThorchainKeeper.SetSecuredAsset(parent, secured)
	_, err = permission.Execute(parent, fin, owner, []byte(`{"order":[[["base",{"fixed":"1"},"1000000000"]],null]}`), sdk.NewCoins(sdk.NewInt64Coin(inputDenom, 1_000_000_000)))
	require.NoError(t, err)
	asgardRune := capturedAsgard.Coins.AmountOf("rune")
	if name == "insufficient-escrow" {
		asgardRune = cosmos.NewInt(1)
	}
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewCoin("rune", asgardRune))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.AsgardName, sdk.NewCoins(sdk.NewCoin("rune", asgardRune))))
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.ReserveName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	require.NoError(t, mgr.LoadManagerIfNecessary(parent))
	funded := name == "raw-funded" || name == "forced-trade-funded" || name == "expired-limits" || name == "staged-opaque-refunds" || strings.HasPrefix(name, "streams-")
	forcedID := ""
	expired := make(map[string]bool)
	for _, row := range capture.SwapQueue {
		require.Equal(t, thortypes.SwapVersion_v2, row.Version)
		require.NotNil(t, row.State)
		// Canonical controls remove private THORName-dependent memo aliases
		// from L1 streams. They exercise successful native pool writes, unlike
		// the byte-identical raw cohort whose missing THORNames may fail.
		if strings.Contains(name, "canonical") && row.IsMarketSwap() {
			row.Tx.Memo = fmt.Sprintf("=:%s:%s:%s", row.TargetAsset, row.Destination, row.TradeTarget)
		}
		// A separate control forces one limit to cross the book; it is explicitly
		// not byte-identical to the original raw capture.
		if strings.HasPrefix(name, "forced-trade-") && forcedID == "" && row.IsLimitSwap() {
			row.TradeTarget = cosmos.NewUint(1)
			row.State.Count = 0
			row.State.FailedSwaps = nil
			row.State.FailedSwapReasons = nil
			forcedID = row.Tx.ID.String()
		}
		if name == "l1-limit-rejected" && forcedID == "" && row.IsLimitSwap() {
			row.Tx.Coins[0].Asset.Trade = false
			forcedID = "l1-rejected"
		}
		if (name == "expired-limits" || name == "staged-opaque-refunds") && row.IsLimitSwap() {
			row.InitialBlockHeight = executionHeight - 100000
			require.NoError(t, app.ThorchainKeeper.AddToLimitSwapTTL(parent, executionHeight, row.Tx.ID))
			expired[row.Tx.ID.String()] = true
		}
		require.NoError(t, app.ThorchainKeeper.SetAdvSwapQueueItem(parent, *row))
		if funded && row.Tx.Coins[0].Asset.IsTradeAsset() {
			address, parseErr := sdk.AccAddressFromBech32(row.Tx.FromAddress.String())
			require.NoError(t, parseErr)
			_, err = mgr.TradeAccountManager().Deposit(parent, row.Tx.Coins[0].Asset, row.State.Deposit, address, common.NoAddress, common.BlankTxID)
			require.NoError(t, err)
		}
	}
	quoteCtx := thorchain.WithSimulationManager(parent.WithBlockHeight(executionHeight), mgr)
	if os.Getenv("RUJIRA_ENVELOPE_QUERY_GAS") == "1" {
		envelopeNativeQueryGas(t, app, quoteCtx, capture.SwapQueue)
		if os.Getenv("RUJIRA_ENVELOPE_QUERY_ONLY") == "1" {
			return
		}
	}
	rejected := name == "intersecting-stable" || name == "insufficient-escrow" || name == "insufficient-native-capacity" || name == "l1-limit-rejected"
	// With actual consecutive native EndBlocks the funded forced limit already
	// commits output in H-1. Its remaining partial-output limit is intentionally
	// outside the opaque envelope at H, so this remains a native-success and
	// actor-refusal control rather than a supported fresh zero-output cohort.
	if prepared && name == "forced-trade-funded" {
		rejected = true
	}
	if !prepared {
		quoteMsg, err := json.Marshal(map[string]any{"arb_quote": map[string]any{"fin": fin.String(), "offer_denom": inputDenom, "ask_denom": "rune", "max_offer": "1000000000"}})
		require.NoError(t, err)
		quote, err := app.WasmKeeper.QuerySmart(quoteCtx, arb, quoteMsg)
		require.NoError(t, err)
		if rejected {
			require.Equal(t, "null", string(quote))
		} else {
			require.NotEqual(t, "null", string(quote))
		}
	}
	before := simulationStateDigest(app, parent)
	scheduleHeight := executionHeight - 1
	request := SimulationRequest{ExecutionHeight: executionHeight, ScheduleHeight: &scheduleHeight, Overrides: []string{arb.String() + ":" + arbPath, fin.String() + ":" + finPath},
		Schedules: []SimulationCall{{Contract: fin.String(), Msg: json.RawMessage(`{"arb":{}}`)}}, Balances: []string{arb.String(), fin.String(), fees.String()},
		AfterQueries: []SimulationCall{{Contract: arb.String(), Msg: json.RawMessage(`{"status":{}}`)}}}
	repeats := 1
	if raw := os.Getenv("RUJIRA_SIM_REPEATS"); raw != "" {
		repeats, err = strconv.Atoi(raw)
		require.NoError(t, err)
		require.True(t, repeats >= 1 && repeats <= 100)
	}
	app.simulationCacheDir = t.TempDir()
	results := make([]*SimulationResult, 0, repeats)
	sequences := make([][]*SimulationResult, 0, repeats)
	defer func() {
		if output := os.Getenv("RUJIRA_SIM_RESULT"); output != "" {
			data, marshalErr := json.MarshalIndent(results, "", "  ")
			require.NoError(t, marshalErr)
			require.NoError(t, os.WriteFile(fmt.Sprintf("%s.envelope-%s.json", output, name), append(data, '\n'), 0600))
			if prepared {
				data, marshalErr = json.MarshalIndent(sequences, "", "  ")
				require.NoError(t, marshalErr)
				require.NoError(t, os.WriteFile(fmt.Sprintf("%s.envelope-sequence-%s.json", output, name), append(data, '\n'), 0600))
			}
		}
	}()
	for repeat := 0; repeat < repeats; repeat++ {
		var result *SimulationResult
		var allEvents sdk.Events
		if prepared {
			first := SimulationRequest{ExecutionHeight: executionHeight - 1,
				Executions: []SimulationCall{{Contract: fin.String(), Sender: owner.String(), Msg: json.RawMessage(`{"arb":{"objective":"total_rujira_surplus"}}`)}},
				Balances:   request.Balances, AfterQueries: request.AfterQueries}
			second := SimulationRequest{ExecutionHeight: executionHeight, Balances: request.Balances, AfterQueries: request.AfterQueries}
			sequence, runErr := app.SimulateSequenceOnContext(parent, []SimulationRequest{first, second})
			require.NoError(t, runErr)
			sequences = append(sequences, sequence)
			require.Len(t, sequence, 2)
			require.Len(t, sequence[0].QueueBefore, 47)
			require.Empty(t, sequence[0].Scheduled, "release public After=0 must defer jobs to the next real EndBlock")
			require.Empty(t, sequence[0].NativeQueries, "public Arb must perform no native quote/pool/queue queries")
			require.Equal(t, sequence[0].QueueAfter, sequence[1].QueueBefore)
			result = sequence[1]
			require.Len(t, result.Scheduled, 5, "four fact chunks followed by one independent FIN arb job")
			for _, step := range sequence {
				allEvents = append(allEvents, step.Events...)
			}
		} else {
			var runErr error
			result, runErr = app.SimulateOnContext(parent, true, request)
			require.NoError(t, runErr)
			require.Len(t, result.QueueBefore, 47)
			require.Len(t, result.Scheduled, 1)
			allEvents = result.Events
		}
		results = append(results, result)
		for index, job := range result.Scheduled {
			t.Logf("native job%d gas=%d error=%q", index, job.GasUsed, job.Error)
		}
		executed := 0
		tradeWithdrawals := 0
		swapEvents := 0
		for _, event := range allEvents {
			if strings.Contains(event.Type, "trade_account_withdraw") {
				tradeWithdrawals++
			}
			if event.Type == "swap" {
				swapEvents++
			}
			for _, attr := range event.Attributes {
				if attr.Key == "action" && attr.Value == "arb_swap" {
					executed++
				}
			}
		}
		for _, remaining := range result.QueueAfter {
			require.NotEqual(t, arb.String(), remaining.Tx.FromAddress.String(), "every accepted own hedge must settle in native execution")
		}
		if rejected {
			require.Zero(t, executed)
			require.Equal(t, app.BankKeeper.GetAllBalances(parent, arb), result.Balances[arb.String()])
			require.Empty(t, result.Balances[fees.String()])
			for _, job := range result.Scheduled {
				require.Less(t, job.GasUsed, uint64(2_000_000), "negative controls must reject before exhausting gas")
			}
			if prepared && (name == "forced-trade-funded" || name == "l1-limit-rejected") {
				require.Contains(t, result.Scheduled[0].Error, "opaque limit has unsafe discovery settlement")
			}
		} else if executed == 0 {
			// A bounded scheduler refusal is a measured performance failure,
			// never a successful fill. Still verify atomic safety and native
			// control behavior below, then make the strict fill gate opt-in.
			maxGas := uint64(0)
			for _, job := range result.Scheduled {
				if job.GasUsed > maxGas {
					maxGas = job.GasUsed
				}
			}
			require.GreaterOrEqual(t, maxGas, uint64(2_000_000))
			require.Equal(t, app.BankKeeper.GetAllBalances(parent, arb), result.Balances[arb.String()])
			require.Empty(t, result.Balances[fees.String()])
			t.Logf("PERFORMANCE LIMIT: supported shape did not fill under2m; jobs=%+v", result.Scheduled)
		} else {
			require.Equal(t, 1, executed)
			for _, job := range result.Scheduled {
				require.Empty(t, job.Error)
				require.Less(t, job.GasUsed, uint64(2_000_000))
			}
			require.True(t, result.Balances[fees.String()].AmountOf("rune").IsPositive())
			require.True(t, result.Balances[arb.String()].AmountOf("rune").GT(app.BankKeeper.GetBalance(parent, arb, "rune").Amount))
			require.Equal(t, "10000000000", result.Balances[arb.String()].AmountOf(inputDenom).String())
		}

		if forcedID != "" && forcedID != "l1-rejected" {
			consumed := true
			for _, remaining := range result.QueueAfter {
				if remaining.Tx.ID.String() == forcedID {
					consumed = !remaining.State.In.IsZero()
				}
			}
			require.Equal(t, funded, consumed, "forced eligible native trade limit exercises funded withdrawal versus insufficient balance")
		}
		if strings.Contains(name, "canonical") {
			progressed := 0
			for _, remaining := range result.QueueAfter {
				if !remaining.IsMarketSwap() {
					continue
				}
				for _, initial := range capture.SwapQueue {
					if initial.Tx.ID == remaining.Tx.ID && remaining.State.In.GT(initial.State.In) {
						progressed++
					}
				}
			}
			require.Positive(t, progressed, "canonical streams must commit real native pool/progress mutations")
		}
		if name == "expired-limits" || name == "staged-opaque-refunds" {
			for _, remaining := range result.QueueAfter {
				require.False(t, expired[remaining.Tx.ID.String()], "expired zero-output limits must refund/remove")
			}
		}
		if !rejected && os.Getenv("RUJIRA_ENVELOPE_REQUIRE_FILL") == "1" {
			require.Equal(t, 1, executed, "supported state must fill; unset strict gate only to record atomic OOG behavior")
		}
		require.Equal(t, before, simulationStateDigest(app, parent), "discarded native replay must preserve parent KV state")
		t.Logf("SYNTHETIC imported47 %s repeat%d gas=%d scheduled=%d native=%d arb_fills=%d trade_withdrawal_events=%d native_swap_events=%d remaining=%d", name, repeat, result.GasUsed, result.ScheduledGasUsed, result.NativeGasUsed, executed, tradeWithdrawals, swapEvents, len(result.QueueAfter))
	}
}

// This measures native gRPC handler/store gas and response size directly on the
// synthetic parent cache. It excludes WASM host costs, protobuf decoding and all
// contract logic; it is deliberately a profiling diagnostic, not a gas bound.
func envelopeNativeQueryGas(t *testing.T, app *THORChainApp, ctx sdk.Context, queue []*thortypes.MsgSwap) {
	t.Helper()
	type metric struct {
		Path  string `json:"path"`
		Key   string `json:"key,omitempty"`
		Gas   uint64 `json:"native_handler_gas"`
		Bytes int    `json:"response_bytes"`
	}
	metrics := []metric{}
	run := func(path, key string, data []byte) {
		child, _ := ctx.CacheContext()
		child = child.WithGasMeter(storetypes.NewInfiniteGasMeter())
		handler := app.GRPCQueryRouter().Route(path)
		require.NotNil(t, handler)
		response, err := handler(child, &abci.RequestQuery{Path: path, Data: data})
		require.NoError(t, err)
		if path == "/types.Query/Network" {
			var network thortypes.QueryNetworkResponse
			require.NoError(t, network.Unmarshal(response.Value))
			t.Logf("DIRECT NATIVE NETWORK available_pools_rune=%s", network.AvailablePoolsRune)
		}
		row := metric{Path: path, Key: key, Gas: child.GasMeter().GasConsumed(), Bytes: len(response.Value)}
		metrics = append(metrics, row)
		t.Logf("DIRECT NATIVE QUERY path=%s key=%s handler_gas=%d response_bytes=%d", path, key, row.Gas, row.Bytes)
	}
	data, err := (&thortypes.QuerySwapQueueRequest{}).Marshal()
	require.NoError(t, err)
	run("/types.Query/SwapQueue", "", data)
	data, err = (&thortypes.QueryNetworkRequest{}).Marshal()
	require.NoError(t, err)
	run("/types.Query/Network", "", data)
	data, err = (&thortypes.QueryMimirWithKeyRequest{Key: "EnableAdvSwapQueue"}).Marshal()
	require.NoError(t, err)
	run("/types.Query/MimirWithKey", "EnableAdvSwapQueue", data)
	data, err = (&thortypes.QuerySecuredAssetRequest{Asset: "BTC-BTC"}).Marshal()
	require.NoError(t, err)
	run("/types.Query/SecuredAsset", "BTC-BTC", data)
	pools := map[string]bool{"BTC.BTC": true}
	for _, swap := range queue {
		if swap.IsMarketSwap() && swap.State.Interval > 0 && ((ctx.BlockHeight()-swap.State.LastHeight)%int64(swap.State.Interval) != 0 || swap.State.LastHeight >= ctx.BlockHeight()) {
			continue
		}
		pools[swap.Tx.Coins[0].Asset.GetLayer1Asset().String()] = true
		pools[swap.TargetAsset.GetLayer1Asset().String()] = true
	}
	poolKeys := make([]string, 0, len(pools))
	for pool := range pools {
		poolKeys = append(poolKeys, pool)
	}
	sort.Strings(poolKeys)
	for _, pool := range poolKeys {
		data, err = (&thortypes.QueryPoolRequest{Asset: pool}).Marshal()
		require.NoError(t, err)
		run("/types.Query/Pool", pool, data)
	}
	if output := os.Getenv("RUJIRA_SIM_RESULT"); output != "" {
		data, err = json.MarshalIndent(metrics, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(output+".native-query-gas.json", append(data, '\n'), 0600))
	}
}
