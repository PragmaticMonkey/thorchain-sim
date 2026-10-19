package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Real release WASM files are explicit inputs, allowing this independent repo to
// replay any candidate build without bundling an opaque contract binary.
func TestSimulationRujiraRealFINAndArbNativeSettlement(t *testing.T) {
	for _, test := range []struct {
		name        string
		queue, fins int
	}{{"empty", 0, 1}, {"queued-one", 1, 1}, {"queued-nine", 9, 1}, {"budget-rejected", 10, 1}, {"shared-pool", 0, 2}, {"live-empty", 0, 1}, {"live-queued49", 49, 1}, {"live-budget-rejected", 50, 1}, {"legacy-rejected", 1, 1}, {"priority-after-budget", 10, 1}, {"failing-tail", 10, 1}, {"disjoint", 0, 2}, {"disjoint-budget", 9, 2}, {"prior-after-budget", 9, 2}, {"lifecycle", 0, 1}} {
		t.Run(test.name, func(t *testing.T) { runRujiraReplay(t, test.name, test.queue, test.fins) })
	}
}

func runRujiraReplay(t *testing.T, name string, queueCount, finCount int) {
	arbPath, finPath := os.Getenv("RUJIRA_ARB_WASM"), os.Getenv("RUJIRA_FIN_WASM")
	if arbPath == "" || finPath == "" {
		t.Skip("set RUJIRA_ARB_WASM and RUJIRA_FIN_WASM to exercise actual candidate contracts")
	}
	arbCode, err := os.ReadFile(arbPath)
	require.NoError(t, err)
	finCode, err := os.ReadFile(finPath)
	require.NoError(t, err)
	app, parent := simulationFixture(t)
	disjoint := strings.HasPrefix(name, "disjoint") || name == "prior-after-budget"
	lifecycle := name == "lifecycle"
	depositLots := finCount
	if lifecycle {
		depositLots++
	}
	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	owner, fees := rujiraSimulationAddress("owner"), rujiraSimulationAddress("fees")
	finID, _, err := permission.Create(parent, owner, finCode, nil)
	require.NoError(t, err)
	finInit, err := json.Marshal(map[string]any{
		"denoms": []string{"btc-btc", "rune"}, "oracles": nil, "market_makers": []string{}, "arb_market_makers": []any{}, "commits": []any{}, "arb_commits": []any{},
		"tick": 4, "range_delta": "0.01", "range_min": "0.0001", "fee_taker": "0", "fee_maker": "0", "fee_range": "0", "fee_address": fees.String(),
	})
	require.NoError(t, err)
	fin, _, err := permission.Instantiate(parent, finID, owner, nil, finInit, "actual-fin", nil)
	require.NoError(t, err)
	fins := []sdk.AccAddress{fin}
	for i := 1; i < finCount; i++ {
		extraInit := finInit
		if disjoint {
			var value map[string]any
			require.NoError(t, json.Unmarshal(finInit, &value))
			value["denoms"] = []string{"eth-eth", "rune"}
			extraInit, err = json.Marshal(value)
			require.NoError(t, err)
		}
		extra, _, err := permission.Instantiate(parent, finID, owner, nil, extraInit, fmt.Sprintf("actual-fin-%d", i), nil)
		require.NoError(t, err)
		fins = append(fins, extra)
	}
	markets := make([]string, len(fins))
	for i, address := range fins {
		markets[i] = address.String()
	}
	defaults := map[string]int64{"EnableAdvSwapQueue": 1, "PoolCycle": 100000, "AdvSwapQueueRapidSwapMax": 1, "MinSwapsPerBlock": 10, "MaxSwapsPerBlock": 100, "SecuredAssetSlipMinBps": 0, "L1SlipMinBps": 0, "StableSlipMinBps": 0, "WasmArbSlipMinBps": 0, "StreamingSwapPause": 0}
	minimum := 10
	if strings.HasPrefix(name, "live-") {
		minimum = 50
		defaults["MinSwapsPerBlock"] = 50
		defaults["AdvSwapQueueRapidSwapMax"] = 3
	}
	legacy := name == "legacy-rejected"
	prefixMode := os.Getenv("RUJIRA_QUEUE_PREFIX") == "1"
	for name, value := range defaults {
		app.ThorchainKeeper.SetMimir(parent, name, value)
	}
	arbID, _, err := permission.Create(parent, owner, arbCode, nil)
	require.NoError(t, err)
	denoms := []string{"rune", "btc-btc"}
	if disjoint {
		denoms = append(denoms, "eth-eth")
	}
	arbInit, err := json.Marshal(map[string]any{"markets": markets, "denoms": denoms, "max_queue": 128, "max_offer_bps": 1000, "reserve_fee": "0.01", "fee": []string{"0.01", fees.String()}, "chain_defaults": defaults})
	require.NoError(t, err)
	arb, _, err := permission.Instantiate(parent, arbID, owner, nil, arbInit, "actual-arb", nil)
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(parent, arb, []byte(`{"set_paused":{"paused":false}}`))
	require.NoError(t, err)
	update, err := json.Marshal(map[string]any{"update_config": map[string]any{"arb_market_makers": []any{map[string]string{"endblock": arb.String()}}}})
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(parent, fin, update)
	require.NoError(t, err)
	for _, extra := range fins[1:] {
		_, err = app.WasmKeeper.Sudo(parent, extra, update)
		require.NoError(t, err)
	}
	fund := func(address sdk.AccAddress, coins sdk.Coins) {
		require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, coins))
		require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(parent, thortypes.ModuleName, address, coins))
	}
	fund(arb, sdk.NewCoins(sdk.NewInt64Coin("rune", 10_000_000_000), sdk.NewInt64Coin("btc-btc", 10_000_000_000)))
	fund(owner, sdk.NewCoins(sdk.NewInt64Coin("btc-btc", 1_000_000_000*int64(depositLots))))
	if disjoint {
		fund(arb, sdk.NewCoins(sdk.NewInt64Coin("eth-eth", 10_000_000_000)))
		fund(owner, sdk.NewCoins(sdk.NewInt64Coin("eth-eth", 1_000_000_000)))
	}
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("rune", 1_000_000_000_000))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.AsgardName, sdk.NewCoins(sdk.NewInt64Coin("rune", 1_000_000_000_000))))
	pool := thorchain.NewPool()
	pool.Asset = common.BTCAsset
	pool.Status = thortypes.PoolStatus_Available
	pool.Decimals = 8
	pool.BalanceAsset = cosmos.NewUint(100_000_000_000)
	pool.BalanceRune = cosmos.NewUint(200_000_000_000)
	pool.LPUnits = cosmos.NewUint(100_000_000_000)
	require.NoError(t, app.ThorchainKeeper.SetPool(parent, pool))
	secured := thortypes.NewSecuredAsset(common.BTCAsset.GetSecuredAsset())
	secured.Depth = cosmos.NewUint(uint64(10_000_000_000 + 1_000_000_000*int64(depositLots)))
	app.ThorchainKeeper.SetSecuredAsset(parent, secured)
	if disjoint {
		ethPool := pool
		ethPool.Asset = common.ETHAsset
		ethPool.BalanceAsset = cosmos.NewUint(200_000_000_000)
		ethPool.BalanceRune = cosmos.NewUint(400_000_000_000)
		ethPool.LPUnits = cosmos.NewUint(200_000_000_000)
		require.NoError(t, app.ThorchainKeeper.SetPool(parent, ethPool))
		ethSecured := thortypes.NewSecuredAsset(common.ETHAsset.GetSecuredAsset())
		ethSecured.Depth = cosmos.NewUint(11_000_000_000)
		app.ThorchainKeeper.SetSecuredAsset(parent, ethSecured)
	}
	for index, market := range fins {
		orderDenom := "btc-btc"
		if disjoint && index == 1 {
			orderDenom = "eth-eth"
		}
		_, err = permission.Execute(parent, market, owner, []byte(`{"order":[[["base",{"fixed":"1"},"1000000000"]],null]}`), sdk.NewCoins(sdk.NewInt64Coin(orderDenom, 1_000_000_000)))
		require.NoError(t, err)
	}
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.ReserveName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	require.NoError(t, mgr.LoadManagerIfNecessary(parent))
	if queueCount > 0 {
		queuedOwner := rujiraSimulationAddress("queued-owner")
		queueAmount := int64(5_000_000)
		if name == "priority-after-budget" || name == "prior-after-budget" {
			queueAmount = 50_000_000_000
		}
		memoLimit := "0"
		if name == "failing-tail" {
			memoLimit = "1000000000000000000"
		}
		fund(queuedOwner, sdk.NewCoins(sdk.NewInt64Coin("rune", queueAmount*int64(queueCount))))
		for i := 0; i < queueCount; i++ {
			deposit := thortypes.NewMsgDeposit(common.Coins{common.NewCoin(common.RuneAsset(), cosmos.NewUint(uint64(queueAmount)))}, "=:BTC-BTC:"+queuedOwner.String()+":"+memoLimit+"/1/1", queuedOwner)
			deposit.Salt = []byte(fmt.Sprintf("queue-%d", i))
			_, err := thorchain.NewDepositHandler(mgr).Run(parent, deposit)
			require.NoError(t, err)
		}
	}
	if legacy {
		iterator := app.ThorchainKeeper.GetAdvSwapQueueItemIterator(parent)
		swaps := []thortypes.MsgSwap{}
		for ; iterator.Valid(); iterator.Next() {
			var msg thortypes.MsgSwap
			app.appCodec.MustUnmarshal(iterator.Value(), &msg)
			swaps = append(swaps, msg)
		}
		iterator.Close()
		require.Len(t, swaps, queueCount)
		for _, msg := range swaps {
			require.NoError(t, app.ThorchainKeeper.RemoveAdvSwapQueueItem(parent, msg.Tx.ID, int(msg.Index)))
			msg.Version = thortypes.SwapVersion_v1
			msg.State = nil
			msg.StreamQuantity = 0
			msg.StreamInterval = 0
			msg.Tx.Memo = "=:BTC-BTC:" + msg.Destination.String() + ":0"
			require.NoError(t, app.ThorchainKeeper.SetSwapQueueItem(parent, msg, int(msg.Index)))
		}
	}
	quoteCtx := thorchain.WithSimulationManager(parent.WithBlockHeight(parent.BlockHeight()+1), mgr)
	quoteMsg, err := json.Marshal(map[string]any{"arb_quote": map[string]any{"fin": fin.String(), "offer_denom": "btc-btc", "ask_denom": "rune", "max_offer": "1000000000"}})
	require.NoError(t, err)
	quote, err := app.WasmKeeper.QuerySmart(quoteCtx, arb, quoteMsg)
	require.NoError(t, err)
	t.Logf("actual quote present: %t", string(quote) != "null")
	expectQuote := !legacy && (queueCount < minimum || (prefixMode && name != "priority-after-budget"))
	if expectQuote {
		require.NotEqual(t, "null", string(quote), "supported native state must produce an actual lot")
	} else {
		require.Equal(t, "null", string(quote), "insufficient queue budget must fail closed")
	}
	before := simulationStateDigest(app, parent)
	schedules := make([]SimulationCall, len(fins))
	for i, market := range fins {
		schedules[i] = SimulationCall{Contract: market.String(), Msg: json.RawMessage(`{"arb":{}}`)}
	}
	request := SimulationRequest{Overrides: []string{arb.String() + ":" + arbPath, fin.String() + ":" + finPath}, Schedules: schedules, Balances: []string{arb.String(), fin.String(), fees.String()}, AfterQueries: []SimulationCall{{Contract: arb.String(), Msg: json.RawMessage(`{"status":{}}`)}}}
	if lifecycle {
		second := SimulationRequest{Overrides: request.Overrides, Executions: []SimulationCall{{Contract: fin.String(), Sender: owner.String(), Msg: json.RawMessage(`{"order":[[["base",{"fixed":"0.9"},"1000000000"]],null]}`), Funds: sdk.NewCoins(sdk.NewInt64Coin("btc-btc", 1_000_000_000))}, {Contract: fin.String(), Sender: owner.String(), Msg: json.RawMessage(`{"arb":{}}`)}}, Balances: request.Balances, AfterQueries: request.AfterQueries}
		third := SimulationRequest{Overrides: request.Overrides, Balances: request.Balances, AfterQueries: request.AfterQueries}
		sequence, err := app.SimulateSequenceOnContext(parent, []SimulationRequest{request, second, third})
		require.NoError(t, err)
		require.Len(t, sequence, 3)
		require.EqualValues(t, 101, sequence[0].ExecutionHeight)
		require.EqualValues(t, 102, sequence[1].ExecutionHeight)
		require.EqualValues(t, 103, sequence[2].ExecutionHeight)
		require.Len(t, sequence[0].Scheduled, 1)
		require.Empty(t, sequence[0].Scheduled[0].Error)
		require.Empty(t, sequence[1].Scheduled, "mainnet public After=0 atH102 must only scheduleH103")
		require.Len(t, sequence[2].Scheduled, 1)
		require.Empty(t, sequence[2].Scheduled[0].Error)
		filled := sequence[2]
		for _, step := range sequence {
			require.Empty(t, step.QueueAfter)
		}
		require.True(t, filled.Balances[arb.String()].AmountOf("rune").GT(sequence[0].Balances[arb.String()].AmountOf("rune")), "fresh next-height hedge must fill after prior bank maturity reconciliation")
		var status struct {
			Height  uint64   `json:"height"`
			Pending uint32   `json:"pending_hedges"`
			Claimed []string `json:"claimed_pools"`
		}
		require.NoError(t, json.Unmarshal(filled.QueryResults[0], &status))
		require.EqualValues(t, filled.ExecutionHeight, status.Height)
		require.EqualValues(t, 1, status.Pending, "old hedges clear before the fresh hedge is retained")
		require.Equal(t, []string{"BTC.BTC"}, status.Claimed)
		require.Equal(t, before, simulationStateDigest(app, parent))
		if output := os.Getenv("RUJIRA_SIM_RESULT"); output != "" {
			encoded, err := json.MarshalIndent(sequence, "", "  ")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(output+".lifecycle.json", append(encoded, '\n'), 0600))
		}
		t.Logf("actual multiheight lifecycle passed: heights101/102/103, jobs %d/%d/%d, finalbalances%s", len(sequence[0].Scheduled), len(sequence[1].Scheduled), len(sequence[2].Scheduled), filled.Balances)
		return
	}
	repeats := 1
	if value := os.Getenv("RUJIRA_SIM_REPEATS"); value != "" {
		repeats, err = strconv.Atoi(value)
		require.NoError(t, err)
		require.True(t, repeats >= 1 && repeats <= 100)
	}
	app.simulationCacheDir = t.TempDir()
	results := make([]*SimulationResult, 0, repeats)
	defer func() {
		if output := os.Getenv("RUJIRA_SIM_RESULT"); output != "" {
			encoded, err := json.MarshalIndent(results, "", "  ")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(output+"."+name+".json", append(encoded, '\n'), 0600))
		}
	}()
	for i := 0; i < repeats; i++ {
		result, err := app.SimulateOnContext(parent, true, request)
		require.NoError(t, err)
		results = append(results, result)
		t.Logf("actual WASM %s run%d: gas=%d scheduled=%d native=%d execution_ns=%d jobs=%+v balances=%s", name, i, result.GasUsed, result.ScheduledGasUsed, result.NativeGasUsed, result.ExecutionNanos, result.Scheduled, result.Balances)
		require.Len(t, result.QueueBefore, queueCount)
		require.Len(t, result.Scheduled, finCount)
		if !prefixMode {
			require.Empty(t, result.QueueAfter)
		}
		for _, remaining := range result.QueueAfter {
			require.NotEqual(t, arb.String(), remaining.Tx.FromAddress.String(), "every accepted owned hedge must complete in the actual native queue")
		}
		executed := 0
		for _, event := range result.Events {
			for _, attribute := range event.Attributes {
				if attribute.Key == "action" && attribute.Value == "arb_swap" {
					executed++
				}
			}
		}
		if executed > 0 {
			expectedExecuted := 1
			if disjoint && name != "prior-after-budget" && (prefixMode || queueCount == 0) {
				expectedExecuted = 2
			}
			require.Equal(t, expectedExecuted, executed, "disjoint lots must preserve every earlier owned hedge; shared routes execute once")
			for _, job := range result.Scheduled {
				require.Empty(t, job.Error)
			}
			require.True(t, result.Balances[fees.String()].AmountOf("rune").IsPositive(), "FIN and provider realize funded fees/profit")
			require.Equal(t, "10000000000", result.Balances[arb.String()].AmountOf("btc-btc").String(), "native hedge burns the secured input sent by FIN")
			require.True(t, result.Balances[arb.String()].AmountOf("rune").GT(app.BankKeeper.GetBalance(parent, arb, "rune").Amount), "provider realizes native reserve surplus")
		} else {
			require.Equal(t, app.BankKeeper.GetAllBalances(parent, arb), result.Balances[arb.String()], "unexecuted/rejected arb cannot change provider funds")
			require.True(t, result.Balances[fees.String()].Empty())
		}
		if queueCount == 0 || (prefixMode && expectQuote) {
			expectedExecuted := 1
			if disjoint && name != "prior-after-budget" && (prefixMode || queueCount == 0) {
				expectedExecuted = 2
			}
			if expectedExecuted != executed {
				t.Errorf("expected %d actual arb fills, got %d; preserving failed replay for every requested repeat", expectedExecuted, executed)
			}
		}
		if !expectQuote {
			require.Zero(t, executed)
		}
		require.Equal(t, before, simulationStateDigest(app, parent))
	}
}

func rujiraSimulationAddress(label string) sdk.AccAddress {
	hash := sha256.Sum256([]byte("rujira-sim-" + label))
	return sdk.AccAddress(hash[:20])
}
