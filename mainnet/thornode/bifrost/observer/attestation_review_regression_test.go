package observer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

func signReviewItem(t *testing.T, signer *secp256k1.PrivKey, item AttestableItem) *common.Attestation {
	t.Helper()
	payload, err := item.GetSignablePayload()
	require.NoError(t, err)
	signature, err := signer.Sign(payload)
	require.NoError(t, err)
	return &common.Attestation{PubKey: signer.PubKey().Bytes(), Signature: signature}
}

func TestSolvencyNoncanonicalIDCannotPoisonHonestQuorum(t *testing.T) {
	for _, ingress := range []string{"live", "restart"} {
		for _, variant := range []string{"different", "case-only"} {
			t.Run(ingress+"/"+variant, func(t *testing.T) {
				ag, _, _, client, _, _ := setupTestGossip(t)
				attacker, first, second := secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
				setIntegrityActiveValidators(t, ag, attacker, first, second)
				honest := common.Solvency{
					Chain: common.BTCChain, Height: 100, PubKey: observerTestPubKey(t, first),
					Coins: common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(100))},
				}
				var err error
				honest.Id, err = honest.Hash()
				require.NoError(t, err)
				forged := honest
				forged.Id = common.TxID(observerTestHash("forged-solvency"))
				if variant == "case-only" {
					forged.Id = common.TxID(strings.ToLower(honest.Id.String()))
				}
				require.NotEqual(t, honest.Id, forged.Id)
				ingest := func(report common.Solvency, signer *secp256k1.PrivKey) {
					msg := common.AttestSolvency{Solvency: &report, Attestation: signReviewItem(t, signer, &report)}
					if ingress == "live" {
						sendIntegrityLiveBatch(t, ag, observerTestPeerID(t, attacker), common.AttestationBatch{AttestSolvencies: []*common.AttestSolvency{&msg}})
					} else {
						ag.processAttestationStateBatch(log.Logger, common.QuorumState{QuoSolvencies: []*common.QuorumSolvency{{Solvency: msg.Solvency, Attestations: []*common.Attestation{msg.Attestation}}}})
					}
				}
				var delivered *common.QuorumSolvency
				client.sendQuorumSolvencyFunc = func(_ context.Context, report *common.QuorumSolvency, _ ...grpc.CallOption) (*ebifrost.SendQuorumSolvencyResult, error) {
					delivered = report
					return &ebifrost.SendQuorumSolvencyResult{}, nil
				}
				ingest(forged, attacker)
				require.Empty(t, ag.solvencies, "a signed ID mismatch must never publish a bucket")
				ingest(honest, first)
				ingest(honest, second)
				require.NotNil(t, delivered)
				require.Equal(t, honest.Id, delivered.Solvency.Id)
				require.Len(t, delivered.Attestations, 2)
			})
		}
	}
}

func TestOrdinaryDeliveryRPCsHaveBoundedDeadlines(t *testing.T) {
	for _, kind := range []string{"observed", "network-fee", "solvency", "errata"} {
		t.Run(kind, func(t *testing.T) {
			ag, _, _, client, _, _ := setupTestGossip(t)
			calls := 0
			check := func(ctx context.Context) error {
				calls++
				deadline, ok := ctx.Deadline()
				require.True(t, ok, "even a background caller must have an RPC deadline")
				require.Positive(t, time.Until(deadline))
				require.LessOrEqual(t, time.Until(deadline), time.Second)
				return errors.New("retryable delivery failure")
			}
			client.sendQuorumTxFunc = func(ctx context.Context, _ *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				return nil, check(ctx)
			}
			client.sendQuorumNetworkFeeFunc = func(ctx context.Context, _ *common.QuorumNetworkFee, _ ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
				return nil, check(ctx)
			}
			client.sendQuorumSolvencyFunc = func(ctx context.Context, _ *common.QuorumSolvency, _ ...grpc.CallOption) (*ebifrost.SendQuorumSolvencyResult, error) {
				return nil, check(ctx)
			}
			client.sendQuorumErrataFunc = func(ctx context.Context, _ *common.QuorumErrataTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumErrataTxResult, error) {
				return nil, check(ctx)
			}
			switch kind {
			case "observed":
				assert.False(t, ag.sendObservedTxAttestationsToThornode(context.Background(), common.ObservedTx{}, nil, true, false))
			case "network-fee":
				assert.False(t, ag.sendNetworkFeeAttestationsToThornode(context.Background(), common.NetworkFee{}, nil))
			case "solvency":
				assert.False(t, ag.sendSolvencyAttestationsToThornode(context.Background(), common.Solvency{}, nil))
			case "errata":
				assert.False(t, ag.sendErrataAttestationsToThornode(context.Background(), common.ErrataTx{}, nil))
			}
			require.Equal(t, 1, calls)
		})
	}
}

type deliveryWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *deliveryWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestDeliveryWaitHonorsCancellation(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	tx := integrityObservedTx("cancel-delivery-wait", "=:THOR.RUNE")
	key := mustObservedTxKey(t, tx, true, false)
	started, release, ownerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }); <-ownerDone })
	client.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		close(started)
		<-release
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	msg := signedIntegrityObservedTx(t, signer, tx, true, false)
	go func() {
		defer close(ownerDone)
		ag.handleActiveObservedTxAttestation(context.Background(), msg)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("owner delivery did not start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitCtx := &deliveryWaitContext{Context: ctx, waiting: make(chan struct{})}
	waiterDone := make(chan struct{})
	go func() { defer close(waiterDone); ag.deliverObservedTxAttestations(waitCtx, key, true) }()
	t.Cleanup(func() { unblock.Do(func() { close(release) }); <-waiterDone })
	select {
	case <-waitCtx.waiting:
	case <-time.After(time.Second):
		t.Fatal("second delivery did not enter the cancelable wait")
	}
	cancel()
	select {
	case <-waiterDone:
	case <-time.After(time.Second):
		t.Fatal("cancelled delivery is still waiting for another caller's RPC")
	}
	ag.mu.Lock()
	state := ag.observedTxs[key]
	state.mu.Lock()
	ag.mu.Unlock()
	assert.Equal(t, 1, state.UnsentCount())
	assert.NotNil(t, state.deliveryDone, "cancelling a waiter must not release the owner")
	state.mu.Unlock()
}

func TestPriceFeedReceivedDuringDeliveryIsAutomaticallySent(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	ag.priceFeeds = make(map[string]*AttestationState[*common.PriceFeed])
	ag.priceFeedsPool = NewAttestationStatePool[*common.PriceFeed]()
	ag.priceFeedsDelay = NewDelay()
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	sent := make(chan int64, 4)
	var calls atomic.Int32
	client.sendQuorumPriceFeedBatchFunc = func(ctx context.Context, batch *common.QuorumPriceFeedBatch, _ ...grpc.CallOption) (*ebifrost.SendQuorumPriceFeedBatchResult, error) {
		sent <- batch.QuorumPriceFeeds[0].PriceFeed.Time
		if calls.Add(1) == 1 {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &ebifrost.SendQuorumPriceFeedBatchResult{}, nil
	}
	queue := func(timestamp int64) {
		feed := &common.PriceFeed{Time: timestamp}
		ag.handleActivePriceFeedAttestation(ctx, common.AttestPriceFeed{PriceFeed: feed, Attestation: signReviewItem(t, signer, feed)})
	}
	queue(1)
	select {
	case got := <-sent:
		require.EqualValues(t, 1, got)
	case <-time.After(time.Second):
		t.Fatal("first price feed was not sent")
	}
	queue(2)
	unblock.Do(func() { close(release) })
	select {
	case got := <-sent:
		require.EqualValues(t, 2, got)
	case <-time.After(time.Second):
		t.Fatal("newer price feed was retained without scheduling delivery")
	}
	require.Eventually(t, func() bool { return !ag.priceFeedsDelay.IsRunning() }, time.Second, time.Millisecond)
}

func TestOrdinaryDeliveryTimeoutRetainsEvidenceForRetry(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	item := &common.NetworkFee{Chain: common.BTCChain, Height: 100, TransactionSize: 250, TransactionRate: 10}
	msg := common.AttestNetworkFee{NetworkFee: item, Attestation: signReviewItem(t, signer, item)}
	client.sendQuorumNetworkFeeFunc = func(ctx context.Context, quorum *common.QuorumNetworkFee, _ ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// A caller's shorter deadline must take precedence over the RPC default.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	ag.handleActiveNetworkFeeAttestation(ctx, msg)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	state := ag.networkFees[*item]
	require.NotNil(t, state)
	require.Equal(t, 1, state.UnsentCount())
	require.True(t, state.lastAttestationsSent.IsZero())
	require.True(t, state.quorumAttestationsSent.IsZero())
	require.Nil(t, state.deliveryDone)
	client.sendQuorumNetworkFeeFunc = func(_ context.Context, quorum *common.QuorumNetworkFee, _ ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
		require.Equal(t, []*common.Attestation{msg.Attestation}, quorum.Attestations)
		return &ebifrost.SendQuorumNetworkFeeResult{}, nil
	}
	ag.handleActiveNetworkFeeAttestation(context.Background(), msg)
	require.Zero(t, state.UnsentCount())
	require.False(t, state.quorumAttestationsSent.IsZero())
}

func TestPriceFeedFailureRetriesWithoutNewUpdate(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempted := make(chan time.Time, 4)
	var calls atomic.Int32
	client.sendQuorumPriceFeedBatchFunc = func(_ context.Context, batch *common.QuorumPriceFeedBatch, _ ...grpc.CallOption) (*ebifrost.SendQuorumPriceFeedBatchResult, error) {
		assert.EqualValues(t, 1, batch.QuorumPriceFeeds[0].PriceFeed.Time)
		attempted <- time.Now()
		if calls.Add(1) == 1 {
			return nil, errors.New("temporary price delivery failure")
		}
		return &ebifrost.SendQuorumPriceFeedBatchResult{}, nil
	}
	item := &common.PriceFeed{Time: 1}
	ag.handleActivePriceFeedAttestation(ctx, common.AttestPriceFeed{PriceFeed: item, Attestation: signReviewItem(t, signer, item)})
	var first time.Time
	select {
	case first = <-attempted:
	case <-time.After(time.Second):
		t.Fatal("first attempt did not start")
	}
	ag.mu.Lock()
	assert.Len(t, ag.priceFeeds, 1, "failed evidence must remain queued")
	ag.mu.Unlock()
	select {
	case second := <-attempted:
		require.GreaterOrEqual(t, second.Sub(first), time.Second, "retries must be bounded")
	case <-time.After(3 * time.Second):
		t.Fatal("failed price feed did not retry automatically")
	}
	require.Eventually(t, func() bool { return !ag.priceFeedsDelay.IsRunning() }, time.Second, time.Millisecond)
	ag.mu.Lock()
	assert.Empty(t, ag.priceFeeds)
	ag.mu.Unlock()
}

func TestPriceFeedCancellationReleasesWorker(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	signer := secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	queue := func(ctx context.Context, timestamp int64) {
		feed := &common.PriceFeed{Time: timestamp}
		ag.handleActivePriceFeedAttestation(ctx, common.AttestPriceFeed{PriceFeed: feed, Attestation: signReviewItem(t, signer, feed)})
	}
	queue(cancelled, 1)
	require.Eventually(t, func() bool { return !ag.priceFeedsDelay.IsRunning() }, time.Second, time.Millisecond)
	sent := make(chan int64, 1)
	client.sendQuorumPriceFeedBatchFunc = func(_ context.Context, batch *common.QuorumPriceFeedBatch, _ ...grpc.CallOption) (*ebifrost.SendQuorumPriceFeedBatchResult, error) {
		sent <- batch.QuorumPriceFeeds[0].PriceFeed.Time
		return &ebifrost.SendQuorumPriceFeedBatchResult{}, nil
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	queue(ctx, 2)
	select {
	case timestamp := <-sent:
		require.EqualValues(t, 2, timestamp)
	case <-time.After(time.Second):
		t.Fatal("cancelled worker prevented a subsequent price delivery")
	}
	require.Eventually(t, func() bool { return !ag.priceFeedsDelay.IsRunning() }, time.Second, time.Millisecond)
}

func TestPriceFeedPruningKeepsRecentPendingUpdate(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	now := time.Now()
	old := ag.priceFeedsPool.NewAttestationState(&common.PriceFeed{Time: 1})
	old.firstAttestationObserved = now.Add(-ag.config.ObserveReconcileInterval)
	recent := ag.priceFeedsPool.NewAttestationState(&common.PriceFeed{Time: 2})
	recent.firstAttestationObserved = now.Add(-time.Millisecond)
	ag.priceFeeds["old"], ag.priceFeeds["recent"] = old, recent
	ag.mu.Lock()
	ag.pruneExpiredPriceFeedsLocked(now)
	assert.NotContains(t, ag.priceFeeds, "old")
	assert.Same(t, recent, ag.priceFeeds["recent"], "a reconciliation tick must preserve an update awaiting the next batch")
	assert.Nil(t, old.Item, "expired state is returned to the pool")
	ag.pruneExpiredPriceFeedsLocked(now.Add(ag.config.ObserveReconcileInterval))
	assert.Empty(t, ag.priceFeeds, "unsent prices still have a bounded lifetime")
	ag.mu.Unlock()
}
