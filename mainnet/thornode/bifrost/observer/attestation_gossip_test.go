package observer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/monero/sidecar"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/libp2p/go-libp2p-core/network"
	"github.com/libp2p/go-libp2p-core/peer"
	"github.com/libp2p/go-libp2p-core/protocol"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"gitlab.com/thorchain/thornode/v3/bifrost/p2p"
	"gitlab.com/thorchain/thornode/v3/bifrost/p2p/conversion"
	tctypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

// TestLogWriter is a custom writer that writes to testing.T.Log
type TestLogWriter struct {
	t *testing.T
}

// Write implements the io.Writer interface
func (w TestLogWriter) Write(p []byte) (n int, err error) {
	w.t.Log(string(p))
	return len(p), nil
}

func getTestLogger(t *testing.T) zerolog.Logger {
	// Create a writer that writes to testing.T.Log
	writer := TestLogWriter{t: t}

	// Set up a pretty console writer for readable test output
	consoleWriter := zerolog.ConsoleWriter{
		Out:     writer,
		NoColor: false, // Set to true if you don't want colors
	}

	// Create a logger with the test writer
	return zerolog.New(consoleWriter).
		Level(zerolog.DebugLevel). // Use debug level for tests
		With().
		Timestamp().
		Caller(). // Include caller information
		Logger()
}

// setupTestGossip sets up a test instance of AttestationGossip with mocked dependencies
func setupTestGossip(t *testing.T) (*AttestationGossip, *MockHost, *MockKeys, *MockGRPCClient, *MockThorchainBridge, *MockEventClient) {
	privKey := secp256k1.GenPrivKey()
	keys := &MockKeys{
		privKey: privKey,
	}

	pubkey2 := thorchain.GetRandomPubKey()
	pubkey3 := thorchain.GetRandomPubKey()

	// derive peer IDs
	peer1, err := conversion.GetPeerIDFromSecp256PubKey(privKey.PubKey().Bytes())
	require.NoError(t, err)
	pubkey2Bz, err := cosmos.GetPubKeyFromBech32(cosmos.Bech32PubKeyTypeAccPub, pubkey2.String())
	require.NoError(t, err)
	peer2, err := conversion.GetPeerIDFromSecp256PubKey(pubkey2Bz.Bytes())
	require.NoError(t, err)
	pubkey3Bz, err := cosmos.GetPubKeyFromBech32(cosmos.Bech32PubKeyTypeAccPub, pubkey3.String())
	require.NoError(t, err)
	peer3, err := conversion.GetPeerIDFromSecp256PubKey(pubkey3Bz.Bytes())
	require.NoError(t, err)

	peers := []peer.ID{peer1, peer2, peer3}
	host := NewMockHost(peers)

	pubKey, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey.PubKey())
	require.NoError(t, err)

	grpcClient := &MockGRPCClient{
		sendQuorumTxFunc: func(ctx context.Context, tx *common.QuorumTx, opts ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
			return &ebifrost.SendQuorumTxResult{}, nil
		},
		sendQuorumNetworkFeeFunc: func(ctx context.Context, quorumNetworkFee *common.QuorumNetworkFee, opts ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
			return &ebifrost.SendQuorumNetworkFeeResult{}, nil
		},
		sendQuorumSolvencyFunc: func(ctx context.Context, quorumSolvency *common.QuorumSolvency, opts ...grpc.CallOption) (*ebifrost.SendQuorumSolvencyResult, error) {
			return &ebifrost.SendQuorumSolvencyResult{}, nil
		},
		sendQuorumErrataFunc: func(ctx context.Context, quorumErrata *common.QuorumErrataTx, opts ...grpc.CallOption) (*ebifrost.SendQuorumErrataTxResult, error) {
			return &ebifrost.SendQuorumErrataTxResult{}, nil
		},
	}

	bridge := &MockThorchainBridge{}

	eventClient := NewMockEventClient()

	// Create config
	cfg := config.BifrostAttestationGossipConfig{
		ObserveReconcileInterval:   1 * time.Second,
		LateObserveTimeout:         2 * time.Minute,
		NonQuorumTimeout:           10 * time.Hour,
		MinTimeBetweenAttestations: 10 * time.Second,
		AskPeers:                   2,
		AskPeersDelay:              1 * time.Second,
		MaxBatchSize:               100,
		BatchInterval:              100 * time.Millisecond,
	}

	batcher := NewAttestationBatcher(NewMockHost(peers), getTestLogger(t), nil, 1*time.Second, 100, 10*time.Second, 4)

	// Create the attestation gossip directly without calling NewAttestationGossip
	ag := &AttestationGossip{
		// Generic gossip fixtures opt out explicitly. Canonical-gate tests wire
		// their validator, and missing-hook tests remove this fixture override.
		observationValidationRequired: func(common.Chain) bool { return false },
		logger:                        getTestLogger(t),
		host:                          host,
		privKey:                       privKey,
		pubKey:                        privKey.PubKey().Bytes(),
		grpcClient:                    grpcClient,
		config:                        cfg,
		bridge:                        bridge,
		eventClient:                   eventClient,
		batcher:                       batcher,

		observedTxs:                make(map[txKey]*AttestationState[*attestableObservedTx]),
		networkFees:                make(map[common.NetworkFee]*AttestationState[*common.NetworkFee]),
		solvencies:                 make(map[common.TxID]*AttestationState[*common.Solvency]),
		errataTxs:                  make(map[common.ErrataTx]*AttestationState[*common.ErrataTx]),
		priceFeeds:                 make(map[string]*AttestationState[*common.PriceFeed]),
		priceFeedsDelay:            NewDelay(),
		authorizedXMRSpentRefs:     make(map[xmrSpentRefsConflictKey]*xmrSpentRefsConflictEntry),
		applySpentRefsSem:          make(chan struct{}, 16),
		applyCommittedSpentRefsSem: make(chan struct{}, 4),

		observedTxsPool: NewAttestationStatePool[*attestableObservedTx](),
		networkFeesPool: NewAttestationStatePool[*common.NetworkFee](),
		solvenciesPool:  NewAttestationStatePool[*common.Solvency](),
		errataTxsPool:   NewAttestationStatePool[*common.ErrataTx](),
		priceFeedsPool:  NewAttestationStatePool[*common.PriceFeed](),

		peerMgr: newPeerManager(getTestLogger(t), 2),
	}

	// Set active validators
	ag.setActiveValidators([]common.PubKey{common.PubKey(pubKey), pubkey2, pubkey3})
	storage, tempDir := setupTestDB(t)
	t.Cleanup(func() { cleanupTestDB(t, storage, tempDir) })
	ag.SetObserverStorage(storage)

	return ag, host, keys, grpcClient, bridge, eventClient
}

// TestNormalizeConfig tests the config normalization function
func TestNormalizeConfig(t *testing.T) {
	t.Run("uses defaults for empty config", func(t *testing.T) {
		config := config.BifrostAttestationGossipConfig{}
		normalizeConfig(&config)

		assert.Equal(t, defaultObserveReconcileInterval, config.ObserveReconcileInterval)
		assert.Equal(t, defaultLateObserveTimeout, config.LateObserveTimeout)
		assert.Equal(t, defaultNonQuorumTimeout, config.NonQuorumTimeout)
		assert.Equal(t, defaultMinTimeBetweenAttestations, config.MinTimeBetweenAttestations)
		assert.Equal(t, defaultAskPeers, config.AskPeers)
		assert.Equal(t, defaultAskPeersDelay, config.AskPeersDelay)
	})

	t.Run("respects provided values", func(t *testing.T) {
		config := config.BifrostAttestationGossipConfig{
			ObserveReconcileInterval:   30 * time.Second,
			LateObserveTimeout:         10 * time.Minute,
			NonQuorumTimeout:           1 * time.Hour,
			MinTimeBetweenAttestations: 60 * time.Second,
			AskPeers:                   5,
			AskPeersDelay:              30 * time.Second,
		}
		normalizeConfig(&config)

		assert.Equal(t, 30*time.Second, config.ObserveReconcileInterval)
		assert.Equal(t, 10*time.Minute, config.LateObserveTimeout)
		assert.Equal(t, 1*time.Hour, config.NonQuorumTimeout)
		assert.Equal(t, 60*time.Second, config.MinTimeBetweenAttestations)
		assert.Equal(t, 5, config.AskPeers)
		assert.Equal(t, 30*time.Second, config.AskPeersDelay)
	})
}

// TestActiveValidatorCount tests the active validator count functions
func TestActiveValidatorCount(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)

	// Test initial value
	count := ag.activeValidatorCount()
	assert.Equal(t, 3, count)

	privKey1 := secp256k1.GenPrivKey()
	privKey2 := secp256k1.GenPrivKey()
	privKey3 := secp256k1.GenPrivKey()

	pub1, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey1.PubKey())
	require.NoError(t, err)
	pub2, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey2.PubKey())
	require.NoError(t, err)

	// Test setting a new value
	ag.setActiveValidators([]common.PubKey{common.PubKey(pub1), common.PubKey(pub2)})
	count = ag.activeValidatorCount()
	assert.Equal(t, 2, count)

	peer1, err := conversion.GetPeerIDFromSecp256PubKey(privKey1.PubKey().Bytes())
	require.NoError(t, err)
	peer2, err := conversion.GetPeerIDFromSecp256PubKey(privKey2.PubKey().Bytes())
	require.NoError(t, err)
	peer3, err := conversion.GetPeerIDFromSecp256PubKey(privKey3.PubKey().Bytes())
	require.NoError(t, err)

	// Test isActiveValidator function
	assert.True(t, ag.isActiveValidator(peer1))
	assert.True(t, ag.isActiveValidator(peer2))
	assert.False(t, ag.isActiveValidator(peer3))
}

// TestAttestObservedTx tests attesting to an observed transaction
func TestAttestObservedTx(t *testing.T) {
	// Disable deadline application during tests
	originalApplyDeadline := p2p.ApplyDeadline.Load()
	p2p.ApplyDeadline.Store(false)
	defer func() { p2p.ApplyDeadline.Store(originalApplyDeadline) }()

	ag, host, _, _, _, _ := setupTestGossip(t)

	// Override verifySignature for testing
	origVerifySignature := verifySignature
	defer func() { verifySignature = origVerifySignature }()
	verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
		return nil // Always succeed in tests
	}

	t.Run("successfully attests and sends to peers", func(t *testing.T) {
		// Create a test tx
		tx := &common.ObservedTx{
			Tx: common.Tx{
				ID:    "tx1",
				Chain: common.BSCChain,
			},
		}

		var streamsMu sync.Mutex
		streams := make(map[peer.ID]*streamPair)

		// Mock stream creation
		host.streamFunc = func(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
			if p == host.ID() {
				return nil, errors.New("cannot create stream to self")
			}

			clientToServer := &bytes.Buffer{}
			serverToClient := &bytes.Buffer{}
			pair := &streamPair{
				clientToServer: clientToServer,
				serverToClient: serverToClient,
				peer:           p,
			}

			// Register the stream for later inspection
			streamsMu.Lock()
			streams[p] = pair
			streamsMu.Unlock()

			// Create a stream that writes to clientToServer and reads from serverToClient
			stream := &MockStream{
				reader: serverToClient,
				writer: clientToServer,
				peer:   p,
				mu:     new(sync.Mutex),
			}

			// Set up a goroutine to automatically respond with "done"
			go func() {
				time.Sleep(50 * time.Millisecond)
				// Write "done" using proper protocol format
				lengthBytes := make([]byte, p2p.LengthHeader)
				binary.LittleEndian.PutUint32(lengthBytes, 4) // "done" is 4 bytes
				stream.mu.Lock()
				defer stream.mu.Unlock()
				serverToClient.Write(lengthBytes)
				serverToClient.WriteString("done")
			}()

			return stream, nil
		}

		// Test the function
		err := ag.AttestObservedTx(context.Background(), tx, true, false)
		require.NoError(t, err)

		// Wait a bit for all operations to complete
		time.Sleep(100 * time.Millisecond)

		// Verify the tx was added to observedTxs
		ag.mu.Lock()
		defer ag.mu.Unlock()

		key := mustObservedTxKey(t, *tx, true, false)

		state, exists := ag.observedTxs[key]
		assert.True(t, exists, "Observed tx should be added to the map")

		if exists {
			assert.Equal(t, 1, state.AttestationCount(), "Should have one attestation")
		}
	})
}

