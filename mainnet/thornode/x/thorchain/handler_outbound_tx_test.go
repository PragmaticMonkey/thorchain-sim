package thorchain

import (
	"errors"

	"github.com/blang/semver"
	se "github.com/cosmos/cosmos-sdk/types/errors"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

type HandlerOutboundTxSuite struct{}

type TestOutboundTxKeeper struct {
	keeper.KVStoreDummy
	activeNodeAccount NodeAccount
	vault             Vault
}

func (k *TestOutboundTxKeeper) GetNodeAccount(_ cosmos.Context, addr cosmos.AccAddress) (NodeAccount, error) {
	if k.activeNodeAccount.NodeAddress.Equals(addr) {
		return k.activeNodeAccount, nil
	}
	return NodeAccount{}, nil
}

var _ = Suite(&HandlerOutboundTxSuite{})

func (s *HandlerOutboundTxSuite) SetUpSuite(_ *C) {
	SetupConfigForTest()
}

func (s *HandlerOutboundTxSuite) TestValidate(c *C) {
	ctx, mgr := setupManagerForTest(c)

	k := &TestOutboundTxKeeper{
		activeNodeAccount: GetRandomValidatorNode(NodeActive),
		vault:             GetRandomVault(),
	}

	mgr.K = k
	mgr.slasher = newSlasher(k, NewDummyEventMgr())

	handler := NewOutboundTxHandler(mgr)

	addr, err := k.vault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)

	tx := NewObservedTx(common.Tx{
		ID:          GetRandomTxHash(),
		Chain:       common.BTCChain,
		Coins:       common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1*common.One))},
		Memo:        "",
		FromAddress: GetRandomBTCAddress(),
		ToAddress:   addr,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, 12, GetRandomPubKey(), 12)

	msgOutboundTx := NewMsgOutboundTx(tx, tx.Tx.ID, k.activeNodeAccount.NodeAddress)
	sErr := handler.validate(ctx, *msgOutboundTx)
	c.Assert(sErr, IsNil)

	result, err := handler.handle(ctx, *msgOutboundTx)
	c.Check(result, IsNil)
	c.Check(err, NotNil)

	// invalid msg
	msgOutboundTx = &MsgOutboundTx{}
	sErr = handler.validate(ctx, *msgOutboundTx)
	c.Assert(sErr, NotNil)
}

type outboundTxHandlerTestHelper struct {
	ctx           cosmos.Context
	pool          Pool
	version       semver.Version
	keeper        *outboundTxHandlerKeeperHelper
	asgardVault   Vault
	constAccessor constants.ConstantValues
	nodeAccount   NodeAccount
	inboundTx     ObservedTx
	toi           TxOutItem
	mgr           Manager
}

type outboundTxHandlerKeeperHelper struct {
	keeper.Keeper
	observeTxVoterErrHash common.TxID
	errGetTxOut           bool
	errGetNodeAccount     bool
	errGetPool            bool
	errSetPool            bool
	errSetNodeAccount     bool
	errGetNetwork         bool
	errSetNetwork         bool
	vault                 Vault
}

func newOutboundTxHandlerKeeperHelper(keeper keeper.Keeper) *outboundTxHandlerKeeperHelper {
	return &outboundTxHandlerKeeperHelper{
		Keeper:                keeper,
		observeTxVoterErrHash: GetRandomTxHash(),
	}
}

func (k *outboundTxHandlerKeeperHelper) GetObservedTxInVoter(ctx cosmos.Context, hash common.TxID) (ObservedTxVoter, error) {
	if hash.Equals(k.observeTxVoterErrHash) {
		return ObservedTxVoter{}, errKaboom
	}
	return k.Keeper.GetObservedTxOutVoter(ctx, hash)
}

func (k *outboundTxHandlerKeeperHelper) GetTxOut(ctx cosmos.Context, height int64) (*TxOut, error) {
	if k.errGetTxOut {
		return nil, errKaboom
	}
	return k.Keeper.GetTxOut(ctx, height)
}

func (k *outboundTxHandlerKeeperHelper) GetNodeAccountByPubKey(ctx cosmos.Context, pk common.PubKey) (NodeAccount, error) {
	if k.errGetNodeAccount {
		return NodeAccount{}, errKaboom
	}
	return k.Keeper.GetNodeAccountByPubKey(ctx, pk)
}

