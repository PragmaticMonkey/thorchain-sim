package app

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Completing a previously funded LP deposit is a real native transition which
// invalidates a prepared AvailablePoolsRune fact without changing the proposed
// cheap guards: Asgard's RUNE bank balance, raw swap queues, and all mimirs.
// This test uses the production AddLiquidity handler and keeper, not a pool-write
// stub. It is a synthetic state counterexample, not a replay of historical LPs.
func TestSimulationPreparedPoolSumCanChangeWithoutCheapGuardChanges(t *testing.T) {
	app, ctx := simulationFixture(t)
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	require.NoError(t, mgr.LoadManagerIfNecessary(ctx))
	validators, err := app.ThorchainKeeper.ListActiveValidators(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, validators)

	pool := thorchain.NewPool()
	pool.Asset = common.ETHAsset
	pool.Status = thortypes.PoolStatus_Available
	pool.Decimals = 8
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.LPUnits = cosmos.NewUint(100 * common.One)
	require.NoError(t, app.ThorchainKeeper.SetPool(ctx, pool))

	// The inbound-dispatcher bank transfer precedes AddLiquidity.Run. Fund both
	// existing pool principal and the new RUNE leg exactly once in setup.
	pending := cosmos.NewUint(10 * common.One)
	funds := sdk.NewCoins(sdk.NewInt64Coin("rune", 110*common.One))
	require.NoError(t, app.BankKeeper.MintCoins(ctx, thortypes.ModuleName, funds))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(ctx, thortypes.ModuleName, thorchain.AsgardName, funds))
	runeAddress := thortypes.GetRandomTHORAddress()
	assetAddress := thortypes.GetRandomETHAddress()
	asgardAddress, err := app.ThorchainKeeper.GetModuleAddress(thorchain.AsgardName)
	require.NoError(t, err)
	runeTx := common.NewTx(thortypes.GetRandomTxHash(), runeAddress, asgardAddress,
		common.NewCoins(common.NewCoin(common.RuneAsset(), pending)),
		common.Gas{common.NewCoin(common.RuneAsset(), cosmos.OneUint())}, "+:ETH.ETH:"+assetAddress.String())
	handler := thorchain.NewAddLiquidityHandler(mgr)
	_, err = handler.Run(ctx, thortypes.NewMsgAddLiquidity(runeTx, common.ETHAsset, pending, cosmos.ZeroUint(), runeAddress, assetAddress, common.NoAddress, cosmos.ZeroUint(), validators[0].NodeAddress))
	require.NoError(t, err)
	preparedPool, err := app.ThorchainKeeper.GetPool(ctx, common.ETHAsset)
	require.NoError(t, err)
	require.True(t, preparedPool.IsAvailable())
	require.Equal(t, "10000000000", preparedPool.BalanceRune.String())
	require.Equal(t, pending.String(), preparedPool.PendingInboundRune.String())

	preparedBank := app.ThorchainKeeper.GetRuneBalanceOfModule(ctx, thorchain.AsgardName)
	preparedSum := preparationAvailablePoolRune(t, app, ctx)
	preparedQueue := preparationQueueDigest(app, ctx)
	preparedMimirs := preparationMimirDigest(app, ctx)
	preparedSupply := app.BankKeeper.GetSupply(ctx, "rune")

	// An observer-confirmed asset leg completes the paired add. Its RUNE was
	// already in Asgard before preparation, so this handler needs no new RUNE
	// bank transfer and emits no native swap.
	assetTx := common.NewTx(thortypes.GetRandomTxHash(), assetAddress, thortypes.GetRandomETHAddress(),
		common.NewCoins(common.NewCoin(common.ETHAsset, pending)),
		common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(37500))}, "+:ETH.ETH:"+runeAddress.String())
	_, err = handler.Run(ctx, thortypes.NewMsgAddLiquidity(assetTx, common.ETHAsset, cosmos.ZeroUint(), pending, runeAddress, assetAddress, common.NoAddress, cosmos.ZeroUint(), validators[0].NodeAddress))
	require.NoError(t, err)
	completedPool, err := app.ThorchainKeeper.GetPool(ctx, common.ETHAsset)
	require.NoError(t, err)
	require.True(t, completedPool.IsAvailable())
	require.Equal(t, preparedPool.BalanceRune.Add(pending).String(), completedPool.BalanceRune.String())
	require.True(t, completedPool.PendingInboundRune.IsZero())
	require.Equal(t, preparedPool.BalanceAsset.Add(pending).String(), completedPool.BalanceAsset.String())
	require.Equal(t, preparedBank.String(), app.ThorchainKeeper.GetRuneBalanceOfModule(ctx, thorchain.AsgardName).String())
	require.Equal(t, preparedQueue, preparationQueueDigest(app, ctx))
	require.Equal(t, preparedMimirs, preparationMimirDigest(app, ctx))
	require.Equal(t, preparedSupply, app.BankKeeper.GetSupply(ctx, "rune"))
	require.Equal(t, preparedSum.Add(pending).String(), preparationAvailablePoolRune(t, app, ctx).String())

	// Native queryNetwork -> getAvailablePoolsRune sums BalanceRune for every
	// Available non-Native pool (querier.go/helpers.go). ETH remains in that
	// set, so its 10 RUNE increase raises the queried aggregate by exactly10.
	t.Logf("prepared available-pool Rune=%s; completed=%s; unchanged Asgard Rune=%s; queue/mimir/supply guards unchanged", preparedPool.BalanceRune, completedPool.BalanceRune, preparedBank)
}

func preparationAvailablePoolRune(t *testing.T, app *THORChainApp, ctx sdk.Context) cosmos.Uint {
	t.Helper()
	pools, err := app.ThorchainKeeper.GetPools(ctx)
	require.NoError(t, err)
	total := cosmos.ZeroUint()
	for _, pool := range pools {
		if pool.IsAvailable() && !pool.Asset.IsNative() {
			total = total.Add(pool.BalanceRune)
		}
	}
	return total
}

func preparationQueueDigest(app *THORChainApp, ctx sdk.Context) string {
	hash := sha256.New()
	for _, advanced := range []bool{false, true} {
		var iterator cosmos.Iterator
		if advanced {
			iterator = app.ThorchainKeeper.GetAdvSwapQueueItemIterator(ctx)
		} else {
			iterator = app.ThorchainKeeper.GetSwapQueueIterator(ctx)
		}
		for ; iterator.Valid(); iterator.Next() {
			hash.Write(iterator.Key())
			hash.Write(iterator.Value())
		}
		iterator.Close()
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func preparationMimirDigest(app *THORChainApp, ctx sdk.Context) string {
	hash := sha256.New()
	iterator := app.ThorchainKeeper.GetMimirIterator(ctx)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		hash.Write(iterator.Key())
		hash.Write(iterator.Value())
	}
	return hex.EncodeToString(hash.Sum(nil))
}