// TestAttestObservedTxPropagatesAllowFutureObservation verifies that future
// outbound observations keep their AllowFutureObservation bit when they enter
// gossip state. XMR migration observations rely on this bit staying attached to
// the exact attested payload.
func TestAttestObservedTxPropagatesAllowFutureObservation(t *testing.T) {
	ag, _, _, grpcClient, bridge, _ := setupTestGossip(t)

	ag.avMu.Lock()
	ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
	ag.avMu.Unlock()

	vaultPubKey := thorchain.GetRandomPubKey()
	selfPubKey, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, ag.privKey.PubKey())
	require.NoError(t, err)
	bridge.getKeysignPartyFunc = func(pubKey common.PubKey, blockHeight int64) (common.PubKeys, error) {
		require.Equal(t, vaultPubKey, pubKey)
		return common.PubKeys{common.PubKey(selfPubKey)}, nil
	}

	tx := &common.ObservedTx{
		Tx: common.Tx{
			ID:    "future-observation-tx",
			Chain: common.BTCChain,
		},
		ObservedPubKey: vaultPubKey,
	}

	var sentTx *common.QuorumTx
	grpcClient.sendQuorumTxFunc = func(ctx context.Context, quorumTx *common.QuorumTx, opts ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sentTx = quorumTx
		return &ebifrost.SendQuorumTxResult{}, nil
	}

	err = ag.AttestObservedTx(context.Background(), tx, false, true)
	require.NoError(t, err)

	key := mustObservedTxKey(t, *tx, false, true)

	ag.mu.Lock()
	_, exists := ag.observedTxs[key]
	ag.mu.Unlock()

	assert.True(t, exists, "future observation should use a distinct attestation key")
	require.NotNil(t, sentTx)
	assert.True(t, sentTx.AllowFutureObservation)
	assert.False(t, sentTx.Inbound)
}

// s22aMigrationObservation uses distinct derivable source and target vaults.
func s22aMigrationObservation(t *testing.T) (common.ObservedTx, common.PubKey) {
	t.Helper()
	tx, _ := observerTestXMRPlan(t)
	target := randomXMRObservedPubKey(t)
	address, err := target.GetAddress(common.XMRChain)
	require.NoError(t, err)
	tx.Tx.ToAddress = address
	return tx, target
}

func s22aSignedObservation(t *testing.T, tx common.ObservedTx, inbound, future bool, signer *secp256k1.PrivKey) common.AttestTx {
	t.Helper()
	payload, err := tx.GetSignablePayloadWithInbound(inbound)
	require.NoError(t, err)
	signature, err := signer.Sign(payload)
	require.NoError(t, err)
	return common.AttestTx{
		ObsTx: tx, Inbound: inbound, AllowFutureObservation: future,
		Attestation: &common.Attestation{PubKey: signer.PubKey().Bytes(), Signature: signature},
	}
}

// Pending target credit stays held at the common delivery boundary; confirmed
// credit uses a new signed payload instead of promoting the pending signatures.
func TestS22aXMRMigrationTargetSubmissionDeferral(t *testing.T) {
	for _, future := range []bool{false, true} {
		t.Run(fmt.Sprintf("future=%t", future), func(t *testing.T) {
			ag, _, keys, client, _, _ := setupTestGossip(t)
			ag.setActiveValidators(common.PubKeys{observerTestPubKey(t, keys.privKey)})
			var calls atomic.Int64
			client.sendQuorumTxFunc = func(_ context.Context, sent *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				require.True(t, sent.Inbound)
				require.True(t, sent.ObsTx.IsFinal())
				calls.Add(1)
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			tx, target := s22aMigrationObservation(t)
			tx.ObservedPubKey, tx.SpentOutputRefs = target, nil
			tx.BlockHeight, tx.FinaliseHeight = 100, 110
			require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, future))
			key := mustObservedTxKey(t, tx, true, future)
			require.Contains(t, ag.observedTxs, key)
			require.Zero(t, calls.Load(), "pending target credit cannot reach THORNode")
			ag.deliverObservedTxAttestations(context.Background(), key, false)
			require.Zero(t, calls.Load())
			require.False(t, ag.observedTxs[key].attestations[0].sent)
			tx.BlockHeight = tx.FinaliseHeight
			require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, future))
			require.EqualValues(t, 1, calls.Load())
			require.NotEqual(t, key, mustObservedTxKey(t, tx, true, future))
			ag.deliverObservedTxAttestations(context.Background(), key, true)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// Peer and transferred evidence must preserve ordinary source delivery while
// holding target credit. Late delivery also exercises a bucket without quorum.
func TestS22aMigrationPeerStateAndLateDelivery(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late"} {
		for _, future := range []bool{false, true} {
			for _, form := range []string{"pending-target", "final-target", "pending-source", "instant-source"} {
				t.Run(fmt.Sprintf("%s/future=%t/%s", route, future, form), func(t *testing.T) {
					ag, _, keys, client, _, _ := setupTestGossip(t)
					signers := []*secp256k1.PrivKey{keys.privKey, secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
					members := make(common.PubKeys, 0, len(signers))
					for _, signer := range signers {
						members = append(members, observerTestPubKey(t, signer))
					}
					ag.setActiveValidators(members)
					var delivered atomic.Int64
					seen := make(map[string]bool)
					client.sendQuorumTxFunc = func(_ context.Context, sent *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
						for _, attestation := range sent.Attestations {
							signer := string(attestation.PubKey)
							require.False(t, seen[signer], "an attestation must not be delivered twice")
							seen[signer] = true
						}
						delivered.Add(int64(len(sent.Attestations)))
						require.Equal(t, future, sent.AllowFutureObservation)
						return &ebifrost.SendQuorumTxResult{}, nil
					}
					tx, target := s22aMigrationObservation(t)
					tx.BlockHeight, tx.FinaliseHeight = 100, 110
					inbound := form == "pending-target" || form == "final-target"
					if inbound {
						tx.ObservedPubKey, tx.SpentOutputRefs = target, nil
					}
					if form == "final-target" || form == "instant-source" {
						tx.FinaliseHeight = tx.BlockHeight
					}
					quorum := &common.QuorumTx{ObsTx: tx, Inbound: inbound, AllowFutureObservation: future}
					for _, signer := range signers {
						vote := s22aSignedObservation(t, tx, inbound, future, signer)
						quorum.Attestations = append(quorum.Attestations, vote.Attestation)
						if route == "peer" {
							ag.handleActiveObservedTxAttestation(context.Background(), vote)
						}
					}
					if route == "state-transfer" {
						ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{quorum}})
					}
					key := mustObservedTxKey(t, tx, inbound, future)
					if route == "late" {
						ag.handleActiveObservedTxAttestation(context.Background(), s22aSignedObservation(t, tx, inbound, future, signers[0]))
						require.Zero(t, delivered.Load(), "one vote must not create quorum")
						state := ag.observedTxs[key]
						state.mu.Lock()
						state.firstAttestationObserved = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
						late := state.ShouldSendLate(ag.config.MinTimeBetweenAttestations)
						state.mu.Unlock()
						require.True(t, late)
						ag.deliverObservedTxAttestations(context.Background(), key, false)
					}
					want := int64(len(signers))
					if route == "late" {
						want = 1
					}
					if form == "pending-target" {
						want = 0
					}
					require.Equal(t, want, delivered.Load())
					ag.deliverObservedTxAttestations(context.Background(), key, false)
					require.Equal(t, want, delivered.Load(), "retry must neither release pending credit nor duplicate sent evidence")
				})
			}
		}
	}
}

func TestS22aMigrationDeferralControls(t *testing.T) {
	for _, tc := range []struct {
		chain    common.Chain
		memo     string
		deferred bool
	}{
		{common.XMRChain, "MIGRATE:12", true},
		{common.XMRChain, "migrate:12", true},
		{common.XMRChain, "MIGRATE:bad", true},
		{common.BTCChain, "MIGRATE:12", false},
		{common.XMRChain, "RAGNAROK:12", false},
		{common.XMRChain, "CONSOLIDATE", false},
		{common.XMRChain, "OUT:123", false},
		{common.XMRChain, "", false},
	} {
		t.Run(tc.chain.String()+"/"+tc.memo, func(t *testing.T) {
			ag, _, _, client, _, _ := setupTestGossip(t)
			calls := 0
			client.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				calls++
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			tx, _ := observerTestXMRPlan(t)
			tx.Tx.Chain, tx.Tx.Memo = tc.chain, tc.memo
			tx.BlockHeight, tx.FinaliseHeight = 100, 110
			sent := ag.sendObservedTxAttestationsToThornode(context.Background(), tx, nil, true, false)
			require.Equal(t, !tc.deferred, sent)
			expected := 1
			if tc.deferred {
				expected = 0
			}
			require.Equal(t, expected, calls)
		})
	}
}

// TestHandleObservedTxAttestation tests handling an observed transaction attestation.
func TestHandleObservedTxAttestation(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)

	// Override verifySignature for testing
	origVerifySignature := verifySignature
	defer func() { verifySignature = origVerifySignature }()
	verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
		return nil // Always succeed in tests
	}

	t.Run("processes attestation and sends to thornode when quorum reached", func(t *testing.T) {
		// Create private keys and valid signatures for testing
		privKey1 := secp256k1.GenPrivKey()
		privKey2 := secp256k1.GenPrivKey()
		privKey3 := secp256k1.GenPrivKey()

		// Create a test tx
		tx := common.ObservedTx{
			Tx: common.Tx{
				ID:    "tx-quorum",
				Chain: common.BSCChain,
			},
			ObservedPubKey: "pubkey1", // Important for keysign party lookup
		}

		pub1, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey1.PubKey())
		require.NoError(t, err)
		pub2, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey2.PubKey())
		require.NoError(t, err)
		pub3, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey3.PubKey())
		require.NoError(t, err)

		// Set up GRPC client mock to capture the sent tx
		var sentTxs []*common.QuorumTx
		var grpcMu sync.Mutex

		grpcClient.sendQuorumTxFunc = func(ctx context.Context, quorumTx *common.QuorumTx, opts ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
			grpcMu.Lock()
			sentTxs = append(sentTxs, quorumTx)
			grpcMu.Unlock()
			return &ebifrost.SendQuorumTxResult{}, nil
		}

		// Make sure active validator count is set
		ag.setActiveValidators([]common.PubKey{common.PubKey(pub1), common.PubKey(pub2), common.PubKey(pub3)})

		// Create attestations to reach supermajority (3 of 4)
		ag.handleObservedTxAttestation(context.Background(), common.AttestTx{
			ObsTx:   tx,
			Inbound: true,
			Attestation: &common.Attestation{
				PubKey:    privKey1.PubKey().Bytes(),
				Signature: []byte("sig1"),
			},
		})

		ag.handleObservedTxAttestation(context.Background(), common.AttestTx{
			ObsTx:   tx,
			Inbound: true,
			Attestation: &common.Attestation{
				PubKey:    privKey2.PubKey().Bytes(),
				Signature: []byte("sig2"),
			},
		})

		ag.handleObservedTxAttestation(context.Background(), common.AttestTx{
			ObsTx:   tx,
			Inbound: true,
			Attestation: &common.Attestation{
				PubKey:    privKey3.PubKey().Bytes(),
				Signature: []byte("sig3"),
			},
		})

		// Wait a bit for processing to complete
		time.Sleep(200 * time.Millisecond)

		// Verify it was sent to thornode
		grpcMu.Lock()
		defer grpcMu.Unlock()

		require.Len(t, sentTxs, 2, "Should have sent txs to thornode")
		sentAttestations := 0
		for _, sentTx := range sentTxs {
			assert.Equal(t, tx, sentTx.ObsTx, "Sent tx should match original")
			assert.True(t, sentTx.Inbound, "Tx should be marked as inbound")
			sentAttestations += len(sentTx.Attestations)
		}
		assert.Equal(t, sentAttestations, 3, "Should include all attestations")

		// Verify attestations are marked as sent
		ag.mu.Lock()
		defer ag.mu.Unlock()

		key := mustObservedTxKey(t, tx, true, false)

		state, exists := ag.observedTxs[key]
		assert.True(t, exists, "Tx should exist in observed txs map")

		if exists {
			assert.Equal(t, 3, state.AttestationCount(), "Should have 3 attestations")
		}
	})
}

