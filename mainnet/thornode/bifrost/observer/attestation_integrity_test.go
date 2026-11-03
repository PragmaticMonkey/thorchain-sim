package observer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/libp2p/go-libp2p-core/peer"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

func integrityObservedTx(seed, memo string) common.ObservedTx {
	return common.NewObservedTx(
		common.NewTx(
			common.TxID(observerTestHash(seed)),
			common.Address("bc1qintegritysender"),
			common.Address("bc1qintegrityreceiver"),
			common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(100_000_000))},
			common.Gas{common.NewCoin(common.BTCAsset, cosmos.NewUint(1_000))},
			memo,
		),
		100,
		common.PubKey("integrity-vault"),
		100,
	)
}

func signedIntegrityObservedTx(
	t *testing.T,
	priv *secp256k1.PrivKey,
	obsTx common.ObservedTx,
	inbound, allowFutureObservation bool,
) common.AttestTx {
	t.Helper()
	payload, err := obsTx.GetSignablePayloadWithInbound(inbound)
	require.NoError(t, err)
	signature, err := priv.Sign(payload)
	require.NoError(t, err)
	return common.AttestTx{
		ObsTx:                  obsTx,
		Inbound:                inbound,
		AllowFutureObservation: allowFutureObservation,
		Attestation: &common.Attestation{
			PubKey:    priv.PubKey().Bytes(),
			Signature: signature,
		},
	}
}

func setIntegrityActiveValidators(t *testing.T, ag *AttestationGossip, privs ...*secp256k1.PrivKey) {
	t.Helper()
	pubKeys := make(common.PubKeys, 0, len(privs))
	for _, priv := range privs {
		pubKeys = append(pubKeys, observerTestPubKey(t, priv))
	}
	ag.setActiveValidators(pubKeys)
}

func sendIntegrityLiveBatch(
	t *testing.T,
	ag *AttestationGossip,
	remotePeer peer.ID,
	batch common.AttestationBatch,
) {
	t.Helper()
	payload, err := batch.Marshal()
	require.NoError(t, err)
	var reader bytes.Buffer
	reader.Write(encodeStreamMsg(payload))
	stream := &MockStream{
		reader: &reader,
		writer: io.Discard,
		peer:   remotePeer,
		mu:     &sync.Mutex{},
	}
	ag.handleStreamBatchedAttestations(stream)
}

func TestInvalidFirstEvidenceLeavesNoAttestationState(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	badAttestation := &common.Attestation{
		PubKey:    signer.PubKey().Bytes(),
		Signature: []byte("invalid-signature"),
	}

	obsTx := integrityObservedTx("invalid-first-observed", "=:THOR.RUNE")
	ag.handleActiveObservedTxAttestation(context.Background(), common.AttestTx{
		ObsTx: obsTx, Inbound: true, Attestation: badAttestation,
	})
	require.Empty(t, ag.observedTxs)

	networkFee := &common.NetworkFee{Chain: common.BTCChain, Height: 100, TransactionSize: 250, TransactionRate: 10}
	ag.handleActiveNetworkFeeAttestation(context.Background(), common.AttestNetworkFee{
		NetworkFee: networkFee, Attestation: badAttestation,
	})
	require.Empty(t, ag.networkFees)

	solvency := &common.Solvency{
		Chain: common.BTCChain, Height: 100,
		PubKey: common.PubKey("integrity-vault"),
		Coins:  common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1))},
	}
	ag.handleActiveSolvencyAttestation(context.Background(), common.AttestSolvency{
		Solvency: solvency, Attestation: badAttestation,
	})
	require.Empty(t, ag.solvencies)

	errata := &common.ErrataTx{Chain: common.BTCChain, Id: common.TxID(observerTestHash("invalid-first-errata"))}
	ag.handleActiveErrataAttestation(context.Background(), common.AttestErrataTx{
		ErrataTx: errata, Attestation: badAttestation,
	})
	require.Empty(t, ag.errataTxs)
}

