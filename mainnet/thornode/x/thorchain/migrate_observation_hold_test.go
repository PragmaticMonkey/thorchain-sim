package thorchain

import (
	"math/big"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
)

type MigrateObservationHoldSuite struct{}

var _ = Suite(&MigrateObservationHoldSuite{})

// staleMigrateFixture is a retiring five-member vault with one migration that has
// been pending past the stale threshold, as in the stagenet round 5 where three
// of five members combined, broadcast and voted, and quorum never formed.
type staleMigrateFixture struct {
	ctx         cosmos.Context
	mgr         *Mgrs
	networkMgr  *NetworkMgr
	retiring    Vault
	members     []common.PubKey
	staleHeight int64
	item        TxOutItem
	from        common.Address
}

func newStaleMigrateFixture(c *C) staleMigrateFixture {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(5000)
	mgr.txOutStore = NewTxStoreDummy()
	networkMgr := newNetworkMgr(mgr.Keeper(), mgr.TxOutStore(), mgr.EventMgr())
	mgr.Keeper().SetMimir(ctx, constants.FundMigrationInterval.String(), 1)
	mgr.Keeper().SetMimir(ctx, constants.ChurnMigrateRounds.String(), 2)
	c.Assert(mgr.Keeper().SaveNetworkFee(ctx, common.XRPChain, NetworkFee{
		Chain: common.XRPChain, TransactionSize: 1, TransactionFeeRate: 15,
	}), IsNil)

	target := NewVaultV2(ctx.BlockHeight()-1, ActiveVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XRPChain}.Strings(), nil, GetRandomEd25519PubKey())
	c.Assert(mgr.Keeper().SetVault(ctx, target), IsNil)

	staleHeight := ctx.BlockHeight() - mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)*constants.StaleMigratePendingSigningPeriodMultiplier - 1
	retiring := NewVaultV2(ctx.BlockHeight()-1, RetiringVault, AsgardVault, GetRandomPubKey(), common.Chains{common.XRPChain}.Strings(), nil, GetRandomEd25519PubKey())
	members := make([]common.PubKey, 5)
	retiring.Membership = make([]string, 5)
	for i := range members {
		members[i] = GetRandomPubKey()
		retiring.Membership[i] = members[i].String()
	}
	retiring.AddFunds(common.NewCoins(common.NewCoin(common.XRPAsset, cosmos.NewUint(2*common.One))))
	retiring.PendingTxBlockHeights = []int64{staleHeight}
	c.Assert(mgr.Keeper().SetVault(ctx, retiring), IsNil)

	toAddress, err := target.GetAddress(common.XRPChain)
	c.Assert(err, IsNil)
	item := TxOutItem{
		Chain:       common.XRPChain,
		ToAddress:   toAddress,
		VaultPubKey: retiring.PubKey,
		Coin:        common.NewCoin(common.XRPAsset, cosmos.NewUint(common.One)),
		Memo:        NewMigrateMemo(staleHeight).String(),
		InHash:      common.BlankTxID,
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, &TxOut{Height: staleHeight, TxArray: []TxOutItem{item}}), IsNil)
	source, err := txOutSourcePubKey(item)
	c.Assert(err, IsNil)
	from, err := source.GetAddress(common.XRPChain)
	c.Assert(err, IsNil)

	return staleMigrateFixture{
		ctx: ctx, mgr: mgr, networkMgr: networkMgr, retiring: retiring,
		members: members, staleHeight: staleHeight, item: item, from: from,
	}
}

// observation is the outbound the vault broadcast for the stale migration.
func (f staleMigrateFixture) observation(id common.TxID, refs []common.OutputRef) common.ObservedTx {
	tx := common.Tx{
		ID:          id,
		Chain:       common.XRPChain,
		FromAddress: f.from,
		ToAddress:   f.item.ToAddress,
		Coins:       common.Coins{f.item.Coin},
		Gas:         common.Gas{common.NewCoin(common.XRPAsset, cosmos.NewUint(100))},
		Memo:        f.item.Memo,
	}
	obs := NewObservedTx(tx, 100, f.retiring.PubKey, 100)
	obs.SpentOutputRefs = refs
	return obs
}

