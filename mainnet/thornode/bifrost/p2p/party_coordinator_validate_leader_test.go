package p2p

import (
	"github.com/libp2p/go-libp2p-core/peer"
	. "gopkg.in/check.v1"
)

type ValidateLeaderPartyListTestSuite struct{}

var _ = Suite(&ValidateLeaderPartyListTestSuite{})

func (s *ValidateLeaderPartyListTestSuite) TestValidateLeaderPartyList(c *C) {
	peers := generateRandomPeers(c, 5)
	leader := peers[0]
	self := peers[1]
	outsider := generateRandomPeers(c, 1)[0]
	peerGroup := newPeerStatus(peers, self, leader, 2)

	// an honest success response: threshold+1 eligible peers including the leader
	c.Assert(validateLeaderPartyList([]peer.ID{peers[0], peers[1], peers[2]}, peerGroup), IsNil)
	// the local node not being selected is a legitimate outcome
	c.Assert(validateLeaderPartyList([]peer.ID{peers[0], peers[2], peers[3]}, peerGroup), IsNil)
	// full membership
	c.Assert(validateLeaderPartyList(peers, peerGroup), IsNil)

	// a party of size threshold must be rejected
	err := validateLeaderPartyList([]peer.ID{peers[0], peers[2]}, peerGroup)
	c.Assert(err, ErrorMatches, "leader returned 2 peers, need at least 3")
	// a duplicated peer must be rejected
	err = validateLeaderPartyList([]peer.ID{peers[0], peers[2], peers[2]}, peerGroup)
	c.Assert(err, ErrorMatches, "leader returned duplicate peer .*")
	// duplicates may not pad an undersized party up to threshold+1
	err = validateLeaderPartyList([]peer.ID{peers[0], peers[0], peers[0]}, peerGroup)
	c.Assert(err, ErrorMatches, "leader returned duplicate peer .*")
	// a peer outside the ceremony membership must be rejected
	err = validateLeaderPartyList([]peer.ID{peers[0], peers[2], outsider}, peerGroup)
	c.Assert(err, ErrorMatches, "leader returned ineligible peer .*")
	// the leader must be part of the party it formed
	err = validateLeaderPartyList([]peer.ID{peers[1], peers[2], peers[3]}, peerGroup)
	c.Assert(err, ErrorMatches, "leader is not in the party list it returned")
	// an empty response must be rejected
	err = validateLeaderPartyList(nil, peerGroup)
	c.Assert(err, ErrorMatches, "leader returned 0 peers, need at least 3")
}
