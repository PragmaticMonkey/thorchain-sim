package thorchain

import (
	"errors"
	"fmt"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

type HandlerMigrateSuite struct{}

var _ = Suite(&HandlerMigrateSuite{})

type TestMigrateKeeper struct {
	keeper.KVStoreDummy
	activeNodeAccount NodeAccount
	vault             Vault
}

// GetNodeAccount
func (k *TestMigrateKeeper) GetNodeAccount(_ cosmos.Context, addr cosmos.AccAddress) (NodeAccount, error) {
	if k.activeNodeAccount.NodeAddress.Equals(addr) {
		return k.activeNodeAccount, nil
	}
	return NodeAccount{}, nil
}

func (HandlerMigrateSuite) TestMigrate(c *C) {
	ctx, _ := setupKeeperForTest(c)

	keeper := &TestMigrateKeeper{
		activeNodeAccount: GetRandomValidatorNode(NodeActive),
		vault:             GetRandomVault(),
	}

	handler := NewMigrateHandler(NewDummyMgrWithKeeper(keeper))

	addr, err := keeper.vault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)

	tx := NewObservedTx(common.Tx{
		ID:          GetRandomTxHash(),
		Chain:       common.ETHChain,
		Coins:       common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One))},
		Memo:        "",
		FromAddress: GetRandomETHAddress(),
		ToAddress:   addr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(10000)),
		},
	}, 12, GetRandomPubKey(), 12)

	msgMigrate := NewMsgMigrate(tx, 1, keeper.activeNodeAccount.NodeAddress)
	err = handler.validate(ctx, *msgMigrate)
	c.Assert(err, IsNil)

	// invalid msg
	msgMigrate = &MsgMigrate{}
	err = handler.validate(ctx, *msgMigrate)
	c.Assert(err, NotNil)
}

type TestMigrateKeeperHappyPath struct {
	keeper.Keeper
	activeNodeAccount NodeAccount
	newVault          Vault
	retireVault       Vault
	txout             *TxOut
	pool              Pool
}

func (k *TestMigrateKeeperHappyPath) GetVault(_ cosmos.Context, pk common.PubKey) (Vault, error) {
	if pk.Equals(k.retireVault.PubKey) {
		return k.retireVault, nil
	}
	if pk.Equals(k.newVault.PubKey) {
		return k.newVault, nil
	}
	return Vault{}, fmt.Errorf("vault not found")
}

func (k *TestMigrateKeeperHappyPath) GetTxOut(ctx cosmos.Context, blockHeight int64) (*TxOut, error) {
	if k.txout != nil && k.txout.Height == blockHeight {
		return k.txout, nil
	}
	return nil, errKaboom
}

func (k *TestMigrateKeeperHappyPath) SetTxOut(ctx cosmos.Context, blockOut *TxOut) error {
	if k.txout.Height == blockOut.Height {
		k.txout = blockOut
		return nil
	}
	return errKaboom
}

func (k *TestMigrateKeeperHappyPath) GetNodeAccountByPubKey(_ cosmos.Context, _ common.PubKey) (NodeAccount, error) {
	return k.activeNodeAccount, nil
}

func (k *TestMigrateKeeperHappyPath) SetNodeAccount(_ cosmos.Context, na NodeAccount) error {
	k.activeNodeAccount = na
	return nil
}

func (k *TestMigrateKeeperHappyPath) GetPool(_ cosmos.Context, _ common.Asset) (Pool, error) {
	return k.pool, nil
}

func (k *TestMigrateKeeperHappyPath) SetPool(_ cosmos.Context, p Pool) error {
	k.pool = p
	return nil
}

func (HandlerMigrateSuite) TestMigrateHappyPath(c *C) {
	ctx, k := setupKeeperForTest(c)
	retireVault := GetRandomVault()

	newVault := GetRandomVault()
	txout := NewTxOut(1)
	newVaultAddr, err := newVault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	txout.TxArray = append(txout.TxArray, TxOutItem{
		Chain:       common.ETHChain,
		InHash:      common.BlankTxID,
		ToAddress:   newVaultAddr,
		VaultPubKey: retireVault.PubKey,
		Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(1024)),
		Memo:        NewMigrateMemo(1).String(),
	})
	keeper := &TestMigrateKeeperHappyPath{
		Keeper:            k,
		activeNodeAccount: GetRandomValidatorNode(NodeActive),
		newVault:          newVault,
		retireVault:       retireVault,
		txout:             txout,
	}
	addr, err := keeper.retireVault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	handler := NewMigrateHandler(NewDummyMgrWithKeeper(keeper))
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1024)),
		},
		Memo:        NewMigrateMemo(1).String(),
		FromAddress: addr,
		ToAddress:   newVaultAddr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(10000)),
		},
	}, 1, retireVault.PubKey, 1)

	msgMigrate := NewMsgMigrate(tx, 1, keeper.activeNodeAccount.NodeAddress)
	_, err = handler.Run(ctx, msgMigrate)
	c.Assert(err, IsNil)
	c.Assert(keeper.txout.TxArray[0].OutHash.Equals(tx.Tx.ID), Equals, true)
}

