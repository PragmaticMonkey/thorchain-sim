package common

import (
	"strings"

	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	. "gopkg.in/check.v1"
)

type ObservedTxSuite struct{}

var _ = Suite(&ObservedTxSuite{})

const (
	testSpendTxHash  = "abcd000000000000000000000000000000000000000000000000000000000001"
	testSpendTxHash2 = "abcd000000000000000000000000000000000000000000000000000000000002"
	testRefTxHashA   = "ef01000000000000000000000000000000000000000000000000000000000001"
	testRefTxHashB   = "ef01000000000000000000000000000000000000000000000000000000000002"
	testKeyImageA    = "ki01000000000000000000000000000000000000000000000000000000000001"
	testKeyImageB    = "ki02000000000000000000000000000000000000000000000000000000000001"
	testXMRTxKey     = "aa01000000000000000000000000000000000000000000000000000000000001"
	testXMRTxKey2    = "aa02000000000000000000000000000000000000000000000000000000000001"
	testPubKey       = PubKey("thorpub1addwnpepqfshsq2y6ejy2ysxmq4gj8n8mzuzyulk9wh4n946jv5w2vpwdn2yuyp6sp4")
)

func makeRef(txHash string, idx uint32, keyImage, spendTxHash string) OutputRef {
	return OutputRef{
		TxHash:      txHash,
		OutputIndex: idx,
		KeyImage:    keyImage,
		SpendTxHash: spendTxHash,
	}
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_Empty(c *C) {
	c.Assert(ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), nil), IsNil)
	c.Assert(ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), []OutputRef{}), IsNil)
	c.Assert(ValidateSpentOutputRefs(BTCChain, TxID(testSpendTxHash), nil), IsNil)
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_NonXMRChain(c *C) {
	refs := []OutputRef{makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)}
	err := ValidateSpentOutputRefs(BTCChain, TxID(testSpendTxHash), refs)
	c.Assert(err, ErrorMatches, "spent output refs are only valid for XMR observed txs")
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_OverCap(c *C) {
	refs := make([]OutputRef, MaxXMRSpentOutputRefs+1)
	for i := range refs {
		refs[i] = makeRef(testRefTxHashA, uint32(i), testKeyImageA, testSpendTxHash)
	}
	err := ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), refs)
	c.Assert(err, ErrorMatches, "spent output refs exceeds max 32")
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_EmptyFields(c *C) {
	tests := []struct {
		ref    OutputRef
		errSub string
	}{
		{makeRef("", 0, testKeyImageA, testSpendTxHash), "tx hash cannot be empty"},
		{makeRef("   ", 0, testKeyImageA, testSpendTxHash), "tx hash cannot be empty"},
		{makeRef(testRefTxHashA, 0, "", testSpendTxHash), "key image cannot be empty"},
		{makeRef(testRefTxHashA, 0, testKeyImageA, ""), "spend tx hash cannot be empty"},
	}
	for _, tc := range tests {
		err := ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), []OutputRef{tc.ref})
		c.Assert(err, NotNil)
		c.Assert(strings.Contains(err.Error(), tc.errSub), Equals, true,
			Commentf("expected %q in %v", tc.errSub, err))
	}
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_MismatchedSpendTxHash(c *C) {
	refs := []OutputRef{makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash2)}
	err := ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), refs)
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "does not match observed tx"), Equals, true)
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_DuplicateSameCase(c *C) {
	ref := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	err := ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), []OutputRef{ref, ref})
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "duplicate spent output ref"), Equals, true)
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_DuplicateCaseInsensitive(c *C) {
	a := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	b := makeRef(strings.ToUpper(testRefTxHashA), 0, strings.ToUpper(testKeyImageA), testSpendTxHash)
	err := ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), []OutputRef{a, b})
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "duplicate spent output ref"), Equals, true)
}

func (s ObservedTxSuite) TestValidateSpentOutputRefs_HappyPath(c *C) {
	refs := []OutputRef{
		makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash),
		makeRef(testRefTxHashB, 1, testKeyImageB, testSpendTxHash),
	}
	c.Assert(ValidateSpentOutputRefs(XMRChain, TxID(testSpendTxHash), refs), IsNil)
}