// TestHandleNetworkFeeAttestation tests handling a network fee attestation
func TestHandleNetworkFeeAttestation(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)

	// Override verifySignature for testing
	origVerifySignature := verifySignature
	defer func() { verifySignature = origVerifySignature }()
	verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
		return nil // Always succeed in tests
	}

	t.Run("processes attestation and sends to thornode when quorum reached", func(t *testing.T) {
		// Create private keys for testing
		privKey1 := secp256k1.GenPrivKey()
		privKey2 := secp256k1.GenPrivKey()
		privKey3 := secp256k1.GenPrivKey()

		// Create a test network fee
		networkFee := common.NetworkFee{
			Chain:  common.BSCChain,
			Height: 200,
		}

		pub1, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey1.PubKey())
		require.NoError(t, err)
		pub2, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey2.PubKey())
		require.NoError(t, err)
		pub3, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, privKey3.PubKey())
		require.NoError(t, err)

		// Set up GRPC client mock with mutex for thread safety
		var sentFees []*common.QuorumNetworkFee
		var grpcMu sync.Mutex

		grpcClient.sendQuorumNetworkFeeFunc = func(ctx context.Context, quorumNetworkFee *common.QuorumNetworkFee, opts ...grpc.CallOption) (*ebifrost.SendQuorumNetworkFeeResult, error) {
			grpcMu.Lock()
			sentFees = append(sentFees, quorumNetworkFee)
			grpcMu.Unlock()
			return &ebifrost.SendQuorumNetworkFeeResult{}, nil
		}

		// Make sure active validator count is set
		ag.setActiveValidators([]common.PubKey{common.PubKey(pub1), common.PubKey(pub2), common.PubKey(pub3)})

		// Create attestations to reach supermajority (3 of 4)
		ag.handleNetworkFeeAttestation(context.Background(), common.AttestNetworkFee{
			NetworkFee: &networkFee,
			Attestation: &common.Attestation{
				PubKey:    privKey1.PubKey().Bytes(),
				Signature: []byte("sig1"),
			},
		})

		ag.handleNetworkFeeAttestation(context.Background(), common.AttestNetworkFee{
			NetworkFee: &networkFee,
			Attestation: &common.Attestation{
				PubKey:    privKey2.PubKey().Bytes(),
				Signature: []byte("sig2"),
			},
		})

		ag.handleNetworkFeeAttestation(context.Background(), common.AttestNetworkFee{
			NetworkFee: &networkFee,
			Attestation: &common.Attestation{
				PubKey:    privKey3.PubKey().Bytes(),
				Signature: []byte("sig3"),
			},
		})

		// Wait for processing to complete
		time.Sleep(200 * time.Millisecond)

		// Verify it was sent to thornode
		grpcMu.Lock()
		defer grpcMu.Unlock()

		require.Len(t, sentFees, 2, "Should have sent network fees to thornode")
		sentAttestations := 0
		for _, sentFee := range sentFees {
			assert.Equal(t, networkFee.Chain, sentFee.NetworkFee.Chain)
			assert.Equal(t, networkFee.Height, sentFee.NetworkFee.Height)
			sentAttestations += len(sentFee.Attestations)
		}
		assert.Equal(t, sentAttestations, 3, "Should include all attestations")

		// Verify attestations are in the state
		ag.mu.Lock()
		defer ag.mu.Unlock()

		state, exists := ag.networkFees[networkFee]
		assert.True(t, exists, "Network fee should exist in networkFees map")

		if exists {
			assert.Equal(t, 3, state.AttestationCount(), "Should have 3 attestations")
		}
	})
}

// TestStart tests starting the attestation gossip service
func TestStart(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)

	t.Run("starts and can be cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())

		// Start in a goroutine
		done := make(chan struct{})
		go func() {
			ag.Start(ctx)
			close(done)
		}()

		// Let it run for a bit
		time.Sleep(100 * time.Millisecond)

		// Cancel and make sure it stops
		cancel()

		select {
		case <-done:
			// Good, it stopped
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not exit after context cancellation")
		}
	})
}

// TestPruningLogic tests pruning of old attestation states
func TestPruningLogic(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)

	// Add an observed tx that should be pruned
	pruneKey := txKey{
		Chain: common.BSCChain,
		ID:    "prune-me",
	}

	pruneTx := &common.Tx{
		ID:    "prune-me",
		Chain: common.BSCChain,
	}

	obsTx := &common.ObservedTx{
		Tx: *pruneTx,
	}

	pruneState := ag.observedTxsPool.NewAttestationState(&attestableObservedTx{ObservedTx: obsTx})

	// Set quorum time in the distant past
	pruneState.quorumAttestationsSent = time.Now().Add(-24 * time.Hour)

	ag.mu.Lock()
	ag.observedTxs[pruneKey] = pruneState
	ag.mu.Unlock()

	// Add a network fee that should be pruned
	pruneFee := common.NetworkFee{
		Chain:  common.BSCChain,
		Height: 400,
	}

	pruneFeeState := ag.networkFeesPool.NewAttestationState(&pruneFee)

	// Set quorum time in the distant past
	pruneFeeState.quorumAttestationsSent = time.Now().Add(-24 * time.Hour)

	ag.mu.Lock()
	ag.networkFees[pruneFee] = pruneFeeState
	ag.mu.Unlock()

	// Run a simulated ticker iteration
	ag.mu.Lock()
	for hash, state := range ag.observedTxs {
		state.mu.Lock()
		if state.ExpiredAfterQuorum(ag.config.LateObserveTimeout, ag.config.NonQuorumTimeout) {
			delete(ag.observedTxs, hash)
		}
		state.mu.Unlock()
	}

	for hash, state := range ag.networkFees {
		state.mu.Lock()
		if state.ExpiredAfterQuorum(ag.config.LateObserveTimeout, ag.config.NonQuorumTimeout) {
			delete(ag.networkFees, hash)
		}
		state.mu.Unlock()
	}
	ag.mu.Unlock()

	// Verify they were pruned
	ag.mu.Lock()
	_, txExists := ag.observedTxs[pruneKey]
	_, feeExists := ag.networkFees[pruneFee]
	ag.mu.Unlock()

	assert.False(t, txExists, "Expired observed tx should be pruned")
	assert.False(t, feeExists, "Expired network fee should be pruned")
}

// TestSendLateAttestations tests sending late attestations
func TestSendLateAttestations(t *testing.T) {
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)

	// Prepare a test tx with late attestations
	tx := &common.Tx{
		ID:    "late-tx",
		Chain: common.BSCChain,
	}

	obsTx := &common.ObservedTx{
		Tx: *tx,
	}

	lateKey := txKey{
		Chain: tx.Chain,
		ID:    tx.ID,
	}

	lateState := ag.observedTxsPool.NewAttestationState(&attestableObservedTx{ObservedTx: obsTx})

	// Add two attestations
	lateState.attestations = append(lateState.attestations, attestationSentState{
		attestation: &common.Attestation{
			PubKey:    []byte("pubkey-late-1"),
			Signature: []byte("sig-late-1"),
		},
		sent: true, // First one was already sent
	})

	// Add a second attestation that hasn't been sent yet
	lateState.attestations = append(lateState.attestations, attestationSentState{
		attestation: &common.Attestation{
			PubKey:    []byte("pubkey-late-2"),
			Signature: []byte("sig-late-2"),
		},
		sent: false, // This one hasn't been sent
	})

	// Set initial attestation time in the past beyond minTimeBetweenAttestations
	lateState.initialAttestationsSent = time.Now().Add(-2 * ag.config.MinTimeBetweenAttestations)
	lateState.lastAttestationsSent = time.Now().Add(-2 * ag.config.MinTimeBetweenAttestations)

	ag.mu.Lock()
	ag.observedTxs[lateKey] = lateState
	ag.mu.Unlock()

	// Set up GRPC client mock
	var sentTx *common.QuorumTx
	grpcClient.sendQuorumTxFunc = func(ctx context.Context, quorumTx *common.QuorumTx, opts ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sentTx = quorumTx
		return &ebifrost.SendQuorumTxResult{}, nil
	}

	// Run the check for late attestations through the unlocked delivery path.
	ag.deliverObservedTxAttestations(context.Background(), lateKey, false)

	// Verify the unsent attestation was sent to thornode
	assert.NotNil(t, sentTx)
	assert.Equal(t, obsTx.Tx.ID, sentTx.ObsTx.Tx.ID)
	assert.Len(t, sentTx.Attestations, 1) // Only the unsent one
	assert.Equal(t, []byte("pubkey-late-2"), sentTx.Attestations[0].PubKey)

	// Verify the late attestation is now marked as sent
	ag.mu.Lock()
	state := ag.observedTxs[lateKey]
	ag.mu.Unlock()

	state.mu.Lock()
	found := false
	for _, att := range state.attestations {
		if bytes.Equal(att.attestation.PubKey, []byte("pubkey-late-2")) {
			found = true
			assert.True(t, att.sent)
		}
	}
	state.mu.Unlock()

	assert.True(t, found, "Late attestation should be found and marked as sent")
}

// TestHandleQuorumTxCommited tests handling committed quorum transactions
func TestHandleQuorumTxCommited(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)

	t.Run("calls observer handler if our attestation is in tx", func(t *testing.T) {
		// Set up observer handler
		handlerCalled := false
		var handledTx common.ObservedTx
		var handledAllowFuture bool
		ag.observerHandleObservedTxCommitted = func(tx common.ObservedTx, allowFutureObservation bool) error {
			handlerCalled = true
			handledTx = tx
			handledAllowFuture = allowFutureObservation
			return nil
		}

		// Create a test tx with our attestation
		tx := common.ObservedTx{
			Tx: common.Tx{
				ID:    "tx-committed",
				Chain: common.BSCChain,
			},
		}

		quorumTx := common.QuorumTx{
			ObsTx:                  tx,
			AllowFutureObservation: true,
			Attestations: []*common.Attestation{
				{
					PubKey:    ag.pubKey,
					Signature: []byte("sig"),
				},
			},
		}

		payload, err := quorumTx.Marshal()
		require.NoError(t, err)

		// Call the handler
		ag.handleQuorumTxCommitted(&ebifrost.EventNotification{
			Payload: payload,
		})

		// Verify handler was called
		assert.True(t, handlerCalled)
		assert.Equal(t, tx, handledTx)
		assert.True(t, handledAllowFuture)
	})

	t.Run("doesn't call handler if our attestation is not in tx", func(t *testing.T) {
		// Set up observer handler
		handlerCalled := false
		ag.observerHandleObservedTxCommitted = func(tx common.ObservedTx, allowFutureObservation bool) error {
			handlerCalled = true
			return nil
		}

		// Create a test tx without our attestation
		tx := common.ObservedTx{
			Tx: common.Tx{
				ID:    "tx-committed-2",
				Chain: common.BSCChain,
			},
		}

		quorumTx := common.QuorumTx{
			ObsTx: tx,
			Attestations: []*common.Attestation{
				{
					PubKey:    []byte("other-pubkey"),
					Signature: []byte("sig"),
				},
			},
		}

		payload, err := quorumTx.Marshal()
		require.NoError(t, err)

		// Call the handler
		ag.handleQuorumTxCommitted(&ebifrost.EventNotification{
			Payload: payload,
		})

		// Verify handler was not called
		assert.False(t, handlerCalled)
	})
}