func (k *outboundTxHandlerKeeperHelper) GetPool(ctx cosmos.Context, asset common.Asset) (Pool, error) {
	if k.errGetPool {
		return NewPool(), errKaboom
	}
	return k.Keeper.GetPool(ctx, asset)
}

func (k *outboundTxHandlerKeeperHelper) SetPool(ctx cosmos.Context, pool Pool) error {
	if k.errSetPool {
		return errKaboom
	}
	return k.Keeper.SetPool(ctx, pool)
}

func (k *outboundTxHandlerKeeperHelper) SetNodeAccount(ctx cosmos.Context, na NodeAccount) error {
	if k.errSetNodeAccount {
		return errKaboom
	}
	return k.Keeper.SetNodeAccount(ctx, na)
}

func (k *outboundTxHandlerKeeperHelper) GetAsgardVaultsByStatus(ctx cosmos.Context, status VaultStatus) (Vaults, error) {
	return k.Keeper.GetAsgardVaultsByStatus(ctx, status)
}

func (k *outboundTxHandlerKeeperHelper) GetVault(_ cosmos.Context, _ common.PubKey) (Vault, error) {
	return k.vault, nil
}

func (k *outboundTxHandlerKeeperHelper) SetVault(_ cosmos.Context, v Vault) error {
	k.vault = v
	return nil
}

func (k *outboundTxHandlerKeeperHelper) GetNetwork(ctx cosmos.Context) (Network, error) {
	if k.errGetNetwork {
		return Network{}, errKaboom
	}
	return k.Keeper.GetNetwork(ctx)
}

func (k *outboundTxHandlerKeeperHelper) SetNetwork(ctx cosmos.Context, data Network) error {
	if k.errSetNetwork {
		return errKaboom
	}
	return k.Keeper.SetNetwork(ctx, data)
}

// resetFeeMultiplierForAsset resets the fee multiplier for an asset to 10_000bps (100%)
func (k *outboundTxHandlerKeeperHelper) resetFeeMultiplierForAsset(ctx cosmos.Context, asset common.Asset) error {
	surplus := k.GetSurplusForTargetMultiplier(ctx, cosmos.NewUint(10_000))
	spent, err := k.GetOutboundFeeSpentRune(ctx, asset)
	if err != nil {
		return err
	}
	withheld, err := k.GetOutboundFeeWithheldRune(ctx, asset)
	if err != nil {
		return err
	}
	if surplus.GT(withheld.Sub(spent)) {
		return k.AddToOutboundFeeWithheldRune(ctx, asset, surplus.Sub(withheld.Sub(spent)))
	} else {
		return k.AddToOutboundFeeSpentRune(ctx, asset, withheld.Sub(spent).Sub(surplus))
	}
}

