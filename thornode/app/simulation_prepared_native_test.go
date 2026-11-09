package app

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	schedulertypes "gitlab.com/thorchain/thornode/v3/x/scheduler/types"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type preparedNativeFixture struct {
	app                *THORChainApp
	parent             sdk.Context
	owner, arb, fees   sdk.AccAddress
	fins               []sdk.AccAddress
	configurationError error
}

func newPreparedNativeFixture(t *testing.T, name string, finCount int) preparedNativeFixture {
	arbPath, finPath := os.Getenv("RUJIRA_ARB_WASM"), os.Getenv("RUJIRA_FIN_WASM")
	if arbPath == "" || finPath == "" {
		t.Skip("set RUJIRA_ARB_WASM and RUJIRA_FIN_WASM to exercise actual candidate contracts")
	}
	arbCode, err := os.ReadFile(arbPath)
	require.NoError(t, err)
	finCode, err := os.ReadFile(finPath)
	require.NoError(t, err)
	app, parent := simulationFixture(t)
	depositLots := finCount

	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	owner, fees := rujiraSimulationAddress("owner"), rujiraSimulationAddress("fees")
	finID, _, err := permission.Create(parent, owner, finCode, nil)
	require.NoError(t, err)
	finFee := fees.String()
	finRangeFee := "0"
	if name == "module-fin-fee" {
		finRangeFee = "0.01"
	}
	if name == "module-fin-fee" || name == "module-fin-zero-fee" {
		finFee = authtypes.NewModuleAddress(thortypes.ModuleName).String()
	}
	finInit, err := json.Marshal(map[string]any{
		"denoms": []string{"btc-btc", "rune"}, "oracles": nil, "market_makers": []string{}, "arb_market_makers": []any{}, "commits": []any{}, "arb_commits": []any{},
		"tick": 4, "range_delta": "0.01", "range_min": "0.0001", "fee_taker": "0", "fee_maker": "0", "fee_range": finRangeFee, "fee_address": finFee,
	})
	require.NoError(t, err)
	fin, _, err := permission.Instantiate(parent, finID, owner, nil, finInit, "actual-fin", nil)
	require.NoError(t, err)
	fins := []sdk.AccAddress{fin}
	for i := 1; i < finCount; i++ {
		extraInit := finInit
		extraID := finID
		if path := os.Getenv("RUJIRA_FIN_SECOND_WASM"); path != "" {
			code, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NotEqual(t, sha256.Sum256(finCode), sha256.Sum256(code), "mixed FIN versions need distinct bytecode")
			extraID, _, err = permission.Create(parent, owner, code, nil)
			require.NoError(t, err)
		}

		extra, _, err := permission.Instantiate(parent, extraID, owner, nil, extraInit, fmt.Sprintf("actual-fin-%d", i), nil)
		require.NoError(t, err)
		fins = append(fins, extra)
	}
	markets := make([]string, len(fins))
	for i, address := range fins {
		markets[i] = address.String()
	}
	defaults := map[string]int64{"EnableAdvSwapQueue": 1, "PoolCycle": 100000, "AdvSwapQueueRapidSwapMax": 1, "MinSwapsPerBlock": 10, "MaxSwapsPerBlock": 100, "SecuredAssetSlipMinBps": 0, "L1SlipMinBps": 0, "StableSlipMinBps": 0, "WasmArbSlipMinBps": 0, "StreamingSwapPause": 0}

	for name, value := range defaults {
		app.ThorchainKeeper.SetMimir(parent, name, value)
	}
	arbID, _, err := permission.Create(parent, owner, arbCode, nil)
	require.NoError(t, err)
	denoms := []string{"rune", "btc-btc"}

	checksum := sha256.Sum256(finCode)
	if name == "wrong-checksum" {
		checksum[0] ^= 1
	}
	actorFee := fees.String()
	actorFeeAmount := "0.01"
	if name == "module-actor-fee" || name == "module-actor-zero-fee" {
		actorFee = authtypes.NewModuleAddress(thortypes.ModuleName).String()
	}
	if name == "module-actor-zero-fee" {
		actorFeeAmount = "0"
	}
	arbInit, err := json.Marshal(map[string]any{"prepared_fin_checksum": checksum[:], "markets": markets, "denoms": denoms, "max_queue": 128, "max_offer_bps": 1000, "reserve_fee": "0.01", "fee": []string{actorFeeAmount, actorFee}, "chain_defaults": defaults})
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

	for _, market := range fins {
		orderDenom := "btc-btc"

		_, err = permission.Execute(parent, market, owner, []byte(`{"order":[[["base",{"fixed":"1"},"1000000000"]],null]}`), sdk.NewCoins(sdk.NewInt64Coin(orderDenom, 1_000_000_000)))
		require.NoError(t, err)
	}
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.ReserveName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_000_000))))

	var configurationError error
	if name == "impure-config" {
		msg, err := json.Marshal(map[string]any{"update_config": map[string]any{"arb_market_makers": []any{map[string]string{"endblock": arb.String()}, map[string]string{"standard": fees.String()}}, "arb_commits": []any{map[string]any{"addr": fees.String(), "msg": []byte(`{}`)}}}})
		require.NoError(t, err)
		beforeConfiguration := simulationStateDigest(app, parent)
		_, configurationError = app.WasmKeeper.Sudo(parent, fin, msg)
		if configurationError != nil {
			require.Equal(t, beforeConfiguration, simulationStateDigest(app, parent), "rejected impure config must not change state")
		}
	}
	return preparedNativeFixture{app, parent, owner, arb, fees, fins, configurationError}
}