// vote records an outbound vote by the given members, linked as the outbound
// attestation path links MIGRATE votes.
func (f staleMigrateFixture) vote(c *C, obs common.ObservedTx, memberIdx ...int) {
	k := f.mgr.Keeper()
	voter, err := k.GetObservedTxOutVoter(f.ctx, obs.Tx.ID)
	c.Assert(err, IsNil)
	for _, i := range memberIdx {
		signer, addrErr := f.members[i].GetAddress(common.THORChain)
		c.Assert(addrErr, IsNil)
		acc, accErr := cosmos.AccAddressFromBech32(signer.String())
		c.Assert(accErr, IsNil)
		voter.Add(obs, acc)
	}
	k.SetObservedTxOutVoter(f.ctx, voter)
	k.SetObservedLink(f.ctx, migrateObservationLinkID(common.XRPChain, f.staleHeight), obs.Tx.ID)
}

// assertHeld checks the stale migration stayed pending and nothing was reissued.
func (f staleMigrateFixture) assertHeld(c *C, held bool) {
	c.Assert(f.networkMgr.migrateFunds(f.ctx, f.mgr), IsNil)
	items, err := f.mgr.TxOutStore().GetOutboundItems(f.ctx)
	c.Assert(err, IsNil)
	txOut, err := f.mgr.Keeper().GetTxOut(f.ctx, f.staleHeight)
	c.Assert(err, IsNil)
	vault, err := f.mgr.Keeper().GetVault(f.ctx, f.retiring.PubKey)
	c.Assert(err, IsNil)
	if held {
		c.Check(items, HasLen, 0)
		c.Check(txOut.TxArray[0].OutHash.IsEmpty(), Equals, true)
		c.Check(vault.PendingTxBlockHeights, DeepEquals, []int64{f.staleHeight})
		return
	}
	c.Check(items, HasLen, 1)
	c.Check(txOut.TxArray[0].OutHash.Equals(common.BlankTxID), Equals, true)
	c.Check(vault.PendingTxBlockHeights, DeepEquals, []int64{f.ctx.BlockHeight()})
}

func spentRefs(spendTx common.TxID, keyImage byte) []common.OutputRef {
	hash := func(b byte) string {
		out := make([]byte, 64)
		for i := range out {
			out[i] = "0123456789abcdef"[b%16]
		}
		return string(out)
	}
	return []common.OutputRef{{TxHash: hash(1), OutputIndex: 1, KeyImage: hash(keyImage), SpendTxHash: spendTx.String()}}
}

// Round 5: three of five members voted the same outbound. A majority of the
// vault saw its inputs spent, so the migration is held rather than replaced by
// one that can never be signed.
func (s *MigrateObservationHoldSuite) TestStaleMigrateHeldOnMemberMajority(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	f.vote(c, f.observation(id, spentRefs(id, 2)), 1, 2, 4)
	f.assertHeld(c, true)
}

// Two of five is not evidence the vault spent it; the migration is replaced.
func (s *MigrateObservationHoldSuite) TestStaleMigrateReplacedOnMemberMinority(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	f.vote(c, f.observation(id, spentRefs(id, 2)), 1, 2)
	f.assertHeld(c, false)
}

// Votes that name different spent outputs are not counted together.
func (s *MigrateObservationHoldSuite) TestStaleMigrateVotesMustNameSameSpentOutputs(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	f.vote(c, f.observation(id, spentRefs(id, 2)), 1, 2)
	f.vote(c, f.observation(id, spentRefs(id, 3)), 4)
	f.assertHeld(c, false)
}

// Only votes for this migration count: another coin is a different outbound.
func (s *MigrateObservationHoldSuite) TestStaleMigrateIgnoresMismatchedOutbound(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	obs := f.observation(id, spentRefs(id, 2))
	obs.Tx.Coins = common.Coins{common.NewCoin(common.XRPAsset, cosmos.NewUint(3*common.One))}
	f.vote(c, obs, 1, 2, 4)
	f.assertHeld(c, false)
}

// Votes from non-members do not count toward the vault majority.
func (s *MigrateObservationHoldSuite) TestStaleMigrateCountsOnlyVaultMembers(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	obs := f.observation(id, spentRefs(id, 2))
	f.vote(c, obs, 1)
	voter, err := f.mgr.Keeper().GetObservedTxOutVoter(f.ctx, id)
	c.Assert(err, IsNil)
	for i := 0; i < 3; i++ {
		voter.Add(obs, GetRandomBech32Addr())
	}
	f.mgr.Keeper().SetObservedTxOutVoter(f.ctx, voter)
	f.assertHeld(c, false)
}