// TestConcurrentAttestationHandling tests handling attestations concurrently
func TestConcurrentAttestationHandling(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)

	// Override verifySignature for testing
	origVerifySignature := verifySignature
	defer func() { verifySignature = origVerifySignature }()
	verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
		return nil // Always succeed in tests
	}

	tx := &common.ObservedTx{Tx: common.Tx{Chain: "BTC", ID: "tx1"}}
	numAttestations := 10

	valPrivs := make([]*secp256k1.PrivKey, numAttestations)
	valKeys := make([]common.PubKey, numAttestations)
	for i := 0; i < numAttestations; i++ {
		valPrivs[i] = secp256k1.GenPrivKey()
		pub, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, valPrivs[i].PubKey())
		require.NoError(t, err)
		valKeys[i] = common.PubKey(pub)
	}

	signBz, err := tx.Tx.Marshal()
	require.NoError(t, err)

	ag.setActiveValidators(valKeys)

	var wg sync.WaitGroup
	wg.Add(numAttestations)

	// Create a channel that all goroutines will notify when they're ready
	startupChan := make(chan struct{})
	readyChan := make(chan struct{})

	for i := 0; i < numAttestations; i++ {
		obsTx := *tx
		go func(i int) {
			// Notify that this goroutine is ready
			startupChan <- struct{}{}

			// Wait for the signal to start
			<-readyChan

			defer wg.Done()

			sig, _ := valPrivs[i].Sign(signBz)

			// Create a unique attestation
			attestTx := common.AttestTx{
				ObsTx: obsTx,
				Attestation: &common.Attestation{
					PubKey:    valPrivs[i].PubKey().Bytes(),
					Signature: sig,
				},
			}
			ag.handleObservedTxAttestation(context.Background(), attestTx)
		}(i)
	}

	// Wait for all goroutines to be ready
	for i := 0; i < numAttestations; i++ {
		<-startupChan
	}

	// Signal all goroutines to proceed, forces contention (for max concurrency)
	close(readyChan)

	wg.Wait()

	// Verify that all attestations were processed correctly
	ag.mu.Lock()
	defer ag.mu.Unlock()
	key := mustObservedTxKey(t, *tx, false, false)
	state, exists := ag.observedTxs[key]
	assert.True(t, exists)
	assert.Equal(t, numAttestations, state.AttestationCount())
}

// TestXMRSpentOutputRefsCallback covers the handler-level spent-ref callback
// filter before the deeper XMR authorization helper runs. It proves only XMR
// outbound refs are candidates and unauthorized peer refs are skipped.
func TestXMRSpentOutputRefsCallback(t *testing.T) {
	ag, _, _, _, bridge, _ := setupTestGossip(t)

	origVerifySignature := verifySignature
	defer func() { verifySignature = origVerifySignature }()
	verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
		return nil
	}

	bridge.getKeysignPartyFunc = func(pubKey common.PubKey, _ int64) (common.PubKeys, error) {
		return common.PubKeys{"pk1", "pk2", "pk3"}, nil
	}

	t.Run("callback does not fire for lone local XMR attestation", func(t *testing.T) {
		var callbackTx *common.ObservedTx
		ag.SetObserverApplySpentOutputRefs(func(request spentOutputRefsImport, onOutcome func(applied bool)) {
			callbackTx = &request.Tx
			if onOutcome != nil {
				onOutcome(true)
			}
		})

		refs := []common.OutputRef{
			{TxHash: "aaa111", OutputIndex: 0, KeyImage: "ki_aaa111", SpendTxHash: "xmr-out-1"},
			{TxHash: "bbb222", OutputIndex: 1, KeyImage: "ki_bbb222", SpendTxHash: "xmr-out-1"},
		}
		tx := common.ObservedTx{
			Tx:              common.Tx{ID: "xmr-out-1", Chain: common.XMRChain},
			ObservedPubKey:  "pk1",
			SpentOutputRefs: refs,
		}
		att := common.AttestTx{
			ObsTx:                  tx,
			Inbound:                false,
			AllowFutureObservation: true,
			Attestation:            &common.Attestation{PubKey: ag.pubKey, Signature: []byte("sig")},
		}
		ag.handleObservedTxAttestation(context.Background(), att)

		time.Sleep(50 * time.Millisecond)

		require.Nil(t, callbackTx, "local identity must not bypass source-vault quorum")
	})

	t.Run("callback skips unauthorized peer XMR outbound spent refs", func(t *testing.T) {
		var called bool
		ag.SetObserverApplySpentOutputRefs(func(_ spentOutputRefsImport, onOutcome func(applied bool)) {
			called = true
			if onOutcome != nil {
				onOutcome(true)
			}
		})

		// This peer has a syntactically valid attestation, but it is not an
		// source-vault quorum with a matching planned outbound. The
		// handler should retain the peer vote without importing refs.
		tx := common.ObservedTx{
			Tx:              common.Tx{ID: "xmr-peer-out-1", Chain: common.XMRChain},
			ObservedPubKey:  "pk1",
			SpentOutputRefs: []common.OutputRef{{TxHash: "x", OutputIndex: 0, KeyImage: "ki_x", SpendTxHash: "xmr-peer-out-1"}},
		}
		privKey := secp256k1.GenPrivKey()
		att := common.AttestTx{
			ObsTx:       tx,
			Inbound:     false,
			Attestation: &common.Attestation{PubKey: privKey.PubKey().Bytes(), Signature: []byte("sig")},
		}
		ag.handleObservedTxAttestation(context.Background(), att)

		time.Sleep(50 * time.Millisecond)
		assert.False(t, called)
	})

	t.Run("callback does not fire for non-XMR chain", func(t *testing.T) {
		var called bool
		ag.SetObserverApplySpentOutputRefs(func(_ spentOutputRefsImport, onOutcome func(applied bool)) {
			called = true
			if onOutcome != nil {
				onOutcome(true)
			}
		})

		tx := common.ObservedTx{
			Tx:              common.Tx{ID: "btc-out-1", Chain: common.BTCChain},
			ObservedPubKey:  "pk1",
			SpentOutputRefs: []common.OutputRef{{TxHash: "x", OutputIndex: 0}},
		}
		privKey := secp256k1.GenPrivKey()
		att := common.AttestTx{
			ObsTx:       tx,
			Inbound:     false,
			Attestation: &common.Attestation{PubKey: privKey.PubKey().Bytes(), Signature: []byte("sig")},
		}
		ag.handleObservedTxAttestation(context.Background(), att)

		time.Sleep(50 * time.Millisecond)
		assert.False(t, called)
	})

	t.Run("callback does not fire for inbound XMR", func(t *testing.T) {
		var called bool
		ag.SetObserverApplySpentOutputRefs(func(_ spentOutputRefsImport, onOutcome func(applied bool)) {
			called = true
			if onOutcome != nil {
				onOutcome(true)
			}
		})

		tx := common.ObservedTx{
			Tx:              common.Tx{ID: "xmr-in-1", Chain: common.XMRChain},
			ObservedPubKey:  "pk1",
			SpentOutputRefs: []common.OutputRef{{TxHash: "x", OutputIndex: 0, KeyImage: "ki_x", SpendTxHash: "xmr-in-1"}},
		}
		privKey := secp256k1.GenPrivKey()
		att := common.AttestTx{
			ObsTx:       tx,
			Inbound:     true,
			Attestation: &common.Attestation{PubKey: privKey.PubKey().Bytes(), Signature: []byte("sig")},
		}
		ag.handleObservedTxAttestation(context.Background(), att)

		time.Sleep(50 * time.Millisecond)
		assert.False(t, called)
	})

	t.Run("callback does not fire when refs exceed cap", func(t *testing.T) {
		var called bool
		ag.SetObserverApplySpentOutputRefs(func(_ spentOutputRefsImport, onOutcome func(applied bool)) {
			called = true
			if onOutcome != nil {
				onOutcome(true)
			}
		})

		refs := make([]common.OutputRef, 33)
		for i := range refs {
			refs[i] = common.OutputRef{TxHash: fmt.Sprintf("tx%d", i), OutputIndex: uint32(i)}
		}
		tx := common.ObservedTx{
			Tx:              common.Tx{ID: "xmr-big-1", Chain: common.XMRChain},
			ObservedPubKey:  "pk1",
			SpentOutputRefs: refs,
		}
		privKey := secp256k1.GenPrivKey()
		att := common.AttestTx{
			ObsTx:       tx,
			Inbound:     false,
			Attestation: &common.Attestation{PubKey: privKey.PubKey().Bytes(), Signature: []byte("sig")},
		}
		ag.handleObservedTxAttestation(context.Background(), att)

		time.Sleep(50 * time.Millisecond)
		assert.False(t, called)
	})
}

// TestGetSignablePayloadConsistency verifies that ObservedTx and AttestTx sign
// the same canonical payload. This matters for XMR because spent refs are part
// of the signed observation and must aggregate consistently across peers.
func TestGetSignablePayloadConsistency(t *testing.T) {
	refs := []common.OutputRef{
		{TxHash: "aaa", OutputIndex: 0, KeyImage: "ki_aaa", SpendTxHash: "test-tx"},
		{TxHash: "bbb", OutputIndex: 1, KeyImage: "ki_bbb", SpendTxHash: "test-tx"},
	}
	obsTx := common.ObservedTx{
		Tx:              common.Tx{ID: "test-tx", Chain: common.XMRChain, Memo: "OUT:abc"},
		SpentOutputRefs: refs,
	}

	payload1, err := obsTx.GetSignablePayloadWithInbound(false)
	require.NoError(t, err)

	attestTx := common.AttestTx{ObsTx: obsTx}
	payload2, err := attestTx.GetSignablePayload()
	require.NoError(t, err)

	assert.Equal(t, payload1, payload2, "ObservedTx and AttestTx signable payloads must match")

	obsTxNoRefs := common.ObservedTx{
		Tx: common.Tx{ID: "test-tx", Chain: common.XMRChain, Memo: "OUT:abc"},
	}
	payloadNoRefs, err := obsTxNoRefs.GetSignablePayloadWithInbound(false)
	require.NoError(t, err)

	assert.NotEqual(t, payload1, payloadNoRefs, "payload with refs should differ from without")
}

func TestOwnSignatureReplayNeedsCurrentLocalValidation(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late-retry"} {
		t.Run(route, func(t *testing.T) {
			ag, _, _, grpcClient, _, _ := setupTestGossip(t)
			ag.batcher = nil
			ag.avMu.Lock()
			ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
			ag.avMu.Unlock()
			ag.observationValidationRequired = func(common.Chain) bool { return true }
			ag.observationGeneration = func(common.Chain) uint64 { return 1 }
			canonical := true
			validations := 0
			ag.observationValidator = func(_ context.Context, tx common.ObservedTx, previous *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
				validations++
				if !canonical {
					return tctypes.ObservationValidation{}, tctypes.ErrObservedTxOrphaned
				}
				return tctypes.ObservationValidation{Occurrence: tctypes.ObservationOccurrence{Chain: tx.Tx.Chain, TxID: tx.Tx.ID, Height: 100, BlockHash: "A"}, TipHash: "tip-A", Generation: 1}, nil
			}
			tx := common.ObservedTx{Tx: common.Tx{ID: "replayed-own-vote", Chain: common.BTCChain}, BlockHeight: 110, FinaliseHeight: 110}
			attempts := 0
			grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				attempts++
				return nil, errors.New("keep original quorum pending")
			}
			require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
			payload, err := tx.GetSignablePayloadWithInbound(true)
			require.NoError(t, err)
			signature, err := ag.privKey.Sign(payload)
			require.NoError(t, err)
			msg := common.AttestTx{ObsTx: tx, Inbound: true, Attestation: &common.Attestation{PubKey: ag.pubKey, Signature: signature}}
			canonical = false
			attempts = 0
			switch route {
			case "peer":
				// Re-importing our signature must not recreate local validation.
				ag.mu.Lock()
				ag.observedTxs = make(map[txKey]*AttestationState[*attestableObservedTx])
				ag.mu.Unlock()
				ag.handleObservedTxAttestation(context.Background(), msg)
			case "state-transfer":
				ag.mu.Lock()
				ag.observedTxs = make(map[txKey]*AttestationState[*attestableObservedTx])
				ag.mu.Unlock()
				ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: true, Attestations: []*common.Attestation{msg.Attestation}}}})
			case "late-retry":
				ag.deliverObservedTxAttestations(context.Background(), mustObservedTxKey(t, tx, true, false), false)
			}
			require.Zero(t, attempts, "a missed orphan event must not submit a stale final vote")
			require.Positive(t, validations, "a local signature needs fresh canonical proof")
			require.Empty(t, ag.observationValidations)
		})
	}
}