func savePreparedNative(t *testing.T, name string, value any) {
	t.Helper()
	if prefix := os.Getenv("RUJIRA_PREPARED_RESULT"); prefix != "" {
		data, err := json.MarshalIndent(value, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(prefix+"."+name+".json", data, 0600))
	}
}

func TestSimulationPreparedPublicArbConsecutiveJobs(t *testing.T) {
	for _, name := range []string{"single", "shared-pool", "wrong-checksum", "impure-config"} {
		t.Run(name, func(t *testing.T) {
			count := 1
			if name == "shared-pool" {
				count = 2
			}
			f := newPreparedNativeFixture(t, name, count)
			before := simulationStateDigest(f.app, f.parent)
			if f.configurationError != nil {
				require.Equal(t, "impure-config", name)
				require.ErrorContains(t, f.configurationError, "obsolete")
				savePreparedNative(t, name, map[string]any{"configuration_error": f.configurationError.Error(), "parent_unchanged": true})
				return
			}
			first := SimulationRequest{Balances: []string{f.arb.String(), f.fees.String()}}
			for _, fin := range f.fins {
				first.Executions = append(first.Executions, SimulationCall{Contract: fin.String(), Sender: f.owner.String(), Msg: json.RawMessage(`{"arb":{"objective":"total_rujira_surplus"}}`)})
			}
			second := SimulationRequest{Balances: first.Balances}
			results, err := f.app.SimulateSequenceOnContext(f.parent, []SimulationRequest{first, second})
			// Old artifacts reject mismatched pins; new artifacts must settle
			// the same native fixture despite the obsolete checksum value.
			pinned := os.Getenv("RUJIRA_FIN_CODE_UNPINNED") != "1"
			if (name == "wrong-checksum" && pinned) || name == "impure-config" {
				require.Error(t, err)
				if name == "wrong-checksum" {
					require.ErrorContains(t, err, "untrusted prepared FIN code")
				} else {
					require.ErrorContains(t, err, "internal arbitrage only")
				}
				require.Equal(t, before, simulationStateDigest(f.app, f.parent))
				savePreparedNative(t, name, map[string]any{"error": err.Error(), "parent_unchanged": true})
				return
			}
			require.NoError(t, err)
			var jobs, fills int
			for _, result := range results {
				require.Empty(t, result.Overrides)
				for _, job := range result.Scheduled {
					position := jobs % 5
					var message map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(job.Msg, &message))
					if position < 4 {
						require.Equal(t, f.arb.String(), job.Sender)
						var chunk struct {
							Index uint32 `json:"index"`
						}
						require.NoError(t, json.Unmarshal(message["fact_chunk"], &chunk))
						require.EqualValues(t, position, chunk.Index)
					} else {
						require.Equal(t, f.fins[jobs/5].String(), job.Sender)
						require.NotEmpty(t, message["arb"])
					}
					t.Logf("%s height%d job%d gas%d", name, result.ExecutionHeight, jobs, job.GasUsed)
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
			require.Equal(t, 5*count, jobs, "four fact jobs must precede each FIN arb")
			require.Equal(t, 1, fills, "shared pool may execute only once")
			final := results[len(results)-1]
			require.Empty(t, final.QueueAfter, "every admitted native hedge fills")
			require.Equal(t, "10000000000", final.Balances[f.arb.String()].AmountOf("btc-btc").String())
			require.True(t, final.Balances[f.arb.String()].AmountOf("rune").GT(cosmos.NewInt(10_000_000_000)))
			require.Equal(t, before, simulationStateDigest(f.app, f.parent))
			savePreparedNative(t, name, results)
		})
	}
}

func TestSimulationPreparedMissingFailedChunkAndCapacityRollback(t *testing.T) {
	for _, name := range []string{"missing-chunk", "failed-chunk", "capacity"} {
		t.Run(name, func(t *testing.T) {
			count := 1
			if name == "capacity" {
				count = 3
			}
			f := newPreparedNativeFixture(t, name, count)
			parentDigest := simulationStateDigest(f.app, f.parent)
			ctx, _ := f.parent.CacheContext()
			mgr := thorchain.NewManagers(f.app.ThorchainKeeper, f.app.appCodec, f.app.keys[thortypes.StoreKey], f.app.BankKeeper, f.app.AccountKeeper, f.app.UpgradeKeeper, f.app.WasmKeeper, &thorchain.Tracer{})
			require.NoError(t, mgr.LoadManagerIfNecessary(ctx))
			mgr.GasMgr().BeginBlock()
			ctx = thorchain.WithSimulationManager(ctx, mgr)
			register := func(fin sdk.AccAddress) error {
				transaction, commit := ctx.CacheContext()
				_, err := mgr.WasmManager().ExecuteContract(wasmtypes.WithTXCounter(transaction, 0), fin, f.owner, []byte(`{"arb":{}}`), nil)
				if err == nil {
					commit()
				}
				return err
			}
			require.NoError(t, register(f.fins[0]))
			atCurrent, err := f.app.SchedulerKeeper.GetSchedule(ctx, uint64(ctx.BlockHeight()))
			require.NoError(t, err)
			due := uint64(ctx.BlockHeight() + 1)
			if len(atCurrent.Msgs) > 0 {
				due = uint64(ctx.BlockHeight())
			}
			schedule, err := f.app.SchedulerKeeper.GetSchedule(ctx, due)
			require.NoError(t, err)
			require.Len(t, schedule.Msgs, 5)
			if name == "capacity" {
				require.NoError(t, register(f.fins[1]))
				beforeThird := simulationStateDigest(f.app, ctx)
				thirdErr := register(f.fins[2])
				require.ErrorContains(t, thirdErr, "full")
				require.Equal(t, beforeThird, simulationStateDigest(f.app, ctx), "third public Arb rolls back its partial registration atomically")
				schedule, err = f.app.SchedulerKeeper.GetSchedule(ctx, due)
				require.NoError(t, err)
				require.Len(t, schedule.Msgs, 10)
				savePreparedNative(t, name, map[string]any{"third_error": thirdErr.Error(), "earlier_schedule": schedule, "third_transaction_unchanged": true})
			} else {
				if name == "missing-chunk" {
					schedule.Msgs = append(schedule.Msgs[:1], schedule.Msgs[2:]...)
				} else {
					var msg map[string]any
					require.NoError(t, json.Unmarshal(schedule.Msgs[1].Msg, &msg))
					msg["fact_chunk"].(map[string]any)["index"] = 99
					schedule.Msgs[1].Msg, err = json.Marshal(msg)
					require.NoError(t, err)
				}
				require.NoError(t, f.app.SchedulerKeeper.SetSchedule(ctx, *schedule))
				result, err := f.app.SimulateOnContext(ctx, true, SimulationRequest{ExecutionHeight: int64(due), Balances: []string{f.arb.String()}})
				require.NoError(t, err)
				failures := 0
				for _, job := range result.Scheduled {
					if job.Error != "" {
						failures++
					}
				}
				require.Positive(t, failures)
				for _, event := range result.Events {
					require.NotEqual(t, "wasm-rujira-fin/arb_lot", event.Type)
				}
				require.Equal(t, "10000000000", result.Balances[f.arb.String()].AmountOf("rune").String())
				require.Equal(t, "10000000000", result.Balances[f.arb.String()].AmountOf("btc-btc").String())
				savePreparedNative(t, name, result)
			}
			require.Equal(t, parentDigest, simulationStateDigest(f.app, f.parent))
		})
	}
}

// This observes the exact native scheduler phase before either native queue
// manager runs. Candidate code is genuinely stored; there are no overrides,
// invented CodeInfo hashes, or changes to consensus dispatch.
func TestSimulationPreparedSchedulerLeavesPoolKVUnchanged(t *testing.T) {
	f := newPreparedNativeFixture(t, "pool-kv-invariance", 1)
	parentDigest := simulationStateDigest(f.app, f.parent)
	ctx, _ := f.parent.CacheContext()
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	mgr := thorchain.NewManagers(f.app.ThorchainKeeper, f.app.appCodec, f.app.keys[thortypes.StoreKey], f.app.BankKeeper, f.app.AccountKeeper, f.app.UpgradeKeeper, f.app.WasmKeeper, &thorchain.Tracer{})
	require.NoError(t, mgr.LoadManagerIfNecessary(ctx))
	mgr.GasMgr().BeginBlock()
	ctx = thorchain.WithSimulationManager(ctx, mgr)
	tx, commit := ctx.CacheContext()
	_, err := mgr.WasmManager().ExecuteContract(wasmtypes.WithTXCounter(tx, 0), f.fins[0], f.owner, []byte(`{"arb":{}}`), nil)
	require.NoError(t, err)
	commit()
	atCurrent, err := f.app.SchedulerKeeper.GetSchedule(ctx, uint64(ctx.BlockHeight()))
	require.NoError(t, err)
	due := ctx.BlockHeight() + 1
	if len(atCurrent.Msgs) > 0 {
		due = ctx.BlockHeight()
	}
	// Preserve the real intervening native scheduler and queue phases where
	// the release profile schedules public After=0 at the following height.
	for ctx.BlockHeight() < due {
		require.NoError(t, f.app.SchedulerKeeper.ExecuteSchedule(ctx))
		require.NoError(t, mgr.SwapQ().EndBlock(ctx, mgr))
		require.NoError(t, mgr.AdvSwapQueueMgr().EndBlock(ctx, mgr, false))
		ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1).WithBlockTime(ctx.BlockTime().Add(time.Second)).WithEventManager(sdk.NewEventManager())
	}
	beforePools, poolCount := preparedPoolKVDigest(f.app, ctx)
	beforeQueue := preparationQueueDigest(f.app, ctx)
	beforeFees := f.app.BankKeeper.GetAllBalances(ctx, f.fees)
	var jobs []schedulertypes.SimulationExecution
	ctx = schedulertypes.WithSimulationObserver(ctx, func(execution schedulertypes.SimulationExecution) { jobs = append(jobs, execution) })
	require.NoError(t, f.app.SchedulerKeeper.ExecuteSchedule(ctx))
	require.Len(t, jobs, 5)
	for _, job := range jobs {
		require.Empty(t, job.Error)
		require.Less(t, job.GasUsed, uint64(2_000_000))
	}
	afterSchedulerPools, afterCount := preparedPoolKVDigest(f.app, ctx)
	require.Equal(t, poolCount, afterCount)
	require.Equal(t, beforePools, afterSchedulerPools, "fact jobs, FIN payouts/fees and canonical native enqueue must preserve every Pool KV entry")
	require.NotEqual(t, beforeQueue, preparationQueueDigest(f.app, ctx), "native hedge must actually be enqueued")
	require.NotEqual(t, beforeFees, f.app.BankKeeper.GetAllBalances(ctx, f.fees), "real non-module fee payouts must execute before the final receipt")
	query := thorchain.NewQueryServerImpl(mgr, f.app.txConfig, cosmos.KeybaseStore{})
	queued, err := query.SwapQueue(ctx, &thortypes.QuerySwapQueueRequest{})
	require.NoError(t, err)
	require.Len(t, queued.SwapQueue, 1)
	require.NoError(t, mgr.SwapQ().EndBlock(ctx, mgr))
	require.NoError(t, mgr.AdvSwapQueueMgr().EndBlock(ctx, mgr, false))
	afterNativePools, _ := preparedPoolKVDigest(f.app, ctx)
	require.NotEqual(t, beforePools, afterNativePools, "the native queue phase must really update the pool")
	settled, err := query.SwapQueue(ctx, &thortypes.QuerySwapQueueRequest{})
	require.NoError(t, err)
	require.Empty(t, settled.SwapQueue)
	balances := f.app.BankKeeper.GetAllBalances(ctx, f.arb)
	require.Equal(t, "10000000000", balances.AmountOf("btc-btc").String())
	require.True(t, balances.AmountOf("rune").GT(cosmos.NewInt(10_000_000_000)))
	require.Equal(t, parentDigest, simulationStateDigest(f.app, f.parent))
	savePreparedNative(t, "pool-kv-invariance", map[string]any{"height": due, "pool_entries": poolCount, "before_pool_sha256": beforePools, "after_scheduler_pool_sha256": afterSchedulerPools, "after_native_pool_sha256": afterNativePools, "jobs": jobs, "queued": queued, "settled": settled, "balances": balances, "parent_unchanged": true})
}