// newOutboundTxHandlerTestHelper setup all the basic condition to test OutboundTxHandler
func newOutboundTxHandlerTestHelper(c *C) outboundTxHandlerTestHelper {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(1023)
	pool := NewPool()
	pool.Asset = common.BTCAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.LPUnits = pool.BalanceRune

	version := GetCurrentVersion()
	asgardVault := GetRandomVault()
	asgardVault.Membership = []string{asgardVault.PubKey.String()}
	usdtAsset, err := common.NewAsset("ETH.USDT-0XA3910454BF2CB59B8B3A401589A3BACC5CA42306")
	c.Check(err, IsNil)
	vaultCoins := common.Coins{
		common.NewCoin(common.BTCAsset, cosmos.NewUint(2*common.One)),
		common.NewCoin(common.ETHAsset, cosmos.NewUint(2*common.One)),
		common.NewCoin(usdtAsset, cosmos.NewUint(2*common.One)),
	}
	asgardVault.AddFunds(vaultCoins)
	c.Assert(mgr.Keeper().SetVault(ctx, asgardVault), IsNil)
	addr, err := asgardVault.GetAddress(common.RuneAsset().Chain)
	c.Check(err, IsNil)

	tx := NewObservedTx(common.Tx{
		ID:          GetRandomTxHash(),
		Chain:       common.RuneAsset().Chain,
		Coins:       common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1*common.One))},
		Memo:        "SWAP:" + common.RuneAsset().String(),
		FromAddress: GetRandomBTCAddress(),
		ToAddress:   addr,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, 12, GetRandomPubKey(), 12)

	keeperHelper := newOutboundTxHandlerKeeperHelper(mgr.Keeper())
	keeperHelper.vault = asgardVault

	nodeAccount := GetRandomValidatorNode(NodeActive)
	nodeAccount.NodeAddress, err = asgardVault.PubKey.GetThorAddress()
	c.Assert(err, IsNil)
	nodeAccount.Bond = cosmos.NewUint(100 * common.One)
	FundModule(c, ctx, mgr.Keeper(), BondName, nodeAccount.Bond.Uint64())
	nodeAccount.PubKeySet = common.NewPubKeySet(asgardVault.PubKey, asgardVault.PubKey)
	c.Assert(keeperHelper.SetNodeAccount(ctx, nodeAccount), IsNil)

	c.Assert(keeperHelper.SetPool(ctx, pool), IsNil)
	voter := NewObservedTxVoter(tx.Tx.ID, make(ObservedTxs, 0))
	voter.Add(tx, nodeAccount.NodeAddress)
	voter.Height = ctx.BlockHeight()
	voter.FinalisedHeight = ctx.BlockHeight()
	voter.Tx = *voter.GetTx(NodeAccounts{nodeAccount})
	keeperHelper.SetObservedTxOutVoter(ctx, voter)

	constAccessor := constants.GetConstantValues(version)
	txOutStorage := newTxOutStorage(keeperHelper, constAccessor, NewDummyEventMgr(), newGasMgr(constAccessor, keeperHelper))
	toi := TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   tx.Tx.FromAddress,
		VaultPubKey: asgardVault.PubKey,
		Coin:        common.NewCoin(common.BTCAsset, cosmos.NewUint(2*common.One)),
		Memo:        NewOutboundMemo(tx.Tx.ID).String(),
		InHash:      tx.Tx.ID,
	}
	mgr.K = keeperHelper
	mgr.slasher = newSlasher(keeperHelper, NewDummyEventMgr())
	result, err := txOutStorage.TryAddTxOutItem(ctx, mgr, toi, cosmos.ZeroUint())
	c.Assert(err, IsNil)
	c.Check(result, Equals, true)

	return outboundTxHandlerTestHelper{
		ctx:           ctx,
		pool:          pool,
		version:       version,
		keeper:        keeperHelper,
		asgardVault:   asgardVault,
		nodeAccount:   nodeAccount,
		inboundTx:     tx,
		toi:           toi,
		constAccessor: constAccessor,
		mgr:           mgr,
	}
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerShouldUpdateTxOut(c *C) {
	testCases := []struct {
		name           string
		messageCreator func(helper outboundTxHandlerTestHelper, tx ObservedTx) cosmos.Msg
		runner         func(handler OutboundTxHandler, helper outboundTxHandlerTestHelper, msg cosmos.Msg) (*cosmos.Result, error)
		expectedResult error
	}{
		{
			name: "invalid message should return an error",
			messageCreator: func(helper outboundTxHandlerTestHelper, tx ObservedTx) cosmos.Msg {
				return NewMsgNoOp(GetRandomObservedTx(), helper.nodeAccount.NodeAddress, "")
			},
			runner: func(handler OutboundTxHandler, helper outboundTxHandlerTestHelper, msg cosmos.Msg) (*cosmos.Result, error) {
				return handler.Run(helper.ctx, msg)
			},
			expectedResult: errInvalidMessage,
		},
		{
			name: "fail to get observed TxVoter should result in an error",
			messageCreator: func(helper outboundTxHandlerTestHelper, tx ObservedTx) cosmos.Msg {
				return NewMsgOutboundTx(tx, helper.keeper.observeTxVoterErrHash, helper.nodeAccount.NodeAddress)
			},
			runner: func(handler OutboundTxHandler, helper outboundTxHandlerTestHelper, msg cosmos.Msg) (*cosmos.Result, error) {
				return handler.Run(helper.ctx, msg)
			},
			expectedResult: errInternal,
		},
		{
			name: "fail to get txout should result in an error",
			messageCreator: func(helper outboundTxHandlerTestHelper, tx ObservedTx) cosmos.Msg {
				return NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
			},
			runner: func(handler OutboundTxHandler, helper outboundTxHandlerTestHelper, msg cosmos.Msg) (*cosmos.Result, error) {
				helper.keeper.errGetTxOut = true
				return handler.Run(helper.ctx, msg)
			},
			expectedResult: se.ErrUnknownRequest,
		},
		{
			name: "valid outbound message, no event, no txout",
			messageCreator: func(helper outboundTxHandlerTestHelper, tx ObservedTx) cosmos.Msg {
				return NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
			},
			runner: func(handler OutboundTxHandler, helper outboundTxHandlerTestHelper, msg cosmos.Msg) (*cosmos.Result, error) {
				return handler.Run(helper.ctx, msg)
			},
			expectedResult: nil,
		},
	}

	for _, tc := range testCases {
		helper := newOutboundTxHandlerTestHelper(c)
		handler := NewOutboundTxHandler(helper.mgr)
		fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
		c.Assert(err, IsNil)
		tx := NewObservedTx(common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.Coins{
				common.NewCoin(common.BTCAsset, cosmos.NewUint(common.One)),
			},
			Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
			FromAddress: fromAddr,
			ToAddress:   helper.inboundTx.Tx.FromAddress,
			Gas: common.Gas{
				common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
			},
		}, helper.ctx.BlockHeight(), helper.asgardVault.PubKey, helper.ctx.BlockHeight())
		msg := tc.messageCreator(helper, tx)
		_, err = tc.runner(handler, helper, msg)
		if tc.expectedResult == nil {
			c.Check(err, IsNil)
		} else {
			c.Check(errors.Is(err, tc.expectedResult), Equals, true, Commentf("name: %s, Err: %s", tc.name, err))
		}
	}
}

