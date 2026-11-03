package thorchain

import (
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/constants"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Both keygens share a block and members. XMR absence and late arrival must
// leave unrelated points and the Asgard charge/jail intact, even after reloading
// persisted voter state. Asgard's own late report still refunds its own charge.
func (s *HandlerTssSuite) TestXMRKeygenSuccessPreservesOtherPenalties(c *C) {
	for _, arrival := range []string{"same block", "flex boundary", "outside flex", "validity boundary"} {
		helper := newTssHandlerTestHelper(c)
		mgr := NewDummyMgrWithKeeper(helper.keeper)
		handler := NewTssHandler(mgr)
		slasher, ok := mgr.Slasher().(*DummySlasher)
		c.Assert(ok, Equals, true)
		ctx := helper.ctx
		block := NewKeygenBlock(ctx.BlockHeight())
		block.Keygens = []Keygen{
			{Type: AsgardKeygen, Members: helper.members.Strings()},
			{Type: XMRMonovaultKeygen, Members: helper.members.Strings()},
		}
		helper.keeper.SetKeygenBlock(ctx, block)
		asgardPK, asgardED, xmrPK, frostPK := GetRandomPubKey(), GetRandomPubKey(), GetRandomPubKey(), GetRandomEd25519PubKey()
		message := func(member common.PubKey, kind ttypes.KeygenType) *MsgTssPool {
			addr, err := member.GetThorAddress()
			c.Assert(err, IsNil)
			var msg *MsgTssPool
			if kind == XMRMonovaultKeygen {
				msg, err = NewMsgTssPoolV3(helper.members.Strings(), xmrPK, nil, nil, kind,
					block.Height, nil, xmrMonovaultChains().Strings(), addr, 1024,
					common.EmptyPubKey, nil, validTssKeyshareBackup(), frostPK, 777)
			} else {
				msg, err = NewMsgTssPoolV2(helper.members.Strings(), asgardPK, nil, nil, kind,
					block.Height, nil, common.Chains{common.THORChain}.Strings(), addr, 1024,
					asgardED, nil, nil, common.EmptyPubKey)
			}
			c.Assert(err, IsNil)
			return msg
		}
		victim := helper.members[len(helper.members)-1]
		victimAddr, err := victim.GetThorAddress()
		c.Assert(err, IsNil)
		const unrelated = int64(37)
		slasher.IncSlashPoints(ctx, unrelated, victimAddr)
		q := 1
		for !HasSuperMajority(q, len(helper.members)) {
			q++
		}
		for _, member := range helper.members[:q] {
			c.Assert(handler.handle(ctx, message(member, AsgardKeygen)), IsNil)
		}
		absence := mgr.GetConstants().GetInt64Value(constants.LackOfObservationPenalty)
		failKeygen := mgr.GetConstants().GetInt64Value(constants.FailKeygenSlashPoints)
		expected := unrelated + absence + failKeygen
		c.Assert(slasher.pts[victimAddr.String()], Equals, expected, Commentf("%s: Asgard charge", arrival))
		jailBefore, err := helper.keeper.GetNodeAccountJail(ctx, victimAddr)
		c.Assert(err, IsNil)
		c.Assert(jailBefore.IsJailed(ctx), Equals, true)
		for _, member := range helper.members[:q] {
			c.Assert(handler.handle(ctx, message(member, XMRMonovaultKeygen)), IsNil)
		}
		c.Assert(slasher.pts[victimAddr.String()], Equals, expected, Commentf("%s: XMR absence", arrival))
		late := message(victim, XMRMonovaultKeygen)
		voter, err := helper.keeper.GetTssVoter(ctx, late.ID)
		c.Assert(err, IsNil)
		c.Assert(voter.MajorityConsensusBlockHeight, Equals, ctx.BlockHeight())
		c.Assert(voter.BlockHeight, Equals, ctx.BlockHeight())
		c.Assert(helper.keeper.VaultExists(ctx, xmrPK), Equals, true)
		flex := helper.keeper.GetConfigInt64(ctx, constants.ObservationDelayFlexibility)
		validity := keygenResultValidityBlocksForBlock(ctx, helper.keeper, XMRMonovaultKeygen, block)
		var delay int64
		switch arrival {
		case "flex boundary":
			delay = flex
		case "outside flex":
			delay = flex + 1
		case "validity boundary":
			delay = validity
		}
		lateCtx := ctx.WithBlockHeight(ctx.BlockHeight() + delay)
		// A new handler must load the persisted voter instead of relying on
		// the first handler's in-memory consensus marker for refund safety.
		reloaded := NewTssHandler(mgr)
		c.Assert(reloaded.handle(lateCtx, late), IsNil)
		c.Assert(slasher.pts[victimAddr.String()], Equals, expected, Commentf("%s: late XMR refund", arrival))
		jailAfter, err := helper.keeper.GetNodeAccountJail(lateCtx, victimAddr)
		c.Assert(err, IsNil)
		c.Assert(jailAfter, DeepEquals, jailBefore)
		// Duplicate-message costs still apply, even to XMR success.
		c.Assert(reloaded.handle(lateCtx, late), IsNil)
		observe := mgr.GetConstants().GetInt64Value(constants.ObserveSlashPoints)
		c.Assert(slasher.pts[victimAddr.String()], Equals, expected+observe)
		// Expired XMR reports cannot bypass the existing validity guard.
		expired := ctx.WithBlockHeight(ctx.BlockHeight() + validity + 1)
		c.Assert(reloaded.validate(expired, late), ErrorMatches, ".*invalid keygen block.*")
		// The Asgard report refunds only its original charge.
		c.Assert(reloaded.handle(lateCtx, message(victim, AsgardKeygen)), IsNil)
		remaining := unrelated + observe
		if delay > flex {
			remaining += absence
		}
		c.Assert(slasher.pts[victimAddr.String()], Equals, remaining, Commentf("%s: late Asgard refund", arrival))
	}
}