func preparedPoolKVDigest(app *THORChainApp, ctx sdk.Context) (string, int) {
	hash := sha256.New()
	iterator := app.ThorchainKeeper.GetPoolIterator(ctx)
	defer iterator.Close()
	count := 0
	for ; iterator.Valid(); iterator.Next() {
		for _, value := range [][]byte{iterator.Key(), iterator.Value()} {
			var length [8]byte
			binary.BigEndian.PutUint64(length[:], uint64(len(value)))
			hash.Write(length[:])
			hash.Write(value)
		}
		count++
	}
	return hex.EncodeToString(hash.Sum(nil)), count
}

func TestSimulationPreparedRejectsNativeModuleFeeRecipients(t *testing.T) {
	if os.Getenv("RUJIRA_PREPARED_FEE_GUARDS") != "1" {
		t.Skip("set RUJIRA_PREPARED_FEE_GUARDS=1 for certified actor artifacts")
	}
	for _, name := range []string{"module-actor-fee", "module-actor-zero-fee", "module-fin-fee", "module-fin-zero-fee"} {
		t.Run(name, func(t *testing.T) {
			f := newPreparedNativeFixture(t, name, 1)
			before := simulationStateDigest(f.app, f.parent)
			_, err := f.app.SimulateSequenceOnContext(f.parent, []SimulationRequest{{Executions: []SimulationCall{{Contract: f.fins[0].String(), Sender: f.owner.String(), Msg: json.RawMessage(`{"arb":{}}`)}}}, {}})
			require.ErrorContains(t, err, "fee cannot target THORCHAIN module")
			require.Equal(t, before, simulationStateDigest(f.app, f.parent))
			for _, height := range []uint64{uint64(f.parent.BlockHeight()), uint64(f.parent.BlockHeight() + 1), uint64(f.parent.BlockHeight() + 2)} {
				schedule, readErr := f.app.SchedulerKeeper.GetSchedule(f.parent, height)
				require.NoError(t, readErr)
				require.Empty(t, schedule.Msgs)
			}
			savePreparedNative(t, name, map[string]any{"error": err.Error(), "native_thorchain_module": authtypes.NewModuleAddress(thortypes.ModuleName).String(), "jobs": 0, "parent_unchanged": true})
		})
	}
}