// An outbound that already reached consensus holds the migration on its own.
func (s *MigrateObservationHoldSuite) TestStaleMigrateHeldOnConsensus(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	obs := f.observation(id, spentRefs(id, 2))
	f.vote(c, obs, 1)
	voter, err := f.mgr.Keeper().GetObservedTxOutVoter(f.ctx, id)
	c.Assert(err, IsNil)
	voter.Height = f.ctx.BlockHeight() - 10
	voter.Tx = obs
	f.mgr.Keeper().SetObservedTxOutVoter(f.ctx, voter)
	f.assertHeld(c, true)
}

// The majority votes are sign-time observations: each signer votes right after
// broadcasting, with zero confirmations, so the vote looks final whether or not
// the tx ever mines. They hold the migration only for a bounded time; past that
// it is replaced, so a tx that never mined cannot block the vault forever.
func (s *MigrateObservationHoldSuite) TestStaleMigrateHoldOnSignTimeVotesExpires(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	obs := f.observation(id, spentRefs(id, 2))
	// sign-time observation: zero confirmations, so FinaliseHeight == BlockHeight
	obs.BlockHeight, obs.FinaliseHeight = 100, 100
	c.Assert(obs.IsFinal(), Equals, true)
	f.vote(c, obs, 1, 2, 4)

	holdBlocks := f.mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) *
		constants.StaleMigratePendingSigningPeriodMultiplier * constants.StaleMigrateHoldMultiplier
	f.ctx = f.ctx.WithBlockHeight(f.staleHeight + holdBlocks)
	f.assertHeld(c, true)

	f.ctx = f.ctx.WithBlockHeight(f.staleHeight + holdBlocks + 1)
	f.assertHeld(c, false)
}

// Two identical migrations at one height: consensus on the outbound completed
// the first, so it is not evidence for the second, which is replaced and can
// still complete instead of being held forever.
func (s *MigrateObservationHoldSuite) TestStaleMigrateDuplicateNotHeldByOtherItemsOutbound(c *C) {
	f := newStaleMigrateFixture(c)
	k := f.mgr.Keeper()
	id := GetRandomTxHash()
	obs := f.observation(id, spentRefs(id, 2))
	f.vote(c, obs, 1)
	voter, err := k.GetObservedTxOutVoter(f.ctx, id)
	c.Assert(err, IsNil)
	voter.Height = f.ctx.BlockHeight() - 10
	voter.Tx = obs
	k.SetObservedTxOutVoter(f.ctx, voter)
	done := f.item
	done.OutHash = id
	c.Assert(k.SetTxOut(f.ctx, &TxOut{Height: f.staleHeight, TxArray: []TxOutItem{done, f.item}}), IsNil)

	c.Assert(f.networkMgr.migrateFunds(f.ctx, f.mgr), IsNil)
	txOut, err := k.GetTxOut(f.ctx, f.staleHeight)
	c.Assert(err, IsNil)
	c.Check(txOut.TxArray[0].OutHash.Equals(id), Equals, true)
	c.Check(txOut.TxArray[1].OutHash.Equals(common.BlankTxID), Equals, true)
	items, err := f.mgr.TxOutStore().GetOutboundItems(f.ctx)
	c.Assert(err, IsNil)
	c.Check(items, HasLen, 1)
	vault, err := k.GetVault(f.ctx, f.retiring.PubKey)
	c.Assert(err, IsNil)
	c.Check(vault.PendingTxBlockHeights, DeepEquals, []int64{f.ctx.BlockHeight()})
}

// XMR votes count only when they name spent outputs: they are what proves the
// vault's inputs are gone.
func (s *MigrateObservationHoldSuite) TestXMRMigrateVotesNeedSpentOutputs(c *C) {
	f := newStaleMigrateFixture(c)
	matches := func(refs []common.OutputRef) bool {
		item := f.item
		item.Chain = common.XMRChain
		item.Coin = common.NewCoin(common.XMRAsset, cosmos.NewUint(common.One))
		item.VaultPubKeyFrost = GetRandomEd25519PubKey()
		obs := f.observation(GetRandomTxHash(), refs)
		obs.ObservedPubKey = item.VaultPubKeyFrost
		obs.Tx.Chain = common.XMRChain
		obs.Tx.Coins = common.Coins{item.Coin}
		obs.Tx.Gas = common.Gas{common.NewCoin(common.XMRAsset, cosmos.NewUint(100))}
		source, err := txOutSourcePubKey(item)
		c.Assert(err, IsNil)
		obs.Tx.FromAddress, err = source.GetAddress(common.XMRChain)
		c.Assert(err, IsNil)
		k := f.mgr.Keeper()
		voter, err := k.GetObservedTxOutVoter(f.ctx, obs.Tx.ID)
		c.Assert(err, IsNil)
		for _, i := range []int{1, 2, 4} {
			signer, addrErr := f.members[i].GetAddress(common.THORChain)
			c.Assert(addrErr, IsNil)
			acc, accErr := cosmos.AccAddressFromBech32(signer.String())
			c.Assert(accErr, IsNil)
			voter.Add(obs, acc)
		}
		k.SetObservedTxOutVoter(f.ctx, voter)
		k.SetObservedLink(f.ctx, migrateObservationLinkID(common.XMRChain, f.staleHeight), obs.Tx.ID)
		return migrateOutboundObserved(f.ctx, f.mgr, f.retiring, nil, item, f.staleHeight)
	}
	c.Check(matches(nil), Equals, false)
	id := GetRandomTxHash()
	c.Check(matches(spentRefs(id, 2)), Equals, true)
}