func TestOrphanedLocalObservationIsNotSigned(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.observationValidationRequired = func(common.Chain) bool { return true }
	ag.observationGeneration = func(common.Chain) uint64 { return 1 }
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		return tctypes.ObservationValidation{}, tctypes.ErrObservedTxOrphaned
	}
	tx := common.ObservedTx{Tx: common.Tx{ID: "no-final-signature", Chain: common.BTCChain}, BlockHeight: 110, FinaliseHeight: 110}
	require.ErrorIs(t, ag.AttestObservedTx(context.Background(), &tx, true, false), tctypes.ErrObservedTxOrphaned)
	require.Empty(t, ag.observedTxs)
	require.Empty(t, ag.observationValidations)
}

func TestPreservesMigrationTargetCreditDeferral(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	ag.batcher = nil
	ag.avMu.Lock()
	ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
	ag.avMu.Unlock()
	sends := 0
	client.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sends++
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	tx := common.ObservedTx{Tx: common.Tx{ID: "migration-hold-preserved", Chain: common.XMRChain, Memo: "MIGRATE:100"}, BlockHeight: 100, FinaliseHeight: 110, XmrMinedHeight: 100}
	require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
	require.Zero(t, sends, "orphan handling must not reintroduce early target-vault credit")
	require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, false, false))
	require.Equal(t, 1, sends, "source-side observation policy stays separate")
}

func TestValidationFinishingAfterInvalidationCannotSign(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.observationValidationRequired = func(common.Chain) bool { return true }
	generation := uint64(1)
	ag.observationGeneration = func(common.Chain) uint64 { return generation }
	ag.observationValidator = func(_ context.Context, tx common.ObservedTx, _ *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		old := generation
		generation++
		return tctypes.ObservationValidation{Occurrence: tctypes.ObservationOccurrence{Chain: tx.Tx.Chain, TxID: tx.Tx.ID, Height: 100, BlockHash: "A"}, TipHash: "tip", Generation: old}, nil
	}
	tx := common.ObservedTx{Tx: common.Tx{ID: "superseded-proof", Chain: common.BTCChain}, BlockHeight: 110, FinaliseHeight: 110}
	require.ErrorIs(t, ag.AttestObservedTx(context.Background(), &tx, true, false), tctypes.ErrObservedTxOrphaned)
	require.Empty(t, ag.observedTxs)
	require.Empty(t, ag.observationValidations)
}

func TestPeerOwnSignatureCannotCreateValidationRecord(t *testing.T) {
	ag, _, _, client, _, _ := setupTestGossip(t)
	ag.avMu.Lock()
	ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
	ag.avMu.Unlock()
	ag.observationValidationRequired = func(common.Chain) bool { return true }
	ag.observationGeneration = func(common.Chain) uint64 { return 1 }
	checks := 0
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		checks++
		return tctypes.ObservationValidation{}, nil
	}
	sends := 0
	client.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sends++
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	tx := common.ObservedTx{Tx: common.Tx{ID: "old-own-signature", Chain: common.BTCChain}, BlockHeight: 110, FinaliseHeight: 110}
	payload, err := tx.GetSignablePayloadWithInbound(true)
	require.NoError(t, err)
	signature, err := ag.privKey.Sign(payload)
	require.NoError(t, err)
	ag.handleObservedTxAttestation(context.Background(), common.AttestTx{ObsTx: tx, Inbound: true, Attestation: &common.Attestation{PubKey: ag.pubKey, Signature: signature}})
	require.Zero(t, sends)
	require.Zero(t, checks, "a peer cannot manufacture local provenance by forcing a new validation")
	require.Empty(t, ag.observationValidations)
}

func TestMissingHooksHoldFinalXMRInbound(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.observationValidationRequired = nil
	ag.observationValidator = nil
	ag.observationGeneration = nil
	tx := common.ObservedTx{Tx: common.Tx{ID: "missing-hooks", Chain: common.XMRChain}, BlockHeight: 110, FinaliseHeight: 110, XmrMinedHeight: 100}
	require.False(t, ag.allowCanonicalSubmission(context.Background(), tx, true))
	require.ErrorContains(t, ag.AttestObservedTx(context.Background(), &tx, true, false), "verifier is unavailable")
	require.Empty(t, ag.observedTxs)
	require.Empty(t, ag.observationValidations)
	require.True(t, ag.allowCanonicalSubmission(context.Background(), tx, false), "outbound policy remains separate")
	tx.BlockHeight = 100
	require.True(t, ag.allowCanonicalSubmission(context.Background(), tx, true), "non-final inbound observations retain their ordinary policy")
}

// This pins the fleet boundary: three old signatures can still constitute
// quorum evidence, but a protected carrier cannot forward that orphaned payload.
func TestFourValidatorSplitRequiresCanonicalCarrier(t *testing.T) {
	for _, staleVotes := range []int{2, 3} {
		t.Run(fmt.Sprint(staleVotes), func(t *testing.T) {
			ag, _, _, client, _, _ := setupTestGossip(t)
			ag.batcher = nil
			peers := []*secp256k1.PrivKey{secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
			vals := []common.PubKey{}
			localKey, supported := ag.privKey.(*secp256k1.PrivKey)
			require.True(t, supported)
			for _, key := range append(peers, localKey) {
				pub, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, key.PubKey())
				require.NoError(t, err)
				vals = append(vals, common.PubKey(pub))
			}
			ag.setActiveValidators(vals)
			ag.observationValidationRequired = func(common.Chain) bool { return true }
			ag.observationGeneration = func(common.Chain) uint64 { return 2 }
			ag.observationValidator = func(_ context.Context, tx common.ObservedTx, _ *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
				if tx.XmrMinedHeight != 125 {
					return tctypes.ObservationValidation{}, tctypes.ErrObservedTxOrphaned
				}
				return tctypes.ObservationValidation{Occurrence: tctypes.ObservationOccurrence{Chain: tx.Tx.Chain, TxID: tx.Tx.ID, Height: 125, BlockHash: "new-B", ConfirmationRequired: 10}, TipHash: "new-tip", Generation: 2}, nil
			}
			old := common.ObservedTx{Tx: common.Tx{ID: "split-deposit", Chain: common.XMRChain}, BlockHeight: 110, FinaliseHeight: 110, XmrMinedHeight: 100}
			sends := 0
			client.sendQuorumTxFunc = func(_ context.Context, q *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				sends++
				require.Equal(t, int64(125), q.ObsTx.XmrMinedHeight)
				require.Len(t, q.Attestations, 3)
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			importVote := func(tx common.ObservedTx, key *secp256k1.PrivKey) {
				payload, err := tx.GetSignablePayloadWithInbound(true)
				require.NoError(t, err)
				sig, err := key.Sign(payload)
				require.NoError(t, err)
				ag.handleObservedTxAttestation(context.Background(), common.AttestTx{ObsTx: tx, Inbound: true, Attestation: &common.Attestation{PubKey: key.PubKey().Bytes(), Signature: sig}})
			}
			require.ErrorIs(t, ag.AttestObservedTx(context.Background(), &old, true, false), tctypes.ErrObservedTxOrphaned)
			for _, key := range peers[:staleVotes] {
				importVote(old, key)
			}
			state := ag.observedTxs[mustObservedTxKey(t, old, true, false)]
			require.NotNil(t, state)
			state.mu.Lock()
			require.Equal(t, staleVotes, state.AttestationCount())
			state.mu.Unlock()
			require.Zero(t, sends, "a peer quorum, including three stale votes, cannot create this carrier's local canonical proof")
			fresh := old
			fresh.BlockHeight, fresh.FinaliseHeight, fresh.XmrMinedHeight = 135, 135, 125
			oldPayload, err := old.GetSignablePayloadWithInbound(true)
			require.NoError(t, err)
			freshPayload, err := fresh.GetSignablePayloadWithInbound(true)
			require.NoError(t, err)
			require.NotEqual(t, oldPayload, freshPayload)
			require.NoError(t, ag.AttestObservedTx(context.Background(), &fresh, true, false))
			require.Zero(t, sends)
			importVote(fresh, peers[0])
			require.Zero(t, sends, "old votes must not complete the different canonical payload")
			importVote(fresh, peers[1])
			require.Equal(t, 1, sends)
		})
	}
}

func TestFutureFlagCannotPreserveMinedOrphan(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	mined := common.ObservedTx{Tx: common.Tx{ID: "future-mined", Chain: common.XMRChain}, BlockHeight: 110, FinaliseHeight: 110, XmrMinedHeight: 100}
	instant := mined
	instant.XmrMinedHeight = 0
	minedKey := mustObservedTxKey(t, mined, false, true)
	instantKey := mustObservedTxKey(t, instant, false, true)
	ag.observedTxs[minedKey] = &AttestationState[*attestableObservedTx]{Item: &attestableObservedTx{ObservedTx: &mined}}
	ag.observedTxs[instantKey] = &AttestationState[*attestableObservedTx]{Item: &attestableObservedTx{ObservedTx: &instant}}
	ag.batcher.observedTxBatch = []*common.AttestTx{{ObsTx: mined, AllowFutureObservation: true}, {ObsTx: instant, AllowFutureObservation: true}}
	ag.removeObservedTxsForErrata(common.ErrataTx{Chain: common.XMRChain, Id: mined.Tx.ID}, 100, true)
	require.NotContains(t, ag.observedTxs, minedKey)
	require.Contains(t, ag.observedTxs, instantKey)
	require.Len(t, ag.batcher.observedTxBatch, 1)
	require.Zero(t, ag.batcher.observedTxBatch[0].ObsTx.XmrMinedHeight)
}

func canonicalTestProof(t *testing.T, tx common.ObservedTx) tctypes.ObservationValidation {
	t.Helper()
	proof := tctypes.ObservationValidation{Occurrence: tctypes.ObservationOccurrence{Chain: tx.Tx.Chain, TxID: tx.Tx.ID, Height: 100, BlockHash: strings.Repeat("a", 64)}, TipHash: strings.Repeat("b", 64), Generation: 1}
	data, err := json.Marshal(map[string]any{"CheckedAt": time.Now(), "ExpiresAt": time.Now().Add(2 * time.Second), "TipHeight": 110})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &proof))
	return proof
}

func pendingCanonicalDelivery(t *testing.T) (*AttestationGossip, *MockGRPCClient, common.ObservedTx, txKey) {
	t.Helper()
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	ag.batcher = nil
	tx := common.ObservedTx{Tx: common.Tx{ID: "review-pending", Chain: common.XMRChain}, BlockHeight: 110, FinaliseHeight: 110, XmrMinedHeight: 100}
	ag.observationValidationRequired = func(common.Chain) bool { return true }
	ag.observationGeneration = func(common.Chain) uint64 { return 1 }
	payload, err := tx.GetSignablePayloadWithInbound(true)
	require.NoError(t, err)
	signature, err := ag.privKey.Sign(payload)
	require.NoError(t, err)
	key := mustObservedTxKey(t, tx, true, false)
	state := ag.observedTxsPool.NewAttestationState(&attestableObservedTx{ObservedTx: &tx, inbound: true})
	require.NoError(t, state.AddAttestation(&common.Attestation{PubKey: ag.pubKey, Signature: signature}))
	ag.observedTxs[key] = state
	ag.observationValidations = map[[sha256.Size]byte]tctypes.ObservationValidation{sha256.Sum256(payload): canonicalTestProof(t, tx)}
	return ag, grpcClient, tx, key
}