func (s ObservedTxSuite) TestValidateXMRTxKey(c *C) {
	c.Assert(ValidateXMRTxKey(XMRChain, ""), IsNil)
	c.Assert(ValidateXMRTxKey(XMRChain, testXMRTxKey), IsNil)
	c.Assert(ValidateXMRTxKey(XMRChain, strings.ToUpper(testXMRTxKey)), IsNil)

	err := ValidateXMRTxKey(BTCChain, testXMRTxKey)
	c.Assert(err, ErrorMatches, "xmr tx key is only valid for XMR observed txs")

	err = ValidateXMRTxKey(XMRChain, "abc")
	c.Assert(err, ErrorMatches, "xmr tx key must be 64 hex characters")

	err = ValidateXMRTxKey(XMRChain, strings.Repeat("z", 64))
	c.Assert(err, ErrorMatches, "xmr tx key must be hex")
}

func (s ObservedTxSuite) TestGetSignablePayloadXMRTxKeyMetadata(c *C) {
	txKeyUpper := strings.ToUpper(testXMRTxKey)
	txKeyLower := strings.ToLower(testXMRTxKey)

	withUpperKey := makeXMRObservedTx(c, nil)
	withUpperKey.XmrTxKey = txKeyUpper
	upperPayload, err := withUpperKey.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	withLowerKey := makeXMRObservedTx(c, nil)
	withLowerKey.XmrTxKey = txKeyLower
	lowerPayload, err := withLowerKey.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	emptyTx := makeXMRObservedTx(c, nil)
	emptyPayload, err := emptyTx.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	c.Assert(string(upperPayload), Equals, string(lowerPayload))
	c.Assert(string(lowerPayload) == string(emptyPayload), Equals, false)
}

func (s ObservedTxSuite) TestGetSignablePayloadXMRMetadataDeterministicAcrossRefOrder(c *C) {
	a := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	b := makeRef(testRefTxHashB, 1, testKeyImageB, testSpendTxHash)

	tx1 := makeXMRObservedTx(c, []OutputRef{a, b})
	tx1.XmrTxKey = testXMRTxKey
	payload1, err := tx1.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	tx2 := makeXMRObservedTx(c, []OutputRef{b, a})
	tx2.XmrTxKey = strings.ToUpper(testXMRTxKey)
	payload2, err := tx2.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	txNoRefs := makeXMRObservedTx(c, nil)
	txNoRefs.XmrTxKey = testXMRTxKey
	payloadNoRefs, err := txNoRefs.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)

	c.Assert(string(payload1), Equals, string(payload2))
	c.Assert(string(payload1) == string(payloadNoRefs), Equals, false)
}

// helpers for consensus-equality tests

func makeXMRObservedTx(c *C, refs []OutputRef) ObservedTx {
	xmrAddr := XMRSeededDummyAddress(0x12, []byte("from-seed"))
	to := XMRSeededDummyAddress(0x12, []byte("to-seed"))
	id, err := NewTxID(testSpendTxHash)
	c.Assert(err, IsNil)
	tx := NewTx(
		id,
		Address(xmrAddr),
		Address(to),
		Coins{NewCoin(XMRAsset, cosmos.NewUint(One))},
		Gas{NewCoin(XMRAsset, cosmos.NewUint(1000))},
		"=:THOR.RUNE",
	)
	tx.Chain = XMRChain
	otx := NewObservedTx(tx, 100, testPubKey, 100)
	otx.SpentOutputRefs = refs
	return otx
}

func (s ObservedTxSuite) TestEqualsConsensus_SameRefsDifferentOrder(c *C) {
	a := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	b := makeRef(testRefTxHashB, 1, testKeyImageB, testSpendTxHash)
	tx1 := makeXMRObservedTx(c, []OutputRef{a, b})
	tx2 := makeXMRObservedTx(c, []OutputRef{b, a})
	c.Assert(tx1.EqualsConsensus(tx2), Equals, true)
	c.Assert(tx1.EqualsConsensusIgnoreGas(tx2), Equals, true)
	c.Assert(tx1.HasEquivalentSpentOutputRefs(tx2), Equals, true)
}

