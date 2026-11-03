package observer

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

func aggregatorKeyObservedTx() common.ObservedTx {
	tx := integrityObservedTx("aggregator-key", "OUT:"+observerTestHash("aggregator-outbound"))
	tx.Tx.Chain = common.ETHChain
	tx.Tx.Coins = common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(100))}
	tx.Tx.Gas = common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10))}
	tx.Aggregator = "0xAgG"
	tx.AggregatorTarget = "0xTarget"
	return tx
}

// These checks preserve the upstream AttestationUniqueHash regression coverage
// at its replacement, the production observer bucket-key helper.
func TestObservedTxKeyUsesSignedPayload(t *testing.T) {
	xmr, _ := observerTestXMRPlan(t)
	for _, tx := range []common.ObservedTx{aggregatorKeyObservedTx(), xmr} {
		for _, inbound := range []bool{false, true} {
			payload, err := tx.GetSignablePayloadWithInbound(inbound)
			require.NoError(t, err)
			key := mustObservedTxKey(t, tx, inbound, false)
			require.Equal(t, sha256.Sum256(payload), key.PayloadHash)
		}
	}
}

func TestObservedTxKeyIgnoresKeysignMs(t *testing.T) {
	base := aggregatorKeyObservedTx()
	timed := base
	timed.KeysignMs = 4321
	require.Equal(t, mustObservedTxKey(t, base, false, false), mustObservedTxKey(t, timed, false, false))
}

// A signed field omitted from the key would let a conflicting first observation
// claim the honest payload's bucket and suppress its subsequent attestations.
func TestObservedTxKeySeparatesSignedFields(t *testing.T) {
	base := aggregatorKeyObservedTx()
	baseKey := mustObservedTxKey(t, base, false, false)
	otherLimit := cosmos.NewUint(501)
	zero := cosmos.ZeroUint()
	mutations := map[string]func(*common.ObservedTx){
		"Tx.Memo": func(o *common.ObservedTx) { o.Tx.Memo = "OUT:" + observerTestHash("other-outbound") },
		"Tx.Gas": func(o *common.ObservedTx) {
			o.Tx.Gas = common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(11))}
		},
		"ObservedPubKey": func(o *common.ObservedTx) { o.ObservedPubKey = "" },
		"Status":         func(o *common.ObservedTx) { o.Status = common.Status_done },
		"OutHashes":      func(o *common.ObservedTx) { o.OutHashes = []string{observerTestHash("other-hash")} },
		"Signers":        func(o *common.ObservedTx) { o.Signers = []string{"signer1"} },
		"FinaliseHeight": func(o *common.ObservedTx) { o.FinaliseHeight = base.BlockHeight + 5 },
		"BlockHeight":    func(o *common.ObservedTx) { o.BlockHeight = base.BlockHeight + 5 },
		"Aggregator":     func(o *common.ObservedTx) { o.Aggregator = "0xEvil" },
		// Consensus grouping folds case and nil-vs-zero limits, but the signed
		// payload preserves these differences, so attestation buckets must too.
		"Aggregator case":                   func(o *common.ObservedTx) { o.Aggregator = strings.ToLower(o.Aggregator) },
		"AggregatorTarget":                  func(o *common.ObservedTx) { o.AggregatorTarget = "0xEvilTarget" },
		"AggregatorTargetLimit":             func(o *common.ObservedTx) { o.AggregatorTargetLimit = &otherLimit },
		"AggregatorTargetLimit nil-vs-zero": func(o *common.ObservedTx) { o.AggregatorTargetLimit = &zero },
		"XmrTxKey":                          func(o *common.ObservedTx) { o.XmrTxKey = strings.Repeat("a", 64) },
		"SpentOutputRefs": func(o *common.ObservedTx) {
			o.SpentOutputRefs = []common.OutputRef{observerTestOutputRef("other-ref", o.Tx.ID.String())}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			mutated := base
			mutate(&mutated)
			require.NotEqual(t, baseKey, mustObservedTxKey(t, mutated, false, false))
		})
	}
}

func TestObservedTxKeyCanonicalizesSpentRefOrder(t *testing.T) {
	tx, _ := observerTestXMRPlan(t)
	a := observerTestOutputRef("key-ref-a", tx.Tx.ID.String())
	b := observerTestOutputRef("key-ref-b", tx.Tx.ID.String())
	tx.SpentOutputRefs = []common.OutputRef{a, b}
	reordered := tx
	reordered.SpentOutputRefs = []common.OutputRef{b, a}
	require.Equal(t, mustObservedTxKey(t, tx, false, false), mustObservedTxKey(t, reordered, false, false))

	tx.SpentOutputRefs = []common.OutputRef{a}
	reordered.SpentOutputRefs = []common.OutputRef{b}
	require.NotEqual(t, mustObservedTxKey(t, tx, false, false), mustObservedTxKey(t, reordered, false, false))
}

func TestObservedTxKeyToleratesUninitializedAggregatorLimit(t *testing.T) {
	base := aggregatorKeyObservedTx()
	bz, err := base.Marshal()
	require.NoError(t, err)

	// Field 11 is present but empty, leaving a non-nil limit with a nil big.Int.
	var malformed common.ObservedTx
	require.NoError(t, malformed.Unmarshal(append(bz, 0x5a, 0x00)))
	require.NotNil(t, malformed.AggregatorTargetLimit)
	require.True(t, malformed.AggregatorTargetLimit.IsNil())
	zeroLimit := cosmos.ZeroUint()
	zero := base
	zero.AggregatorTargetLimit = &zeroLimit

	key := mustObservedTxKey(t, malformed, false, false)
	require.Equal(t, mustObservedTxKey(t, zero, false, false), key)
	require.NotEqual(t, mustObservedTxKey(t, base, false, false), key)
}