func TestValidationHasSeparateDeliveryBudget(t *testing.T) {
	ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
	ag.observationValidator = func(ctx context.Context, _ common.ObservedTx, _ *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		select {
		case <-time.After(1200 * time.Millisecond):
			return canonicalTestProof(t, tx), nil
		case <-ctx.Done():
			return tctypes.ObservationValidation{}, ctx.Err()
		}
	}
	calls := 0
	grpcClient.sendQuorumTxFunc = func(ctx context.Context, _ *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		calls++
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.Greater(t, time.Until(deadline), 800*time.Millisecond)
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	ag.deliverObservedTxAttestations(context.Background(), key, true)
	require.Equal(t, 1, calls, "slow valid evidence must not spend the THORNode RPC budget")
}

func TestCleanupProceedsDuringProofAndRejectsDetachedBucket(t *testing.T) {
	ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
	entered, release := make(chan struct{}), make(chan struct{})
	ag.observationValidator = func(ctx context.Context, _ common.ObservedTx, _ *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		close(entered)
		select {
		case <-release:
			return canonicalTestProof(t, tx), nil
		case <-ctx.Done():
			return tctypes.ObservationValidation{}, ctx.Err()
		}
	}
	sent := false
	grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sent = true
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	done := make(chan struct{})
	go func() { ag.deliverObservedTxAttestations(context.Background(), key, true); close(done) }()
	<-entered
	cleaned := make(chan struct{})
	go func() {
		ag.xmrErrataBarrier.Lock()
		ag.removeObservedTxsForErrata(common.ErrataTx{Chain: common.XMRChain, Id: tx.Tx.ID}, 100, true)
		ag.xmrErrataBarrier.Unlock()
		close(cleaned)
	}()
	blocked := false
	select {
	case <-cleaned:
	case <-time.After(100 * time.Millisecond):
		blocked = true
	}
	close(release)
	<-done
	<-cleaned
	require.False(t, blocked, "daemon evidence fetch must not hold the cleanup barrier")
	require.False(t, sent, "a detached bucket must not be submitted even without a generation bump")
}

func TestBarrierWaitRefreshesSilentTipChange(t *testing.T) {
	for _, flip := range []bool{false, true} {
		t.Run(fmt.Sprint(flip), func(t *testing.T) {
			ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
			var changed atomic.Bool
			var tipCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/monero/chain/height" {
					tipCalls.Add(1)
					_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 110})
					return
				}
				hash := strings.Repeat("b", 64)
				if changed.Load() {
					hash = strings.Repeat("c", 64)
				}
				_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 110, Hash: hash})
			}))
			defer server.Close()
			sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
			require.NoError(t, err)
			prepared := make(chan struct{})
			ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
				// Stamp the tip check before signalling so the sleep below
				// always ages it past the refresh threshold.
				proof := canonicalTestProof(t, tx)
				proof.TipCheckedAt = time.Now()
				close(prepared)
				return proof, nil
			}
			ag.observationTipValidator = func(ctx context.Context, _ common.ObservedTx, p tctypes.ObservationValidation) error {
				h, hash, err := sc.CanonicalEvidence().TipContext(ctx)
				if err != nil {
					return err
				}
				if h != p.TipHeight || hash != p.TipHash {
					return errors.New("tip changed without an invalidation")
				}
				return nil
			}
			calls := 0
			grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				calls++
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			ag.xmrErrataBarrier.Lock()
			done := make(chan struct{})
			go func() { ag.deliverObservedTxAttestations(context.Background(), key, true); close(done) }()
			select {
			case <-prepared:
			case <-time.After(time.Second):
				ag.xmrErrataBarrier.Unlock()
				t.Fatal("proof incorrectly waited for cleanup barrier")
			}
			time.Sleep(80 * time.Millisecond)
			changed.Store(flip)
			ag.xmrErrataBarrier.Unlock()
			<-done
			require.Equal(t, int32(1), tipCalls.Load(), "a delayed proof needs a fresh tip even when generation stayed unchanged")
			expected := 1
			if flip {
				expected = 0
			}
			require.Equal(t, expected, calls)
			state := ag.observedTxs[key]
			require.Nil(t, state.deliveryDone)
			if flip {
				require.Equal(t, 1, state.UnsentCount())
			} else {
				require.Zero(t, state.UnsentCount())
			}
		})
	}
}

func TestExpiredProofDoesNotConsumeDelivery(t *testing.T) {
	ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		p := canonicalTestProof(t, tx)
		p.ExpiresAt = time.Now().Add(-time.Second)
		return p, nil
	}
	calls := 0
	grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		calls++
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	ag.deliverObservedTxAttestations(context.Background(), key, true)
	require.Zero(t, calls)
	require.Equal(t, 1, ag.observedTxs[key].UnsentCount())
	require.Nil(t, ag.observedTxs[key].deliveryDone)
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		return canonicalTestProof(t, tx), nil
	}
	ag.deliverObservedTxAttestations(context.Background(), key, true)
	require.Equal(t, 1, calls, "refusal must not consume the retry slot")
}

func TestCleanupTrafficDoesNotStarveDelivery(t *testing.T) {
	ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
	validations := 0
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		validations++
		return canonicalTestProof(t, tx), nil
	}
	ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
	calls := 0
	grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		calls++
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	started, trafficDone := make(chan struct{}), make(chan struct{})
	go func() {
		for i := 0; i < 60; i++ {
			ag.xmrErrataBarrier.Lock()
			if i == 0 {
				close(started)
			}
			ag.removeObservedTxsForErrata(common.ErrataTx{Chain: common.XMRChain, Id: "unrelated"}, 100)
			time.Sleep(2 * time.Millisecond)
			ag.xmrErrataBarrier.Unlock()
			time.Sleep(2 * time.Millisecond)
		}
		close(trafficDone)
	}()
	<-started
	delivered := make(chan struct{})
	go func() { ag.deliverObservedTxAttestations(context.Background(), key, true); close(delivered) }()
	select {
	case <-delivered:
	case <-time.After(time.Second):
		<-trafficDone
		<-delivered
		t.Fatal("stable delivery starved under bounded cleanup traffic")
	}
	<-trafficDone
	require.Equal(t, 1, calls)
	require.Equal(t, 1, validations, "retain the proof while waiting rather than repeating daemon work")
}

func TestPeerStateAndLateRoutesShareWaitFence(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late-retry"} {
		t.Run(route, func(t *testing.T) {
			ag, grpcClient, tx, key := pendingCanonicalDelivery(t)
			foreign := secp256k1.GenPrivKey()
			foreignID, err := conversion.GetPeerIDFromSecp256PubKey(foreign.PubKey().Bytes())
			require.NoError(t, err)
			ag.avMu.Lock()
			ag.activeVals = map[peer.ID]bool{ag.host.ID(): true, foreignID: true}
			ag.avMu.Unlock()
			payload, err := tx.GetSignablePayloadWithInbound(true)
			require.NoError(t, err)
			signature, err := foreign.Sign(payload)
			require.NoError(t, err)
			att := &common.Attestation{PubKey: foreign.PubKey().Bytes(), Signature: signature}
			entered, release, prepared := make(chan struct{}), make(chan struct{}), make(chan struct{})
			ag.observationValidator = func(ctx context.Context, _ common.ObservedTx, _ *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
				close(entered)
				select {
				case <-release:
					p := canonicalTestProof(t, tx)
					close(prepared)
					return p, nil
				case <-ctx.Done():
					return tctypes.ObservationValidation{}, ctx.Err()
				}
			}
			ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error {
				return errors.New("silent tip replacement")
			}
			calls := 0
			grpcClient.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				calls++
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			if route == "late-retry" {
				require.NoError(t, ag.observedTxs[key].AddAttestation(att))
				ag.config.MinTimeBetweenAttestations = time.Nanosecond
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				switch route {
				case "peer":
					ag.handleActiveObservedTxAttestation(context.Background(), common.AttestTx{ObsTx: tx, Inbound: true, Attestation: att})
				case "state-transfer":
					ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: true, Attestations: []*common.Attestation{att}}}})
				case "late-retry":
					ag.reconcileObservedTx(context.Background(), key)
				}
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				close(release)
				<-done
				t.Fatal("route did not reach canonical proof")
			}
			ag.xmrErrataBarrier.Lock()
			close(release)
			<-prepared
			time.Sleep(80 * time.Millisecond)
			ag.xmrErrataBarrier.Unlock()
			<-done
			require.Zero(t, calls)
			require.Equal(t, 2, ag.observedTxs[key].UnsentCount())
			require.Nil(t, ag.observedTxs[key].deliveryDone)
			ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
				return canonicalTestProof(t, tx), nil
			}
			ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
			ag.deliverObservedTxAttestations(context.Background(), key, true)
			require.Equal(t, 1, calls, "a refused delivery stays retryable with fresh evidence")
		})
	}
}

func TestStartupLegacyReuseAcrossQuorumDeliveryRoutes(t *testing.T) {
	for _, marked := range []bool{false, true} {
		for _, route := range []string{"peer", "state-transfer", "late-retry"} {
			t.Run(fmt.Sprintf("marked=%t/%s", marked, route), func(t *testing.T) {
				f := newLegacyRecoveryFixture(t, marked)
				ag, _, _, receiver, _, _ := setupTestGossip(t)
				ag.batcher = nil
				f.observer.attestationGossip = ag
				ag.SetObserverStorage(f.storage)
				ag.observationValidationRequired = f.observer.requiresCanonicalObservation
				ag.observationValidator = f.observer.validateCanonicalObservation
				ag.observationGeneration = f.observer.observationGeneration
				ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
				peers := []*secp256k1.PrivKey{secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
				local, ok := ag.privKey.(*secp256k1.PrivKey)
				require.True(t, ok)
				var vals []common.PubKey
				for _, key := range append(peers, local) {
					pub, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, key.PubKey())
					require.NoError(t, err)
					vals = append(vals, common.PubKey(pub))
				}
				ag.setActiveValidators(vals)
				sends := 0
				receiver.sendQuorumTxFunc = func(_ context.Context, q *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
					sends++
					require.GreaterOrEqual(t, len(q.Attestations), 3)
					payload, err := q.ObsTx.GetSignablePayloadWithInbound(true)
					require.NoError(t, err)
					for _, attestation := range q.Attestations {
						require.NoError(t, verifySignature(payload, attestation.Signature, attestation.PubKey))
					}
					return nil, errors.New("keep validated quorum available for the route test")
				}
				tx := f.original
				var messages []common.AttestTx
				for _, key := range peers {
					messages = append(messages, s22aSignedObservation(t, tx, true, false, key))
				}
				key := mustObservedTxKey(t, tx, true, false)
				deliver := func() {
					switch route {
					case "peer":
						ag.handleActiveObservedTxAttestation(context.Background(), messages[0])
					case "state-transfer":
						ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: true, Attestations: []*common.Attestation{messages[0].Attestation}}}})
					case "late-retry":
						ag.deliverObservedTxAttestations(context.Background(), key, false)
					}
				}
				// Old peer signatures alone must never create a local validation record
				// or a startup marker, even when they already form a supermajority.
				for _, msg := range messages {
					ag.handleActiveObservedTxAttestation(context.Background(), msg)
				}
				deliver()
				require.Zero(t, sends)
				require.Empty(t, ag.observationValidations)
				tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
				require.NoError(t, err)
				if !marked {
					require.Nil(t, tombstone)
					require.Error(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
					deliver()
					require.Zero(t, sends)
					return
				}
				assertLegacyMarker(t, tombstone.OrphanOccurrences[0], true)
				fresh := f.reextract(t, strings.Repeat("b", 64))
				for _, msg := range messages {
					ag.handleActiveObservedTxAttestation(context.Background(), msg)
				}
				require.Zero(t, sends, "a startup marker and canonical deck alone do not create a local vote validation")
				oldBytes, err := tx.GetSignablePayloadWithInbound(true)
				require.NoError(t, err)
				newBytes, err := fresh.GetSignablePayloadWithInbound(true)
				require.NoError(t, err)
				require.Equal(t, oldBytes, newBytes)
				require.NoError(t, ag.AttestObservedTx(context.Background(), &fresh, true, false))
				require.Equal(t, 1, sends)
				sends = 0
				receiver.sendQuorumTxFunc = func(_ context.Context, q *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
					sends++
					require.GreaterOrEqual(t, len(q.Attestations), 3)
					return &ebifrost.SendQuorumTxResult{}, nil
				}
				deliver()
				require.Equal(t, 1, sends)
				deliver()
				require.Equal(t, 1, sends, "the same pending quorum must not be delivered twice")
			})
		}
	}
}

