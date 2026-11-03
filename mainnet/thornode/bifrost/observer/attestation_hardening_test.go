package observer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/libp2p/go-libp2p-core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

func TestInFlightAttestationStateIsNotPooled(t *testing.T) {
	for _, removal := range []string{"churn", "expiry"} {
		for _, kind := range []string{"observed", "network-fee", "solvency", "errata"} {
			t.Run(removal+"/"+kind, func(t *testing.T) {
				ag, _, _, _, _, _ := setupTestGossip(t)
				switch kind {
				case "observed":
					tx := integrityObservedTx("pinned-observed", "=:THOR.RUNE")
					key := mustObservedTxKey(t, tx, true, false)
					exercisePinnedAttestationState(t, ag, removal, ag.observedTxs, ag.observedTxsPool, key, &attestableObservedTx{ObservedTx: &tx, inbound: true}, func(ctx context.Context) { ag.deliverObservedTxAttestations(ctx, key, true) })
				case "network-fee":
					item := &common.NetworkFee{Chain: common.BTCChain, Height: 100, TransactionSize: 250, TransactionRate: 10}
					exercisePinnedAttestationState(t, ag, removal, ag.networkFees, ag.networkFeesPool, *item, item, func(ctx context.Context) { ag.deliverNetworkFeeAttestations(ctx, *item, true) })
				case "solvency":
					item := &common.Solvency{Chain: common.BTCChain, Height: 100, PubKey: common.PubKey("pinned-vault"), Coins: common.Coins{common.NewCoin(common.BTCAsset, cosmos.NewUint(1))}}
					var err error
					item.Id, err = item.Hash()
					require.NoError(t, err)
					exercisePinnedAttestationState(t, ag, removal, ag.solvencies, ag.solvenciesPool, item.Id, item, func(ctx context.Context) { ag.deliverSolvencyAttestations(ctx, item.Id, true) })
				case "errata":
					item := &common.ErrataTx{Chain: common.BTCChain, Id: common.TxID(observerTestHash("pinned-errata"))}
					exercisePinnedAttestationState(t, ag, removal, ag.errataTxs, ag.errataTxsPool, *item, item, func(ctx context.Context) { ag.deliverErrataAttestations(ctx, *item, true) })
				}
			})
		}
	}
}

func exercisePinnedAttestationState[K comparable, T AttestableItem](t *testing.T, ag *AttestationGossip, removal string, states map[K]*AttestationState[T], pool *AttestationStatePool[T], key K, item T, deliver func(context.Context)) {
	t.Helper()
	client, ok := ag.grpcClient.(*MockGRPCClient)
	require.True(t, ok, "test gossip must use MockGRPCClient")
	signer, replacementSigner := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	setIntegrityActiveValidators(t, ag, signer)
	state := pool.NewAttestationState(item)
	require.NoError(t, state.AddAttestation(signReviewItem(t, signer, item)))
	state.firstAttestationObserved = time.Now().Add(-time.Hour)
	observedAt := state.firstAttestationObserved
	states[key] = state

	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }); <-done })
	// Hold the RPC beyond either removal path, even if the caller times out.
	block := func() { close(started); <-release }
	client.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		block()
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	client.sendQuorumNetworkFeeFunc = func(context.Context, *common.QuorumNetworkFee, ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
		block()
		return &ebifrost.SendQuorumNetworkFeeResult{}, nil
	}
	client.sendQuorumSolvencyFunc = func(context.Context, *common.QuorumSolvency, ...grpc.CallOption) (*ebifrost.SendQuorumSolvencyResult, error) {
		block()
		return &ebifrost.SendQuorumSolvencyResult{}, nil
	}
	client.sendQuorumErrataFunc = func(context.Context, *common.QuorumErrataTx, ...grpc.CallOption) (*ebifrost.SendQuorumErrataTxResult, error) {
		block()
		return &ebifrost.SendQuorumErrataTxResult{}, nil
	}
	go func() { defer close(done); deliver(context.Background()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("delivery did not start")
	}
	if removal == "churn" {
		setIntegrityActiveValidators(t, ag, replacementSigner)
	} else {
		ag.config.ObserveReconcileInterval = 5 * time.Millisecond
		ag.config.NonQuorumTimeout = time.Minute
		ag.config.AskPeersDelay = time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { defer close(stopped); ag.Start(ctx) }()
		removed := assert.Eventually(t, func() bool {
			ag.mu.Lock()
			defer ag.mu.Unlock()
			return len(states) == 0
		}, time.Second, time.Millisecond)
		cancel()
		<-stopped // Wait for the entire pruning pass, including its pooling decision.
		require.True(t, removed)
	}
	require.Empty(t, states)
	state.mu.Lock()
	assert.Equal(t, item, state.Item, "PutAttestationState would clear the in-flight item")
	assert.Equal(t, observedAt, state.firstAttestationObserved)
	assert.NotNil(t, state.deliveryDone)
	state.mu.Unlock()

	// Reuse the same key for different evidence while the old snapshot is away.
	replacement := pool.NewAttestationState(item)
	require.NotSame(t, state, replacement)
	require.NoError(t, replacement.AddAttestation(signReviewItem(t, replacementSigner, item)))
	ag.mu.Lock()
	states[key] = replacement
	ag.mu.Unlock()
	unblock.Do(func() { close(release) })
	<-done
	assert.Nil(t, state.deliveryDone)
	assert.Equal(t, 1, replacement.UnsentCount(), "the old RPC must not mark replacement evidence sent")
}