func (HandlerMigrateSuite) TestSlash(c *C) {
	ctx, k := setupKeeperForTest(c)
	retireVault := GetRandomVault()
	newVault := GetRandomVault()
	vaultCoins := common.Coins{
		common.NewCoin(common.ETHAsset, cosmos.NewUint(2*common.One)),
	}
	retireVault.AddFunds(vaultCoins)
	txout := NewTxOut(1)
	newVaultAddr, err := newVault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)

	pool := NewPool()
	pool.Asset = common.ETHAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	na := GetRandomValidatorNode(NodeActive)
	na.Bond = cosmos.NewUint(100 * common.One)
	retireVault.Membership = []string{
		na.PubKeySet.Secp256k1.String(),
	}
	keeper := &TestMigrateKeeperHappyPath{
		Keeper:            k,
		activeNodeAccount: na,
		newVault:          newVault,
		retireVault:       retireVault,
		txout:             txout,
		pool:              pool,
	}
	addr, err := keeper.retireVault.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	mgr := NewDummyMgrWithKeeper(keeper)
	mgr.slasher = newSlasher(keeper, NewDummyEventMgr())
	handler := NewMigrateHandler(mgr)
	tx := NewObservedTx(common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(1024)),
		},
		Memo:        NewMigrateMemo(1).String(),
		FromAddress: addr,
		ToAddress:   newVaultAddr,
		Gas: common.Gas{
			common.NewCoin(common.ETHAsset, cosmos.NewUint(10000)),
		},
	}, 1, retireVault.PubKey, 1)

	msgMigrate := NewMsgMigrate(tx, 1, keeper.activeNodeAccount.NodeAddress)
	_, err = handler.handle(ctx, *msgMigrate)
	c.Assert(err, IsNil)
	c.Assert(keeper.activeNodeAccount.Bond, DeepEquals, cosmos.NewUint(9999983464))
}

func (HandlerMigrateSuite) TestHandlerMigrateValidation(c *C) {
	// invalid message should return an error
	ctx, mgr := setupManagerForTest(c)
	h := NewMigrateHandler(mgr)
	result, err := h.Run(ctx, NewMsgNetworkFee(ctx.BlockHeight(), common.ETHChain, 1, 10000, GetRandomBech32Addr()))
	c.Check(err, NotNil)
	c.Check(result, IsNil)
	c.Check(errors.Is(err, errInvalidMessage), Equals, true)
}

// Compatibility control for S22a: production handlers complete a migration
// when Bifrost submits only final observations. S22a requires finality only for
// the target credit; the source may still arrive earlier. The guard itself is
// tested in bifrost/observer; this fixture does not run a daemon or model churn.
type s22aMigrationFixture struct {
	ctx            cosmos.Context
	mgr            *Mgrs
	nodes          NodeAccounts
	source, target Vault
	tx             common.Tx
}

func newS22aMigrationFixture(c *C) *s22aMigrationFixture {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(100)
	f := &s22aMigrationFixture{ctx: ctx, mgr: mgr}
	for range 3 {
		node := GetRandomValidatorNode(NodeActive)
		c.Assert(mgr.Keeper().SetNodeAccount(ctx, node), IsNil)
		f.nodes = append(f.nodes, node)
	}
	f.source = NewVaultV2(1, RetiringVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XMRChain}.Strings(), nil, GetRandomEd25519PubKey())
	f.source.PubKeyFrost = GetRandomEd25519PubKey()
	f.source.AddFunds(common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(1025))))
	f.source.AppendPendingTxBlockHeights(12, mgr.GetConstants())
	f.target = NewVaultV2(2, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XMRChain}.Strings(), nil, GetRandomEd25519PubKey())
	f.target.PubKeyFrost = GetRandomEd25519PubKey()
	c.Assert(mgr.Keeper().SetVault(ctx, f.source), IsNil)
	c.Assert(mgr.Keeper().SetVault(ctx, f.target), IsNil)
	sourceAddr, err := f.source.PubKeyFrost.GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	targetAddr, err := f.target.PubKeyFrost.GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	f.tx = common.NewTx(GetRandomTxHash(), sourceAddr, targetAddr,
		common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(1024))),
		common.Gas{common.NewCoin(common.XMRAsset, cosmos.NewUint(1))}, NewMigrateMemo(12).String())
	txout := NewTxOut(12)
	txout.TxArray = []TxOutItem{{
		Chain: common.XMRChain, InHash: common.BlankTxID,
		ToAddress: targetAddr, VaultPubKeyFrost: f.source.PubKeyFrost,
		Coin: f.tx.Coins[0], MaxGas: f.tx.Gas, Memo: f.tx.Memo,
	}}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txout), IsNil)
	return f
}