func TestStartupLegacyReuseRejectsStaleProofOnEveryDeliveryRoute(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late-retry"} {
		t.Run(route, func(t *testing.T) {
			f := newLegacyRecoveryFixture(t, true)
			fresh := f.reextract(t, strings.Repeat("b", 64))
			ag, _, _, receiver, _, _ := setupTestGossip(t)
			ag.batcher = nil
			ag.avMu.Lock()
			ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
			ag.avMu.Unlock()
			f.observer.attestationGossip = ag
			ag.SetObserverStorage(f.storage)
			ag.observationValidationRequired = f.observer.requiresCanonicalObservation
			ag.observationValidator = f.observer.validateCanonicalObservation
			ag.observationGeneration = f.observer.observationGeneration
			ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
			sends := 0
			receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				sends++
				return nil, errors.New("retain pending quorum")
			}
			require.NoError(t, ag.AttestObservedTx(context.Background(), &fresh, true, false))
			require.Equal(t, 1, sends)
			local, ok := ag.privKey.(*secp256k1.PrivKey)
			require.True(t, ok)
			msg := s22aSignedObservation(t, fresh, true, false, local)
			f.client.validate = func(context.Context, tctypes.ObservationOccurrence) (tctypes.ObservationValidation, error) {
				return tctypes.ObservationValidation{}, tctypes.ErrObservedTxOrphaned
			}
			sends = 0
			switch route {
			case "peer":
				ag.handleActiveObservedTxAttestation(context.Background(), msg)
			case "state-transfer":
				ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: fresh, Inbound: true, Attestations: []*common.Attestation{msg.Attestation}}}})
			case "late-retry":
				ag.deliverObservedTxAttestations(context.Background(), mustObservedTxKey(t, fresh, true, false), false)
			}
			require.Zero(t, sends)
			require.Empty(t, ag.observationValidations)
			f.observer.drainLocalReobservations()
			replacement := f.reextract(t, strings.Repeat("c", 64))
			require.ErrorContains(t, ag.AttestObservedTx(context.Background(), &replacement, true, false), "re-entry held")
		})
	}
}

func TestCanonicalLateVotesAfterCommit(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late-retry"} {
		for _, failure := range []string{"none", "timeout", "orphan", "generation"} {
			t.Run(route+"/"+failure, func(t *testing.T) {
				client := &durableObserverTestClient{}
				o, store := newCommittedRetryObserver(t, t.TempDir(), client)
				tx, deckKey := committedRetryDeck(t, o, true)
				ag, _, _, receiver, _, _ := setupTestGossip(t)
				ag.batcher = nil
				ag.SetObserverStorage(store)
				ag.SetObserverHandleObservedTxCommitted(o)
				peers := []*secp256k1.PrivKey{secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
				local, ok := ag.privKey.(*secp256k1.PrivKey)
				require.True(t, ok)
				var vals []common.PubKey
				for _, key := range append(peers, local) {
					pub, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, key.PubKey())
					require.NoError(t, err)
					vals = append(vals, common.PubKey(pub))
				}
				ag.setActiveValidators(vals)
				ag.observationValidationRequired = func(common.Chain) bool { return true }
				generation := uint64(1)
				validationErr := error(nil)
				checks := 0
				ag.observationGeneration = func(common.Chain) uint64 { return generation }
				ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
					checks++
					return canonicalTestProof(t, tx), validationErr
				}
				ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
				sends := 0
				receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
					sends++
					return &ebifrost.SendQuorumTxResult{}, nil
				}
				require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
				first := s22aSignedObservation(t, tx, true, false, peers[0])
				second := s22aSignedObservation(t, tx, true, false, peers[1])
				ag.handleActiveObservedTxAttestation(context.Background(), first)
				ag.handleActiveObservedTxAttestation(context.Background(), second)
				require.Equal(t, 1, sends)
				own := s22aSignedObservation(t, tx, true, false, local)
				payload, err := (&common.QuorumTx{ObsTx: tx, Inbound: true, Attestations: []*common.Attestation{own.Attestation, first.Attestation, second.Attestation}}).Marshal()
				require.NoError(t, err)
				ag.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: payload})
				require.NotContains(t, o.onDeck, deckKey, "successful final callback removed deck")
				key := mustObservedTxKey(t, tx, true, false)
				require.Contains(t, ag.observedTxs, key, "bucket remains for late votes")
				require.Len(t, ag.observationValidations, 1, "commit must retain local provenance for late votes")
				late := s22aSignedObservation(t, tx, true, false, peers[2])
				deliver := func() {
					switch route {
					case "peer":
						ag.handleActiveObservedTxAttestation(context.Background(), late)
					case "state-transfer":
						ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: true, Attestations: []*common.Attestation{late.Attestation}}}})
					case "late-retry":
						ag.mu.Lock()
						state := ag.observedTxs[key]
						state.mu.Lock()
						addErr := state.AddAttestation(late.Attestation)
						state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
						state.mu.Unlock()
						ag.mu.Unlock()
						require.NoError(t, addErr)
						ag.reconcileObservedTx(context.Background(), key)
					}
				}
				checksBefore := checks
				switch failure {
				case "timeout":
					validationErr = context.DeadlineExceeded
				case "orphan":
					validationErr = tctypes.ErrObservedTxOrphaned
				case "generation":
					generation++
				}
				deliver()
				require.Greater(t, checks, checksBefore, "every route must fetch fresh evidence after commit")
				if failure == "none" {
					require.Equal(t, 2, sends)
				} else {
					require.Equal(t, 1, sends)
					validationErr = nil
					if failure == "timeout" {
						require.Len(t, ag.observationValidations, 1, "a transient failure must remain retryable without a deck item")
						deliver()
						require.Equal(t, 2, sends)
					} else {
						require.Empty(t, ag.observationValidations, "definitive invalidation revokes local provenance")
						deliver()
						require.Equal(t, 1, sends, "peer signatures cannot recreate local provenance")
					}
				}
				ag.mu.Lock()
				state := ag.observedTxs[key]
				state.mu.Lock()
				state.lastAttestationsSent = time.Now().Add(-ag.config.NonQuorumTimeout - time.Second)
				state.mu.Unlock()
				ag.mu.Unlock()
				ag.reconcileObservedTx(context.Background(), key)
				require.NotContains(t, ag.observedTxs, key)
				require.Empty(t, ag.observationValidations, "retained provenance expires with its bucket")
			})
		}
	}
}

func setupPostCommitAdmission(t *testing.T, inbound, legacy bool) (*legacyRecoveryFixture, *AttestationGossip, common.ObservedTx, []*secp256k1.PrivKey, *MockGRPCClient) {
	t.Helper()
	f := newLegacyRecoveryFixture(t, false)
	if !inbound {
		source, err := f.item.ObservedVaultPubKey.GetAddress(common.XMRChain)
		require.NoError(t, err)
		f.item.Sender = source.String()
		f.item.Memo = "CONSOLIDATE"
	}
	if !legacy {
		f.item.BlockHash = strings.Repeat("a", 64)
	}
	old := errataOrderingTxIn(common.XMRChain, 100, 10, f.item)
	require.NoError(t, f.storage.AddOrUpdateTx(old))
	require.NoError(t, f.observer.restoreDeck())
	if !legacy {
		require.NoError(t, f.observer.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, f.item.Tx, 100, f.item.BlockHash)))
	}
	fresh := f.reextract(t, strings.Repeat("b", 64))
	ag, _, _, receiver, _, _ := setupTestGossip(t)
	ag.batcher = nil
	f.observer.attestationGossip = ag
	ag.SetObserverStorage(f.storage)
	ag.SetObserverHandleObservedTxCommitted(f.observer)
	ag.observationValidationRequired = f.observer.requiresCanonicalObservation
	ag.observationGeneration = f.observer.observationGeneration
	ag.observationValidator = f.observer.validateCanonicalObservation
	ag.observationTipValidator = func(context.Context, common.ObservedTx, tctypes.ObservationValidation) error { return nil }
	peers := []*secp256k1.PrivKey{secp256k1.GenPrivKey(), secp256k1.GenPrivKey(), secp256k1.GenPrivKey()}
	local, ok := ag.privKey.(*secp256k1.PrivKey)
	require.True(t, ok)
	var vals []common.PubKey
	for _, key := range append(peers, local) {
		pub, err := cosmos.Bech32ifyPubKey(cosmos.Bech32PubKeyTypeAccPub, key.PubKey())
		require.NoError(t, err)
		vals = append(vals, common.PubKey(pub))
	}
	ag.setActiveValidators(vals)
	return f, ag, fresh, peers, receiver
}

func commitPostAdmission(t *testing.T, f *legacyRecoveryFixture, ag *AttestationGossip, tx common.ObservedTx, peers []*secp256k1.PrivKey, inbound bool) {
	t.Helper()
	require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, inbound, false))
	first := s22aSignedObservation(t, tx, inbound, false, peers[0])
	second := s22aSignedObservation(t, tx, inbound, false, peers[1])
	ag.handleActiveObservedTxAttestation(context.Background(), first)
	ag.handleActiveObservedTxAttestation(context.Background(), second)
	local, ok := ag.privKey.(*secp256k1.PrivKey)
	require.True(t, ok)
	own := s22aSignedObservation(t, tx, inbound, false, local)
	data, err := (&common.QuorumTx{ObsTx: tx, Inbound: inbound, Attestations: []*common.Attestation{own.Attestation, first.Attestation, second.Attestation}}).Marshal()
	require.NoError(t, err)
	ag.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: data})
	require.Empty(t, f.observer.onDeck)
}

func TestLocalAdmissionSurvivesFinalCommit(t *testing.T) {
	for _, kind := range []string{"legacy-inbound", "legacy-outbound", "remined-outbound"} {
		for _, route := range []string{"peer", "state-transfer", "late-retry", "batch-enqueue", "state-export"} {
			t.Run(kind+"/"+route, func(t *testing.T) {
				inbound := kind == "legacy-inbound"
				f, ag, tx, peers, receiver := setupPostCommitAdmission(t, inbound, kind != "remined-outbound")
				sends := 0
				receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
					sends++
					return &ebifrost.SendQuorumTxResult{}, nil
				}
				commitPostAdmission(t, f, ag, tx, peers, inbound)
				require.Equal(t, 1, sends)
				late := s22aSignedObservation(t, tx, inbound, false, peers[2])
				key := mustObservedTxKey(t, tx, inbound, false)
				switch route {
				case "peer":
					ag.handleActiveObservedTxAttestation(context.Background(), late)
				case "state-transfer":
					ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: inbound, Attestations: []*common.Attestation{late.Attestation}}}})
				case "late-retry":
					ag.mu.Lock()
					state := ag.observedTxs[key]
					state.mu.Lock()
					err := state.AddAttestation(late.Attestation)
					state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
					state.mu.Unlock()
					ag.mu.Unlock()
					require.NoError(t, err)
					ag.reconcileObservedTx(context.Background(), key)
				case "batch-enqueue":
					batcher := NewAttestationBatcher(ag.host, ag.logger, getSharedTestMetrics(), time.Second, 100, time.Second, 1)
					ag.batcher = batcher
					ag.SetObserverStorage(f.storage)
					ag.enqueueObservedTxAttestation(late)
					require.Len(t, batcher.observedTxBatch, 1, "batch admission must agree with gossip after the deck is gone")
					return
				case "state-export":
					stream := NewAutoResponderStream(ag.host.ID())
					require.NoError(t, ag.sendAttestationStateBatch(stream, 0, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: inbound, Attestations: []*common.Attestation{late.Attestation}}}}))
					messages := ParseMessages(stream.GetWrittenData())
					require.Len(t, messages, 2)
					var sent common.QuorumState
					require.NoError(t, sent.Unmarshal(bytes.TrimPrefix(messages[1], prefixBatchData)))
					require.Len(t, sent.QuoTxs, 1)
					return
				}
				require.Equal(t, 2, sends, "a locally admitted occurrence must remain forwardable after commitment")
			})
		}
	}
}