type failingActiveValidatorBridge struct{ thorclient.ThorchainBridge }

func (failingActiveValidatorBridge) FetchActiveNodes() ([]common.PubKey, error) {
	return nil, errors.New("active-validator endpoint unavailable")
}

func TestActiveValidatorRefreshMetrics(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.m = &metrics.Metrics{}
	failures := ag.m.GetCounter(metrics.ActiveValidatorRefreshFailures)
	lastSuccess := ag.m.GetGauge(metrics.LastActiveValidatorRefresh)
	initialFailures := testutil.ToFloat64(failures)
	signer := secp256k1.GenPrivKey()
	pub := observerTestPubKey(t, signer)
	for _, snapshot := range []common.PubKeys{{pub}, {pub}, {}} {
		lastSuccess.Set(0)
		ag.setActiveValidators(snapshot)
		require.InDelta(t, float64(time.Now().Unix()), testutil.ToFloat64(lastSuccess), 2, "changed, unchanged and empty refreshes must all report success")
	}
	setIntegrityActiveValidators(t, ag, signer)
	tx := integrityObservedTx("refresh-health", "=:THOR.RUNE")
	ag.handleActiveObservedTxAttestation(context.Background(), signedIntegrityObservedTx(t, signer, tx, true, false))
	previous := testutil.ToFloat64(lastSuccess)
	invalidCurve, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, &secp256k1.PubKey{Key: make([]byte, 33)})
	require.NoError(t, err)
	for i, invalid := range []common.PubKey{"invalid-bech32", common.PubKey(invalidCurve)} {
		ag.setActiveValidators(common.PubKeys{pub, invalid})
		require.Equal(t, initialFailures+float64(i+1), testutil.ToFloat64(failures))
		require.Equal(t, previous, testutil.ToFloat64(lastSuccess))
		require.Equal(t, 1, ag.activeValidatorCount())
		require.Len(t, ag.observedTxs, 1)
	}
	o := Observer{logger: log.Logger, thorchainBridge: failingActiveValidatorBridge{}, attestationGossip: ag}
	o.sendDeck(context.Background())
	require.Equal(t, initialFailures+3, testutil.ToFloat64(failures))
	require.Equal(t, previous, testutil.ToFloat64(lastSuccess))
	require.Equal(t, 1, ag.activeValidatorCount())
	require.Len(t, ag.observedTxs, 1)
}

func TestActiveAttestationFilterUsesOnlyItsSnapshot(t *testing.T) {
	active, inactive := secp256k1.GenPrivKey(), secp256k1.GenPrivKey()
	parsed, err := btcec.ParsePubKey(active.PubKey().Bytes())
	require.NoError(t, err)
	activeID, inactiveID := observerTestPeerID(t, active), observerTestPeerID(t, inactive)
	first := activeAttestationFilter(map[peer.ID]bool{activeID: true})
	second := activeAttestationFilter(map[peer.ID]bool{inactiveID: true})
	for i := 0; i < 5; i++ {
		for _, tc := range []struct {
			att                   *common.Attestation
			wantFirst, wantSecond bool
		}{
			{&common.Attestation{PubKey: active.PubKey().Bytes()}, true, false},
			{&common.Attestation{PubKey: parsed.SerializeUncompressed()}, true, false},
			{&common.Attestation{PubKey: inactive.PubKey().Bytes()}, false, true},
			{&common.Attestation{PubKey: []byte("malformed")}, false, false},
			{nil, false, false},
		} {
			assert.Equal(t, tc.wantFirst, first(tc.att))
			assert.Equal(t, tc.wantSecond, second(tc.att))
		}
	}
}

// Compare the original per-vote conversion with the sweep-local cache at a
// realistic validator count. All votes survive so each sweep sees identical data.
func BenchmarkPruneInactiveAttestationStates(b *testing.B) {
	active := make(map[peer.ID]bool)
	votes := make([]attestationSentState, 95)
	for i := range votes {
		pub := secp256k1.GenPrivKey().PubKey().Bytes()
		att := &common.Attestation{PubKey: pub}
		id, err := attestationSignerPeer(att)
		require.NoError(b, err)
		active[id] = true
		votes[i] = attestationSentState{attestation: att}
	}
	for _, buckets := range []int{1, 1000} {
		states := make(map[int]*AttestationState[*common.NetworkFee], buckets)
		for i := 0; i < buckets; i++ {
			states[i] = &AttestationState[*common.NetworkFee]{attestations: append([]attestationSentState(nil), votes...)}
		}
		for _, cached := range []bool{false, true} {
			b.Run(fmt.Sprintf("buckets=%d/cached=%t", buckets, cached), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					isActive := func(att *common.Attestation) bool {
						id, err := attestationSignerPeer(att)
						return err == nil && active[id]
					}
					if cached {
						isActive = activeAttestationFilter(active)
					}
					pruneInactiveAttestationStates(states, nil, isActive)
				}
			})
		}
	}
}