func TestOrdinaryIngressRejectsNonActiveEmbeddedSigner(t *testing.T) {
	for _, ingress := range []string{"live", "restart"} {
		for _, kind := range []string{"observed", "network-fee", "solvency", "errata", "price-feed"} {
			t.Run(ingress+"/"+kind, func(t *testing.T) {
				ag, _, _, _, _, _ := setupTestGossip(t)
				active, outsider := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
				setIntegrityActiveValidators(t, ag, active)
				// This test inspects admission; asynchronous price delivery has its own tests.
				ag.priceFeedsDelay.Start()
				ingest := func(signer *secp256k1.PrivKey) int {
					var live common.AttestationBatch
					var restart common.QuorumState
					var count func() int
					switch kind {
					case "observed":
						msg := signedIntegrityObservedTx(t, signer, integrityObservedTx("non-active", "=:THOR.RUNE"), true, false)
						live.AttestTxs = []*common.AttestTx{&msg}
						restart.QuoTxs = []*common.QuorumTx{{ObsTx: msg.ObsTx, Inbound: true, Attestations: []*common.Attestation{msg.Attestation}}}
						count = func() int { return len(ag.observedTxs) }
					case "network-fee":
						item := &common.NetworkFee{Chain: common.BTCChain, Height: 100, TransactionSize: 250, TransactionRate: 10}
						att := signReviewItem(t, signer, item)
						live.AttestNetworkFees = []*common.AttestNetworkFee{{NetworkFee: item, Attestation: att}}
						restart.QuoNetworkFees = []*common.QuorumNetworkFee{{NetworkFee: item, Attestations: []*common.Attestation{att}}}
						count = func() int { return len(ag.networkFees) }
					case "solvency":
						item := &common.Solvency{Chain: common.BTCChain, Height: 100, PubKey: observerTestPubKey(t, active), Coins: common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1))}}
						att := signReviewItem(t, signer, item)
						live.AttestSolvencies = []*common.AttestSolvency{{Solvency: item, Attestation: att}}
						restart.QuoSolvencies = []*common.QuorumSolvency{{Solvency: item, Attestations: []*common.Attestation{att}}}
						count = func() int { return len(ag.solvencies) }
					case "errata":
						item := &common.ErrataTx{Chain: common.BTCChain, Id: common.TxID(observerTestHash("non-active-errata"))}
						att := signReviewItem(t, signer, item)
						live.AttestErrataTxs = []*common.AttestErrataTx{{ErrataTx: item, Attestation: att}}
						restart.QuoErrataTxs = []*common.QuorumErrataTx{{ErrataTx: item, Attestations: []*common.Attestation{att}}}
						count = func() int { return len(ag.errataTxs) }
					case "price-feed":
						item := &common.PriceFeed{Time: 1}
						att := signReviewItem(t, signer, item)
						live.AttestPriceFeeds = []*common.AttestPriceFeed{{PriceFeed: item, Attestation: att}}
						restart.QuoPriceFeeds = []*common.QuorumPriceFeed{{PriceFeed: item, Attestations: []*common.Attestation{att}}}
						count = func() int { return len(ag.priceFeeds) }
					}
					if ingress == "live" {
						sendIntegrityLiveBatch(t, ag, observerTestPeerID(t, active), live)
					} else {
						ag.processAttestationStateBatch(log.Logger, restart)
					}
					return count()
				}
				require.Zero(t, ingest(outsider), "an active transport must not lend membership to the embedded signer")
				require.Equal(t, 1, ingest(active), "the same ingress must accept current active evidence")
			})
		}
	}
}

func TestForgedMemoBucketCannotPoisonHonestFinalObservation(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	first := secp256k1.GenPrivKey()
	second := secp256k1.GenPrivKey()
	third := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, first, second, third)

	honest := integrityObservedTx("memo-poison", "=:THOR.RUNE")
	forged := honest
	forged.Tx.Memo = "MIGRATE:FAKE"
	require.True(t, forged.IsFinal())

	var sent []*common.QuorumTx
	grpcClient.sendQuorumTxFunc = func(
		_ context.Context,
		quorumTx *common.QuorumTx,
		_ ...grpc.CallOption,
	) (*ebifrost.SendQuorumTxResult, error) {
		sent = append(sent, quorumTx)
		return &ebifrost.SendQuorumTxResult{}, nil
	}

	// A malicious-but-active validator may retain an isolated observation. It
	// must not select the honest payload's bucket or suppress its quorum.
	ag.handleObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, first, forged, true, false))
	for _, signer := range []*secp256k1.PrivKey{first, second, third} {
		ag.handleObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, signer, honest, true, false))
	}

	require.Len(t, ag.observedTxs, 2)
	require.NotEmpty(t, sent)
	for _, quorumTx := range sent {
		assert.Equal(t, honest.Tx.Memo, quorumTx.ObsTx.Tx.Memo)
		assert.NotEqual(t, forged.Tx.Memo, quorumTx.ObsTx.Tx.Memo)
	}
}