func (f *s22aMigrationFixture) observe(c *C, inbound, final bool, height int64) {
	finaliseHeight := height + 10
	if final {
		finaliseHeight = height
	}
	pubkey := f.source.PubKeyFrost
	if inbound {
		pubkey = f.target.PubKeyFrost
	}
	tx := NewObservedTx(f.tx, height, pubkey, finaliseHeight)
	tx.XmrMinedHeight = height
	if !inbound {
		tx.XmrTxKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	for _, node := range f.nodes {
		var err error
		if inbound {
			_, err = NewObservedTxInHandler(f.mgr).Run(f.ctx, NewMsgObservedTxIn(ObservedTxs{tx}, node.NodeAddress))
		} else {
			_, err = NewObservedTxOutHandler(f.mgr).Run(f.ctx, NewMsgObservedTxOut(ObservedTxs{tx}, node.NodeAddress))
		}
		c.Assert(err, IsNil)
	}
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1)
}

func (f *s22aMigrationFixture) check(c *C, source, target, gas uint64, sourceStatus VaultStatus, pending int, matched, inReverted, outReverted, inFinal, outFinal bool) {
	k := f.mgr.Keeper()
	from, err := k.GetVault(f.ctx, f.source.PubKeyFrost)
	c.Assert(err, IsNil)
	to, err := k.GetVault(f.ctx, f.target.PubKeyFrost)
	c.Assert(err, IsNil)
	c.Check(from.GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(source)), Equals, true, Commentf("source balance"))
	c.Check(to.GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(target)), Equals, true, Commentf("destination balance"))
	c.Check(from.Status, Equals, sourceStatus)
	c.Check(to.Status, Equals, ActiveVault)
	c.Check(from.PendingTxBlockHeights, HasLen, pending)
	c.Check(from.HasDeficit(), Equals, false)
	c.Check(to.HasDeficit(), Equals, false)
	c.Check(f.mgr.GasMgr().GetGas().ToCoins().GetCoin(common.XMRAsset).Amount.Equal(cosmos.NewUint(gas)), Equals, true)
	txout, err := k.GetTxOut(f.ctx, 12)
	c.Assert(err, IsNil)
	c.Assert(txout.TxArray, HasLen, 1)
	c.Check(txout.TxArray[0].OutHash.Equals(f.tx.ID), Equals, matched)
	in, err := k.GetObservedTxInVoter(f.ctx, f.tx.ID)
	c.Assert(err, IsNil)
	out, err := k.GetObservedTxOutVoter(f.ctx, f.tx.ID)
	c.Assert(err, IsNil)
	c.Check(in.Reverted, Equals, inReverted)
	c.Check(out.Reverted, Equals, outReverted)
	c.Check(in.HasFinalised(f.nodes), Equals, inFinal)
	c.Check(out.HasFinalised(f.nodes), Equals, outFinal)
	count := int64(0)
	if matched {
		count = 1
	}
	c.Check(from.OutboundTxCount, Equals, count)
	c.Check(to.InboundTxCount, Equals, count)
	c.Check(in.UpdatedVault, Equals, matched)
}

func (HandlerMigrateSuite) TestS22aMigrateDeferredFinalDeliveryCompletes(c *C) {
	f := newS22aMigrationFixture(c)
	// Before observations arrive, both balances and the migration are unchanged.
	// This compatibility control delivers a final source followed by final credit.
	f.check(c, 1025, 0, 0, RetiringVault, 1, false, false, false, false, false)
	f.observe(c, false, true, 23)
	f.observe(c, true, true, 23)
	f.check(c, 0, 1024, 1, InactiveVault, 0, true, false, false, true, true)
	f.observe(c, false, true, 23)
	f.observe(c, true, true, 23)
	f.check(c, 0, 1024, 1, InactiveVault, 0, true, false, false, true, true)
}

// Pin the limit of target-only S22a: a final-looking instant source quorum is
// accepted on THORChain before the target observation and retires the source.
func (HandlerMigrateSuite) TestS22aEarlySourceRetirementRemains(c *C) {
	f := newS22aMigrationFixture(c)
	f.observe(c, false, true, 100)
	source, err := f.mgr.Keeper().GetVault(f.ctx, f.source.PubKeyFrost)
	c.Assert(err, IsNil)
	target, err := f.mgr.Keeper().GetVault(f.ctx, f.target.PubKeyFrost)
	c.Assert(err, IsNil)
	c.Assert(source.GetCoin(common.XMRAsset).Amount.IsZero(), Equals, true)
	c.Assert(source.Status, Equals, InactiveVault)
	c.Assert(source.PendingTxBlockHeights, HasLen, 0)
	c.Assert(target.GetCoin(common.XMRAsset).Amount.IsZero(), Equals, true)
	txout, err := f.mgr.Keeper().GetTxOut(f.ctx, 12)
	c.Assert(err, IsNil)
	c.Assert(txout.TxArray[0].OutHash.Equals(f.tx.ID), Equals, true)
	// S22a supplies no target vote until final confirmation. Once it arrives,
	// credit and duplicate handling still complete through the real handlers.
	f.observe(c, true, true, 111)
	f.check(c, 0, 1024, 1, InactiveVault, 0, true, false, false, true, true)
	f.observe(c, true, true, 111)
	f.check(c, 0, 1024, 1, InactiveVault, 0, true, false, false, true, true)
}