func (s ObservedTxSuite) TestEqualsConsensus_XMRAddressCaseVariantsDoNotCoalesce(c *C) {
	exact := makeXMRObservedTx(c, nil)
	fromVariant := makeXMRObservedTx(c, nil)
	fromVariant.Tx.FromAddress = Address(strings.ToUpper(fromVariant.Tx.FromAddress.String()))
	toVariant := makeXMRObservedTx(c, nil)
	toVariant.Tx.ToAddress = Address(strings.ToUpper(toVariant.Tx.ToAddress.String()))

	c.Assert(exact.EqualsConsensus(fromVariant), Equals, false)
	c.Assert(exact.EqualsConsensusIgnoreGas(fromVariant), Equals, false)
	c.Assert(exact.EqualsConsensus(toVariant), Equals, false)
	c.Assert(exact.EqualsConsensusIgnoreGas(toVariant), Equals, false)
}

func (s ObservedTxSuite) TestEqualsConsensus_OneRefDiffers(c *C) {
	a := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	b := makeRef(testRefTxHashB, 1, testKeyImageB, testSpendTxHash)
	other := makeRef(testRefTxHashB, 1, "ki03000000000000000000000000000000000000000000000000000000000001", testSpendTxHash)
	tx1 := makeXMRObservedTx(c, []OutputRef{a, b})
	tx2 := makeXMRObservedTx(c, []OutputRef{a, other})
	c.Assert(tx1.EqualsConsensus(tx2), Equals, false)
	c.Assert(tx1.HasEquivalentSpentOutputRefs(tx2), Equals, false)
}

func (s ObservedTxSuite) TestEqualsConsensus_MissingRefsDoesNotSplitConsensus(c *C) {
	ref := makeRef(testRefTxHashA, 0, testKeyImageA, testSpendTxHash)
	txWithRefs := makeXMRObservedTx(c, []OutputRef{ref})
	txWithoutRefs := makeXMRObservedTx(c, nil)
	txWithRefs.XmrTxKey = testXMRTxKey
	txWithoutRefs.XmrTxKey = testXMRTxKey

	c.Assert(txWithRefs.Equals(txWithoutRefs), Equals, false)
	c.Assert(txWithRefs.EqualsConsensus(txWithoutRefs), Equals, true)
	c.Assert(txWithRefs.EqualsConsensusIgnoreGas(txWithoutRefs), Equals, true)
	c.Assert(txWithRefs.HasEquivalentSpentOutputRefs(txWithoutRefs), Equals, true)
}

func (s ObservedTxSuite) TestEqualsConsensus_OneXMRTxKeyDiffers(c *C) {
	tx1 := makeXMRObservedTx(c, nil)
	tx2 := makeXMRObservedTx(c, nil)
	tx1.XmrTxKey = testXMRTxKey
	tx2.XmrTxKey = testXMRTxKey2
	c.Assert(tx1.EqualsConsensus(tx2), Equals, false)
	c.Assert(tx1.EqualsConsensusIgnoreGas(tx2), Equals, false)
	c.Assert(tx1.HasEquivalentXMRTxKey(tx2), Equals, false)
}

func (s ObservedTxSuite) TestEqualsConsensus_BothNonXMREmpty(c *C) {
	id, err := NewTxID(testSpendTxHash)
	c.Assert(err, IsNil)
	tx := NewTx(
		id,
		Address("0x90f2b1ae50e6018230e90a33f98c7844a0ab635a"),
		Address("0x90f2b1ae50e6018230e90a33f98c7844a0ab635b"),
		Coins{NewCoin(ETHAsset, cosmos.NewUint(5*One))},
		Gas{NewCoin(ETHAsset, cosmos.NewUint(10000))},
		"=:THOR.RUNE",
	)
	pk := testPubKey
	a := NewObservedTx(tx, 100, pk, 100)
	b := NewObservedTx(tx, 100, pk, 100)
	c.Assert(a.EqualsConsensus(b), Equals, true)
	c.Assert(a.HasEquivalentSpentOutputRefs(b), Equals, true)
}