func TestActiveSetChurnPrunesAndRearmsOrdinaryVotes(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	first := secp256k1.GenPrivKey()
	second := secp256k1.GenPrivKey()
	third := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, first, second, third)
	obsTx := integrityObservedTx("active-churn", "=:THOR.RUNE")

	ag.handleObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, first, obsTx, true, false))
	ag.handleObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, second, obsTx, true, false))
	var initialSent, quorumSent, lastSent time.Time
	for _, state := range ag.observedTxs {
		state.mu.Lock()
		initialSent = state.initialAttestationsSent
		quorumSent = state.quorumAttestationsSent
		lastSent = state.lastAttestationsSent
		state.mu.Unlock()
	}
	require.False(t, lastSent.IsZero())
	setIntegrityActiveValidators(t, ag, second, third)

	stateAttesters := func() map[string]struct{} {
		t.Helper()
		ag.mu.Lock()
		defer ag.mu.Unlock()
		require.Len(t, ag.observedTxs, 1)
		for _, state := range ag.observedTxs {
			state.mu.Lock()
			defer state.mu.Unlock()
			attesters := make(map[string]struct{}, state.AttestationCount())
			for _, item := range state.attestations {
				attesters[string(item.attestation.PubKey)] = struct{}{}
			}
			return attesters
		}
		return nil
	}
	require.Equal(t, map[string]struct{}{string(second.PubKey().Bytes()): {}}, stateAttesters())
	for _, state := range ag.observedTxs {
		state.mu.Lock()
		assert.Equal(t, initialSent, state.initialAttestationsSent)
		assert.Equal(t, quorumSent, state.quorumAttestationsSent)
		assert.Equal(t, lastSent, state.lastAttestationsSent)
		state.mu.Unlock()
	}

	var sent *common.QuorumTx
	grpcClient.sendQuorumTxFunc = func(
		_ context.Context,
		quorumTx *common.QuorumTx,
		_ ...grpc.CallOption,
	) (*ebifrost.SendQuorumTxResult, error) {
		sent = quorumTx
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	transport := observerTestPeerID(t, second)
	sendIntegrityLiveBatch(t, ag, transport, common.AttestationBatch{AttestTxs: []*common.AttestTx{
		func() *common.AttestTx {
			msg := signedIntegrityObservedTx(t, third, obsTx, true, false)
			return &msg
		}(),
	}})
	require.NotNil(t, sent)
	require.Len(t, sent.Attestations, 2, "surviving evidence must be re-armed under the new active set")

	// Replaying the churned-out signer's valid old signature through an active
	// transport cannot restore it to the ordinary quorum.
	stale := signedIntegrityObservedTx(t, first, obsTx, true, false)
	sendIntegrityLiveBatch(t, ag, transport, common.AttestationBatch{AttestTxs: []*common.AttestTx{&stale}})
	attesters := stateAttesters()
	require.Len(t, attesters, 2)
	assert.NotContains(t, attesters, string(first.PubKey().Bytes()))
}

func TestActiveSetJoinDoesNotRearmOrResetOrdinaryVotes(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	first := secp256k1.GenPrivKey()
	second := secp256k1.GenPrivKey()
	third := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, first, second)
	obsTx := integrityObservedTx("active-join", "=:THOR.RUNE")
	for _, signer := range []*secp256k1.PrivKey{first, second} {
		ag.handleActiveObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, signer, obsTx, true, false))
	}
	key, err := observedTxKey(obsTx, true, false)
	require.NoError(t, err)

	ag.mu.Lock()
	state := ag.observedTxs[key]
	require.NotNil(t, state)
	state.mu.Lock()
	ag.mu.Unlock()
	initialSent := state.initialAttestationsSent
	quorumSent := state.quorumAttestationsSent
	lastSent := state.lastAttestationsSent
	for _, attestation := range state.attestations {
		require.True(t, attestation.sent)
	}
	state.mu.Unlock()

	setIntegrityActiveValidators(t, ag, first, second, third)

	ag.mu.Lock()
	state = ag.observedTxs[key]
	require.NotNil(t, state)
	state.mu.Lock()
	ag.mu.Unlock()
	defer state.mu.Unlock()
	assert.Equal(t, initialSent, state.initialAttestationsSent)
	assert.Equal(t, quorumSent, state.quorumAttestationsSent)
	assert.Equal(t, lastSent, state.lastAttestationsSent)
	for _, attestation := range state.attestations {
		assert.True(t, attestation.sent)
	}
	assert.False(t, state.ShouldSendLate(ag.config.MinTimeBetweenAttestations))
}

