package thorchain

import (
	"errors"

	"github.com/btcsuite/btcd/btcec"
	"github.com/cometbft/cometbft/crypto/secp256k1"
	se "github.com/cosmos/cosmos-sdk/types/errors"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

type BanLifecycleSuite struct{}

var _ = Suite(&BanLifecycleSuite{})

func banLifecycleNodes(c *C, ctx cosmos.Context, k keeper.Keeper, statuses ...NodeStatus) NodeAccounts {
	nodes := make(NodeAccounts, 0, len(statuses))
	for _, status := range statuses {
		na := GetRandomValidatorNode(status)
		na.Bond = cosmos.NewUint(100 * common.One)
		c.Assert(k.SetNodeAccount(ctx, na), IsNil)
		nodes = append(nodes, na)
	}
	return nodes
}

func (s *BanLifecycleSuite) TestVotingAndEconomics(c *C) {
	for _, status := range []NodeStatus{NodeActive, NodeStandby, NodeReady} {
		for _, slash := range []int64{0, 7 * common.One, 200 * common.One} {
			ctx, mgr := setupManagerForTest(c)
			k := mgr.Keeper()
			k.SetMimir(ctx, constants.BondSlashBan.String(), slash)
			voters := banLifecycleNodes(c, ctx, k, NodeActive, NodeActive, NodeActive, NodeActive)
			target := banLifecycleNodes(c, ctx, k, status)[0]
			FundModule(c, ctx, k, BondName, target.Bond.Uint64())
			handler := NewBanHandler(mgr)
			reserveBefore := k.GetRuneBalanceOfModule(ctx, ReserveName)
			bondBefore := k.GetRuneBalanceOfModule(ctx, BondName)
			activeCount := len(voters)
			if status == NodeActive {
				activeCount++
			}
			required := (2*activeCount + 2) / 3
			slashAmount := cosmos.NewUint(uint64(slash))
			if slashAmount.GT(target.Bond) {
				slashAmount = target.Bond
			}

			for i, voter := range voters {
				// A duplicate before quorum cannot add voting weight; after quorum
				// neither duplicate nor additional voters may charge the bond again.
				for repeat := 0; repeat < 2; repeat++ {
					result, err := handler.Run(ctx, NewMsgBan(target.NodeAddress, voter.NodeAddress))
					c.Assert(err, IsNil, Commentf("status=%s slash=%d vote=%d", status, slash, i))
					c.Assert(result, NotNil)
					current, err := k.GetNodeAccount(ctx, target.NodeAddress)
					c.Assert(err, IsNil)
					banned := i+1 >= required
					c.Assert(current.ForcedToLeave, Equals, banned)
					c.Assert(current.Status, Equals, status)
					expectedSlash := cosmos.ZeroUint()
					if banned {
						expectedSlash = slashAmount
						c.Assert(current.LeaveScore, Equals, uint64(1))
					}
					c.Assert(current.Bond.Equal(target.Bond.Sub(expectedSlash)), Equals, true)
					c.Assert(k.GetRuneBalanceOfModule(ctx, ReserveName).Equal(reserveBefore.Add(expectedSlash)), Equals, true)
					c.Assert(k.GetRuneBalanceOfModule(ctx, BondName).Equal(bondBefore.Sub(expectedSlash)), Equals, true)
					ban, err := k.GetBanVoter(ctx, target.NodeAddress)
					c.Assert(err, IsNil)
					c.Assert(ban.Signers, HasLen, min(i+1, required))
					if banned {
						c.Assert(ban.BlockHeight, Equals, ctx.BlockHeight())
					} else {
						c.Assert(ban.BlockHeight, Equals, int64(0))
					}
				}
				currentVoter, err := k.GetNodeAccount(ctx, voter.NodeAddress)
				c.Assert(err, IsNil)
				c.Assert(currentVoter.Bond.Equal(voter.Bond), Equals, true)
			}

			// The early ForcedToLeave check intentionally precedes target-status
			// rejection, so repeating a ban after disablement remains a no-op.
			target, err := k.GetNodeAccount(ctx, target.NodeAddress)
			c.Assert(err, IsNil)
			target.UpdateStatus(NodeDisabled, ctx.BlockHeight()+1)
			c.Assert(k.SetNodeAccount(ctx, target), IsNil)
			_, err = handler.Run(ctx, NewMsgBan(target.NodeAddress, voters[0].NodeAddress))
			c.Assert(err, IsNil)
			current, err := k.GetNodeAccount(ctx, target.NodeAddress)
			c.Assert(err, IsNil)
			c.Assert(current.Bond.Equal(target.Bond), Equals, true)
			c.Assert(current.ForcedToLeave, Equals, true)
		}
	}
}

func (s *BanLifecycleSuite) TestRejectedTargetsAndSigners(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	active := banLifecycleNodes(c, ctx, k, NodeActive)[0]
	handler := NewBanHandler(mgr)
	for _, status := range []NodeStatus{NodeUnknown, NodeWhiteListed, NodeDisabled} {
		target := banLifecycleNodes(c, ctx, k, status)[0]
		_, err := handler.Run(ctx, NewMsgBan(target.NodeAddress, active.NodeAddress))
		c.Assert(err, NotNil, Commentf("target status=%s", status))
		ban, err := k.GetBanVoter(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(ban.Signers, HasLen, 0)
	}
	target := banLifecycleNodes(c, ctx, k, NodeReady)[0]
	for _, status := range []NodeStatus{NodeUnknown, NodeWhiteListed, NodeDisabled, NodeStandby, NodeReady} {
		signer := banLifecycleNodes(c, ctx, k, status)[0]
		_, err := handler.Run(ctx, NewMsgBan(target.NodeAddress, signer.NodeAddress))
		c.Assert(errors.Is(err, se.ErrUnauthorized), Equals, true, Commentf("signer status=%s", status))
	}
	ban, err := k.GetBanVoter(ctx, target.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(ban.Signers, HasLen, 0)
}

func (s *BanLifecycleSuite) TestVaultMembershipCannotPromoteForcedNodes(c *C) {
	for _, chains := range []common.Chains{{common.THORChain, common.BTCChain}, {common.XMRChain}} {
		ctx, mgr := setupManagerForTest(c)
		k := mgr.Keeper()
		nodes := banLifecycleNodes(c, ctx, k, NodeReady, NodeStandby, NodeDisabled, NodeActive, NodeReady, NodeStandby)
		for i := range nodes[:4] {
			nodes[i].ForcedToLeave = true
			nodes[i].LeaveScore = 1
			c.Assert(k.SetNodeAccount(ctx, nodes[i]), IsNil)
		}
		vault := NewVault(ctx.BlockHeight(), InitVault, AsgardVault, GetRandomPubKey(), chains.Strings(), nil)
		for _, na := range nodes {
			vault.Membership = append(vault.Membership, na.PubKeySet.Secp256k1.String())
		}
		network := newNetworkMgr(k, mgr.TxOutStore(), mgr.EventMgr())
		c.Assert(network.RotateVault(ctx, vault), IsNil)
		vm := newValidatorMgr(k, network, mgr.TxOutStore(), mgr.EventMgr())
		added, removed, err := vm.getChangedNodes(ctx, NodeAccounts{nodes[3]})
		c.Assert(err, IsNil)
		c.Assert(added, HasLen, 2)
		c.Assert(added.Contains(nodes[4]), Equals, true)
		c.Assert(added.Contains(nodes[5]), Equals, true)
		c.Assert(removed, HasLen, 1)
		c.Assert(removed[0].NodeAddress.Equals(nodes[3].NodeAddress), Equals, true)
		for _, original := range nodes[:4] {
			na, readErr := k.GetNodeAccount(ctx, original.NodeAddress)
			c.Assert(readErr, IsNil)
			c.Assert(na.ForcedToLeave, Equals, true)
			c.Assert(na.LeaveScore, Equals, uint64(1))
			c.Assert(na.Status, Equals, original.Status)
		}
		storedVault, err := k.GetVault(ctx, vault.PubKey)
		c.Assert(err, IsNil)
		c.Assert(storedVault.Membership, DeepEquals, vault.Membership)
	}
}

func (s *BanLifecycleSuite) TestGenesisDoesNotNominateForcedReadyNodes(c *C) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(genesisBlockHeight)
	k := mgr.Keeper()
	nodes := banLifecycleNodes(c, ctx, k, NodeReady, NodeReady, NodeActive)
	nodes[0].ForcedToLeave = true
	nodes[0].LeaveScore = 1
	nodes[0].StatusSince = 0 // first Ready candidate if the ban is ignored
	c.Assert(k.SetNodeAccount(ctx, nodes[0]), IsNil)
	// Existing Active accounts retain their current genesis behavior.
	nodes[2].ForcedToLeave = true
	nodes[2].LeaveScore = 1
	c.Assert(k.SetNodeAccount(ctx, nodes[2]), IsNil)
	k.SetMimir(ctx, constants.DesiredValidatorSet.String(), 2)
	vault := NewVault(1, ActiveVault, AsgardVault, GetRandomPubKey(),
		common.Chains{common.THORChain, common.BTCChain}.Strings(), nil)
	for _, na := range nodes {
		vault.Membership = append(vault.Membership, na.PubKeySet.Secp256k1.String())
	}
	c.Assert(k.SetVault(ctx, vault), IsNil)
	// This configuration is exported/imported with genesis. The first
	// EndBlock starts Ragnarok before applying the normal active-ban removals.
	k.SetMimir(ctx, constants.ArtificialRagnarokBlockHeight.String(), genesisBlockHeight)
	exported := ExportGenesis(ctx, k)
	ctx, mgr = setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(genesisBlockHeight)
	k = mgr.Keeper()
	c.Assert(InitGenesis(ctx, k, exported), HasLen, 1)
	vm := newValidatorMgr(k, mgr.NetworkMgr(), mgr.TxOutStore(), mgr.EventMgr())
	c.Assert(vm.BeginBlock(ctx, mgr, nil), IsNil)
	c.Assert(vm.EndBlock(ctx, mgr), HasLen, 0)
	c.Assert(k.RagnarokInProgress(ctx), Equals, true)
	banned, err := k.GetNodeAccount(ctx, nodes[0].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(banned.Status, Equals, NodeReady)
	c.Assert(banned.ForcedToLeave, Equals, true)
	c.Assert(banned.LeaveScore, Equals, uint64(1))
	healthy, err := k.GetNodeAccount(ctx, nodes[1].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(healthy.Status, Equals, NodeActive)
	active, err := k.GetNodeAccount(ctx, nodes[2].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(active.Status, Equals, NodeActive)
	c.Assert(active.ForcedToLeave, Equals, true)
}

func (s *BanLifecycleSuite) TestLateKeygenSuccessAfterBanAndReadyReset(c *C) {
	// Cover direct Ready promotion and both existing ways of resetting Ready
	// to Standby before delayed success from the same ceremony reaches quorum.
	for _, reset := range []string{"none", "failed keygen", "active ban"} {
		ctx, mgr := setupManagerForTest(c)
		ctx = ctx.WithBlockHeight(100)
		k := mgr.Keeper()
		k.SetMimir(ctx, constants.MinimumBondInRune.String(), common.One)
		k.SetMimir(ctx, constants.BondSlashBan.String(), 7*common.One)
		k.SetMimir(ctx, constants.ChurnRetryInterval.String(), 100)
		nodes := banLifecycleNodes(c, ctx, k, NodeActive, NodeActive, NodeActive, NodeActive, NodeActive, NodeReady, NodeReady)
		target, healthy := nodes[5], nodes[6]
		FundModule(c, ctx, k, BondName, 200*common.One)
		oldVault := NewVault(1, ActiveVault, AsgardVault, GetRandomPubKey(),
			common.Chains{common.THORChain, common.BTCChain}.Strings(), nil)
		for _, na := range nodes[:5] {
			oldVault.Membership = append(oldVault.Membership, na.PubKeySet.Secp256k1.String())
		}
		c.Assert(k.SetVault(ctx, oldVault), IsNil)
		members := make(common.PubKeys, 0, len(nodes))
		for _, na := range nodes {
			members = append(members, na.PubKeySet.Secp256k1)
		}
		keygen, err := NewKeygen(ctx.BlockHeight(), members.Strings(), AsgardKeygen)
		c.Assert(err, IsNil)
		block := NewKeygenBlock(ctx.BlockHeight())
		block.Keygens = []Keygen{keygen}
		k.SetKeygenBlock(ctx, block)

		// Supply a real check signature so every report uses the normal Run path.
		privateKey, err := btcec.NewPrivateKey(btcec.S256())
		c.Assert(err, IsNil)
		poolPubKey, err := common.NewPubKeyFromCrypto(secp256k1.PubKey(privateKey.PubKey().SerializeCompressed()))
		c.Assert(err, IsNil)
		signature, err := privateKey.Sign([]byte(poolPubKey.String()))
		c.Assert(err, IsNil)
		checkSignature := make([]byte, 64)
		signature.R.FillBytes(checkSignature[:32])
		signature.S.FillBytes(checkSignature[32:])
		poolEddsa := GetRandomPubKey()
		report := func(signer cosmos.AccAddress, height int64, blame []Blame) *MsgTssPool {
			msg, msgErr := NewMsgTssPoolV2(members.Strings(), poolPubKey, checkSignature, nil,
				AsgardKeygen, height, blame, common.Chains{common.THORChain, common.BTCChain}.Strings(),
				signer, 1, poolEddsa, nil, nil, common.EmptyPubKey)
			c.Assert(msgErr, IsNil)
			return msg
		}
		tss := NewTssHandler(mgr)
		// Four of seven reports are below quorum.
		for _, na := range nodes[:4] {
			_, err = tss.Run(ctx, report(na.NodeAddress, 100, nil))
			c.Assert(err, IsNil)
		}
		c.Assert(k.VaultExists(ctx, poolPubKey), Equals, false)
		ctx = ctx.WithBlockHeight(101)
		for _, na := range nodes[:4] {
			_, err = NewBanHandler(mgr).Run(ctx, NewMsgBan(target.NodeAddress, na.NodeAddress))
			c.Assert(err, IsNil)
		}
		banned, err := k.GetNodeAccount(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(banned.ForcedToLeave, Equals, true)
		c.Assert(banned.Bond.Uint64(), Equals, uint64(93*common.One))

		switch reset {
		case "failed keygen":
			// Success and failure have separate voters. Exercise the generic
			// failed-report reset for this same stored keygen, with no attributed
			// blame or additional economic penalty. Current Bifrost does not
			// submit these reports; this covers the on-chain handler contract.
			blame := []Blame{{FailReason: "keygen failed"}}
			for _, na := range nodes[:5] {
				_, err = tss.Run(ctx, report(na.NodeAddress, 100, blame))
				c.Assert(err, IsNil)
			}
		case "active ban":
			// A normal Active ban churns out one of five validators and resets
			// both Ready nodes, without creating an overlapping keygen block.
			for _, na := range nodes[1:5] {
				_, err = NewBanHandler(mgr).Run(ctx, NewMsgBan(nodes[0].NodeAddress, na.NodeAddress))
				c.Assert(err, IsNil)
			}
			vm := newValidatorMgr(k, mgr.NetworkMgr(), mgr.TxOutStore(), mgr.EventMgr())
			vm.EndBlock(ctx, mgr)
			removed, readErr := k.GetNodeAccount(ctx, nodes[0].NodeAddress)
			c.Assert(readErr, IsNil)
			c.Assert(removed.Status, Equals, NodeDisabled)
			c.Assert(removed.ForcedToLeave, Equals, true)
		}
		if reset != "none" {
			banned, err = k.GetNodeAccount(ctx, target.NodeAddress)
			c.Assert(err, IsNil)
			c.Assert(banned.Status, Equals, NodeStandby)
			c.Assert(banned.ForcedToLeave, Equals, true)
			c.Assert(banned.LeaveScore, Equals, uint64(1))
			control, controlErr := k.GetNodeAccount(ctx, healthy.NodeAddress)
			c.Assert(controlErr, IsNil)
			c.Assert(control.Status, Equals, NodeStandby)
			c.Assert(control.ForcedToLeave, Equals, false)
		}

		// Recreate the handler and managers from persisted keeper state.
		ctx = ctx.WithBlockHeight(102)
		network := newNetworkMgr(k, mgr.TxOutStore(), mgr.EventMgr())
		mgr.networkMgr = network
		_, err = NewTssHandler(mgr).Run(ctx, report(nodes[4].NodeAddress, 100, nil))
		c.Assert(err, IsNil)
		vault, err := k.GetVault(ctx, poolPubKey)
		c.Assert(err, IsNil)
		c.Assert(vault.Status, Equals, ActiveVault)
		c.Assert(vault.MembershipEquals(members), Equals, true)
		vm := newValidatorMgr(k, network, mgr.TxOutStore(), mgr.EventMgr())
		updates := vm.EndBlock(ctx, mgr)
		c.Assert(updates, HasLen, 1)
		healthyPK, err := cosmos.GetPubKeyFromBech32(cosmos.Bech32PubKeyTypeConsPub, healthy.ValidatorConsPubKey)
		c.Assert(err, IsNil)
		c.Assert(updates[0].PubKey.GetEd25519(), DeepEquals, healthyPK.Bytes())
		c.Assert(updates[0].Power, Equals, int64(100))
		banned, err = k.GetNodeAccount(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(banned.Status, Equals, NodeStandby)
		c.Assert(banned.ForcedToLeave, Equals, true)
		c.Assert(banned.LeaveScore, Equals, uint64(1))
		c.Assert(banned.ActiveBlockHeight, Equals, int64(0))
		c.Assert(banned.Bond.Uint64(), Equals, uint64(93*common.One))
		control, err := k.GetNodeAccount(ctx, healthy.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(control.Status, Equals, NodeActive)
		// Replaying EndBlock cannot promote the banned member from the active vault.
		c.Assert(vm.EndBlock(ctx.WithBlockHeight(103), mgr), HasLen, 0)
		c.Assert(vm.markReadyActors(ctx), IsNil)
		banned, err = k.GetNodeAccount(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(banned.Status, Equals, NodeDisabled)
		c.Assert(banned.ForcedToLeave, Equals, true)
	}
}
