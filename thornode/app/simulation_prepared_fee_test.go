package app

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// This synthetic counterexample uses the unchanged production bank MsgSend,
// deposit, memoless-reference and AddLiquidity handlers. A fee transfer is not
// pool-neutral if its recipient is the THORCHAIN module: without an outer memo,
// the amount can select a previously registered liquidity-add reference.
func TestSimulationPreparedFeeModuleCanMutatePoolsThroughMemolessDeposit(t *testing.T) {
	for _, recipient := range []string{"account", "thorchain", "asgard"} {
		t.Run(recipient, func(t *testing.T) {
			app, parent := simulationFixture(t)
			beforeParent := simulationStateDigest(app, parent)
			ctx, _ := parent.CacheContext()
			ctx = ctx.WithBlockHeight(parent.BlockHeight() + 1)
			mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
			require.NoError(t, mgr.LoadManagerIfNecessary(ctx))
			ctx = thorchain.WithSimulationManager(ctx, mgr)
			require.Nil(t, ctx.Value(thorchain.ContextKeyTxMemo), "scheduled execution supplies no outer transaction memo")

			pool := thorchain.NewPool()
			pool.Asset = common.ETHAsset
			pool.Status = thortypes.PoolStatus_Available
			pool.Decimals = 8
			pool.BalanceRune = cosmos.NewUint(100 * common.One)
			pool.BalanceAsset = cosmos.NewUint(100 * common.One)
			pool.LPUnits = cosmos.NewUint(100 * common.One)
			require.NoError(t, app.ThorchainKeeper.SetPool(ctx, pool))
			principal := sdk.NewCoins(sdk.NewInt64Coin("rune", 100*common.One))
			require.NoError(t, app.BankKeeper.MintCoins(ctx, thortypes.ModuleName, principal))
			require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(ctx, thortypes.ModuleName, thorchain.AsgardName, principal))

			sender := rujiraSimulationAddress("prepared-fee-sender")
			amount := int64(10*common.One + 23)
			funds := sdk.NewCoins(sdk.NewInt64Coin("rune", amount))
			require.NoError(t, app.BankKeeper.MintCoins(ctx, thortypes.ModuleName, funds))
			require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(ctx, thortypes.ModuleName, sender, funds))
			app.ThorchainKeeper.SetMimir(ctx, "MemolessTxnRefCount", 99) // Two-digit amount suffix.
			app.ThorchainKeeper.SetMimir(ctx, "MemolessTxnTTL", 100)
			app.ThorchainKeeper.SetMimir(ctx, "MemolessTxnMaxUse", 100)
			app.ThorchainKeeper.SetMimir(ctx, "HaltMemoless", 0)
			app.ThorchainKeeper.SetReferenceMemo(ctx, thortypes.NewReferenceMemo(common.RuneAsset(), "+:ETH.ETH", "23", ctx.BlockHeight()-1))

			to := rujiraSimulationAddress("prepared-fee-account")
			if recipient != "account" {
				to = authtypes.NewModuleAddress(recipient)
			}
			queueBefore := preparationQueueDigest(app, ctx)
			message := &banktypes.MsgSend{FromAddress: sender.String(), ToAddress: to.String(), Amount: funds}
			route := app.msgServiceRouter.Handler(message)
			require.NotNil(t, route)
			_, err := route(ctx, message)
			if recipient == "asgard" {
				require.ErrorContains(t, err, "cannot use MsgSend for Module transactions")
			} else {
				require.NoError(t, err)
			}
			after, err := app.ThorchainKeeper.GetPool(ctx, pool.Asset)
			require.NoError(t, err)
			require.Equal(t, queueBefore, preparationQueueDigest(app, ctx), "none of these bank sends queues a swap")
			if recipient == "thorchain" {
				require.Equal(t, pool.BalanceRune.Add(cosmos.NewUint(uint64(amount))).String(), after.BalanceRune.String())
				require.Equal(t, pool.BalanceAsset, after.BalanceAsset)
				require.NotEqual(t, pool, after, "module fee routing has committed a genuine Pool write")
				reference, err := app.ThorchainKeeper.GetReferenceMemo(ctx, common.RuneAsset(), "23")
				require.NoError(t, err)
				require.EqualValues(t, 1, reference.GetUsageCount())
				t.Logf("memoless module fee changed Pool RUNE %s -> %s without adding a swap", pool.BalanceRune, after.BalanceRune)
			} else {
				require.Equal(t, pool, after)
				if recipient == "account" {
					require.Equal(t, funds[0].Amount, app.BankKeeper.GetBalance(ctx, to, "rune").Amount)
				}
			}
			require.Equal(t, beforeParent, simulationStateDigest(app, parent), "counterexample must remain in a discarded cache")
		})
	}
}