func TestEmptyActiveSetRetainsOrdinaryEvidence(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	obsTx := integrityObservedTx("empty-active-set", "=:THOR.RUNE")
	ag.handleActiveObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, signer, obsTx, true, false))
	require.Len(t, ag.observedTxs, 1)

	ag.setActiveValidators(nil)

	assert.Zero(t, ag.activeValidatorCount())
	assert.Len(t, ag.observedTxs, 1, "a transient empty fetch must not erase evidence")
}

func TestMalformedActiveSetUpdatePreservesPreviousSnapshot(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	obsTx := integrityObservedTx("malformed-active-set", "=:THOR.RUNE")
	ag.handleActiveObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, signer, obsTx, true, false))
	require.Len(t, ag.observedTxs, 1)

	ag.setActiveValidators(common.PubKeys{observerTestPubKey(t, signer), common.PubKey("invalid")})

	assert.Equal(t, 1, ag.activeValidatorCount(), "a partial conversion must not replace the active snapshot")
	assert.Len(t, ag.observedTxs, 1)
}

func TestBlockedDeliveryDoesNotBlockActiveSetUpdate(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	oldSigner := secp256k1.GenPrivKey()
	newSigner := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, oldSigner)
	newSignerPubKey := observerTestPubKey(t, newSigner)
	obsTx := integrityObservedTx("blocked-delivery", "=:THOR.RUNE")
	message := signedIntegrityObservedTx(t, oldSigner, obsTx, true, false)

	deliveryStarted := make(chan struct{})
	allowDelivery := make(chan struct{})
	grpcClient.sendQuorumTxFunc = func(
		_ context.Context,
		_ *common.QuorumTx,
		_ ...grpc.CallOption,
	) (*ebifrost.SendQuorumTxResult, error) {
		close(deliveryStarted)
		<-allowDelivery
		return &ebifrost.SendQuorumTxResult{}, nil
	}

	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		ag.handleActiveObservedTxAttestation(context.Background(), message)
	}()
	select {
	case <-deliveryStarted:
	case <-time.After(time.Second):
		t.Fatal("quorum delivery did not start")
	}

	activeSetUpdated := make(chan struct{})
	go func() {
		ag.setActiveValidators(common.PubKeys{newSignerPubKey})
		close(activeSetUpdated)
	}()
	select {
	case <-activeSetUpdated:
	case <-time.After(time.Second):
		close(allowDelivery)
		t.Fatal("blocked gRPC delivery stalled the active-set update")
	}
	close(allowDelivery)
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("handler did not finish after gRPC was released")
	}
	assert.True(t, ag.isActiveValidator(observerTestPeerID(t, newSigner)))
}

