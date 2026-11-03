package thorchain

import (
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	. "gopkg.in/check.v1"
)

func xmrAccountabilitySetup(c *C, targetStatus NodeStatus) (tssHandlerTestHelper, *DummyMgr, TssHandler) {
	helper := newTssHandlerTestHelper(c)
	mgr := NewDummyMgrWithKeeper(helper.keeper)
	mgr.slasher = newSlasher(helper.keeper, mgr.EventMgr())
	helper.keeper.SetMimir(helper.ctx, constants.MinimumBondInRune.String(), 1)
	block := NewKeygenBlock(helper.ctx.BlockHeight())
	block.Keygens = []Keygen{{Type: XMRMonovaultKeygen, Members: helper.members.Strings()}}
	helper.keeper.SetKeygenBlock(helper.ctx, block)
	for i, member := range helper.members {
		status := NodeActive
		if i == 7 {
			status = targetStatus
		}
		setKeygenMemberNodeAccount(c, helper, member, status)
	}
	return helper, mgr, NewTssHandler(mgr)
}

func xmrAbsenceReport(c *C, helper tssHandlerTestHelper, signerIndex, target int) *MsgTssPool {
	signer, err := helper.members[signerIndex].GetThorAddress()
	c.Assert(err, IsNil)
	msg, err := NewMsgTssPoolV3(helper.members.Strings(), common.EmptyPubKey, nil, nil,
		XMRMonovaultKeygen, helper.ctx.BlockHeight(),
		[]Blame{{
			FailReason: "absent throughout frost keygen admission", Round: "frost_dkg_presence",
			BlameNodes: []Node{{Pubkey: helper.members[target].String()}},
		}},
		common.Chains{common.THORChain, common.XMRChain}.Strings(), signer, 0, common.EmptyPubKey,
		nil, nil, common.EmptyPubKey, 0)
	c.Assert(err, IsNil)
	return msg
}