func (s *HandlerOutboundTxSuite) TestOutboundTxNormalCase(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)

	fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	gasMgr := newGasMgr(helper.constAccessor, helper.keeper)

	err = helper.keeper.resetFeeMultiplierForAsset(helper.ctx, common.BTCAsset)
	c.Assert(err, IsNil)

	outboundFee, err := gasMgr.GetAssetOutboundFee(helper.ctx, common.BTCAsset, false)
	c.Assert(err, IsNil)

	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.BTCChain,
		Coins: common.Coins{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(2*common.One).Sub(outboundFee)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   helper.inboundTx.Tx.FromAddress,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, helper.ctx.BlockHeight(), helper.asgardVault.PubKey, helper.ctx.BlockHeight())

	// valid outbound message, with event, with txout
	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	// txout should had been complete
	txOut, err := helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
	c.Assert(err, IsNil)
	c.Assert(txOut.TxArray[0].OutHash.IsEmpty(), Equals, false)
}

func (s *HandlerOutboundTxSuite) TestOuboundTxHandlerSendExtraFundShouldBeSlashed(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.BTCChain,
		Coins: common.Coins{
			common.NewCoin(common.RuneAsset(), cosmos.NewUint(2*common.One)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   helper.inboundTx.Tx.FromAddress,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())
	expectedBond := cosmos.NewUint(9999985019)
	expectedVaultTotalReserve := cosmos.NewUint(10000000006424470)
	// valid outbound message, with event, with txout
	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(na.Bond, DeepEquals, expectedBond)
	newReserve := helper.keeper.GetRuneBalanceOfModule(helper.ctx, ReserveName)
	c.Assert(err, IsNil)
	c.Assert(newReserve, DeepEquals, expectedVaultTotalReserve)
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerSendAdditionalCoinsShouldBeSlashed(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.BTCChain,
		Coins: common.Coins{
			common.NewCoin(common.RuneAsset(), cosmos.NewUint(1*common.One)),
			common.NewCoin(common.BTCAsset, cosmos.NewUint(1*common.One)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   helper.inboundTx.Tx.FromAddress,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())
	expectedBond := cosmos.NewUint(9850177541)
	// slash one BTC, and one rune
	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond, DeepEquals, expectedBond)
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerInvalidObservedTxVoterShouldSlash(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.BTCChain,
		Coins: common.Coins{
			common.NewCoin(common.RuneAsset(), cosmos.NewUint(1*common.One)),
			common.NewCoin(common.BTCAsset, cosmos.NewUint(1*common.One)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   helper.inboundTx.Tx.FromAddress,
		Gas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())

	expectedBond := cosmos.NewUint(9850177541)

	// expected 0.5 slashed RUNE be added to reserve
	expectedVaultTotalReserve := cosmos.NewUint(10000000056360296)
	pool, err := helper.keeper.GetPool(helper.ctx, common.BTCAsset)
	c.Assert(err, IsNil)
	poolBTC := common.SafeSub(pool.BalanceAsset, cosmos.NewUint(common.One).AddUint64(10000))

	// given the outbound tx doesn't have relevant OservedTxVoter in system ,
	// thus it should be slashed with 1.5 * the full amount of assets
	outMsg := NewMsgOutboundTx(tx, tx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond, DeepEquals, expectedBond)

	newReserve := helper.keeper.GetRuneBalanceOfModule(helper.ctx, ReserveName)
	c.Assert(newReserve, DeepEquals, expectedVaultTotalReserve)
	pool, err = helper.keeper.GetPool(helper.ctx, common.BTCAsset)
	c.Assert(err, IsNil)
	c.Assert(pool.BalanceRune, DeepEquals, cosmos.NewUint(10093462163))
	c.Assert(pool.BalanceAsset, DeepEquals, poolBTC)
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerETHChainSpendTooMuchGasShouldSlash(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.LPUnits = pool.BalanceRune
	c.Assert(helper.keeper.SetPool(helper.ctx, pool), IsNil)
	fromAddr, err := helper.asgardVault.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	usdtAsset, err := common.NewAsset("ETH.USDT-0XA3910454BF2CB59B8B3A401589A3BACC5CA42306")
	c.Assert(err, IsNil)

	txOutStorage := newTxOutStorage(helper.keeper, helper.constAccessor, NewDummyEventMgr(), newGasMgr(helper.constAccessor, helper.keeper))
	pubKey := GetRandomPubKey()
	toAddr, err := pubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	toi := TxOutItem{
		Chain:       common.ETHChain,
		ToAddress:   toAddr,
		VaultPubKey: helper.asgardVault.PubKey,
		Coin:        common.NewCoin(usdtAsset, cosmos.NewUint(2*common.One)),
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		InHash:      helper.inboundTx.Tx.ID,
	}
	c.Assert(txOutStorage.UnSafeAddTxOutItem(helper.ctx, helper.mgr, toi, helper.ctx.BlockHeight()), IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(usdtAsset, cosmos.NewUint(2*common.One)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   toAddr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())
	expectedBond := cosmos.NewUint(9850000000)

	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond, DeepEquals, expectedBond)
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerETHChainSpendTooMuchGasPerTHORNodeInstructionShouldNotSlash(c *C) {
	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.LPUnits = pool.BalanceRune
	c.Assert(helper.keeper.SetPool(helper.ctx, pool), IsNil)
	fromAddr, err := helper.asgardVault.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	usdtAsset, err := common.NewAsset("ETH.USDT-0XA3910454BF2CB59B8B3A401589A3BACC5CA42306")
	c.Assert(err, IsNil)

	txOutStorage := newTxOutStorage(helper.keeper, helper.constAccessor, NewDummyEventMgr(), newGasMgr(helper.constAccessor, helper.keeper))
	pubKey := GetRandomPubKey()
	toAddr, err := pubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	toi := TxOutItem{
		Chain:       common.ETHChain,
		ToAddress:   toAddr,
		VaultPubKey: helper.asgardVault.PubKey,
		Coin:        common.NewCoin(usdtAsset, cosmos.NewUint(2*common.One)),
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		InHash:      helper.inboundTx.Tx.ID,
		MaxGas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One)),
		},
	}
	c.Assert(txOutStorage.UnSafeAddTxOutItem(helper.ctx, helper.mgr, toi, helper.ctx.BlockHeight()), IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(usdtAsset, cosmos.NewUint(2*common.One)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   toAddr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())
	expectedBond := cosmos.NewUint(10000000000)

	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond.Equal(expectedBond), Equals, true, Commentf("%d/%d", na.Bond.Uint64(), expectedBond.Uint64()))
}

func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerMismatchDecimalShouldNotSlash(c *C) {
	usdtAsset, err := common.NewAsset("ETH.USDT-0XA3910454BF2CB59B8B3A401589A3BACC5CA42306")
	c.Assert(err, IsNil)

	helper := newOutboundTxHandlerTestHelper(c)
	handler := NewOutboundTxHandler(helper.mgr)
	pool := NewPool()
	pool.Asset = usdtAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.Decimals = 6
	pool.LPUnits = pool.BalanceRune
	c.Assert(helper.keeper.SetPool(helper.ctx, pool), IsNil)
	fromAddr, err := helper.asgardVault.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)

	txOutStorage := newTxOutStorage(helper.keeper, helper.constAccessor, NewDummyEventMgr(), newGasMgr(helper.constAccessor, helper.keeper))
	pubKey := GetRandomPubKey()
	toAddr, err := pubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	toi := TxOutItem{
		Chain:       common.ETHChain,
		ToAddress:   toAddr,
		VaultPubKey: helper.asgardVault.PubKey,
		Coin:        common.NewCoin(usdtAsset, cosmos.NewUint(418847787978)),
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		InHash:      helper.inboundTx.Tx.ID,
	}
	c.Assert(txOutStorage.UnSafeAddTxOutItem(helper.ctx, helper.mgr, toi, helper.ctx.BlockHeight()), IsNil)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(usdtAsset, cosmos.NewUint(418847787900)),
		},
		Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
		FromAddress: fromAddr,
		ToAddress:   toAddr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One/100)),
		},
	}, helper.ctx.BlockHeight(), helper.nodeAccount.PubKeySet.Secp256k1, helper.ctx.BlockHeight())
	// no bond should be slashed
	expectedBond := cosmos.NewUint(10000000000)

	outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
	_, err = handler.Run(helper.ctx, outMsg)
	c.Assert(err, IsNil)
	na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(na.Bond.Equal(expectedBond), Equals, true, Commentf("%d/%d", na.Bond.Uint64(), expectedBond.Uint64()))
}

