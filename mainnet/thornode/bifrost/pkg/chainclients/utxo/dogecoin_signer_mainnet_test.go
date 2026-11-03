//go:build !stagenet && !chainnet && !mocknet
// +build !stagenet,!chainnet,!mocknet

package utxo

import (
	"github.com/eager7/dogd/chaincfg"
	"github.com/eager7/dogutil"
	. "gopkg.in/check.v1"
)

func (s *DogecoinSignerSuite) TestGetChainCfg(c *C) {
	param := s.client.getChainCfgDOGE()
	c.Assert(param, Equals, &chaincfg.MainNetParams)
}

func (s *DogecoinSignerSuite) TestSignTxForeignDestinationNetwork(c *C) {
	var cases []signerDestinationCase
	allowed, err := dogutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"mainnet signing control", allowed.String(), true})
	addr0, err := dogutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"bc1q", addr0.String(), false})
	addr1, err := dogutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sb1q", addr1.String(), false})
	addr2, err := dogutil.NewAddressWitnessScriptHash(make([]byte, 32), &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"bc1q P2WSH", addr2.String(), false})
	addr3, err := dogutil.NewAddressWitnessScriptHash(make([]byte, 32), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sb1q P2WSH", addr3.String(), false})
	addr4, err := dogutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"bcrt1q", addr4.String(), false})
	checkSignerDestinations(c, s.client, cases)
}