func makeAggregatorObservedTx(aggregator, target string, limit *cosmos.Uint) ObservedTx {
	tx := Tx{
		ID:          TxID(testSpendTxHash),
		Chain:       ETHChain,
		FromAddress: Address("0x3a196410a0f5facd08fd7880a4b8551cd085c031"),
		ToAddress:   Address("0xf6da288748ec4c77642f6c5543717539b3ae001b"),
		Coins:       Coins{NewCoin(ETHAsset, cosmos.NewUint(100))},
		Gas:         Gas{NewCoin(ETHAsset, cosmos.NewUint(10))},
		Memo:        "OUT:" + testSpendTxHash2,
	}
	return ObservedTx{
		Tx:                    tx,
		Status:                Status_incomplete,
		BlockHeight:           1,
		FinaliseHeight:        1,
		ObservedPubKey:        testPubKey,
		Aggregator:            aggregator,
		AggregatorTarget:      target,
		AggregatorTargetLimit: limit,
	}
}

// Consensus grouping must distinguish the aggregator metadata that
// CommonOutboundTxHandler authorizes against, otherwise a forged candidate can
// inherit an honest supermajority. See issue #3255.
func (s ObservedTxSuite) TestEqualsConsensusComparesAggregatorFields(c *C) {
	limit := cosmos.NewUint(500)
	other := cosmos.NewUint(501)
	base := makeAggregatorObservedTx("0xAgg", "0xTarget", &limit)

	same := makeAggregatorObservedTx("0xAgg", "0xTarget", &limit)
	c.Assert(base.EqualsConsensus(same), Equals, true)
	c.Assert(base.EqualsConsensusIgnoreGas(same), Equals, true)
	c.Assert(base.Equals(same), Equals, true)

	for _, diff := range []ObservedTx{
		makeAggregatorObservedTx("0xEvil", "0xTarget", &limit),
		makeAggregatorObservedTx("0xAgg", "0xEvilTarget", &limit),
		makeAggregatorObservedTx("0xAgg", "0xTarget", &other),
		makeAggregatorObservedTx("", "0xTarget", &limit),
		makeAggregatorObservedTx("0xAgg", "", &limit),
	} {
		c.Assert(base.EqualsConsensus(diff), Equals, false, Commentf("agg=%q target=%q limit=%v", diff.Aggregator, diff.AggregatorTarget, diff.AggregatorTargetLimit))
		c.Assert(base.EqualsConsensusIgnoreGas(diff), Equals, false)
		c.Assert(base.Equals(diff), Equals, false)
	}
}

func (s ObservedTxSuite) TestEqualsConsensusAggregatorCaseAndNilLimit(c *C) {
	limit := cosmos.NewUint(500)
	zero := cosmos.ZeroUint()

	// Case differences must not split honest quorum.
	base := makeAggregatorObservedTx("0xAgGrEgAtOr", "0xTaRgEt", &limit)
	lowered := makeAggregatorObservedTx("0xaggregator", "0xtarget", &limit)
	c.Assert(base.EqualsConsensus(lowered), Equals, true)
	c.Assert(base.Equals(lowered), Equals, true)

	// A nil limit is equivalent to zero, and comparing must not mutate either side.
	nilLimit := makeAggregatorObservedTx("0xAgg", "0xTarget", nil)
	zeroLimit := makeAggregatorObservedTx("0xAgg", "0xTarget", &zero)
	c.Assert(nilLimit.EqualsConsensus(zeroLimit), Equals, true)
	c.Assert(zeroLimit.EqualsConsensus(nilLimit), Equals, true)
	c.Assert(nilLimit.Equals(zeroLimit), Equals, true)
	c.Assert(nilLimit.AggregatorTargetLimit, IsNil)

	nonZero := makeAggregatorObservedTx("0xAgg", "0xTarget", &limit)
	c.Assert(nilLimit.EqualsConsensus(nonZero), Equals, false)
}