// The outbound attestation path links MIGRATE votes under the migration's chain
// and memo height.
func (s *MigrateObservationHoldSuite) TestMigrateLinkKeyIsPerChainAndHeight(c *C) {
	a := migrateObservationLinkID(common.XRPChain, 100)
	c.Check(a.Equals(migrateObservationLinkID(common.XRPChain, 100)), Equals, true)
	c.Check(a.Equals(migrateObservationLinkID(common.XRPChain, 101)), Equals, false)
	c.Check(a.Equals(migrateObservationLinkID(common.XMRChain, 100)), Equals, false)
	_, err := common.NewTxID(a.String())
	c.Check(err, IsNil)
}

// memberNodes stores an active node account for each retiring vault member.
func (f staleMigrateFixture) memberNodes(c *C) NodeAccounts {
	nas := make(NodeAccounts, len(f.members))
	for i, member := range f.members {
		na := GetRandomValidatorNode(NodeActive)
		na.PubKeySet.Secp256k1 = member
		addr, err := member.GetThorAddress()
		c.Assert(err, IsNil)
		na.NodeAddress = addr
		c.Assert(f.mgr.Keeper().SetNodeAccount(f.ctx, na), IsNil)
		nas[i] = na
	}
	return nas
}

// attest files obs as signer through the outbound attestation path.
func (f staleMigrateFixture) attest(c *C, nas NodeAccounts, obs common.ObservedTx, signer cosmos.AccAddress) {
	voter, err := f.mgr.Keeper().GetObservedTxOutVoter(f.ctx, obs.Tx.ID)
	c.Assert(err, IsNil)
	processTxOutAttestation(f.ctx, f.mgr, voter, nas, obs, signer, true)
}

// A MIGRATE outbound vote is linked under its chain and memo height, so the
// stale-migrate check can find it before consensus, once a majority of the
// source vault's members stand behind that outbound.
func (s *MigrateObservationHoldSuite) TestOutboundAttestationLinksMigrateVotes(c *C) {
	f := newStaleMigrateFixture(c)
	k := f.mgr.Keeper()
	nas := f.memberNodes(c)
	linkID := migrateObservationLinkID(common.XRPChain, f.staleHeight)

	obs := f.observation(GetRandomTxHash(), nil)
	f.attest(c, nas, obs, nas[0].NodeAddress)
	f.attest(c, nas, obs, nas[1].NodeAddress)
	c.Check(k.GetObservedLink(f.ctx, linkID), HasLen, 0)
	f.attest(c, nas, obs, nas[2].NodeAddress)
	c.Check(k.GetObservedLink(f.ctx, linkID), DeepEquals, []common.TxID{obs.Tx.ID})

	// A fabricated outbound to another address under the same memo is not.
	fake := f.observation(GetRandomTxHash(), nil)
	var err error
	fake.Tx.ToAddress, err = GetRandomPubKey().GetAddress(common.XRPChain)
	c.Assert(err, IsNil)
	for _, na := range nas {
		f.attest(c, nas, fake, na.NodeAddress)
	}
	c.Check(k.GetObservedLink(f.ctx, linkID), DeepEquals, []common.TxID{obs.Tx.ID})
}

