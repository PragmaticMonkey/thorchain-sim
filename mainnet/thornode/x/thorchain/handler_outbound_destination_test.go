package thorchain

import (
	"github.com/btcsuite/btcutil/bech32"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

type HandlerOutboundDestinationSuite struct{}

var _ = Suite(&HandlerOutboundDestinationSuite{})

// reEncodeHRP spells a segwit v0 address under another human-readable part; the
// witness program (and so the output script) is unchanged.
func reEncodeHRP(c *C, addr common.Address, hrp string) common.Address {
	_, data, err := bech32.Decode(addr.String())
	c.Assert(err, IsNil)
	out, err := bech32.Encode(hrp, data)
	c.Assert(err, IsNil)
	return common.Address(out)
}

// A scheduled outbound whose destination is spelled with a different HRP than the
// chain daemon reports for the same output script is still the paid outbound: it
// is matched (OutHash set) and the paying vault is not slashed.
func (s *HandlerOutboundDestinationSuite) TestOutboundMatchedByScriptNotSpelling(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)

	canonical := helper.inboundTx.Tx.FromAddress // what the daemon reports
	scheduled := reEncodeHRP(c, canonical, "sb")
	c.Assert(scheduled.Equals(canonical), Equals, false)

	txOut, err := helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
	c.Assert(err, IsNil)
	c.Assert(txOut.TxArray, HasLen, 1)
	txOut.TxArray[0].ToAddress = scheduled
	c.Assert(helper.keeper.SetTxOut(helper.ctx, txOut), IsNil)
	voter, err := helper.keeper.GetObservedTxInVoter(helper.ctx, helper.inboundTx.Tx.ID)
	c.Assert(err, IsNil)
	for i := range voter.Actions {
		voter.Actions[i].ToAddress = scheduled
	}
	helper.keeper.SetObservedTxOutVoter(helper.ctx, voter)

	fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	gasMgr := newGasMgr(helper.constAccessor, helper.keeper)
	c.Assert(helper.keeper.resetFeeMultiplierForAsset(helper.ctx, common.BTCAsset), IsNil)
	outboundFee, err := gasMgr.GetAssetOutboundFee(helper.ctx, common.BTCAsset, false)
	c.Assert(err, IsNil)

	bondBefore := helper.nodeAccount.Bond
	tx := NewObservedTx(common.Tx{
		ID:          GetRandomTxHash(),
		Chain:       common.BTCChain,
		Coins:       common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(2*common.One).Sub(outboundFee))},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   canonical,
		Gas:         common.Gas{common.NewCoin(common.BTCAsset, cosmos.NewUint(10000))},
	}, helper.ctx.BlockHeight(), helper.asgardVault.PubKey, helper.ctx.BlockHeight())
	_, err = handler.Run(helper.ctx, NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress))
	c.Assert(err, IsNil)

	txOut, err = helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
	c.Assert(err, IsNil)
	c.Assert(txOut.TxArray[0].OutHash.Equals(tx.Tx.ID), Equals, true)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond.Equal(bondBefore), Equals, true)
}
