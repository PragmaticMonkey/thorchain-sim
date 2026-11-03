//go:build !stagenet && !chainnet && !mocknet
// +build !stagenet,!chainnet,!mocknet

package common

import (
	"encoding/hex"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcutil"
	"github.com/btcsuite/btcutil/bech32"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"
)

// The same 20-byte witness program (the BIP-173 test vector) spelled under the
// mainnet HRP and under the registered simnet HRP.
const (
	segwitMainnetBTC = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	segwitSimnetBTC  = "sb1qw508d6qejxtdg4y5r3zarvary0c5xw7krxe8se"
)

// respell encodes addr's bech32 data under another HRP.
func respell(c *C, addr, hrp string) string {
	_, data, err := bech32.Decode(addr)
	c.Assert(err, IsNil)
	out, err := bech32.Encode(hrp, data)
	c.Assert(err, IsNil)
	return out
}

// On a mainnet build a segwit address under a foreign HRP is not a BTC/LTC address
// of this network: IsChain rejects it and GetNetwork never reports MainNet, so the
// swap destination gate refuses it.
func (s *AddressSuite) TestForeignSegwitHRPRejectedOnMainnet(c *C) {
	c.Assert(CurrentChainNetwork, Equals, MainNet)

	for _, tc := range []struct {
		chain   Chain
		mainnet string
		foreign string
	}{
		{BTCChain, segwitMainnetBTC, segwitSimnetBTC},
		{LTCChain, respell(c, segwitMainnetBTC, "ltc"), respell(c, segwitMainnetBTC, "sltc")},
	} {
		real, err := NewAddress(tc.mainnet)
		c.Assert(err, IsNil)
		c.Assert(real.IsChain(tc.chain), Equals, true, Commentf("%s %s", tc.chain, tc.mainnet))
		c.Assert(real.GetNetwork(tc.chain), Equals, MainNet)

		foreign, err := NewAddress(tc.foreign)
		c.Assert(err, IsNil)
		c.Assert(foreign.IsChain(tc.chain), Equals, false, Commentf("%s %s", tc.chain, tc.foreign))
		c.Assert(foreign.GetNetwork(tc.chain) == MainNet, Equals, false)
		c.Assert(CurrentChainNetwork.SoftEquals(foreign.GetNetwork(tc.chain)), Equals, false)
	}

	// Taproot (bech32m) under the mainnet HRP is still accepted.
	taproot := Address("bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0")
	c.Assert(taproot.IsChain(BTCChain), Equals, true)
	c.Assert(taproot.GetNetwork(BTCChain), Equals, MainNet)
}

// Both spellings pay the identical output script, and outbound matching treats
// them as one destination even though the strings differ.
func (s *AddressSuite) TestSameOutboundDestinationBySegwitProgram(c *C) {
	realBtc, err := btcutil.DecodeAddress(segwitMainnetBTC, &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	fakeBtc, err := btcutil.DecodeAddress(segwitSimnetBTC, &chaincfg.MainNetParams)
	c.Assert(err, IsNil)
	realScript, err := txscript.PayToAddrScript(realBtc)
	c.Assert(err, IsNil)
	fakeScript, err := txscript.PayToAddrScript(fakeBtc)
	c.Assert(err, IsNil)
	c.Assert(hex.EncodeToString(fakeScript), Equals, hex.EncodeToString(realScript))

	scheduled, observed := Address(segwitSimnetBTC), Address(segwitMainnetBTC)
	c.Assert(scheduled.Equals(observed), Equals, false)
	c.Assert(SameOutboundDestination(BTCChain, scheduled, observed), Equals, true)
	c.Assert(SameOutboundDestination(LTCChain, Address(respell(c, segwitMainnetBTC, "sltc")), Address(respell(c, segwitMainnetBTC, "ltc"))), Equals, true)

	// A different program is a different destination.
	other := Address(respell(c, "bc1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3", "bc"))
	c.Assert(SameOutboundDestination(BTCChain, observed, other), Equals, false)
	// Chains without segwit programs keep plain string equality.
	c.Assert(SameOutboundDestination(ETHChain, "0xABC", "0xabc"), Equals, true)
	c.Assert(SameOutboundDestination(DOGEChain, scheduled, observed), Equals, false)
}