// One active validator files many fabricated outbounds that match the pending
// migration's fields before the real votes arrive. None is linked, so they can
// neither grow the link nor push the real outbound out of what the hold reads.
func (s *MigrateObservationHoldSuite) TestFabricatedMigrateVotesCannotHideMemberMajority(c *C) {
	f := newStaleMigrateFixture(c)
	k := f.mgr.Keeper()
	nas := f.memberNodes(c)
	attacker := GetRandomValidatorNode(NodeActive)
	c.Assert(k.SetNodeAccount(f.ctx, attacker), IsNil)
	nas = append(nas, attacker)
	linkID := migrateObservationLinkID(common.XRPChain, f.staleHeight)

	for range len(f.members) * 2 {
		f.attest(c, nas, f.observation(GetRandomTxHash(), nil), attacker.NodeAddress)
	}
	// A vault member filing fabricated outbounds alone gains nothing either.
	for range len(f.members) * 2 {
		f.attest(c, nas, f.observation(GetRandomTxHash(), nil), nas[4].NodeAddress)
	}
	c.Check(k.GetObservedLink(f.ctx, linkID), HasLen, 0)

	genuine := f.observation(GetRandomTxHash(), nil)
	for _, i := range []int{1, 2, 3} {
		f.attest(c, nas, genuine, nas[i].NodeAddress)
	}
	c.Check(k.GetObservedLink(f.ctx, linkID), DeepEquals, []common.TxID{genuine.Tx.ID})
	f.assertHeld(c, true)
}

// A vote whose amount and gas would overflow when added is rejected rather
// than panicking: the hold evaluates single, unconfirmed observations.
func (s *MigrateObservationHoldSuite) TestMigrateObservationMatchRejectsOverflowingAmounts(c *C) {
	f := newStaleMigrateFixture(c)
	maxUint := cosmos.NewUintFromBigInt(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)))
	tx := f.observation(GetRandomTxHash(), nil).Tx
	tx.Coins = common.Coins{common.NewCoin(common.XRPAsset, maxUint)}
	tx.Gas = common.Gas{common.NewCoin(common.XRPAsset, cosmos.NewUint(1))}
	item := f.item
	item.MaxGas = common.Gas{common.NewCoin(common.XRPAsset, cosmos.NewUint(100))}
	c.Check(migrateObservationMatchesTxOut(tx, item), Equals, false)
	tx.Memo = ""
	obs := common.NewObservedTx(tx, 100, f.retiring.PubKey, 100)
	c.Check(migrateVoteMatches(f.mgr.GetVersion(), obs, item, f.staleHeight), Equals, false)
}

// A gas-asset migration sweeps its unused gas into the destination, so the
// observed coin is the scheduled coin plus MaxGas less the gas actually paid.
func (s *MigrateObservationHoldSuite) TestMigrateObservationMatchesGasSweep(c *C) {
	f := newStaleMigrateFixture(c)
	item := f.item
	item.MaxGas = common.Gas{common.NewCoin(common.XRPAsset, cosmos.NewUint(300))}
	match := func(gas uint64) bool {
		obs := f.observation(GetRandomTxHash(), nil)
		swept := item.Coin.Amount.Add(cosmos.NewUint(300)).Sub(cosmos.NewUint(gas))
		obs.Tx.Coins = common.Coins{common.NewCoin(common.XRPAsset, swept)}
		obs.Tx.Gas = common.Gas{common.NewCoin(common.XRPAsset, cosmos.NewUint(gas))}
		return migrateObservationMatchesTxOut(obs.Tx, item)
	}
	c.Check(match(100), Equals, true)
	c.Check(match(300), Equals, true)
	// gas above MaxGas is not this migration, whatever the total
	c.Check(match(301), Equals, false)
}

// migrateFunds runs every block; a held migration is reported once per signing
// period, not on every block of the hold.
func (s *MigrateObservationHoldSuite) TestStaleMigrateHoldReportedOncePerSigningPeriod(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	f.vote(c, f.observation(id, spentRefs(id, 2)), 1, 2, 4)
	period := f.mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	securityEvents := func(height int64) int {
		ctx := f.ctx.WithBlockHeight(height).WithEventManager(cosmos.NewEventManager())
		c.Assert(f.networkMgr.migrateFunds(ctx, f.mgr), IsNil)
		n := 0
		for _, e := range ctx.EventManager().Events() {
			if e.Type == "security" {
				n++
			}
		}
		return n
	}
	start := f.ctx.BlockHeight()
	c.Check(securityEvents(start), Equals, 1)
	c.Check(securityEvents(start+1), Equals, 0)
	c.Check(securityEvents(start+period-1), Equals, 0)
	c.Check(securityEvents(start+period), Equals, 1)
	f.ctx = f.ctx.WithBlockHeight(start + 1)
	f.assertHeld(c, true)
}