func TestBlockedPriceFeedDeliveryDoesNotDropNewerFeed(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	ag.priceFeeds = make(map[string]*AttestationState[*common.PriceFeed])
	ag.priceFeedsPool = NewAttestationStatePool[*common.PriceFeed]()
	key := "price-feed-signer"
	oldState := ag.priceFeedsPool.NewAttestationState(&common.PriceFeed{Time: 1})
	oldState.attestations = []attestationSentState{{
		attestation: &common.Attestation{PubKey: []byte(key), Signature: []byte("old")},
	}}
	ag.priceFeeds[key] = oldState

	deliveryStarted := make(chan struct{})
	allowDelivery := make(chan struct{})
	grpcClient.sendQuorumPriceFeedBatchFunc = func(
		_ context.Context,
		_ *common.QuorumPriceFeedBatch,
		_ ...grpc.CallOption,
	) (*ebifrost.SendQuorumPriceFeedBatchResult, error) {
		close(deliveryStarted)
		<-allowDelivery
		return &ebifrost.SendQuorumPriceFeedBatchResult{}, nil
	}
	deliveryDone := make(chan struct{})
	go func() {
		defer close(deliveryDone)
		ag.sendPriceFeedAttestationsToThornode(context.Background())
	}()
	select {
	case <-deliveryStarted:
	case <-time.After(time.Second):
		t.Fatal("price-feed delivery did not start")
	}

	updated := make(chan struct{})
	go func() {
		newState := ag.priceFeedsPool.NewAttestationState(&common.PriceFeed{Time: 2})
		newState.attestations = []attestationSentState{{
			attestation: &common.Attestation{PubKey: []byte(key), Signature: []byte("new")},
		}}
		ag.mu.Lock()
		ag.priceFeeds[key] = newState
		ag.mu.Unlock()
		close(updated)
	}()
	select {
	case <-updated:
	case <-time.After(time.Second):
		close(allowDelivery)
		t.Fatal("blocked price-feed gRPC held the global state lock")
	}
	close(allowDelivery)
	select {
	case <-deliveryDone:
	case <-time.After(time.Second):
		t.Fatal("price-feed delivery did not finish")
	}

	ag.mu.Lock()
	state := ag.priceFeeds[key]
	require.NotNil(t, state)
	state.mu.Lock()
	ag.mu.Unlock()
	defer state.mu.Unlock()
	assert.EqualValues(t, 2, state.Item.Time)
	assert.Equal(t, []byte("new"), state.attestations[0].attestation.Signature)
}

func TestConcurrentFirstInsertPublishesOneVerifiedState(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	msg := signedIntegrityObservedTx(t, signer, integrityObservedTx("concurrent-first", "=:THOR.RUNE"), true, false)

	originalVerify := verifySignature
	var verifications atomic.Int64
	verifySignature = func(signBz, signature, attester []byte) error {
		verifications.Add(1)
		return originalVerify(signBz, signature, attester)
	}
	defer func() {
		verifySignature = originalVerify
	}()

	const concurrency = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ag.handleObservedTxAttestation(context.Background(), msg)
		}()
	}
	close(start)
	wg.Wait()

	require.Len(t, ag.observedTxs, 1)
	for _, state := range ag.observedTxs {
		require.Equal(t, 1, state.AttestationCount())
	}
	require.GreaterOrEqual(t, verifications.Load(), int64(1))
	require.LessOrEqual(t, verifications.Load(), int64(concurrency), "only concurrent first candidates may repeat signature work")
}

func TestFirstSignatureVerificationDoesNotHoldStateMapLock(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	msg := signedIntegrityObservedTx(t, signer, integrityObservedTx("unlocked-first-verify", "=:THOR.RUNE"), true, false)

	originalVerify := verifySignature
	verificationStarted := make(chan struct{})
	allowVerification := make(chan struct{})
	var once sync.Once
	verifySignature = func(signBz, signature, attester []byte) error {
		once.Do(func() { close(verificationStarted) })
		<-allowVerification
		return originalVerify(signBz, signature, attester)
	}
	defer func() { verifySignature = originalVerify }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ag.handleObservedTxAttestation(context.Background(), msg)
	}()
	select {
	case <-verificationStarted:
	case <-time.After(time.Second):
		t.Fatal("signature verification did not start")
	}

	stateCountWhileVerifying := make(chan int, 1)
	go func() {
		ag.mu.Lock()
		stateCount := len(ag.observedTxs)
		ag.mu.Unlock()
		stateCountWhileVerifying <- stateCount
	}()
	select {
	case stateCount := <-stateCountWhileVerifying:
		require.Zero(t, stateCount, "state published before signature verification completed")
	case <-time.After(time.Second):
		close(allowVerification)
		t.Fatal("signature verification held the global state-map lock")
	}
	close(allowVerification)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("attestation insertion did not finish")
	}
	require.Len(t, ag.observedTxs, 1)
}