// The loss #3255 causes lands here: CommonOutboundTxHandler authorizes an outbound
// by matching the observed aggregator metadata against the scheduled TxOutItem, so
// whichever variant consensus elects decides whether the honest vault's members are
// slashed and whether OutHash is ever set. Pin that property at the handler rather
// than only at the comparator that currently implements the election -- a future
// refactor of the tally could otherwise reopen the hole with the type-level tests
// still green.
func (s *HandlerOutboundTxSuite) TestOutboundTxHandlerAggregatorMetadataGatesSlashing(c *C) {
	const (
		aggregator       = "0x69800327b38A4CeF30367Dec3f64c2f2386f3848"
		aggregatorTarget = "0x2260FAC5E5542a773Aa44fBCfeDf7C193bc2C599"
	)

	run := func(observedAggregator string) (bondBefore, bondAfter cosmos.Uint, outHashSet bool) {
		helper := newOutboundTxHandlerTestHelper(c)
		handler := NewOutboundTxHandler(helper.mgr)

		// Schedule the outbound through an aggregator.
		txOut, err := helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
		c.Assert(err, IsNil)
		c.Assert(len(txOut.TxArray) > 0, Equals, true)
		txOut.TxArray[0].Aggregator = aggregator
		txOut.TxArray[0].AggregatorTargetAsset = aggregatorTarget
		c.Assert(helper.keeper.SetTxOut(helper.ctx, txOut), IsNil)

		fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
		c.Assert(err, IsNil)
		gasMgr := newGasMgr(helper.constAccessor, helper.keeper)
		c.Assert(helper.keeper.resetFeeMultiplierForAsset(helper.ctx, common.BTCAsset), IsNil)
		outboundFee, err := gasMgr.GetAssetOutboundFee(helper.ctx, common.BTCAsset, false)
		c.Assert(err, IsNil)

		tx := NewObservedTx(common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.BTCChain,
			Coins: common.Coins{
				common.NewCoin(common.BTCAsset, cosmos.NewUint(2*common.One).Sub(outboundFee)),
			},
			Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
			FromAddress: fromAddr,
			ToAddress:   helper.inboundTx.Tx.FromAddress,
			Gas: common.Gas{
				common.NewCoin(common.BTCAsset, cosmos.NewUint(10000)),
			},
		}, helper.ctx.BlockHeight(), helper.asgardVault.PubKey, helper.ctx.BlockHeight())
		tx.Aggregator = observedAggregator
		tx.AggregatorTarget = aggregatorTarget

		na, err := helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
		c.Assert(err, IsNil)
		bondBefore = na.Bond

		outMsg := NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress)
		_, err = handler.Run(helper.ctx, outMsg)
		c.Assert(err, IsNil)

		na, err = helper.keeper.GetNodeAccount(helper.ctx, helper.nodeAccount.NodeAddress)
		c.Assert(err, IsNil)
		bondAfter = na.Bond

		txOut, err = helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
		c.Assert(err, IsNil)
		outHashSet = !txOut.TxArray[0].OutHash.IsEmpty()
		return bondBefore, bondAfter, outHashSet
	}

	// The honest observation matches the scheduled aggregator: the outbound is
	// matched, nothing is slashed, and the item is marked done.
	before, after, outHashSet := run(aggregator)
	c.Assert(after.Equal(before), Equals, true,
		Commentf("honest aggregator must not be slashed: %s -> %s", before, after))
	c.Assert(outHashSet, Equals, true)

	// Forged aggregator metadata matches no scheduled item, so the vault is slashed
	// and OutHash stays empty -- which is what makes the outbound get rescheduled as
	// a duplicate. This is the damage electing the honest candidate prevents.
	before, after, outHashSet = run("0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	c.Assert(after.LT(before), Equals, true,
		Commentf("forged aggregator must slash: %s -> %s", before, after))
	c.Assert(outHashSet, Equals, false)
}

