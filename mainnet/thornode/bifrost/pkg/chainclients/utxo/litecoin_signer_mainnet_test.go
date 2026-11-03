//go:build !stagenet && !chainnet && !mocknet
// +build !stagenet,!chainnet,!mocknet

package utxo

import (
	"github.com/ltcsuite/ltcd/chaincfg"
	"github.com/ltcsuite/ltcutil"
	. "gopkg.in/check.v1"
)

func (s *LitecoinSignerSuite) TestGetChainCfg(c *C) {
	param := s.client.getChainCfgLTC()
	c.Assert(param, Equals, &chaincfg.MainNetParams)
}

func (s *LitecoinSignerSuite) TestSignTxForeignDestinationNetwork(c *C) {
	var cases []signerDestinationCase
	allowed, err := ltcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"mainnet signing control", allowed.String(), true})
	addr0, err := ltcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sltc1q", addr0.String(), false})
	addr1, err := ltcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.TestNet4Params)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"tltc1q", addr1.String(), false})
	addr2, err := ltcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"rltc1q", addr2.String(), false})
	addr3, err := ltcutil.NewAddressWitnessScriptHash(make([]byte, 32), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sltc1q P2WSH", addr3.String(), false})
	checkSignerDestinations(c, s.client, cases)
}