func TestAttestationWorkAndRetentionAtDesiredValidatorSet(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	desiredValidatorSet := int(constants.NewConstantValue().GetInt64Value(constants.DesiredValidatorSet))
	require.Positive(t, desiredValidatorSet)
	validators := make([]*secp256k1.PrivKey, 0, desiredValidatorSet)
	for range desiredValidatorSet {
		validators = append(validators, secp256k1.GenPrivKey())
	}
	setIntegrityActiveValidators(t, ag, validators...)
	obsTx := integrityObservedTx("validator-bound", "=:THOR.RUNE")
	messages := make([]common.AttestTx, 0, desiredValidatorSet)
	for _, validator := range validators {
		messages = append(messages, signedIntegrityObservedTx(t, validator, obsTx, true, false))
	}

	originalVerify := verifySignature
	var verifications atomic.Int64
	verifySignature = func(signBz, signature, attester []byte) error {
		verifications.Add(1)
		return originalVerify(signBz, signature, attester)
	}
	defer func() {
		verifySignature = originalVerify
	}()

	for _, msg := range messages {
		ag.handleObservedTxAttestation(context.Background(), msg)
	}
	require.Len(t, ag.observedTxs, 1)
	require.EqualValues(t, desiredValidatorSet, verifications.Load())
	for _, state := range ag.observedTxs {
		require.Equal(t, desiredValidatorSet, state.AttestationCount())
	}

	for _, msg := range messages {
		ag.handleObservedTxAttestation(context.Background(), msg)
	}
	require.EqualValues(t, desiredValidatorSet, verifications.Load(), "duplicate replay must do zero additional signature checks")
	require.Len(t, ag.observedTxs, 1, "one canonical payload retains one bucket at the desired validator-set size")
}

func TestLegacyEmptyStateExpiresAndIsPruned(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.config.ObserveReconcileInterval = 5 * time.Millisecond
	ag.config.NonQuorumTimeout = 10 * time.Millisecond
	ag.config.AskPeersDelay = time.Hour
	obsTx := integrityObservedTx("legacy-empty", "=:THOR.RUNE")
	state := ag.observedTxsPool.NewAttestationState(&attestableObservedTx{ObservedTx: &obsTx, inbound: true})
	state.firstAttestationObserved = time.Now().Add(-time.Hour)
	ag.observedTxs[txKey{ID: "legacy-empty"}] = state

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ag.Start(ctx)
	}()
	require.Eventually(t, func() bool {
		ag.mu.Lock()
		defer ag.mu.Unlock()
		return len(ag.observedTxs) == 0
	}, time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("attestation gossip did not stop")
	}
}

func TestRestartTransferIsIdempotentAndPayloadExact(t *testing.T) {
	sender, _, _, _, _, _ := setupTestGossip(t)
	receiver, _, _, _, _, _ := setupTestGossip(t)
	first := secp256k1.GenPrivKey()
	second := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, sender, first, second)
	setIntegrityActiveValidators(t, receiver, first, second)
	obsTx := integrityObservedTx("restart-transfer", "=:THOR.RUNE")
	firstMsg := signedIntegrityObservedTx(t, first, obsTx, true, false)
	secondMsg := signedIntegrityObservedTx(t, second, obsTx, true, false)
	sender.handleObservedTxAttestation(context.Background(), firstMsg)
	sender.handleObservedTxAttestation(context.Background(), secondMsg)

	stateDump := common.QuorumState{QuoTxs: []*common.QuorumTx{{
		ObsTx: obsTx, Inbound: true,
		Attestations: []*common.Attestation{firstMsg.Attestation, secondMsg.Attestation},
	}}}
	receiver.processAttestationStateBatch(log.Logger, stateDump)
	receiver.processAttestationStateBatch(log.Logger, stateDump)
	require.Len(t, receiver.observedTxs, 1)
	for _, state := range receiver.observedTxs {
		require.Equal(t, 2, state.AttestationCount())
	}

	mutated := obsTx
	mutated.Tx.Memo = fmt.Sprintf("%s:mutated", obsTx.Tx.Memo)
	mutatedDump := common.QuorumState{QuoTxs: []*common.QuorumTx{{
		ObsTx: mutated, Inbound: true,
		Attestations: []*common.Attestation{firstMsg.Attestation},
	}}}
	receiver.processAttestationStateBatch(log.Logger, mutatedDump)
	require.Len(t, receiver.observedTxs, 1, "a transferred signature must not validate against a mutated payload")
}