// securityEventMsgs runs migrateFunds at height and returns the security
// event reasons it emitted.
func (f staleMigrateFixture) securityEventMsgs(c *C, height int64) []string {
	ctx := f.ctx.WithBlockHeight(height).WithEventManager(cosmos.NewEventManager())
	c.Assert(f.networkMgr.migrateFunds(ctx, f.mgr), IsNil)
	var msgs []string
	for _, e := range ctx.EventManager().Events() {
		if e.Type != "security" {
			continue
		}
		for _, attr := range e.Attributes {
			if attr.Key == "msg" {
				msgs = append(msgs, attr.Value)
			}
		}
	}
	return msgs
}

// A held migration whose hold runs out is replaced without on-chain evidence
// that its outbound mined or failed; that is reported once, as it happens.
func (s *MigrateObservationHoldSuite) TestStaleMigrateHoldExpiryReported(c *C) {
	f := newStaleMigrateFixture(c)
	id := GetRandomTxHash()
	f.vote(c, f.observation(id, spentRefs(id, 2)), 1, 2, 4)
	holdBlocks := f.mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) *
		constants.StaleMigratePendingSigningPeriodMultiplier * constants.StaleMigrateHoldMultiplier
	const held = "stale migrate outbound observed but not matched; holding"
	const expired = "stale migrate hold expired; replacing without on-chain evidence"

	// Last block of the hold: still held, and no expiry reported.
	for _, msg := range f.securityEventMsgs(c, f.staleHeight+holdBlocks) {
		c.Check(msg, Equals, held)
	}
	f.ctx = f.ctx.WithBlockHeight(f.staleHeight + holdBlocks)
	f.assertHeld(c, true)

	expiry := f.staleHeight + holdBlocks + 1
	c.Check(f.securityEventMsgs(c, expiry), DeepEquals, []string{expired})
	f.ctx = f.ctx.WithBlockHeight(expiry)
	txOut, err := f.mgr.Keeper().GetTxOut(f.ctx, f.staleHeight)
	c.Assert(err, IsNil)
	c.Check(txOut.TxArray[0].OutHash.Equals(common.BlankTxID), Equals, true)
	vault, err := f.mgr.Keeper().GetVault(f.ctx, f.retiring.PubKey)
	c.Assert(err, IsNil)
	c.Check(vault.PendingTxBlockHeights, DeepEquals, []int64{expiry})

	// The replaced item is not reported again.
	c.Check(f.securityEventMsgs(c, expiry+1), HasLen, 0)
}

// A stale migration nobody voted for (e.g. one that aged during a halt) was never
// held, so it is replaced as an ordinary retry without a hold-expiry report.
func (s *MigrateObservationHoldSuite) TestStaleMigrateNeverHeldExpiresWithoutReport(c *C) {
	f := newStaleMigrateFixture(c)
	holdBlocks := f.mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) *
		constants.StaleMigratePendingSigningPeriodMultiplier * constants.StaleMigrateHoldMultiplier
	expiry := f.staleHeight + holdBlocks + 1
	c.Check(f.securityEventMsgs(c, expiry), HasLen, 0)
	f.ctx = f.ctx.WithBlockHeight(expiry)
	txOut, err := f.mgr.Keeper().GetTxOut(f.ctx, f.staleHeight)
	c.Assert(err, IsNil)
	c.Check(txOut.TxArray[0].OutHash.Equals(common.BlankTxID), Equals, true)
	vault, err := f.mgr.Keeper().GetVault(f.ctx, f.retiring.PubKey)
	c.Assert(err, IsNil)
	c.Check(vault.PendingTxBlockHeights, DeepEquals, []int64{expiry})
}

// Half of an even-sized vault is not a majority.
func (s *MigrateObservationHoldSuite) TestMigrateVoteMajorityIsStrict(c *C) {
	f := newStaleMigrateFixture(c)
	vault := f.retiring
	vault.Membership = vault.Membership[:4]
	signers := func(n int) map[string]bool {
		out := map[string]bool{}
		for _, pk := range f.members[:n] {
			addr, err := pk.GetAddress(common.THORChain)
			c.Assert(err, IsNil)
			out[addr.String()] = true
		}
		return out
	}
	c.Check(migrateVoteHasVaultMajority(vault, signers(2)), Equals, false)
	c.Check(migrateVoteHasVaultMajority(vault, signers(3)), Equals, true)
	c.Check(migrateVoteHasVaultMajority(f.retiring, signers(2)), Equals, false)
	c.Check(migrateVoteHasVaultMajority(f.retiring, signers(3)), Equals, true)
}
