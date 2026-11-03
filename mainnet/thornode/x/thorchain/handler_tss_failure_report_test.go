package thorchain

import (
	"math"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

type keygenFailureHaltErrorKeeper struct {
	keeper.Keeper
}

func (k keygenFailureHaltErrorKeeper) GetMimir(ctx cosmos.Context, key string) (int64, error) {
	if key == constants.MimirKeyHaltKeygenFailureReporting {
		return 0, errKaboom
	}
	return k.Keeper.GetMimir(ctx, key)
}

// Failure consensus and Ready-to-Standby handling survive the penalty halt,
// including reports already in flight when operators change the Mimir.
func (s *HandlerTssSuite) TestAsgardFailureReportContract(c *C) {
	for _, test := range []struct {
		name          string
		kind          types.KeygenType
		identifyNodes bool
		initialHalt   int64
		consensusHalt int64
		lookupError   bool
		penalties     bool
		blameActive   bool
	}{
		{"unset", AsgardKeygen, true, -1, -1, false, true, true},
		{"zero", AsgardKeygen, true, 0, 0, false, true, true},
		{"halted", AsgardKeygen, true, 1, 1, false, false, true},
		{"future positive value halts immediately", AsgardKeygen, true, math.MaxInt64, math.MaxInt64, false, false, true},
		{"halt before consensus", AsgardKeygen, true, 0, 1, false, false, true},
		{"resume before consensus", AsgardKeygen, true, 1, 0, false, true, true},
		{"halt lookup recovers", AsgardKeygen, true, 0, 1, true, false, true},
		{"unattributed failure", AsgardKeygen, false, -1, -1, false, false, true},
		{"halted unattributed failure", AsgardKeygen, false, 1, 1, false, false, true},
		{"XMR failure blames one member", XMRMonovaultKeygen, true, 1, 1, false, true, false},
	} {
		c.Log(test.name)
		helper := newTssHandlerTestHelper(c)
		mgr := NewDummyMgrWithKeeper(helper.keeper)
		mgr.slasher = newSlasher(helper.keeper, mgr.EventMgr())
		handler := NewTssHandler(mgr)
		helper.keeper.SetMimir(helper.ctx, constants.MinimumBondInRune.String(), 1)
		if test.initialHalt >= 0 {
			helper.keeper.SetMimir(helper.ctx, constants.MimirKeyHaltKeygenFailureReporting, test.initialHalt)
		}
		keygenBlock := NewKeygenBlock(helper.ctx.BlockHeight())
		keygenBlock.Keygens = []Keygen{{Type: test.kind, Members: helper.members.Strings()}}
		helper.keeper.SetKeygenBlock(helper.ctx, keygenBlock)
		for i, member := range helper.members {
			status := NodeActive
			if i == 7 {
				status = NodeReady
			}
			setKeygenMemberNodeAccount(c, helper, member, status)
		}
		outsider := GetRandomValidatorNode(NodeReady)
		c.Assert(helper.keeper.SetNodeAccount(helper.ctx, outsider), IsNil)
		active, err := helper.keeper.GetNodeAccountByPubKey(helper.ctx, helper.members[1])
		c.Assert(err, IsNil)
		ready, err := helper.keeper.GetNodeAccountByPubKey(helper.ctx, helper.members[7])
		c.Assert(err, IsNil)
		network := Network{BondRewardRune: cosmos.NewUint(100 * common.One), TotalBondUnits: cosmos.NewUint(10000)}
		c.Assert(helper.keeper.SetNetwork(helper.ctx, network), IsNil)
		bondBalance := helper.keeper.GetRuneBalanceOfModule(helper.ctx, BondName)
		reserveBalance := helper.keeper.GetRuneBalanceOfModule(helper.ctx, ReserveName)
		blame := []Blame{{FailReason: "keygen failed"}}
		if test.identifyNodes {
			// go-tss join failure may name both an offline member and a responsive leader.
			// An XMR failure blames exactly one member.
			if test.blameActive {
				blame[0].BlameNodes = append(blame[0].BlameNodes, Node{Pubkey: helper.members[1].String()})
			}
			blame[0].BlameNodes = append(blame[0].BlameNodes, Node{Pubkey: helper.members[7].String()})
		}
		newReport := func(index int, reportBlame []Blame) *MsgTssPool {
			signer, addrErr := helper.members[index].GetThorAddress()
			c.Assert(addrErr, IsNil)
			msg, msgErr := NewMsgTssPoolV3(helper.members.Strings(), common.EmptyPubKey, nil, nil, test.kind, helper.ctx.BlockHeight(), reportBlame, common.Chains{common.THORChain}.Strings(), signer, 1234, common.EmptyPubKey, nil, nil, common.EmptyPubKey, 0)
			c.Assert(msgErr, IsNil)
			c.Assert(msg.ValidateBasic(), IsNil)
			c.Assert(msg.IsSuccess(), Equals, false)
			return msg
		}
		report := newReport(0, blame)
		if test.kind == XMRMonovaultKeygen {
			// An XMR failure blaming more than one member is rejected outright.
			twoBlamed := []Blame{{FailReason: "keygen failed", BlameNodes: []Node{{Pubkey: helper.members[1].String()}, {Pubkey: helper.members[7].String()}}}}
			_, runErr := handler.Run(helper.ctx, newReport(0, twoBlamed))
			c.Assert(runErr, ErrorMatches, ".*xmr failure requires one blamed member.*")
		}
		for i := 0; i < 5; i++ {
			_, runErr := handler.Run(helper.ctx, newReport(i, blame))
			c.Assert(runErr, IsNil)
		}
		voter, err := helper.keeper.GetTssVoter(helper.ctx, report.ID)
		c.Assert(err, IsNil)
		c.Assert(voter.HasConsensus(), Equals, false)
		unchanged, err := helper.keeper.GetNodeAccount(helper.ctx, outsider.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(unchanged.Status, Equals, NodeReady)
		points, err := helper.keeper.GetNodeAccountSlashPoints(helper.ctx, active.NodeAddress)
		c.Assert(err, IsNil)
		// XMR failure reports are not observation-accounted; only quorum blame is punished.
		observePoints := mgr.GetConstants().GetInt64Value(constants.ObserveSlashPoints)
		if test.kind == XMRMonovaultKeygen {
			observePoints = 0
		}
		c.Assert(points, Equals, observePoints)

		// A sixth report with different blamed nodes is a different voter and cannot
		// complete this failure, even though all six reporters observed a failure.
		otherBlame := []Blame{{FailReason: "different local outcome", BlameNodes: []Node{{Pubkey: helper.members[6].String()}}}}
		fragment := newReport(5, otherBlame)
		c.Assert(fragment.ID == report.ID, Equals, false)
		_, err = handler.Run(helper.ctx, fragment)
		c.Assert(err, IsNil)
		voter, err = helper.keeper.GetTssVoter(helper.ctx, report.ID)
		c.Assert(err, IsNil)
		c.Assert(voter.HasConsensus(), Equals, false)
		unchanged, err = helper.keeper.GetNodeAccount(helper.ctx, outsider.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(unchanged.Status, Equals, NodeReady)

		if test.consensusHalt >= 0 {
			helper.keeper.SetMimir(helper.ctx, constants.MimirKeyHaltKeygenFailureReporting, test.consensusHalt)
		}
		if test.lookupError {
			mgr.K = keygenFailureHaltErrorKeeper{Keeper: helper.keeper}
			beforeEvents := len(helper.ctx.EventManager().Events())
			_, err = handler.Run(helper.ctx, newReport(5, blame))
			c.Assert(err, ErrorMatches, "fail to get keygen failure reporting halt: kaboom")
			voter, err = helper.keeper.GetTssVoter(helper.ctx, report.ID)
			c.Assert(err, IsNil)
			c.Assert(voter.GetSigners(), HasLen, 5)
			c.Assert(voter.BlockHeight, Equals, int64(0))
			unchanged, err = helper.keeper.GetNodeAccount(helper.ctx, outsider.NodeAddress)
			c.Assert(err, IsNil)
			c.Assert(unchanged.Status, Equals, NodeReady)
			c.Assert(len(helper.ctx.EventManager().Events()), Equals, beforeEvents)
			mgr.K = helper.keeper
		}
		_, err = handler.Run(helper.ctx, newReport(5, blame))
		c.Assert(err, IsNil)
		voter, err = helper.keeper.GetTssVoter(helper.ctx, report.ID)
		c.Assert(err, IsNil)
		c.Assert(voter.HasConsensus(), Equals, true)
		c.Assert(voter.BlockHeight, Equals, helper.ctx.BlockHeight())
		after, err := helper.keeper.GetNodeAccount(helper.ctx, ready.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(after.Status, Equals, NodeStandby)
		outsiderAfter, err := helper.keeper.GetNodeAccount(helper.ctx, outsider.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(outsiderAfter.Status, Equals, NodeStandby)
		points, err = helper.keeper.GetNodeAccountSlashPoints(helper.ctx, active.NodeAddress)
		c.Assert(err, IsNil)
		jail, err := helper.keeper.GetNodeAccountJail(helper.ctx, ready.NodeAddress)
		c.Assert(err, IsNil)
		activeAfter, err := helper.keeper.GetNodeAccount(helper.ctx, active.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(activeAfter.Status, Equals, NodeActive)
		c.Assert(activeAfter.Bond.Equal(active.Bond), Equals, true)
		slashBond := cosmos.ZeroUint()
		if test.penalties {
			slashPoints := mgr.GetConstants().GetInt64Value(constants.FailKeygenSlashPoints)
			if test.blameActive {
				c.Assert(points, Equals, slashPoints)
			} else {
				c.Assert(points, Equals, int64(0))
			}
			slashBond = network.CalcNodeRewards(cosmos.NewUint(uint64(slashPoints)))
			c.Assert(slashBond.IsZero(), Equals, false)
			c.Assert(after.Bond.Equal(ready.Bond.Sub(slashBond)), Equals, true)
			c.Assert(jail.ReleaseHeight, Equals, helper.ctx.BlockHeight()+mgr.GetConstants().GetInt64Value(constants.JailTimeKeygen))
			c.Assert(jail.Reason, Equals, "failed to perform keygen")
		} else {
			c.Assert(points, Equals, int64(0))
			c.Assert(after.Bond.Equal(ready.Bond), Equals, true)
			c.Assert(jail.ReleaseHeight, Equals, int64(0))
		}

		c.Assert(helper.keeper.GetRuneBalanceOfModule(helper.ctx, BondName).Equal(bondBalance.Sub(slashBond)), Equals, true)
		c.Assert(helper.keeper.GetRuneBalanceOfModule(helper.ctx, ReserveName).Equal(reserveBalance.Add(slashBond)), Equals, true)

		failureEvents := 0
		for _, event := range helper.ctx.EventManager().Events() {
			if event.Type == types.TSSKeygenFailure {
				failureEvents++
			}
		}
		c.Assert(failureEvents, Equals, len(blame))

		// Resuming after consensus must not retroactively apply skipped penalties.
		helper.keeper.SetMimir(helper.ctx, constants.MimirKeyHaltKeygenFailureReporting, 0)

		// A transport retry keeps the same ID: duplicate handling may charge the
		// reporter observation points, but must not repeat blame penalties or resets.
		outsiderAfter.UpdateStatus(NodeReady, helper.ctx.BlockHeight())
		c.Assert(helper.keeper.SetNodeAccount(helper.ctx, outsiderAfter), IsNil)
		_, err = handler.Run(helper.ctx, report)
		c.Assert(err, IsNil)
		// A new late reporter also cannot re-run the consensus penalty branch.
		_, err = handler.Run(helper.ctx, newReport(6, blame))
		c.Assert(err, IsNil)
		duplicateReady, err := helper.keeper.GetNodeAccount(helper.ctx, ready.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(duplicateReady.Bond.Equal(after.Bond), Equals, true)
		duplicatePoints, err := helper.keeper.GetNodeAccountSlashPoints(helper.ctx, active.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(duplicatePoints, Equals, points)
		duplicateJail, err := helper.keeper.GetNodeAccountJail(helper.ctx, ready.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(duplicateJail, DeepEquals, jail)
		outsiderAfter, err = helper.keeper.GetNodeAccount(helper.ctx, outsider.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(outsiderAfter.Status, Equals, NodeReady)
	}
}

// Bifrost must leave one block between observing height and transaction inclusion.
// THORNode accepts results through age ChurnRetryInterval-1 and rejects them at
// the retry tick itself.
func (s *HandlerTssSuite) TestAsgardFailureReportInclusionDeadline(c *C) {
	for _, test := range []struct {
		validity       int64
		observedOffset int64
		accepted       bool
	}{
		{200, 198, true},
		{200, 199, false},
		{0, 0, false},
	} {
		helper := newTssHandlerTestHelper(c)
		helper.keeper.SetMimir(helper.ctx, constants.ChurnRetryInterval.String(), test.validity)
		handler := NewTssHandler(NewDummyMgrWithKeeper(helper.keeper))
		msg, err := NewMsgTssPoolV3(helper.members.Strings(), common.EmptyPubKey, nil, nil, AsgardKeygen,
			helper.ctx.BlockHeight(), []Blame{{FailReason: "keygen failed"}},
			common.Chains{common.THORChain}.Strings(), helper.signer, 1234, common.EmptyPubKey, nil, nil, common.EmptyPubKey, 0)
		c.Assert(err, IsNil)
		c.Assert(msg.IsSuccess(), Equals, false)
		inclusionCtx := helper.ctx.WithBlockHeight(helper.ctx.BlockHeight() + test.observedOffset + 1)
		_, err = handler.Run(inclusionCtx, msg)
		votes := 0
		if test.accepted {
			c.Assert(err, IsNil)
			votes = 1
		} else {
			c.Assert(err, ErrorMatches, "invalid keygen block: unknown request")
		}
		voter, err := helper.keeper.GetTssVoter(inclusionCtx, msg.ID)
		c.Assert(err, IsNil)
		c.Assert(voter.GetSigners(), HasLen, votes)
	}
}