// A *cosmos.Uint pointing at the zero-value Uint carries a nil big.Int -- what an
// empty encoded field unmarshals to -- and Equal panics on it. These comparisons
// run inside observed-tx handlers, so treat it as the absent limit it represents
// rather than letting a crafted observation halt the chain.
func (s ObservedTxSuite) TestHasEquivalentAggregatorToleratesUninitializedLimit(c *C) {
	var uninitialized cosmos.Uint
	unset := makeAggregatorObservedTx("0xAgg", "0xTarget", &uninitialized)
	nilLimit := makeAggregatorObservedTx("0xAgg", "0xTarget", nil)
	zero := cosmos.ZeroUint()
	zeroLimit := makeAggregatorObservedTx("0xAgg", "0xTarget", &zero)

	c.Assert(unset.HasEquivalentAggregator(nilLimit), Equals, true)
	c.Assert(nilLimit.HasEquivalentAggregator(unset), Equals, true)
	c.Assert(unset.HasEquivalentAggregator(zeroLimit), Equals, true)
	c.Assert(unset.EqualsConsensus(zeroLimit), Equals, true)

	nonZero := cosmos.NewUint(500)
	c.Assert(unset.HasEquivalentAggregator(makeAggregatorObservedTx("0xAgg", "0xTarget", &nonZero)), Equals, false)

	// The signed payload must remain serializable without panicking.
	payload, err := unset.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)
	c.Assert(len(payload) > 0, Equals, true)
}

func (s ObservedTxSuite) TestEqualsConsensusIgnoreGasStillIgnoresGas(c *C) {
	limit := cosmos.NewUint(500)
	base := makeAggregatorObservedTx("0xAgg", "0xTarget", &limit)
	cheaper := makeAggregatorObservedTx("0xAgg", "0xTarget", &limit)
	cheaper.Tx.Gas = Gas{NewCoin(ETHAsset, cosmos.NewUint(7))}

	c.Assert(base.EqualsConsensus(cheaper), Equals, false)
	c.Assert(base.EqualsConsensusIgnoreGas(cheaper), Equals, true)
}

// TestUninitialisedAggregatorTargetLimitDoesNotPanic covers a peer-supplied
// observation whose encoded AggregatorTargetLimit is present but empty (field
// 11, wire type 2, zero length). Unmarshal leaves the pointer non-nil while the
// inner big.Int is nil; every consensus and gossip-key path must survive that
// without panicking, and the present-but-empty field must not collapse into
// the absent case.
func (s *ObservedTxSuite) TestUninitialisedAggregatorTargetLimitDoesNotPanic(c *C) {
	base := makeAggregatorObservedTx("0xAgg", "0xTarget", nil)
	bz, err := base.Marshal()
	c.Assert(err, IsNil)

	var malformed ObservedTx
	c.Assert(malformed.Unmarshal(append(bz, 0x5a, 0x00)), IsNil)
	c.Assert(malformed.AggregatorTargetLimit, NotNil)
	c.Assert(malformed.AggregatorTargetLimit.IsNil(), Equals, true)

	zeroLimit := cosmos.ZeroUint()
	zero := makeAggregatorObservedTx("0xAgg", "0xTarget", &zeroLimit)

	c.Assert(malformed.HasEquivalentAggregator(base), Equals, true)
	c.Assert(malformed.EqualsConsensusIgnoreGas(base), Equals, true)
	c.Assert(malformed.HasEquivalentAggregator(malformed), Equals, true)
	c.Assert(aggregatorTargetLimit(malformed.AggregatorTargetLimit).IsZero(), Equals, true)

	payload, err := malformed.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)
	zeroPayload, err := zero.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)
	basePayload, err := base.GetSignablePayloadWithInbound(false)
	c.Assert(err, IsNil)
	c.Assert(payload, DeepEquals, zeroPayload)
	c.Assert(payload, Not(DeepEquals), basePayload)
}
