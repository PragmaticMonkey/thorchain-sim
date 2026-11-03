//go:build !stagenet && !chainnet && !mocknet
// +build !stagenet,!chainnet,!mocknet

package utxo

import (
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcutil"
	. "gopkg.in/check.v1"
)

func (s *BitcoinSignerSuite) TestGetChainCfg(c *C) {
	param := s.client.getChainCfgBTC()
	c.Assert(param, Equals, &chaincfg.MainNetParams)
}

func (s *BitcoinSignerSuite) TestSignTxForeignDestinationNetwork(c *C) {
	var cases []signerDestinationCase
	allowed, err := btcutil.NewAddressTaproot(make([]byte, 32), &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"mainnet signing control", allowed.String(), true})
	addr0, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sb1q", addr0.String(), false})
	addr1, err := btcutil.NewAddressTaproot(make([]byte, 32), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sb1p", addr1.String(), false})
	addr2, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.TestNet3Params)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"tb1q", addr2.String(), false})
	addr3, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"bcrt1q", addr3.String(), false})
	addr4, err := btcutil.NewAddressWitnessScriptHash(make([]byte, 32), &chaincfg.SimNetParams)
	c.Assert(err, IsNil)
	cases = append(cases, signerDestinationCase{"sb1q P2WSH", addr4.String(), false})
	checkSignerDestinations(c, s.client, cases)
}