func TestLocalAdmissionRejectsLaterInvalidation(t *testing.T) {
	for _, inbound := range []bool{true, false} {
		for _, kind := range []string{"local-orphan", "network-errata", "permanent", "generation", "expired"} {
			t.Run(fmt.Sprintf("inbound=%t/%s", inbound, kind), func(t *testing.T) {
				f, ag, tx, peers, receiver := setupPostCommitAdmission(t, inbound, true)
				sends := 0
				receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
					sends++
					return &ebifrost.SendQuorumTxResult{}, nil
				}
				commitPostAdmission(t, f, ag, tx, peers, inbound)
				switch kind {
				case "local-orphan":
					require.NoError(t, f.observer.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, tx.Tx.ID.String(), 100, strings.Repeat("b", 64))))
				case "network-errata":
					require.NoError(t, f.observer.filterLegacyErrataTx(tctypes.ErrataBlock{Height: 125, Txs: []tctypes.ErrataTx{{Chain: common.XMRChain, TxID: tx.Tx.ID}}}))
				case "permanent":
					require.NoError(t, f.storage.recordLocalErrataCommitted(common.ErrataTx{Chain: common.XMRChain, Id: tx.Tx.ID}, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_REVERTED))
					require.NoError(t, f.storage.recordErrataVoterResult(common.ErrataTx{Chain: common.XMRChain, Id: tx.Tx.ID}, true, nil))
				case "generation":
					f.client.InvalidateObservationView()
				case "expired":
					key := mustObservedTxKey(t, tx, inbound, false)
					ag.mu.Lock()
					state := ag.observedTxs[key]
					state.mu.Lock()
					state.lastAttestationsSent = time.Now().Add(-ag.config.NonQuorumTimeout - time.Second)
					state.mu.Unlock()
					ag.mu.Unlock()
					ag.reconcileObservedTx(context.Background(), key)
				}
				before := sends
				ag.handleActiveObservedTxAttestation(context.Background(), s22aSignedObservation(t, tx, inbound, false, peers[2]))
				require.Equal(t, before, sends)
				require.Error(t, ag.AttestObservedTx(context.Background(), &tx, true, false), "outbound evidence cannot mint an inbound validation record after commit")
			})
		}
	}
}

func TestDuplicateBucketExpiryPreservesLocalProvenance(t *testing.T) {
	ag, _, _, _, _, _ := setupTestGossip(t)
	ag.batcher = nil
	tx, _ := s22aMigrationObservation(t)
	tx.BlockHeight, tx.FinaliseHeight, tx.XmrMinedHeight = 110, 110, 100
	ag.observationValidationRequired = func(common.Chain) bool { return true }
	ag.observationGeneration = func(common.Chain) uint64 { return 1 }
	ag.observationValidator = func(context.Context, common.ObservedTx, *tctypes.ObservationValidation) (tctypes.ObservationValidation, error) {
		return canonicalTestProof(t, tx), nil
	}
	require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
	local, ok := ag.privKey.(*secp256k1.PrivKey)
	require.True(t, ok)
	replay := s22aSignedObservation(t, tx, true, true, local)
	ag.handleObservedTxAttestation(context.Background(), replay)
	ordinary := mustObservedTxKey(t, tx, true, false)
	duplicate := mustObservedTxKey(t, tx, true, true)
	require.Contains(t, ag.observedTxs, ordinary)
	require.Contains(t, ag.observedTxs, duplicate)
	state := ag.observedTxs[duplicate]
	state.mu.Lock()
	state.lastAttestationsSent = time.Now().Add(-ag.config.NonQuorumTimeout - time.Second)
	state.mu.Unlock()
	ag.reconcileObservedTx(context.Background(), duplicate)
	require.NotContains(t, ag.observedTxs, duplicate)
	require.Len(t, ag.observationValidations, 1, "the sibling bucket still owns the provenance")
	state = ag.observedTxs[ordinary]
	state.mu.Lock()
	state.lastAttestationsSent = time.Now().Add(-ag.config.NonQuorumTimeout - time.Second)
	state.mu.Unlock()
	ag.reconcileObservedTx(context.Background(), ordinary)
	require.Empty(t, ag.observationValidations)
}

func TestPeerSignatureCannotCreateOutboundAdmission(t *testing.T) {
	f, ag, tx, peers, receiver := setupPostCommitAdmission(t, false, true)
	sends := 0
	receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
		sends++
		return &ebifrost.SendQuorumTxResult{}, nil
	}
	local, ok := ag.privKey.(*secp256k1.PrivKey)
	require.True(t, ok)
	// Importing our old signature is not a local signing/admission event.
	own := s22aSignedObservation(t, tx, false, false, local)
	first := s22aSignedObservation(t, tx, false, false, peers[0])
	second := s22aSignedObservation(t, tx, false, false, peers[1])
	ag.handleActiveObservedTxAttestation(context.Background(), own)
	ag.handleActiveObservedTxAttestation(context.Background(), first)
	ag.handleActiveObservedTxAttestation(context.Background(), second)
	require.Empty(t, ag.observationValidations)
	data, err := (&common.QuorumTx{ObsTx: tx, Inbound: false, Attestations: []*common.Attestation{own.Attestation, first.Attestation, second.Attestation}}).Marshal()
	require.NoError(t, err)
	ag.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: data})
	require.Empty(t, f.observer.onDeck)
	before := sends
	ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: tx, Inbound: false, Attestations: []*common.Attestation{own.Attestation}}}})
	ag.handleActiveObservedTxAttestation(context.Background(), s22aSignedObservation(t, tx, false, false, peers[2]))
	require.Equal(t, before, sends)
	require.Empty(t, ag.observationValidations)
}

func TestLocalAdmissionKeepsGenericCanonicalInboundProvenance(t *testing.T) {
	for _, chain := range []common.Chain{common.BTCChain, common.ETHChain} {
		t.Run(chain.String(), func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
			client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, generation: 1}
			o.chains = map[common.Chain]chainclients.ChainClient{chain: client}
			item := errataTestDeckItem(t, chain, 1500)
			item.BlockHeight = 100
			item.BlockHash = "CANONICAL"
			deck := errataOrderingTxIn(chain, 100, 10, item)
			o.onDeck[TxInKey(deck)] = deck
			require.NoError(t, storage.AddOrUpdateTx(deck))
			tombstone := errataTombstone{LocalOnly: true, Chain: chain, TxID: common.TxID(item.Tx), Generation: 1, OrphanOccurrences: []orphanOccurrence{{Height: 100, LegacyRebuild: true, FinaliseHeights: []int64{110}}}}
			data, err := json.Marshal(tombstone)
			require.NoError(t, err)
			require.NoError(t, storage.db.Put([]byte(errataTombstoneKey(chain, item.Tx)), data, nil))
			txs, _, err := o.getThorchainTxIns(deck, true, 110)
			require.NoError(t, err)
			require.Len(t, txs, 1)
			tx := txs[0]
			ag, _, _, receiver, _, _ := setupTestGossip(t)
			ag.batcher = nil
			o.attestationGossip = ag
			ag.SetObserverStorage(storage)
			ag.observationValidationRequired = o.requiresCanonicalObservation
			ag.observationGeneration = o.observationGeneration
			ag.observationValidator = o.validateCanonicalObservation
			receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				return nil, errors.New("retain test bucket")
			}
			require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, true, false))
			require.NoError(t, o.acceptObservedTxCommitted(tx, false))
			require.Empty(t, o.onDeck)
			require.True(t, ag.admitXMRObservation(tx, true), "non-XMR canonical clients also rely on stored occurrence provenance after commit")
			require.False(t, ag.admitXMRObservation(tx, false), "signed direction is part of the provenance key")
			changed := tx
			changed.FinaliseHeight++
			require.False(t, ag.admitXMRObservation(changed, true), "a different payload cannot borrow the record")
			client.InvalidateObservationView()
			require.False(t, ag.admitXMRObservation(tx, true))
		})
	}
}

func TestHistoryExhaustionPurgesAllQueuedOccurrences(t *testing.T) {
	for _, kind := range []string{"occurrences", "payloads"} {
		t.Run(kind, func(t *testing.T) {
			f, ag, tx, _, _ := setupPostCommitAdmission(t, false, true)
			tomb, err := f.storage.getErrataTombstone(common.XMRChain, tx.Tx.ID.String())
			require.NoError(t, err)
			if kind == "occurrences" {
				for i := 0; i < 63; i++ {
					tomb.OrphanOccurrences = append(tomb.OrphanOccurrences, orphanOccurrence{Height: int64(1000 + i), BlockHash: fmt.Sprintf("old-%d", i), FinaliseHeights: []int64{int64(1010 + i)}})
				}
			} else {
				occurrence := orphanOccurrence{Height: 200, BlockHash: strings.Repeat("c", 64)}
				for i := 0; i < 64; i++ {
					occurrence.FinaliseHeights = append(occurrence.FinaliseHeights, int64(300+i))
				}
				tomb.OrphanOccurrences = append(tomb.OrphanOccurrences, occurrence)
			}
			raw, err := json.Marshal(tomb)
			require.NoError(t, err)
			require.NoError(t, f.storage.db.Put([]byte(errataTombstoneKey(common.XMRChain, tx.Tx.ID.String())), raw, nil))
			// The cleanup concerns height 200; the queued mined observation is at 100.
			current := f.item.Copy()
			current.BlockHeight, current.BlockHash = 200, strings.Repeat("c", 64)
			deck := errataOrderingTxIn(common.XMRChain, 200, 10, current)
			f.observer.onDeck[TxInKey(deck)] = deck
			require.NoError(t, f.storage.AddOrUpdateTx(deck))
			b := NewAttestationBatcher(ag.host, ag.logger, getSharedTestMetrics(), time.Second, 100, time.Second, 1)
			ag.batcher = b
			ag.SetObserverStorage(f.storage)
			require.NoError(t, ag.AttestObservedTx(context.Background(), &tx, false, false))
			instant := tx
			instant.XmrMinedHeight = 0
			require.NoError(t, ag.AttestObservedTx(context.Background(), &instant, false, true))
			sibling := tx
			sibling.Tx.ID = common.TxID(strings.Repeat("D", 64))
			require.NoError(t, ag.AttestObservedTx(context.Background(), &sibling, false, false))
			require.Len(t, b.observedTxBatch, 3)
			block := localInvalidationBlock(t, common.XMRChain, tx.Tx.ID.String(), 200, current.BlockHash)
			block.Txs = append(block.Txs, tctypes.ErrataTx{Chain: common.XMRChain, TxID: sibling.Tx.ID})
			f.storage.beforeErrataWrite = func() error { return errors.New("history hold write failed") }
			require.ErrorContains(t, f.observer.filterLegacyErrataTx(block), "history hold write failed")
			require.Len(t, b.observedTxBatch, 3, "an uncommitted hold cannot purge queued work")
			require.Len(t, ag.observedTxs, 3)
			saved, err := f.storage.getErrataTombstone(common.XMRChain, tx.Tx.ID.String())
			require.NoError(t, err)
			require.False(t, saved.HistoryExhausted)
			f.storage.beforeErrataWrite = nil
			require.NoError(t, f.observer.filterLegacyErrataTx(block))
			saved, err = f.storage.getErrataTombstone(common.XMRChain, tx.Tx.ID.String())
			require.NoError(t, err)
			require.True(t, saved.HistoryExhausted)
			require.False(t, ag.admitXMRObservation(tx, false))
			require.False(t, ag.admitXMRObservation(instant, false))
			require.Len(t, b.observedTxBatch, 1, "the TxID-wide hold purges other heights and instant outbounds")
			require.Equal(t, sibling.Tx.ID, b.observedTxBatch[0].ObsTx.Tx.ID)
			require.Len(t, ag.observedTxs, 1)
			require.Contains(t, ag.observedTxs, mustObservedTxKey(t, sibling, false, false))
			require.NoError(t, f.observer.filterLegacyErrataTx(block), "duplicate cleanup preserves the hold and sibling")
			host, ok := ag.host.(*MockHost)
			require.True(t, ok)
			remote := peer.ID("history-held-queue-peer")
			host.peers = append(host.peers, remote)
			b.setActiveValGetter(func() map[peer.ID]bool { return map[peer.ID]bool{remote: true} })
			sent := make(chan []byte, 1)
			b.broadcastToPeerFn = func(_ context.Context, _ peer.ID, data []byte) { sent <- append([]byte(nil), data...) }
			b.sendBatches(context.Background(), true)
			select {
			case data := <-sent:
				var batch common.AttestationBatch
				require.NoError(t, batch.Unmarshal(data))
				require.Len(t, batch.AttestTxs, 1)
				require.Equal(t, sibling.Tx.ID, batch.AttestTxs[0].ObsTx.Tx.ID, "a frame prepared after cleanup cannot contain the held TxID")
			case <-time.After(time.Second):
				t.Fatal("unaffected sibling was not broadcast")
			}
			require.NoError(t, f.observer.restoreDeck())
			saved, err = f.storage.getErrataTombstone(common.XMRChain, tx.Tx.ID.String())
			require.NoError(t, err)
			require.True(t, saved.HistoryExhausted, "startup preserves the all-height hold")
			require.False(t, ag.admitXMRObservation(tx, false))
		})
	}
}