func (s *HandlerTssSuite) TestXMRAccountabilityOnlyQuorumTargetIsPenalized(c *C) {
	for _, targetStatus := range []NodeStatus{NodeActive, NodeReady} {
		helper, mgr, handler := xmrAccountabilitySetup(c, targetStatus)
		ctx := helper.ctx
		// The Asgard failure-penalty halt must not affect XMR penalties.
		helper.keeper.SetMimir(ctx, constants.MimirKeyHaltKeygenFailureReporting, 1)
		target, err := helper.keeper.GetNodeAccountByPubKey(ctx, helper.members[7])
		c.Assert(err, IsNil)
		network := Network{BondRewardRune: cosmos.NewUint(100 * common.One), TotalBondUnits: cosmos.NewUint(10000)}
		c.Assert(helper.keeper.SetNetwork(ctx, network), IsNil)
		// Keep unrelated slash points, including on the silent selective victim.
		for _, member := range helper.members {
			addr, addrErr := member.GetThorAddress()
			c.Assert(addrErr, IsNil)
			c.Assert(helper.keeper.IncNodeAccountSlashPoints(ctx, addr, 123), IsNil)
		}
		// Two colluders (<1/3 of 8) cannot frame honest member 6.
		for i := 0; i < 2; i++ {
			_, err = handler.Run(ctx, xmrAbsenceReport(c, helper, i, 6))
			c.Assert(err, IsNil)
		}
		// Five matching votes remain below six-of-eight consensus.
		for i := 0; i < 5; i++ {
			_, err = handler.Run(ctx, xmrAbsenceReport(c, helper, i, 7))
			c.Assert(err, IsNil)
		}
		for _, member := range helper.members {
			addr, _ := member.GetThorAddress()
			points, getErr := helper.keeper.GetNodeAccountSlashPoints(ctx, addr)
			c.Assert(getErr, IsNil)
			c.Assert(points, Equals, int64(123))
		}
		_, err = handler.Run(ctx, xmrAbsenceReport(c, helper, 5, 7))
		c.Assert(err, IsNil)
		// Only the quorum's target receives the existing failure penalty.
		for i, member := range helper.members {
			addr, _ := member.GetThorAddress()
			points, getErr := helper.keeper.GetNodeAccountSlashPoints(ctx, addr)
			c.Assert(getErr, IsNil)
			expected := int64(123)
			if i == 7 && targetStatus == NodeActive {
				expected += mgr.GetConstants().GetInt64Value(constants.FailKeygenSlashPoints)
			}
			c.Assert(points, Equals, expected)
		}
		after, err := helper.keeper.GetNodeAccount(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		jail, err := helper.keeper.GetNodeAccountJail(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		if targetStatus == NodeReady {
			c.Assert(after.Status, Equals, NodeStandby)
			slashBond := network.CalcNodeRewards(cosmos.NewUint(uint64(mgr.GetConstants().GetInt64Value(constants.FailKeygenSlashPoints))))
			c.Assert(slashBond.IsZero(), Equals, false)
			c.Assert(after.Bond.Equal(target.Bond.Sub(slashBond)), Equals, true)
			c.Assert(jail.ReleaseHeight, Equals, ctx.BlockHeight()+mgr.GetConstants().GetInt64Value(constants.JailTimeKeygen))
		} else {
			c.Assert(after.Bond.Equal(target.Bond), Equals, true)
			c.Assert(jail.ReleaseHeight, Equals, int64(0))
		}
		// The non-victim seventh voter reports late. No refund of unrelated points.
		_, err = handler.Run(ctx.WithBlockHeight(ctx.BlockHeight()+1), xmrAbsenceReport(c, helper, 6, 7))
		c.Assert(err, IsNil)
		addr, _ := helper.members[6].GetThorAddress()
		points, err := helper.keeper.GetNodeAccountSlashPoints(ctx, addr)
		c.Assert(err, IsNil)
		c.Assert(points, Equals, int64(123))
		before, err := helper.keeper.GetNodeAccountSlashPoints(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		_, err = handler.Run(ctx, xmrAbsenceReport(c, helper, 0, 7))
		c.Assert(err, IsNil)
		points, err = helper.keeper.GetNodeAccountSlashPoints(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(points, Equals, before)
		duplicate, err := helper.keeper.GetNodeAccount(ctx, target.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(duplicate.Bond.Equal(after.Bond), Equals, true)
	}
}

func (s *HandlerTssSuite) TestXMRAccountabilityRejectsAlternatePenaltyIDs(c *C) {
	helper, _, handler := xmrAccountabilitySetup(c, NodeActive)
	for _, variant := range []string{"empty", "multiple", "pool", "eddsa", "frost", "height"} {
		msg := xmrAbsenceReport(c, helper, 0, 7)
		switch variant {
		case "empty":
			msg.Blame[0].BlameNodes = nil
		case "multiple":
			msg.Blame[0].BlameNodes = append(msg.Blame[0].BlameNodes, Node{Pubkey: helper.members[6].String()})
		case "pool":
			msg.PoolPubKey = GetRandomPubKey()
		case "eddsa":
			msg.PoolPubKeyEddsa = GetRandomPubKey()
		case "frost":
			msg.PoolPubKeyFrost = GetRandomEd25519PubKey()
		case "height":
			msg.ObservedMoneroHeight = 42
		}
		// Recompute the ID so rejection tests the policy, not an invalid hash.
		rebuilt, err := NewMsgTssPoolV3(msg.PubKeys, msg.PoolPubKey, nil, nil, msg.KeygenType,
			msg.Height, msg.Blame, msg.Chains, msg.Signer, 0, msg.PoolPubKeyEddsa, nil, nil,
			msg.PoolPubKeyFrost, msg.ObservedMoneroHeight)
		c.Assert(err, IsNil)
		c.Assert(handler.validate(helper.ctx, rebuilt), NotNil, Commentf("variant %s", variant))
	}
}

func (s *HandlerTssSuite) TestXMRAccountabilityLateSuccessPreservesFailurePenalty(c *C) {
	helper, mgr, handler := xmrAccountabilitySetup(c, NodeActive)
	ctx := helper.ctx
	for i := 0; i < 6; i++ {
		_, err := handler.Run(ctx, xmrAbsenceReport(c, helper, i, 7))
		c.Assert(err, IsNil)
	}
	target, _ := helper.members[7].GetThorAddress()
	failPoints := mgr.GetConstants().GetInt64Value(constants.FailKeygenSlashPoints)
	before, err := helper.keeper.GetNodeAccountSlashPoints(ctx, target)
	c.Assert(err, IsNil)
	c.Assert(before, Equals, failPoints)
	frost := GetRandomEd25519PubKey()
	for i := 0; i < 8; i++ {
		signer, _ := helper.members[i].GetThorAddress()
		success, msgErr := NewMsgTssPoolV3(helper.members.Strings(), frost, nil, nil,
			XMRMonovaultKeygen, helper.ctx.BlockHeight(), nil, common.Chains{common.THORChain, common.XMRChain}.Strings(),
			signer, 1, frost, nil, nil, frost, 100)
		c.Assert(msgErr, IsNil)
		_, err = handler.Run(ctx.WithBlockHeight(ctx.BlockHeight()+1), success)
		c.Assert(err, IsNil)
	}
	// Works both before and with the separate success-absence policy applied.
	after, err := helper.keeper.GetNodeAccountSlashPoints(ctx, target)
	c.Assert(err, IsNil)
	c.Assert(after, Equals, failPoints)
	c.Assert(helper.keeper.VaultExists(ctx, frost), Equals, true)
}
