package thorchain

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func (s *HelperSuite) TestNativeTradeTickerIdentityAndFees(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	a, err := common.NewAsset("ETH~USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48")
	c.Assert(err, IsNil)
	b, err := common.NewAsset("ETH~USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	c.Assert(err, IsNil)
	registered := Pools{}
	for _, asset := range []common.Asset{a, b} {
		pool := NewPool()
		pool.Asset = asset.GetLayer1Asset()
		pool.Status = PoolAvailable
		pool.BalanceAsset = cosmos.NewUint(1_000_000 * common.One)
		pool.BalanceRune = cosmos.NewUint(1_000_000 * common.One)
		pool.Decimals = 8
		registered = append(registered, pool)
		c.Assert(k.SetPool(ctx, pool), IsNil)
		k.SetMimir(ctx, "TorAnchor-"+asset.Chain.String()+"-"+asset.Symbol.String(), 1)
	}
	k.SetMimir(ctx, "StableSlipMinBps", 2)
	k.SetMimir(ctx, "TradeAccountsSlipMinBps", 0)
	book := newSwapQueueAdv(k)
	owner := GetRandomBech32Addr()
	for _, sourceFull := range []bool{false, true} {
		for _, targetFull := range []bool{false, true} {
			source, target := a, b
			if sourceFull {
				source.Ticker = common.Ticker(source.Symbol)
			}
			if targetFull {
				target.Ticker = common.Ticker(target.Symbol)
			}
			c.Assert(source.String(), Equals, a.String())
			c.Assert(target.String(), Equals, b.String())
			c.Assert(source.Equals(a), Equals, !sourceFull)
			c.Assert(isStableToStable(ctx, k, source, target), Equals, !sourceFull && !targetFull)
			pool, err := k.GetPool(ctx, source.GetLayer1Asset())
			c.Assert(err, IsNil)
			c.Assert(pool.Asset.String(), Equals, a.GetLayer1Asset().String())
			c.Assert(types.NewTradeAccount(owner, source).Key(), Equals, types.NewTradeAccount(owner, a).Key())
			c.Assert(types.NewTradeUnit(source).Key(), Equals, types.NewTradeUnit(a).Key())
			amount := cosmos.NewUint(common.One)
			msg := NewMsgSwap(common.Tx{ID: common.TxID("NATIVE-TRADE-TICKER"), Coins: common.Coins{common.NewCoin(source, amount)}},
				target, GetRandomTHORAddress(), cosmos.ZeroUint(), common.NoAddress, cosmos.ZeroUint(),
				"", "", nil, types.SwapType_market, 0, 0, types.SwapVersion_v2, GetRandomBech32Addr())
			msg.State = &types.SwapState{Quantity: 1, Deposit: amount, In: cosmos.ZeroUint(), Out: cosmos.ZeroUint()}
			scored, err := book.scoreMsgs(ctx, swapItems{{msg: *msg, fee: cosmos.ZeroUint()}}, 10_000)
			c.Assert(err, IsNil)
			c.Assert(scored, HasLen, 1)
			want := "198"
			if !sourceFull && !targetFull {
				want = "39994"
			}
			c.Assert(scored[0].fee.String(), Equals, want)
			msg.SwapType = types.SwapType_limit
			msg.TradeTarget = cosmos.NewUint(common.One / 2)
			c.Assert(book.checkWithFeeSwap(ctx, mgr, registered, *msg), Equals, !sourceFull && !targetFull)
			c.Logf("native ticker fee source_full=%t target_full=%t priority=%s", sourceFull, targetFull, scored[0].fee)
		}
	}
}