// A late payment of an item LackSigning parked ahead of the current height
// still matches it, rather than slashing the vault for an unscheduled payment.
func (s *HandlerOutboundTxSuite) TestOutboundTxMatchesParkedItem(c *C) {
	// A parked item matches a late payment whether or not MaxOutboundAttempts
	// is still on: turning it off must not orphan items parked before.
	for _, maxOutboundAttempts := range []int64{1, 0} {
		helper := newOutboundTxHandlerTestHelper(c)
		handler := NewOutboundTxHandler(helper.mgr)
		helper.keeper.SetMimir(helper.ctx, constants.MaxOutboundAttempts.String(), 1)

		current, err := helper.keeper.GetTxOut(helper.ctx, helper.ctx.BlockHeight())
		c.Assert(err, IsNil)
		c.Assert(current.TxArray, HasLen, 1)
		item := current.TxArray[0]
		current.TxArray = nil
		c.Assert(helper.keeper.SetTxOut(helper.ctx, current), IsNil)
		parkedAt := helper.ctx.BlockHeight() + parkedOutboundBlocks(helper.ctx, helper.keeper)
		c.Assert(parkOutbound(helper.ctx, helper.mgr, item, parkedAt), IsNil)
		helper.keeper.SetMimir(helper.ctx, constants.MaxOutboundAttempts.String(), maxOutboundAttempts)

		fromAddr, err := helper.asgardVault.PubKey.GetAddress(common.BTCChain)
		c.Assert(err, IsNil)
		tx := NewObservedTx(common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.BTCChain,
			Coins:       common.Coins{item.Coin},
			Memo:        NewOutboundMemo(helper.inboundTx.Tx.ID).String(),
			FromAddress: fromAddr,
			ToAddress:   item.ToAddress,
			Gas:         item.MaxGas,
		}, helper.ctx.BlockHeight(), helper.asgardVault.PubKey, helper.ctx.BlockHeight())
		_, err = handler.Run(helper.ctx, NewMsgOutboundTx(tx, helper.inboundTx.Tx.ID, helper.nodeAccount.NodeAddress))
		c.Assert(err, IsNil)

		parked, err := helper.keeper.GetTxOut(helper.ctx, parkedAt)
		c.Assert(err, IsNil)
		c.Assert(parked.TxArray, HasLen, 1)
		c.Check(parked.TxArray[0].OutHash.Equals(tx.Tx.ID), Equals, true,
			Commentf("MaxOutboundAttempts %d", maxOutboundAttempts))
	}
}
