package observer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p-core/peer"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/monero"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/monero/sidecar"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"

	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	types "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
	stypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func newErrataOrderingObserver(t *testing.T) (*Observer, *ObserverStorage) {
	t.Helper()
	storage, tempDir := setupTestDB(t)
	t.Cleanup(func() { cleanupTestDB(t, storage, tempDir) })
	thornodeHeight := int64(100)
	return &Observer{
		logger:                          log.Logger,
		storage:                         storage,
		onDeck:                          make(map[txInKey]*types.TxIn),
		lock:                            &sync.Mutex{},
		permanentErrataQuarantineFn:     func(common.ErrataTx, int64) error { return nil },
		permanentErrataBroadcastBlockFn: func(common.ErrataTx) error { return nil },
		thorchainBridge: &MockThorchainBridge{
			getBlockHeightFunc: func() (int64, error) {
				thornodeHeight++
				return thornodeHeight, nil
			},
			getObservedTxVoterFunc: func(txID string) (*stypes.QueryObservedTxVoter, error) {
				return &stypes.QueryObservedTxVoter{TxID: common.TxID(txID), Reverted: true}, nil
			},
		},
	}, storage
}

func errataOrderingTxIn(
	chain common.Chain,
	height, confirmations int64,
	items ...*types.TxInItem,
) *types.TxIn {
	return &types.TxIn{
		Chain:                chain,
		TxArray:              items,
		Filtered:             true,
		ConfirmationRequired: confirmations,
	}
}

func errataOrderingItem(txID string, height int64, view string) *types.TxInItem {
	return &types.TxInItem{
		BlockHeight: height,
		Tx:          txID,
		Memo:        view,
		Sender:      "sender-" + view,
		To:          "to-" + view,
	}
}

// XMR is the chain this test's survival assertion applies to. Removal is
// scoped to the orphan height only for XMR, which pairs it with the TxID-wide
// tombstone backstop in reconcileCommittedXMRErrata; that is what lets a view
// re-mined at height 250 outlive an errata reported at height 100. On BTC a
// genuinely re-mined transaction never produces an errata in the first place
// (utxo/client_internal.go "still exists"), and BTC removal is TxID-wide.
func TestFilterErrataTxAtomicallyRemovesEveryViewAndExactDeckKey(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	first := errataOrderingTxIn(
		common.XMRChain,
		100,
		6,
		errataOrderingItem("tx-a", 100, "inbound"),
		errataOrderingItem("tx-a", 100, "outbound"),
		errataOrderingItem("tx-b", 100, "second-id"),
		errataOrderingItem("tx-keep", 100, "keep"),
	)
	second := errataOrderingTxIn(
		common.XMRChain,
		250,
		9,
		errataOrderingItem("tx-a", 250, "higher-height-deck-entry"),
	)
	firstKey, secondKey := TxInKey(first), TxInKey(second)
	observer.onDeck[firstKey] = first
	observer.onDeck[secondKey] = second
	require.NoError(t, storage.AddOrUpdateTx(first))
	require.NoError(t, storage.AddOrUpdateTx(second))

	err := observer.filterErrataTx(types.ErrataBlock{
		Height: 100,
		Txs: []types.ErrataTx{
			{Chain: common.XMRChain, TxID: common.TxID("tx-a")},
			{Chain: common.XMRChain, TxID: common.TxID("tx-b")},
		},
	})
	require.NoError(t, err)
	require.Len(t, observer.onDeck, 2)
	require.Len(t, observer.onDeck[firstKey].TxArray, 1)
	require.Equal(t, "tx-keep", observer.onDeck[firstKey].TxArray[0].Tx)
	require.Equal(t, int64(6), observer.onDeck[firstKey].ConfirmationRequired)
	require.Equal(t, "tx-a", observer.onDeck[secondKey].TxArray[0].Tx)

	// GetOnDeckTxs is the restart path. Confirmations make the real key 106,
	// not the orphan height 100; this catches deletion under the wrong key.
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 2)
	restoredIDs := make([]string, 0, 2)
	for _, txIn := range restored {
		require.Len(t, txIn.TxArray, 1)
		restoredIDs = append(restoredIDs, txIn.TxArray[0].Tx)
	}
	require.ElementsMatch(t, []string{"tx-keep", "tx-a"}, restoredIDs)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 2)
}

func TestErrataTombstoneWinsAgainstPausedOldObservationWorker(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	ready := make(chan struct{})
	resume := make(chan struct{})
	observer.beforeObservedTxDeckLock = func() {
		close(ready)
		<-resume
	}

	var rejected error
	stored := false
	item := errataOrderingItem("paused-old", 100, "old-branch")
	item.OnObservedTxStored = func() { stored = true }
	item.OnObservedTxRejected = func(err error) { rejected = err }
	done := make(chan struct{})
	var processErr error
	go func() {
		processErr = observer.processObservedTx(*errataOrderingTxIn(common.BTCChain, 100, 0, item))
		close(done)
	}()
	<-ready
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 100,
		Txs:    []types.ErrataTx{{Chain: common.BTCChain, TxID: common.TxID("paused-old")}},
	}))
	close(resume)
	<-done

	require.NoError(t, processErr)
	require.False(t, stored)
	require.ErrorIs(t, rejected, errObservedTxErrata)
	require.NotErrorIs(t, rejected, types.ErrObservedTxPermanentlyReverted)
	require.Empty(t, observer.onDeck)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Empty(t, restored)

	// The same signed transaction may later be mined at a new canonical
	// location. The old-worker fence must not become a TxID-wide quarantine.
	observer.beforeObservedTxDeckLock = nil
	canonicalStored := false
	canonical := errataOrderingItem("paused-old", 250, "canonical-remine")
	canonical.OnObservedTxStored = func() { canonicalStored = true }
	require.NoError(t, observer.processObservedTx(*errataOrderingTxIn(common.BTCChain, 250, 0, canonical)))
	require.True(t, canonicalStored)
	require.Len(t, observer.onDeck, 1)
}

func TestPendingErrataRejectsOnlyOrphanHeight(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	block := types.ErrataBlock{
		Height: 100,
		Txs:    []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID("pending")}},
	}
	require.NoError(t, observer.filterErrataTx(block))

	for _, height := range []int64{100, 250} {
		height := height
		t.Run(fmt.Sprintf("height-%d", height), func(t *testing.T) {
			stored := false
			var rejected error
			item := errataOrderingItem("pending", height, "replay")
			item.OnObservedTxStored = func() { stored = true }
			item.OnObservedTxRejected = func(err error) { rejected = err }
			require.NoError(t, observer.processObservedTx(*errataOrderingTxIn(common.XMRChain, height, 0, item)))
			if height == block.Height {
				require.False(t, stored)
				require.ErrorIs(t, rejected, types.ErrObservedTxOrphaned)
				require.NotErrorIs(t, rejected, types.ErrObservedTxPermanentlyReverted)
				return
			}
			require.True(t, stored)
			require.NoError(t, rejected)
		})
	}
	require.Len(t, observer.onDeck, 1)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
	require.Equal(t, int64(250), restored[0].TxArray[0].BlockHeight)
}

func TestPendingErrataRetriesAcrossObserverRestartUntilCommittedEvent(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("pending-restart")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 77,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	// A new Observer object over the same durable storage models process
	// restart after queue receipt/tombstone fsync but before attestation.
	restarted := &Observer{
		logger:                          log.Logger,
		storage:                         storage,
		onDeck:                          make(map[txInKey]*types.TxIn),
		lock:                            &sync.Mutex{},
		thorchainBridge:                 observer.thorchainBridge,
		permanentErrataQuarantineFn:     func(common.ErrataTx, int64) error { return nil },
		permanentErrataBroadcastBlockFn: func(common.ErrataTx) error { return nil },
	}
	attempts := 0
	restarted.errataAttestFn = func(context.Context, common.ErrataTx) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient gossip failure")
		}
		return nil
	}
	firstAttempt := time.Now()
	restarted.retryPendingErrataAt(context.Background(), firstAttempt)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	restarted.retryPendingErrataAt(context.Background(), firstAttempt.Add(errataAttestationRetryDelay(1)))
	pending, err = storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1, "local enqueue must not clear the durable outbox")
	require.Equal(t, 2, attempts)
	record, found, err := storage.GetPendingErrataTx(types.ErrataTx{Chain: errata.Chain, TxID: errata.Id})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint32(2), record.AttestationAttempts)

	// Only the committed-quorum event is a strong enough terminal receipt.
	require.NoError(t, restarted.handleErrataTxCommitted(errata, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION))
	pending, err = storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.True(t, tombstone.Committed)
}

func TestCallbackErrataUsesDurableRetryBackoffAndExhaustion(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := types.ErrataTx{Chain: common.XMRChain, TxID: common.TxID("callback-retry-ledger")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 79,
		Txs:    []types.ErrataTx{errata},
	}))

	record, found, err := storage.GetPendingErrataTx(errata)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, record.DeliverySeen)
	require.True(t, record.CleanupComplete)

	attempts := 0
	observer.errataAttestFn = func(context.Context, common.ErrataTx) error {
		attempts++
		return nil
	}
	firstAttempt := time.Now()
	observer.retryPendingErrataAt(context.Background(), firstAttempt)
	observer.retryPendingErrataAt(context.Background(), firstAttempt.Add(errataAttestationRetryDelay(1)-time.Nanosecond))
	require.Equal(t, 1, attempts, "durable backoff must suppress an early callback retry")

	observer.retryPendingErrataAt(context.Background(), firstAttempt.Add(errataAttestationRetryHorizon))
	require.Equal(t, 1, attempts, "the 24-hour horizon must quarantine instead of gossiping forever")
	record, found, err = storage.GetPendingErrataTx(errata)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, record.AttestationRetryExhausted)
	require.Equal(t, uint32(1), record.AttestationAttempts)
	pending, err := storage.GetPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCrashAfterLocalErrataEnqueueReplaysOutboxAfterRestart(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("crash-before-batch-send")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 78,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	firstEnqueues := 0
	observer.errataAttestFn = func(context.Context, common.ErrataTx) error {
		firstEnqueues++
		return nil // accepted only by the volatile in-memory batcher
	}
	firstAttempt := time.Now()
	observer.retryPendingErrataAt(context.Background(), firstAttempt)
	require.Equal(t, 1, firstEnqueues)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1, "local enqueue is not a durable terminal receipt")

	// Model a crash before the batcher writes to any peer. A fresh Observer over
	// the same LevelDB must enqueue the vote again.
	restarted := &Observer{
		logger:                          log.Logger,
		storage:                         storage,
		onDeck:                          make(map[txInKey]*types.TxIn),
		lock:                            &sync.Mutex{},
		thorchainBridge:                 observer.thorchainBridge,
		permanentErrataQuarantineFn:     func(common.ErrataTx, int64) error { return nil },
		permanentErrataBroadcastBlockFn: func(common.ErrataTx) error { return nil },
	}
	restartEnqueues := 0
	restarted.errataAttestFn = func(context.Context, common.ErrataTx) error {
		restartEnqueues++
		return nil
	}
	restarted.retryPendingErrataAt(context.Background(), firstAttempt.Add(errataAttestationRetryDelay(1)))
	require.Equal(t, 1, restartEnqueues)
	pending, err = storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1)

	require.NoError(t, restarted.handleErrataTxCommitted(errata, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION))
	pending, err = storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestDuplicateErrataHandoffPreservesCommittedGeneration(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("duplicate-handoff")}
	block := types.ErrataBlock{
		Height: 88,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}
	require.NoError(t, observer.filterErrataTx(block))
	require.NoError(t, observer.handleErrataTxCommitted(errata, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION))
	before, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.True(t, before.Committed)

	// Scanner crash after Observer fsync but before consuming OnStored replays
	// the same errata. It must not manufacture a new pending generation.
	require.NoError(t, observer.filterErrataTx(block))
	after, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.Equal(t, before.Generation, after.Generation)
	require.True(t, after.Committed)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
	_, found, err := storage.GetPendingErrataTx(types.ErrataTx{Chain: errata.Chain, TxID: errata.Id})
	require.NoError(t, err)
	require.False(t, found, "a duplicate callback must not reopen an already committed outbox entry")
}

func TestQuorumErrataCommittedEventClearsOutboxWithoutVolatileState(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("committed-event")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 91,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	gossip := &AttestationGossip{
		logger:    log.Logger,
		pubKey:    []byte("local-validator"),
		errataTxs: make(map[common.ErrataTx]*AttestationState[*common.ErrataTx]),
	}
	gossip.SetObserverHandleErrataTxCommitted(observer)
	payload, err := (&common.QuorumErrataTx{
		Outcome:  common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION,
		ErrataTx: &errata,
		Attestations: []*common.Attestation{{
			PubKey: gossip.pubKey,
		}},
	}).Marshal()
	require.NoError(t, err)
	gossip.handleQuorumErrataTxCommitted(&ebifrost.EventNotification{Payload: payload})

	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestQuorumErrataCommittedEventRetainsOutboxWithoutLocalAttestation(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("other-validator-event")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 92,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	gossip := &AttestationGossip{
		logger:    log.Logger,
		pubKey:    []byte("local-validator"),
		errataTxs: make(map[common.ErrataTx]*AttestationState[*common.ErrataTx]),
	}
	gossip.SetObserverHandleErrataTxCommitted(observer)
	payload, err := (&common.QuorumErrataTx{
		Outcome:  common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION,
		ErrataTx: &errata,
		Attestations: []*common.Attestation{{
			PubKey: []byte("other-validator"),
		}},
	}).Marshal()
	require.NoError(t, err)
	gossip.handleQuorumErrataTxCommitted(&ebifrost.EventNotification{Payload: payload})

	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.False(t, pending[0].Committed)
}

func TestLegacyCommittedErrataEventBeforeScannerHandoffDoesNotReopenOutbox(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("event-before-scanner")}
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	thornodeHeight := int64(100)
	bridge.getBlockHeightFreshFunc = func() (int64, error) { return thornodeHeight, nil }
	bridge.getObservedTxVoterFreshFunc = func(txID string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: common.TxID(txID), Reverted: false}, true, nil
	}
	quarantineCalls := 0
	observer.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		quarantineCalls++
		return nil
	}

	// A matching observation can already be durably on deck when a peer's
	// committed event wins the race. The event has no orphan location and must
	// not delete or reject that observation by TxID alone.
	var deckRejected error
	deckItem := errataOrderingItem(errata.Id.String(), 90, "pre-event-deck")
	deckItem.OnObservedTxRejected = func(err error) { deckRejected = err }
	deckTx := errataOrderingTxIn(errata.Chain, 90, 0, deckItem)
	deckKey := TxInKey(deckTx)
	observer.onDeck[deckKey] = deckTx
	require.NoError(t, storage.AddOrUpdateTx(deckTx))

	require.NoError(t, seedLegacyErrataReceipt(t, observer, errata))
	require.NoError(t, deckRejected)
	require.Contains(t, observer.onDeck, deckKey)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone)
	require.True(t, tombstone.Committed)
	require.Zero(t, tombstone.OrphanHeight)
	require.Equal(t, int64(101), tombstone.VerifyAfterHeight)
	require.Nil(t, tombstone.VoterReverted, "false is not authoritative at the event height")
	require.Zero(t, quarantineCalls)

	thornodeHeight = 101
	unresolved, err := observer.reconcileCommittedXMRErrata()
	require.NoError(t, err)
	require.Equal(t, 1, unresolved)
	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.Nil(t, tombstone.VoterReverted)
	require.Zero(t, quarantineCalls)

	// Once the local scanner supplies the orphan height, only that exact deck
	// location is removed and acknowledged as orphaned.
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 90,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))
	require.ErrorIs(t, deckRejected, types.ErrObservedTxOrphaned)
	require.NotErrorIs(t, deckRejected, types.ErrObservedTxPermanentlyReverted)
	require.Empty(t, observer.onDeck)

	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone)
	require.True(t, tombstone.Committed)
	require.Equal(t, int64(90), tombstone.OrphanHeight)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)

	restarted := &Observer{
		logger:  log.Logger,
		storage: storage,
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
	}
	require.NoError(t, restarted.restoreDeck())
	canonicalStored := false
	canonical := errataOrderingItem(errata.Id.String(), 93, "canonical-remine")
	canonical.OnObservedTxStored = func() { canonicalStored = true }
	require.NoError(t, restarted.processObservedTx(*errataOrderingTxIn(errata.Chain, 93, 0, canonical)))
	require.True(t, canonicalStored)
	require.Len(t, restarted.onDeck, 1)
}

func TestXMRCommittedErrataQuarantinesAfterPendingBarrierBeforeTerminalReceipt(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
	}
	rejected := false
	item := errataOrderingItem(errata.Id.String(), 120, "event-first-local-deck")
	item.OnObservedTxRejected = func(err error) {
		require.ErrorIs(t, err, types.ErrObservedTxPermanentlyReverted)
		rejected = true
	}
	txIn := errataOrderingTxIn(common.XMRChain, 120, 4, item)
	key := TxInKey(txIn)
	observer.onDeck[key] = txIn
	require.NoError(t, storage.AddOrUpdateTx(txIn))

	hookCalls := 0
	observer.permanentErrataQuarantineFn = func(got common.ErrataTx, height int64) error {
		hookCalls++
		require.Equal(t, errata, got)
		require.Zero(t, height, "event-first tombstone has no scanner height yet")
		tombstone, err := storage.getErrataTombstone(got.Chain, got.Id.String())
		require.NoError(t, err)
		require.NotNil(t, tombstone)
		require.True(t, tombstone.Committed, "delivery receipt must precede voter reconciliation")
		require.Nil(t, tombstone.VoterReverted, "permanent state must follow chain quarantine")
		hasDeckRow, err := storage.db.Has([]byte(createObserverTxKey(key.chain, key.height, key.allowFutureObservation)), nil)
		require.NoError(t, err)
		require.True(t, hasDeckRow, "event without an orphan location must not delete a deck row")
		require.Contains(t, observer.onDeck, key)
		require.False(t, rejected, "direct quarantine precedes the receipt callback")
		require.True(t, observer.lock.TryLock(), "quarantine hook ran while Observer lock was held")
		observer.lock.Unlock()
		return nil
	}

	require.NoError(t, observer.handleErrataTxCommitted(errata, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_REVERTED))
	require.Equal(t, 1, hookCalls)
	require.True(t, rejected)
	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.True(t, tombstone.Committed)
	require.NotNil(t, tombstone.VoterReverted)
	require.True(t, *tombstone.VoterReverted)
	require.NotContains(t, observer.onDeck, key)

	var higherRejected error
	higher := errataOrderingItem(errata.Id.String(), 250, "canonical-after-revert")
	higher.OnObservedTxRejected = func(err error) { higherRejected = err }
	require.NoError(t, observer.processObservedTx(*errataOrderingTxIn(common.XMRChain, 250, 0, higher)))
	require.ErrorIs(t, higherRejected, types.ErrObservedTxPermanentlyReverted)
	require.Empty(t, observer.onDeck)

	restarted := &Observer{
		logger:  log.Logger,
		storage: storage,
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
	}
	replayed := 0
	restarted.permanentErrataQuarantineFn = func(got common.ErrataTx, height int64) error {
		require.Equal(t, errata, got)
		require.Zero(t, height)
		replayed++
		return nil
	}
	require.NoError(t, restarted.replayPermanentErrataQuarantines())
	require.Equal(t, 1, replayed)
	var restartedRejected error
	remined := errataOrderingItem(errata.Id.String(), 300, "restart-after-revert")
	remined.OnObservedTxRejected = func(err error) { restartedRejected = err }
	require.NoError(t, restarted.processObservedTx(*errataOrderingTxIn(common.XMRChain, 300, 0, remined)))
	require.ErrorIs(t, restartedRejected, types.ErrObservedTxPermanentlyReverted)
	require.Empty(t, restarted.onDeck)
}

func TestXMRCommittedErrataQuarantineFailureRetriesOutcomeAfterRestart(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
	}
	injected := errors.New("injected XMR quarantine failure")
	observer.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error { return injected }
	require.NoError(t, observer.handleErrataTxCommitted(errata, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_REVERTED))

	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone)
	require.True(t, tombstone.Committed, "DeliverTx receipt must stop duplicate errata votes")
	require.Nil(t, tombstone.VoterReverted, "failed local quarantine must leave outcome retryable")
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)

	// A fresh Observer must not replay unresolved state as permanent. It retries
	// the explicit voter outcome and performs the idempotent local quarantine.
	restarted := &Observer{
		logger:  log.Logger,
		storage: storage,
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
		thorchainBridge: &MockThorchainBridge{
			getBlockHeightFunc: func() (int64, error) { return 1_000, nil },
			getObservedTxVoterFunc: func(txID string) (*stypes.QueryObservedTxVoter, error) {
				return &stypes.QueryObservedTxVoter{TxID: common.TxID(txID), Reverted: true}, nil
			},
		},
	}
	replayed := 0
	restarted.permanentErrataQuarantineFn = func(got common.ErrataTx, height int64) error {
		require.Equal(t, errata, got)
		require.Zero(t, height)
		replayed++
		return nil
	}
	require.NoError(t, restarted.replayPermanentErrataQuarantines())
	require.Zero(t, replayed)
	unresolved, reconcileErr := restarted.reconcileCommittedXMRErrata()
	require.NoError(t, reconcileErr)
	require.Zero(t, unresolved)
	require.Equal(t, 1, replayed)
	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.True(t, tombstone.Committed)
	require.NotNil(t, tombstone.VoterReverted)
	require.True(t, *tombstone.VoterReverted)
}

func TestLegacyXMRCommittedErrataVoterQueryFailureRetainsOutcomeRetry(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("abababababababababababababababababababababababababababababababab"),
	}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 75,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	queries := 0
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	bridge.getObservedTxVoterFreshFunc = func(txID string) (*stypes.QueryObservedTxVoter, bool, error) {
		queries++
		if queries == 1 {
			return nil, false, errors.New("voter block is not query-visible yet")
		}
		return &stypes.QueryObservedTxVoter{TxID: common.TxID(txID), Reverted: true}, true, nil
	}
	quarantines := 0
	observer.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		quarantines++
		return nil
	}

	require.NoError(t, seedLegacyErrataReceipt(t, observer, errata))
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending, "committed delivery must stop duplicate errata votes")

	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.True(t, tombstone.Committed)
	require.Nil(t, tombstone.VoterReverted)
	require.Zero(t, quarantines)

	unresolved, reconcileErr := observer.reconcileCommittedXMRErrata()
	require.NoError(t, reconcileErr)
	require.Zero(t, unresolved)
	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone.VoterReverted)
	require.True(t, *tombstone.VoterReverted)
	require.Equal(t, 1, quarantines)
}

func TestLegacyXMRCommittedErrataReceiptSurvivesConfirmationRPCOutage(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"),
	}
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	bridge.getBlockHeightFreshFunc = func() (int64, error) {
		return 0, errors.New("thornode height unavailable")
	}
	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return nil, false, errors.New("thornode voter unavailable")
	}

	require.NoError(t, seedLegacyErrataReceipt(t, observer, errata))
	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone)
	require.True(t, tombstone.Committed, "the one-shot event must be durable before REST confirmation")
	require.Zero(t, tombstone.VerifyAfterHeight)
	require.Nil(t, tombstone.VoterReverted)
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending, "an RPC outage must not reopen an already delivered vote")
}

func TestLegacyXMRMissingVoterRemainsRecheckableAfterFreshHeightBarrier(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("edededededededededededededededededededededededededededededededed"),
	}
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	height := int64(700)
	bridge.getBlockHeightFreshFunc = func() (int64, error) { return height, nil }
	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return nil, false, nil
	}

	require.NoError(t, seedLegacyErrataReceipt(t, observer, errata))
	tombstone, err := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.Equal(t, int64(701), tombstone.VerifyAfterHeight)
	require.Nil(t, tombstone.VoterReverted)

	height = 701
	unresolved, err := observer.reconcileCommittedXMRErrata()
	require.NoError(t, err)
	require.Equal(t, 1, unresolved)
	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.Nil(t, tombstone.VoterReverted)

	bridge.getObservedTxVoterFreshFunc = func(txID string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: common.TxID(txID), Reverted: true}, true, nil
	}
	unresolved, err = observer.reconcileCommittedXMRErrata()
	require.NoError(t, err)
	require.Zero(t, unresolved)
	tombstone, err = storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, err)
	require.NotNil(t, tombstone.VoterReverted)
	require.True(t, *tombstone.VoterReverted)
}

func TestUnresolvedCommittedErrataDefersOnlyXMRChainStart(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("fefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefe"),
	}
	require.NoError(t, storage.applyCommittedErrata(errata, nil))
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	bridge.getBlockHeightFreshFunc = func() (int64, error) { return 900, nil }
	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: errata.Id, Reverted: false}, true, nil
	}
	xmrChain := &errataStartOrderChain{}
	btcChain := &errataStartOrderChain{}
	observer.chains = map[common.Chain]chainclients.ChainClient{
		common.XMRChain: xmrChain,
		common.BTCChain: btcChain,
	}
	observer.stopChan = make(chan struct{})

	unresolved, err := observer.reconcileCommittedXMRErrata()
	require.NoError(t, err)
	require.Equal(t, 1, unresolved)
	observer.startConfiguredChainClients(true)
	require.Equal(t, 1, btcChain.starts, "unrelated chain clients must remain operational")
	require.Zero(t, xmrChain.starts, "XMR must not scan or rebroadcast before the outcome is classified")
	started := observer.startedChainClientSnapshot()
	require.Len(t, started, 1)
	require.Same(t, btcChain, started[0])
	for _, chain := range started {
		require.NoError(t, chain.RollbackBlockScanner())
	}
	require.Equal(t, 1, btcChain.rollbacks)
	require.Zero(t, xmrChain.rollbacks, "a deferred scanner has no rollback receiver")
	tombstone, getErr := storage.getErrataTombstone(errata.Chain, errata.Id.String())
	require.NoError(t, getErr)
	require.Equal(t, int64(901), tombstone.VerifyAfterHeight)
	require.Nil(t, tombstone.VoterReverted, "a false voter is not a permanent terminal")

	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: errata.Id, Reverted: true}, true, nil
	}
	observer.startDeferredXMRChain(context.Background())
	require.Equal(t, 1, xmrChain.starts)
	observer.stopStartedChainClients()
	require.Equal(t, 1, btcChain.stops)
	require.Equal(t, 1, xmrChain.stops)
}

func TestDeferredXMRChainCannotStartAfterObserverStop(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("abababababababababababababababababababababababababababababababab"),
	}
	require.NoError(t, storage.applyCommittedErrata(errata, nil))
	bridge, bridgeOK := observer.thorchainBridge.(*MockThorchainBridge)
	require.True(t, bridgeOK)
	bridge.getBlockHeightFreshFunc = func() (int64, error) { return 900, nil }
	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: errata.Id, Reverted: false}, true, nil
	}
	xmrChain := &errataStartOrderChain{}
	btcChain := &errataStartOrderChain{}
	observer.chains = map[common.Chain]chainclients.ChainClient{
		common.XMRChain: xmrChain,
		common.BTCChain: btcChain,
	}
	observer.stopChan = make(chan struct{})
	observer.startConfiguredChainClients(true)
	require.Equal(t, 1, btcChain.starts)

	observer.stopStartedChainClients()
	require.Equal(t, 1, btcChain.stops)
	require.Zero(t, xmrChain.stops)

	bridge.getObservedTxVoterFreshFunc = func(string) (*stypes.QueryObservedTxVoter, bool, error) {
		return &stypes.QueryObservedTxVoter{TxID: errata.Id, Reverted: true}, true, nil
	}
	observer.startDeferredXMRChain(context.Background())
	require.Zero(t, xmrChain.starts, "shutdown must win over late errata reconciliation")
}

func TestErrataTombstoneRetainsEveryOrphanHeight(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	txID := common.TxID("multi-location")
	for _, height := range []int64{100, 80} {
		require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
			Height: height,
			Txs:    []types.ErrataTx{{Chain: common.BTCChain, TxID: txID}},
		}))
	}
	tombstone, err := storage.getErrataTombstone(common.BTCChain, txID.String())
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{100, 80}, tombstone.OrphanHeights)
	require.Equal(t, uint64(2), tombstone.Generation)

	for _, height := range []int64{100, 80} {
		var rejected error
		item := errataOrderingItem(txID.String(), height, fmt.Sprintf("stale-%d", height))
		item.OnObservedTxRejected = func(err error) { rejected = err }
		require.NoError(t, observer.processObservedTx(*errataOrderingTxIn(common.BTCChain, height, 0, item)))
		require.ErrorIs(t, rejected, types.ErrObservedTxOrphaned)
	}
	canonicalStored := false
	canonical := errataOrderingItem(txID.String(), 120, "canonical")
	canonical.OnObservedTxStored = func() { canonicalStored = true }
	require.NoError(t, observer.processObservedTx(*errataOrderingTxIn(common.BTCChain, 120, 0, canonical)))
	require.True(t, canonicalStored)
}

type errataStartOrderChain struct {
	mockChainClient
	starts    int
	stops     int
	rollbacks int
}

func (c *errataStartOrderChain) Start(
	chan types.TxIn,
	chan types.ErrataBlock,
	chan types.Solvency,
	chan common.NetworkFee,
) {
	c.starts++
}

func (c *errataStartOrderChain) Stop() {
	c.stops++
}

func (c *errataStartOrderChain) RollbackBlockScanner() error {
	c.rollbacks++
	return nil
}

func TestObserverStartupReplaysOnlyExplicitlyRevertedXMRBeforeChainStart(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	pending := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"),
	}
	delivered := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"),
	}
	reverted := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"),
	}
	require.NoError(t, storage.applyErrata(types.ErrataBlock{
		Height: 44,
		Txs:    []types.ErrataTx{{Chain: pending.Chain, TxID: pending.Id}},
	}, nil))
	require.NoError(t, storage.applyCommittedErrata(delivered, nil))
	require.NoError(t, storage.recordErrataVoterResult(delivered, false, nil))
	require.NoError(t, storage.applyCommittedErrata(reverted, nil))
	require.NoError(t, storage.recordErrataVoterResult(reverted, true, nil))

	seen := make(map[common.TxID]int64)
	observer.permanentErrataQuarantineFn = func(errata common.ErrataTx, height int64) error {
		seen[errata.Id] = height
		return nil
	}
	require.NoError(t, observer.replayPermanentErrataQuarantines())
	require.Equal(t, map[common.TxID]int64{reverted.Id: 0}, seen)

	chain := &errataStartOrderChain{}
	observer.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: chain}
	stopBeforeStart := errors.New("stop after proving replay order")
	deferred, err := observer.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, deferred)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observer.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		require.Zero(t, chain.starts)
		cancel()
		return stopBeforeStart
	}
	observer.startDeferredXMRChain(ctx)
	require.Zero(t, chain.starts)
}

func TestXMRPermanentErrataMissingChainHookFailsClosed(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	errata := common.ErrataTx{
		Chain: common.XMRChain,
		Id:    common.TxID("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"),
	}
	require.NoError(t, storage.applyCommittedErrata(errata, nil))
	require.NoError(t, storage.recordErrataVoterResult(errata, true, nil))
	observer.permanentErrataQuarantineFn = nil
	observer.chains = map[common.Chain]chainclients.ChainClient{
		common.XMRChain: &mockChainClient{},
	}
	require.ErrorContains(t, observer.replayPermanentErrataQuarantines(), "lacks permanent errata quarantine support")
}

func TestPendingErrataResubmitsAfterThrottleUntilCommittedEvent(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	ag, _, _, grpcClient, _, _ := setupTestGossip(t)
	observer.attestationGossip = ag
	ag.SetObserverHandleErrataTxCommitted(observer)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("durable-resubmit")}
	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 101,
		Txs:    []types.ErrataTx{{Chain: errata.Chain, TxID: errata.Id}},
	}))

	originalVerifySignature := verifySignature
	verifySignature = func(_, _, _ []byte) error { return nil }
	t.Cleanup(func() { verifySignature = originalVerifySignature })

	submissions := 0
	grpcClient.sendQuorumErrataFunc = func(
		context.Context,
		*common.QuorumErrataTx,
		...grpc.CallOption,
	) (*ebifrost.SendQuorumErrataTxResult, error) {
		submissions++
		return &ebifrost.SendQuorumErrataTxResult{}, nil
	}

	// The durable outbox contributes this node's vote; one peer vote completes
	// this implementation's two-of-three supermajority and produces the first
	// successful gRPC send.
	firstAttempt := time.Now()
	observer.retryPendingErrataAt(context.Background(), firstAttempt)
	ag.handleErrataAttestation(context.Background(), common.AttestErrataTx{
		ErrataTx: &errata,
		Attestation: &common.Attestation{
			PubKey:    []byte(fmt.Sprintf("peer-%d", 0)),
			Signature: []byte(fmt.Sprintf("signature-%d", 0)),
		},
	})
	require.Equal(t, 1, submissions)

	// A tick before the throttle expires remains deduped end to end.
	observer.retryPendingErrataAt(context.Background(), firstAttempt)
	require.Equal(t, 1, submissions)

	// No committed event arrived. Once the existing throttle expires, the
	// pending tombstone re-arms only uncommitted errata votes and resubmits.
	ag.mu.Lock()
	state := ag.errataTxs[errata]
	require.NotNil(t, state)
	state.mu.Lock()
	ag.mu.Unlock()
	state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
	state.mu.Unlock()
	secondAttempt := firstAttempt.Add(errataAttestationRetryDelay(1))
	observer.retryPendingErrataAt(context.Background(), secondAttempt)
	require.Equal(t, 2, submissions)

	state.mu.Lock()
	committedAttestations := state.AttestationsCopy()
	state.mu.Unlock()
	payload, err := (&common.QuorumErrataTx{
		Outcome:      common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION,
		ErrataTx:     &errata,
		Attestations: committedAttestations,
	}).Marshal()
	require.NoError(t, err)

	// A committed notification is not terminal until Observer fsync succeeds.
	// If that write fails, Gossip must leave votes uncommitted so the durable
	// tombstone can re-arm and submit them again.
	failCommittedWrite := true
	storage.beforeErrataWrite = func() error {
		if failCommittedWrite {
			failCommittedWrite = false
			return errors.New("injected committed tombstone fsync failure")
		}
		return nil
	}
	ag.handleQuorumErrataTxCommitted(&ebifrost.EventNotification{Payload: payload})
	pending, err := storage.getPendingErrata()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	state.mu.Lock()
	for _, attestation := range state.attestations {
		require.False(t, attestation.committed)
	}
	state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
	state.mu.Unlock()
	thirdAttempt := secondAttempt.Add(errataAttestationRetryDelay(2))
	observer.retryPendingErrataAt(context.Background(), thirdAttempt)
	require.Equal(t, 3, submissions)

	// The replayed committed event can now fsync the barrier and only then mark
	// the in-memory votes committed.
	ag.handleQuorumErrataTxCommitted(&ebifrost.EventNotification{Payload: payload})
	pending, err = storage.getPendingErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
	state.mu.Lock()
	for _, attestation := range state.attestations {
		require.True(t, attestation.committed)
	}
	state.mu.Unlock()

	// Even after another nominal retry interval, the committed tombstone is no
	// longer selected by the durable outbox.
	state.mu.Lock()
	state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
	state.mu.Unlock()
	observer.retryPendingErrataAt(context.Background(), thirdAttempt.Add(errataAttestationRetryDelay(3)))
	require.Equal(t, 3, submissions)
}

func TestCommittedErrataWithoutObserverHandlerStillMarksGossipState(t *testing.T) {
	errata := common.ErrataTx{Chain: common.BTCChain, Id: common.TxID("no-observer-handler")}
	attestation := &common.Attestation{PubKey: []byte("validator"), Signature: []byte("signature")}
	state := &AttestationState[*common.ErrataTx]{
		Item: &errata,
		attestations: []attestationSentState{{
			attestation: attestation,
			sent:        true,
		}},
	}
	gossip := &AttestationGossip{
		logger:    log.Logger,
		errataTxs: map[common.ErrataTx]*AttestationState[*common.ErrataTx]{errata: state},
	}
	payload, err := (&common.QuorumErrataTx{
		Outcome:      common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION,
		ErrataTx:     &errata,
		Attestations: []*common.Attestation{attestation},
	}).Marshal()
	require.NoError(t, err)

	gossip.handleQuorumErrataTxCommitted(&ebifrost.EventNotification{Payload: payload})
	state.mu.Lock()
	defer state.mu.Unlock()
	require.True(t, state.attestations[0].committed)
}

func TestErrataBatcherDeduplicatesDurableOutboxRetries(t *testing.T) {
	batcher := &AttestationBatcher{
		errataTxBatch: make([]*common.AttestErrataTx, 0, 2),
		maxBatchSize:  100,
		forceSendChan: make(chan struct{}, 1),
		logger:        log.Logger,
	}
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID("dedupe")}
	message := common.AttestErrataTx{
		ErrataTx: &errata,
		Attestation: &common.Attestation{
			PubKey:    []byte("same-pubkey"),
			Signature: []byte("same-signature"),
		},
	}
	batcher.AddErrataTx(message)
	batcher.AddErrataTx(message)
	require.Len(t, batcher.errataTxBatch, 1)
}

func TestRestoreDropsOnlyExactOrphanDeckRowWhenTombstoneAlreadyDurable(t *testing.T) {
	_, storage := newErrataOrderingObserver(t)
	orphan := errataOrderingTxIn(
		common.BTCChain,
		100,
		6,
		errataOrderingItem("stale-after-crash", 100, "orphan"),
	)
	canonical := errataOrderingTxIn(
		common.BTCChain,
		160,
		6,
		errataOrderingItem("stale-after-crash", 160, "canonical-remine"),
	)
	require.NoError(t, storage.AddOrUpdateTx(orphan))
	require.NoError(t, storage.AddOrUpdateTx(canonical))
	// Simulate storage left by an older/non-atomic handoff: tombstone durable,
	// the exact orphan deck row still present, and a canonical re-mining stored
	// at a later height.
	require.NoError(t, storage.applyErrata(types.ErrataBlock{
		Height: 100,
		Txs: []types.ErrataTx{{
			Chain: common.BTCChain,
			TxID:  common.TxID("stale-after-crash"),
		}},
	}, nil))
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
	require.Equal(t, int64(160), restored[0].TxArray[0].BlockHeight)
}

func TestObserverStartFailsClosedOnCorruptErrataTombstone(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	stale := errataOrderingTxIn(
		common.XMRChain,
		100,
		6,
		errataOrderingItem("corrupt-tombstone", 100, "stale"),
	)
	require.NoError(t, storage.AddOrUpdateTx(stale))
	require.NoError(t, storage.db.Put(
		[]byte(errataTombstoneKey(common.XMRChain, "corrupt-tombstone")),
		[]byte("{not-json"),
		nil,
	))

	err := observer.Start(context.Background())
	require.ErrorContains(t, err, "decode observer errata tombstone")
	require.Empty(t, observer.onDeck, "startup must not continue with a partial restore")
}

func TestInactiveTransitionRetainsAndActiveTransitionRegossipsXMRDeck(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	observer.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	bridge := &MockThorchainBridge2{
		nodeStatus:  stypes.NodeStatus_Standby,
		activeNodes: common.PubKeys{},
	}
	observer.thorchainBridge = bridge
	observer.attestationGossip = &AttestationGossip{
		logger: log.Logger,
		host:   NewMockHost(nil),
	}
	observer.chains = map[common.Chain]chainclients.ChainClient{
		common.XMRChain: &mockChainClient{},
	}
	observer.lastNodeStatus = stypes.NodeStatus_Active
	historical := errataOrderingTxIn(
		common.XMRChain,
		100,
		6,
		errataTestDeckItem(t, common.XMRChain, 3),
	)
	key := TxInKey(historical)
	observer.onDeck[key] = historical
	require.NoError(t, storage.AddOrUpdateTx(historical))

	observer.sendDeck(context.Background())
	require.Contains(t, observer.onDeck, key)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1, "inactive churn must retain the durable scanner handoff")

	regossiped := 0
	observer.sendObservedTxsFn = func(txs common.ObservedTxs, _ bool) {
		require.Equal(t, historical.TxArray[0].Tx, txs[0].Tx.ID.String())
		regossiped++
	}
	bridge.nodeStatus = stypes.NodeStatus_Active
	observer.sendDeck(context.Background())
	require.Equal(t, 1, regossiped)
	require.Contains(t, observer.onDeck, key)
}

func TestErrataStoredCallbackRunsAfterDurableAcceptance(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	observer.stopChan = make(chan struct{})
	observer.globalErrataQueue = make(chan types.ErrataBlock)
	observer.errataAttestFn = func(context.Context, common.ErrataTx) error {
		return errors.New("leave pending for retry")
	}
	stored := make(chan error, 1)
	block := types.ErrataBlock{
		Height: 90,
		Txs:    []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID("durable-ack")}},
		OnStored: func() {
			tombstone, err := storage.getErrataTombstone(common.XMRChain, "durable-ack")
			if err != nil {
				stored <- err
				return
			}
			if tombstone == nil {
				stored <- errors.New("stored callback ran before tombstone was readable")
				return
			}
			stored <- nil
		},
		OnRejected: func(err error) { stored <- err },
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go observer.processErrataTx(ctx)
	observer.globalErrataQueue <- block
	require.NoError(t, <-stored)
	close(observer.stopChan)
}

// A non-XMR errata must remove the on-deck view even when the errata height
// differs from the height the view was recorded at. UTXO mempool observations
// are stamped with the scan cursor rather than the mined height, so a tx seen
// in the mempool at 99 and later mined into 100 produces an errata at 100
// against a deck view at 99. Scoping removal to the errata height would strand
// that view, and mempool deck entries are never final, so the observer would
// keep re-attesting a view of a reverted TxID while attesting its errata.
func TestFilterErrataTxRemovesNonXMRViewAtDifferentHeight(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	txIn := errataOrderingTxIn(
		common.BTCChain,
		99,
		0,
		errataOrderingItem("mempool-drift", 99, "mempool-view"),
		errataOrderingItem("tx-keep", 99, "keep"),
	)
	key := TxInKey(txIn)
	observer.onDeck[key] = txIn
	require.NoError(t, storage.AddOrUpdateTx(txIn))

	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 100,
		Txs:    []types.ErrataTx{{Chain: common.BTCChain, TxID: common.TxID("mempool-drift")}},
	}))

	require.Len(t, observer.onDeck[key].TxArray, 1)
	require.Equal(t, "tx-keep", observer.onDeck[key].TxArray[0].Tx)

	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
	require.Len(t, restored[0].TxArray, 1)
	require.Equal(t, "tx-keep", restored[0].TxArray[0].Tx)
}

// The same drift on XMR is height-scoped: the view at another height survives
// filterErrataTx and is instead removed TxID-wide by the tombstone backstop in
// reconcileCommittedXMRErrata.
func TestFilterErrataTxKeepsXMRViewAtDifferentHeight(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	txIn := errataOrderingTxIn(
		common.XMRChain,
		99,
		0,
		errataOrderingItem("xmr-drift", 99, "view"),
	)
	key := TxInKey(txIn)
	observer.onDeck[key] = txIn
	require.NoError(t, storage.AddOrUpdateTx(txIn))

	require.NoError(t, observer.filterErrataTx(types.ErrataBlock{
		Height: 100,
		Txs:    []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID("xmr-drift")}},
	}))

	require.Len(t, observer.onDeck[key].TxArray, 1)
	require.Equal(t, "xmr-drift", observer.onDeck[key].TxArray[0].Tx)
}

// JSON keeps these regressions independent of the TxInItem field layout.
func hashedErrataItem(t *testing.T, txID string, height int64, hash string) *types.TxInItem {
	t.Helper()
	item := errataOrderingItem(txID, height, hash)
	data, err := json.Marshal(map[string]any{"block_hash": hash})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, item))
	return item
}

func localInvalidationBlock(t *testing.T, chain common.Chain, txID string, height int64, hash string) types.ErrataBlock {
	t.Helper()
	block := types.ErrataBlock{Height: height, Txs: []types.ErrataTx{{Chain: chain, TxID: common.TxID(txID)}}}
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"local_only":true,"block_hash":%q}`, hash)), &block))
	return block
}

func TestLocalInvalidationIsOccurrenceScopedAndDurable(t *testing.T) {
	for _, chain := range []common.Chain{common.XMRChain, common.BTCChain, common.ETHChain} {
		t.Run(chain.String(), func(t *testing.T) {
			observer, storage := newErrataOrderingObserver(t)
			old := errataOrderingTxIn(chain, 100, 10, hashedErrataItem(t, "local-orphan", 100, "A"))
			sameHeight := errataOrderingTxIn(chain, 100, 20, hashedErrataItem(t, "local-orphan", 100, "B"))
			later := errataOrderingTxIn(chain, 140, 20, hashedErrataItem(t, "local-orphan", 140, "C"))
			for _, deck := range []*types.TxIn{old, sameHeight, later} {
				observer.onDeck[TxInKey(deck)] = deck
				require.NoError(t, storage.AddOrUpdateTx(deck))
			}
			require.NoError(t, observer.filterLegacyErrataTx(localInvalidationBlock(t, chain, "local-orphan", 100, "A")))
			require.Len(t, observer.onDeck, 2, "a local orphan must not erase a canonical replacement")
			restored, err := storage.GetOnDeckTxs()
			require.NoError(t, err)
			require.Len(t, restored, 2)
			tombstone, err := storage.getErrataTombstone(chain, "local-orphan")
			require.NoError(t, err)
			require.NotNil(t, tombstone)
			require.True(t, tombstone.blocksTxInItem(old, old.TxArray[0]))
			require.False(t, tombstone.blocksTxInItem(sameHeight, sameHeight.TxArray[0]))
			require.False(t, tombstone.blocksTxInItem(later, later.TxArray[0]))
			outbox, err := storage.GetPendingErrata()
			require.NoError(t, err)
			require.Empty(t, outbox)
		})
	}
}

func TestLocalInvalidationAcknowledgesWithoutErrataVote(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	observer.stopChan = make(chan struct{})
	observer.globalErrataQueue = make(chan types.ErrataBlock)
	votes := 0
	observer.errataAttestFn = func(context.Context, common.ErrataTx) error { votes++; return nil }
	block := localInvalidationBlock(t, common.XMRChain, "never-vote", 100, "A")
	block.Persisted = make(chan error, 1)
	done := make(chan struct{})
	go func() { observer.processErrataTx(context.Background()); close(done) }()
	observer.globalErrataQueue <- block
	require.NoError(t, <-block.Persisted)
	close(observer.stopChan)
	<-done
	require.Zero(t, votes, "local invalidation must never become terminal network errata")
	outbox, err := storage.GetPendingErrata()
	require.NoError(t, err)
	require.Empty(t, outbox)
}

func TestLocalInvalidationFailedWritePreservesDeck(t *testing.T) {
	observer, storage := newErrataOrderingObserver(t)
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, hashedErrataItem(t, "failed-write", 100, "A"))
	observer.onDeck[TxInKey(deck)] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	storage.beforeErrataWrite = func() error { return errors.New("injected fsync failure") }
	block := localInvalidationBlock(t, common.XMRChain, "failed-write", 100, "A")
	require.Error(t, observer.filterLegacyErrataTx(block))
	require.Len(t, observer.onDeck, 1)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
	tombstone, err := storage.getErrataTombstone(common.XMRChain, "failed-write")
	require.NoError(t, err)
	require.Nil(t, tombstone)
	storage.beforeErrataWrite = nil
	require.NoError(t, observer.filterLegacyErrataTx(block))
	require.Empty(t, observer.onDeck)
}

func TestCleanupRestartRetainsPendingCanonicalRescan(t *testing.T) {
	storage, path := setupTestDB(t)
	defer func() { cleanupTestDB(t, storage, path) }()
	observer := &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn)}
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, hashedErrataItem(t, "restart-rescan", 100, "A"))
	observer.onDeck[TxInKey(deck)] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	block := localInvalidationBlock(t, common.XMRChain, "restart-rescan", 100, "A")
	block.Reobserve = true
	require.NoError(t, observer.filterLegacyErrataTx(block))
	require.Empty(t, observer.onDeck)
	require.NoError(t, storage.Close())
	var err error
	storage, err = NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	restarted := &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn)}
	require.NoError(t, restarted.restoreDeck())
	require.Empty(t, restarted.onDeck)
	require.Len(t, restarted.pendingLocalReobservations, 1, "cleanup must not erase the only durable rescan obligation")
	pending, err := storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, int64(10), pending[0].ConfirmationRequired, "conflicting-spend policy must retain the old requirement through cleanup/restart")
	require.NoError(t, storage.CompleteLocalReobservation(pending[0]))
	pending, err = storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

// These adapters model the shared contracts implemented by the UTXO and EVM clients. Network and
// persistence work must finish outside the Observer deck lock.
type canonicalIntegrationClient struct {
	validate func(context.Context, types.ObservationOccurrence) (types.ObservationValidation, error)
	*mockChainClient
	prepare            func(context.Context, []types.ObservationOccurrence) ([]types.ObservationOccurrence, error)
	ready              func(types.TxIn) bool
	estimate           func(types.TxIn) (int64, error)
	reobserve          func(types.ObservationOccurrence) error
	invalidator        func(context.Context, types.ErrataBlock) error
	startedWithBinding bool
	generation         uint64
}

func (c *canonicalIntegrationClient) PrepareObservationReadiness(ctx context.Context, occurrences []types.ObservationOccurrence) ([]types.ObservationOccurrence, error) {
	if c.prepare != nil {
		return c.prepare(ctx, occurrences)
	}
	return nil, nil
}

func (c *canonicalIntegrationClient) ConfirmationCountReady(tx types.TxIn) bool {
	if c.ready != nil {
		return c.ready(tx)
	}
	return false
}

func (c *canonicalIntegrationClient) GetConfirmationCountWithError(tx types.TxIn) (int64, error) {
	if c.estimate != nil {
		return c.estimate(tx)
	}
	return 10, nil
}

func (c *canonicalIntegrationClient) ValidateObservation(ctx context.Context, occurrence types.ObservationOccurrence) (types.ObservationValidation, error) {
	if c.validate != nil {
		return c.validate(ctx, occurrence)
	}
	return types.ObservationValidation{Occurrence: occurrence, TipHash: "tip", Generation: c.generation}, nil
}
func (c *canonicalIntegrationClient) ObservationGeneration() uint64 { return c.generation }
func (c *canonicalIntegrationClient) InvalidateObservationView()    { c.generation++ }
func (c *canonicalIntegrationClient) ReobserveOccurrence(occurrence types.ObservationOccurrence) error {
	if c.reobserve != nil {
		return c.reobserve(occurrence)
	}
	return nil
}

func (c *canonicalIntegrationClient) BindLocalObservationInvalidator(handler func(context.Context, types.ErrataBlock) error) error {
	c.invalidator = handler
	return nil
}

func (c *canonicalIntegrationClient) Start(chan types.TxIn, chan types.ErrataBlock, chan types.Solvency, chan common.NetworkFee) {
	c.startedWithBinding = c.invalidator != nil
}

func TestRestoreHashlessMinedItemsCreatesDurableRescan(t *testing.T) {
	for _, chain := range []common.Chain{common.XMRChain, common.BTCChain, common.ETHChain} {
		t.Run(chain.String(), func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
			o.chains = map[common.Chain]chainclients.ChainClient{chain: client}
			legacy := errataOrderingTxIn(chain, 100, 17, hashedErrataItem(t, "legacy-unanchored", 100, ""))
			anchored := errataOrderingTxIn(chain, 120, 10, hashedErrataItem(t, "anchored", 120, "B"))
			unmined := errataOrderingTxIn(chain, 130, 0, hashedErrataItem(t, "unmined-source", 130, ""))
			unmined.MemPool = true
			for _, deck := range []*types.TxIn{legacy, anchored, unmined} {
				require.NoError(t, storage.AddOrUpdateTx(deck))
			}
			require.NoError(t, o.restoreDeck())
			require.NotContains(t, o.onDeck, TxInKey(legacy), "an old hashless claim must never be relabelled with today's hash")
			require.Contains(t, o.onDeck, TxInKey(anchored))
			require.Contains(t, o.onDeck, TxInKey(unmined))
			pending, err := storage.PendingLocalReobservations()
			require.NoError(t, err)
			require.Equal(t, []types.ObservationOccurrence{{Chain: chain, TxID: "legacy-unanchored", Height: 100, ConfirmationRequired: 17}}, pending)
			outbox, err := storage.GetPendingErrata()
			require.NoError(t, err)
			require.Empty(t, outbox)
			// A second startup reads the obligation even though cleanup removed
			// the legacy deck item before a scanner accepted its request.
			restarted := &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: o.chains}
			require.NoError(t, restarted.restoreDeck())
			require.Len(t, restarted.pendingLocalReobservations, 1)
		})
	}
}

func TestRestoreHashlessFailedWriteStopsStartup(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}}
	legacy := errataOrderingTxIn(common.XMRChain, 100, 10, hashedErrataItem(t, "legacy-fsync", 100, ""))
	require.NoError(t, storage.AddOrUpdateTx(legacy))
	storage.beforeErrataWrite = func() error { return errors.New("legacy cleanup fsync failed") }
	require.ErrorContains(t, o.restoreDeck(), "legacy cleanup fsync failed")
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, restored, 1)
}

func TestDeckPreparationFindsOrphanBeforeReadiness(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
	o.lastNodeStatus = stypes.NodeStatus_Active
	o.attestationGossip = &AttestationGossip{logger: log.Logger}
	item := errataTestDeckItem(t, common.XMRChain, 800)
	item.BlockHash = "A"
	deck := errataOrderingTxIn(common.XMRChain, 100, 17, item)
	o.onDeck[TxInKey(deck)] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	checks, sends, rescans := 0, 0, 0
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
	client.prepare = func(_ context.Context, occurrences []types.ObservationOccurrence) ([]types.ObservationOccurrence, error) {
		require.True(t, o.lock.TryLock(), "daemon preparation must not hold the deck lock")
		o.lock.Unlock()
		checks++
		require.Len(t, occurrences, 1)
		require.Equal(t, int64(17), occurrences[0].ConfirmationRequired)
		return occurrences, types.ErrObservedTxOrphaned
	}
	client.reobserve = func(occurrence types.ObservationOccurrence) error {
		require.True(t, o.lock.TryLock(), "canonical rescan must not hold the deck lock")
		o.lock.Unlock()
		require.Equal(t, int64(17), occurrence.ConfirmationRequired)
		rescans++
		return errors.New("scanner temporarily unavailable")
	}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	o.sendObservedTxsFn = func(common.ObservedTxs, bool) { sends++ }
	o.sendDeck(context.Background())
	require.Equal(t, 1, checks)
	require.Equal(t, 1, rescans)
	require.Zero(t, sends)
	require.Empty(t, o.onDeck)
	pending, err := storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, int64(17), pending[0].ConfirmationRequired)
}

func TestReadinessRunsOutsideDeckLockAndDiscardsChangedSnapshot(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
	o.lastNodeStatus = stypes.NodeStatus_Active
	o.attestationGossip = &AttestationGossip{logger: log.Logger}
	item := errataTestDeckItem(t, common.XMRChain, 801)
	item.BlockHash = "A"
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, item)
	key := TxInKey(deck)
	o.onDeck[key] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	unlocked := false
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
	client.ready = func(types.TxIn) bool {
		if o.lock.TryLock() {
			unlocked = true
			// A concurrent cleanup can finish while the daemon request runs.
			delete(o.onDeck, key)
			o.lock.Unlock()
		}
		return true
	}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	sends := 0
	o.sendObservedTxsFn = func(common.ObservedTxs, bool) { sends++ }
	o.sendDeck(context.Background())
	require.True(t, unlocked)
	require.Zero(t, sends, "a readiness result for a removed deck must not become a vote")
}

func TestPolicyFailureRejectsBeforeDeckPersistence(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, estimate: func(types.TxIn) (int64, error) { return 0, errors.New("confirmation policy unavailable") }}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	item := errataTestDeckItem(t, common.XMRChain, 802)
	item.BlockHash, item.Sender, item.Memo = "A", "external-user", "SWAP:THOR.RUNE"
	var rejected error
	item.OnObservedTxRejected = func(err error) { rejected = err }
	require.ErrorContains(t, o.processObservedTx(types.TxIn{Chain: common.XMRChain, TxArray: []*types.TxInItem{item}}), "confirmation policy unavailable")
	require.ErrorContains(t, rejected, "confirmation policy unavailable")
	require.Empty(t, o.onDeck)
	restored, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Empty(t, restored)
}

func TestBindsDedicatedLocalInvalidatorBeforeClientStartup(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.BTCChain: client}
	_, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, client.startedWithBinding)
	require.NotNil(t, client.invalidator)
	block := localInvalidationBlock(t, common.BTCChain, "dedicated-handler", 100, "A")
	block.Persisted = make(chan error, 1)
	require.NoError(t, client.invalidator(context.Background(), block))
	require.NoError(t, <-block.Persisted)
	outbox, err := storage.GetPendingErrata()
	require.NoError(t, err)
	require.Empty(t, outbox)
	block.LocalOnly = false
	require.Error(t, client.invalidator(context.Background(), block), "this binding must never accept terminal errata")
}

type realXMRClientBridge struct{ *MockThorchainBridge }

func (b *realXMRClientBridge) GetAsgards() (stypes.Vaults, error)            { return nil, nil }
func (b *realXMRClientBridge) GetMimirWithRef(string, string) (int64, error) { return -1, nil }

// Real XMR client + daemon HTTP + Observer persistence + Gossip. No synthetic
// validation callback approves a vote. The daemon flips without scanner notice.
func TestXMRMissedOrphanRestartAndCanonicalRemining(t *testing.T) {
	for _, route := range []string{"peer", "state-transfer", "late-retry", "local-final"} {
		t.Run(route, func(t *testing.T) {
			hashA, hashB, hashC := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			var chainMu sync.Mutex
			head := int64(200)
			oldHash := hashA
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				chainMu.Lock()
				defer chainMu.Unlock()
				switch r.URL.Path {
				case "/v1/monero/info":
					info := sidecar.Info{Protocol: sidecar.ProtocolName, APIMajor: sidecar.APIMajorV2, StateSchema: sidecar.StateSchemaV4, Network: "stagenet", GitCommit: strings.Repeat("1", 40), Capabilities: []string{sidecar.CapabilityAtomicOutgoingV2, sidecar.CapabilityBalanceReconciliation, sidecar.CapabilityBoundRecovery, sidecar.CapabilityPerVaultKeyStatus, sidecar.CapabilityRestartReservation, sidecar.CapabilityDeadOutgoingQuarantine, sidecar.CapabilityScannerContinuity, sidecar.CapabilityDurableInboundReplay, sidecar.CapabilityScannerBoundedRewind, sidecar.CapabilitySharePlanQuarantine, sidecar.CapabilityVerifiedAbsenceBalance, "canonical-outgoing-observation-v1", "canonical-tx-location-v1", "monero-network-identity-v1"}}
					data, encodeErr := json.Marshal(info)
					if encodeErr != nil {
						t.Error(encodeErr)
						http.Error(w, "fixture encoding failed", 500)
						return
					}
					var envelope map[string]any
					if decodeErr := json.Unmarshal(data, &envelope); decodeErr != nil {
						t.Error(decodeErr)
						http.Error(w, "fixture decoding failed", 500)
						return
					}
					// Private daemon-identity enforcement is also preserved in
					// the assembled candidate; older Info readers ignore these.
					envelope["monero_nettype"] = "mainnet"
					envelope["monero_genesis_hash"] = "418015bb9ae982a1975da7d79277c2705727a56894ba0fb246adaabb1f4632e3"
					_ = json.NewEncoder(w).Encode(envelope)
				case "/v1/monero/sessions/clear":
					_ = json.NewEncoder(w).Encode(map[string]any{"cleared_sessions": 0, "status": "ok"})
				case "/v1/monero/chain/height":
					_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: head})
				default:
					height, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
					if err != nil {
						http.NotFound(w, r)
						return
					}
					hash := hashC
					if height == 100 {
						hash = oldHash
					}
					if height == head {
						hash = strings.Repeat("d", 63) + strconv.FormatInt(head%10, 10)
					}
					_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: height, Hash: hash})
				}
			}))
			defer server.Close()
			storage, dbPath := setupTestDB(t)
			t.Cleanup(func() { cleanupTestDB(t, storage, dbPath) })
			o := &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr()}
			bridge := &realXMRClientBridge{MockThorchainBridge: &MockThorchainBridge{}}
			cfg := config.BifrostChainConfiguration{ChainID: common.XMRChain, ChainNetwork: "mainnet", SignerEndpoint: server.URL, SignerExpectedNetwork: "stagenet", SignerAllowInsecureHTTP: true, BlockScanner: config.BifrostBlockScannerConfiguration{ChainID: common.XMRChain, StartBlockHeight: 200, DBPath: t.TempDir()}}
			client, err := monero.NewClient(nil, cfg, &tss.TssServer{}, bridge, getSharedTestMetrics())
			require.NoError(t, err)
			defer func() {
				if client != nil {
					client.Stop()
				}
			}()
			o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
			ag, _, _, receiver, _, _ := setupTestGossip(t)
			ag.batcher = nil
			ag.avMu.Lock()
			ag.activeVals = map[peer.ID]bool{ag.host.ID(): true}
			ag.avMu.Unlock()
			wire := func(observer *Observer) {
				observer.attestationGossip = ag
				ag.SetObserverStorage(observer.storage)
				ag.observationValidationRequired = observer.requiresCanonicalObservation
				ag.observationGeneration = observer.observationGeneration
				ag.observationTipValidator = observer.refreshCanonicalObservationTip
				ag.observationValidator = func(ctx context.Context, tx common.ObservedTx, previous *types.ObservationValidation) (types.ObservationValidation, error) {
					proof, validateErr := observer.validateCanonicalObservation(ctx, tx, previous)
					// Exercise the refresh path deterministically, even on fast runners.
					proof.TipCheckedAt = time.Now().Add(-100 * time.Millisecond)
					return proof, validateErr
				}
			}
			wire(o)
			item := errataTestDeckItem(t, common.XMRChain, 811)
			sender, err := randomXMRObservedPubKey(t).GetAddress(common.XMRChain)
			require.NoError(t, err)
			item.Sender, item.Memo, item.BlockHash = sender.String(), "NOOP", hashA
			old := errataOrderingTxIn(common.XMRChain, 100, 10, item)
			require.NoError(t, o.processObservedTx(*old))
			txs, invalid, err := o.getThorchainTxIns(old, true, 110)
			require.NoError(t, err)
			require.Empty(t, invalid)
			require.Len(t, txs, 1)
			oldTx := txs[0]
			attempts := 0
			receiver.sendQuorumTxFunc = func(context.Context, *common.QuorumTx, ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				attempts++
				return nil, errors.New("retain original quorum for retry")
			}
			require.NoError(t, ag.AttestObservedTx(context.Background(), &oldTx, true, false))
			require.Equal(t, 1, attempts)
			payload, err := oldTx.GetSignablePayloadWithInbound(true)
			require.NoError(t, err)
			signature, err := ag.privKey.Sign(payload)
			require.NoError(t, err)
			replay := common.AttestTx{ObsTx: oldTx, Inbound: true, Attestation: &common.Attestation{PubKey: ag.pubKey, Signature: signature}}
			chainMu.Lock()
			oldHash = hashB
			head = 201
			chainMu.Unlock()
			attempts = 0
			switch route {
			case "local-final":
				require.ErrorIs(t, ag.AttestObservedTx(context.Background(), &oldTx, true, false), types.ErrObservedTxOrphaned)
				require.Zero(t, attempts, "a missed orphan must be detected before a local final attestation")
				// Delivery must independently discard the old local validation;
				// refusing a new signature does not revoke the old certificate.
				ag.handleObservedTxAttestation(context.Background(), replay)
			case "peer":
				ag.handleObservedTxAttestation(context.Background(), replay)
			case "state-transfer":
				ag.processAttestationStateBatch(ag.logger, common.QuorumState{QuoTxs: []*common.QuorumTx{{ObsTx: oldTx, Inbound: true, Attestations: []*common.Attestation{replay.Attestation}}}})
			case "late-retry":
				ag.mu.Lock()
				var key txKey
				for candidate, state := range ag.observedTxs {
					if state.Item.ObservedTx.Tx.ID.Equals(oldTx.Tx.ID) {
						key = candidate
						state.firstAttestationObserved = time.Now().Add(-time.Second)
						state.lastAttestationsSent = time.Now().Add(-ag.config.MinTimeBetweenAttestations - time.Second)
					}
				}
				ag.mu.Unlock()
				ag.reconcileObservedTx(context.Background(), key)
			}
			require.Zero(t, attempts, "the old signature must never escape on any retry route")
			require.Empty(t, ag.observationValidations)
			require.Len(t, o.pendingLocalReobservations, 1)
			o.drainLocalReobservations()
			require.Empty(t, o.onDeck)
			require.NoError(t, storage.Close())
			// Stop/reopen the real client to exercise its durable scanner job,
			// not just the Observer's memory map.
			client.Stop()
			client, err = monero.NewClient(nil, cfg, &tss.TssServer{}, bridge, getSharedTestMetrics())
			require.NoError(t, err)
			storage, err = NewObserverStorage(dbPath, config.LevelDBOptions{})
			require.NoError(t, err)
			o = &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: map[common.Chain]chainclients.ChainClient{common.XMRChain: client}, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr()}
			wire(o)
			require.NoError(t, o.restoreDeck())
			replacement := item.Copy()
			replacement.BlockHeight, replacement.BlockHash = 125, hashC
			count, err := client.(interface {
				GetConfirmationCountWithError(types.TxIn) (int64, error)
			}).GetConfirmationCountWithError(types.TxIn{Chain: common.XMRChain, TxArray: []*types.TxInItem{replacement}})
			require.NoError(t, err)
			require.Equal(t, int64(10), count)
			fresh := errataOrderingTxIn(common.XMRChain, 125, count, replacement)
			require.NoError(t, o.processObservedTx(*fresh))
			txs, invalid, err = o.getThorchainTxIns(fresh, true, 135)
			require.NoError(t, err)
			require.Empty(t, invalid)
			require.Len(t, txs, 1)
			freshTx := txs[0]
			chainMu.Lock()
			head = 129
			chainMu.Unlock()
			require.Error(t, ag.AttestObservedTx(context.Background(), &freshTx, true, false))
			require.Zero(t, attempts, "the old deadline must not mature the replacement")
			chainMu.Lock()
			head = 135
			chainMu.Unlock()
			receiver.sendQuorumTxFunc = func(_ context.Context, quorum *common.QuorumTx, _ ...grpc.CallOption) (*ebifrost.SendQuorumTxResult, error) {
				attempts++
				require.Equal(t, int64(125), quorum.ObsTx.XmrMinedHeight)
				return &ebifrost.SendQuorumTxResult{}, nil
			}
			require.NoError(t, ag.AttestObservedTx(context.Background(), &freshTx, true, false))
			require.Equal(t, 1, attempts)
			o.handleObservedTxCommitted(freshTx, false)
			restored, err := storage.GetOnDeckTxs()
			require.NoError(t, err)
			require.Empty(t, restored)
			ag.handleObservedTxAttestation(context.Background(), replay)
			require.Equal(t, 1, attempts, "late orphan traffic must remain fenced after replacement delivery")
		})
	}
}

// Hide the optional batch-preparation method to exercise the EVM-compatible
// fallback. One immature occurrence must not hold every other block's deposits.
type canonicalOnlyClient struct {
	chainclients.ChainClient
	types.ObservationValidator
}

func TestImmatureFallbackOccurrenceDoesNotHoldOtherBlocks(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
	o.lastNodeStatus = stypes.NodeStatus_Active
	o.attestationGossip = &AttestationGossip{logger: log.Logger}
	immature := errataTestDeckItem(t, common.XMRChain, 901)
	immature.BlockHash = "A"
	mature := errataTestDeckItem(t, common.XMRChain, 902)
	mature.BlockHeight, mature.BlockHash = 120, "B"
	adapter := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, ready: func(types.TxIn) bool { return true }, validate: func(_ context.Context, occ types.ObservationOccurrence) (types.ObservationValidation, error) {
		if occ.Height == 100 {
			return types.ObservationValidation{}, errors.New("canonical observation has insufficient committed confirmations")
		}
		return types.ObservationValidation{Occurrence: occ, TipHash: "tip"}, nil
	}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: &canonicalOnlyClient{ChainClient: adapter, ObservationValidator: adapter}}
	for _, deck := range []*types.TxIn{errataOrderingTxIn(common.XMRChain, 100, 17, immature), errataOrderingTxIn(common.XMRChain, 120, 10, mature)} {
		o.onDeck[TxInKey(deck)] = deck
		require.NoError(t, storage.AddOrUpdateTx(deck))
	}
	var delivered []common.TxID
	o.sendObservedTxsFn = func(txs common.ObservedTxs, _ bool) {
		for _, tx := range txs {
			delivered = append(delivered, tx.Tx.ID)
		}
	}
	o.sendDeck(context.Background())
	require.Equal(t, []common.TxID{common.TxID(mature.Tx)}, delivered)
}

func TestCanonicalReadoptionRetainsConservativeAndNetworkFences(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	item := errataTestDeckItem(t, common.XMRChain, 903)
	item.BlockHash = "A"
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, item)
	require.NoError(t, o.processObservedTx(*deck))
	block := localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")
	require.NoError(t, o.filterLegacyErrataTx(block))
	// A -> B -> A: fresh canonical evidence cannot silently approve old votes
	// for the same hash while the signature-reuse policy remains unresolved.
	readopted := item.Copy()
	var rejected error
	readopted.OnObservedTxRejected = func(err error) { rejected = err }
	require.NoError(t, o.processObservedTx(*errataOrderingTxIn(common.XMRChain, 100, 10, readopted)))
	require.ErrorIs(t, rejected, errObservedTxErrata)
	require.Empty(t, o.onDeck)
	replacement := item.Copy()
	replacement.BlockHash = "B"
	fresh := errataOrderingTxIn(common.XMRChain, 100, 10, replacement)
	require.NoError(t, o.processObservedTx(*fresh))
	txs, invalid, err := o.getThorchainTxIns(fresh, true, 110)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	_, err = o.validateCanonicalObservation(context.Background(), txs[0], nil)
	require.ErrorContains(t, err, "re-entry held")
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 100, Txs: block.Txs}))
	tombstone, err := storage.getErrataTombstone(common.XMRChain, item.Tx)
	require.NoError(t, err)
	require.False(t, tombstone.LocalOnly)
	replacement.BlockHash = "C"
	rejected = nil
	replacement.OnObservedTxRejected = func(err error) { rejected = err }
	require.NoError(t, o.processObservedTx(*errataOrderingTxIn(common.XMRChain, 100, 10, replacement)))
	require.ErrorIs(t, rejected, errObservedTxErrata, "local recovery must never lift a network tombstone")
}

func TestReentryHoldUsesExactTransactionFinaliseHistory(t *testing.T) {
	for _, tc := range []struct {
		chain                                     common.Chain
		oldRequirement, newHeight, newRequirement int64
		hold                                      bool
	}{
		{common.BTCChain, 10, 120, 10, false},
		{common.BTCChain, 10, 103, 7, true},
		{common.BTCChain, 10, 110, 7, false},
		{common.XMRChain, 10, 100, 20, false},
		{common.XMRChain, 10, 100, 10, true},
	} {
		t.Run(fmt.Sprintf("%s/%d/%d", tc.chain, tc.newHeight, tc.newRequirement), func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
			o.chains = map[common.Chain]chainclients.ChainClient{tc.chain: client}
			o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
			item := errataTestDeckItem(t, tc.chain, 921)
			item.BlockHash = "A"
			other := errataTestDeckItem(t, tc.chain, 922)
			other.BlockHash = "A"
			for _, deck := range []*types.TxIn{errataOrderingTxIn(tc.chain, 100, tc.oldRequirement, item), errataOrderingTxIn(tc.chain, 100, 17, other)} {
				require.NoError(t, o.processObservedTx(*deck))
			}
			block := types.ErrataBlock{Height: 100, BlockHash: "A", LocalOnly: true, Txs: []types.ErrataTx{{Chain: tc.chain, TxID: common.TxID(item.Tx)}, {Chain: tc.chain, TxID: common.TxID(other.Tx)}}}
			require.NoError(t, o.filterLegacyErrataTx(block))
			tombstone, err := storage.getErrataTombstone(tc.chain, item.Tx)
			require.NoError(t, err)
			require.Equal(t, int64(17), tombstone.OrphanOccurrences[0].ConfirmationRequired, "the conflict/recovery floor can be a block maximum and must not be mistaken for exact payload identity")
			freshItem := item.Copy()
			freshItem.BlockHeight, freshItem.BlockHash = tc.newHeight, "B"
			fresh := errataOrderingTxIn(tc.chain, tc.newHeight, tc.newRequirement, freshItem)
			require.NoError(t, o.processObservedTx(*fresh))
			txs, indices, err := o.getThorchainTxIns(fresh, true, tc.newHeight+tc.newRequirement)
			require.NoError(t, err)
			require.Empty(t, indices)
			require.Len(t, txs, 1)
			_, err = o.validateCanonicalObservation(context.Background(), txs[0], nil)
			if tc.hold {
				require.ErrorContains(t, err, "re-entry held")
			} else {
				require.NoError(t, err, "a provably different known final payload must not be held")
			}
		})
	}
}

func TestLegacyUnknownPayloadHistoryRemainsHeld(t *testing.T) {
	o, _ := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.BTCChain: client}
	item := errataTestDeckItem(t, common.BTCChain, 923)
	item.BlockHash = "B"
	item.BlockHeight = 120
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.BTCChain, item.Tx, 100, "A")))
	fresh := errataOrderingTxIn(common.BTCChain, 120, 10, item)
	require.NoError(t, o.processObservedTx(*fresh))
	txs, _, err := o.getThorchainTxIns(fresh, true, 130)
	require.NoError(t, err)
	_, err = o.validateCanonicalObservation(context.Background(), txs[0], nil)
	require.ErrorContains(t, err, "re-entry held", "missing old signed identity is uncertainty, not proof of non-collision")
}

type detailedReadinessClient struct {
	*canonicalIntegrationClient
	detailed func(context.Context, []types.ObservationOccurrence) (types.ObservationReadiness, error)
}

func (c *detailedReadinessClient) PrepareObservationReadinessDetailed(ctx context.Context, items []types.ObservationOccurrence) (types.ObservationReadiness, error) {
	return c.detailed(ctx, items)
}

func TestDetailedPreparationDoesNotHoldUnrelatedDeck(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
	o.lastNodeStatus = stypes.NodeStatus_Active
	o.attestationGossip = &AttestationGossip{logger: log.Logger}
	client := &detailedReadinessClient{canonicalIntegrationClient: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, ready: func(types.TxIn) bool { return true }}}
	client.detailed = func(_ context.Context, items []types.ObservationOccurrence) (types.ObservationReadiness, error) {
		var uncertain []types.ObservationOccurrence
		for _, item := range items {
			if item.Height == 100 {
				uncertain = append(uncertain, item)
			}
		}
		return types.ObservationReadiness{Uncertain: uncertain}, nil
	}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	bad, good := errataTestDeckItem(t, common.XMRChain, 924), errataTestDeckItem(t, common.XMRChain, 925)
	bad.BlockHash, good.BlockHash = "A", "B"
	good.BlockHeight = 120
	for _, deck := range []*types.TxIn{errataOrderingTxIn(common.XMRChain, 100, 10, bad), errataOrderingTxIn(common.XMRChain, 120, 10, good)} {
		o.onDeck[TxInKey(deck)] = deck
		require.NoError(t, storage.AddOrUpdateTx(deck))
	}
	var delivered []common.TxID
	o.sendObservedTxsFn = func(txs common.ObservedTxs, _ bool) {
		for _, tx := range txs {
			delivered = append(delivered, tx.Tx.ID)
		}
	}
	o.sendDeck(context.Background())
	require.Equal(t, []common.TxID{common.TxID(strings.ToUpper(good.Tx))}, delivered)
}

func TestRejectsOldEnvelopeAfterDifferentHeightReentry(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	item := errataTestDeckItem(t, common.XMRChain, 991)
	item.BlockHeight, item.BlockHash = 100, "A"
	old := errataOrderingTxIn(common.XMRChain, 100, 20, item)
	o.onDeck[TxInKey(old)] = old
	require.NoError(t, storage.AddOrUpdateTx(old))
	txs, invalid, err := o.getThorchainTxIns(old, false, 120)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	stale := txs[0]
	require.Equal(t, int64(100), stale.XmrMinedHeight)
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")))
	replacement := item.Copy()
	replacement.BlockHeight, replacement.BlockHash = 110, "B"
	fresh := errataOrderingTxIn(common.XMRChain, 110, 10, replacement)
	require.NoError(t, storage.AddOrUpdateTx(fresh))
	admitted, err := storage.admitXMRObservation(stale)
	require.NoError(t, err)
	require.False(t, admitted, "a replacement at height 110 must not authorize the height-100 envelope")
}

func TestNetworkTombstoneRetainsLocalRecovery(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	item := errataTestDeckItem(t, common.XMRChain, 992)
	item.BlockHeight, item.BlockHash = 100, "A"
	deck := errataOrderingTxIn(common.XMRChain, 100, 20, item)
	o.onDeck[TxInKey(deck)] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 80, Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID(item.Tx)}}}))
	block := localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")
	block.Reobserve = true
	require.NoError(t, o.filterLegacyErrataTx(block))
	pending, err := storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Len(t, pending, 1, "recovery must survive only in durable storage after deck deletion")
	require.Equal(t, int64(100), pending[0].Height)
	tombstone, err := storage.getErrataTombstone(common.XMRChain, item.Tx)
	require.NoError(t, err)
	require.False(t, tombstone.LocalOnly)
	require.Equal(t, int64(80), tombstone.OrphanHeight, "local recovery must not broaden the network barrier")
	require.NoError(t, storage.CompleteLocalReobservations(pending))
	pending, err = storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestTombstoneWritersShareMutationLock(t *testing.T) {
	for _, voterResult := range []bool{false, true} {
		t.Run(fmt.Sprint(voterResult), func(t *testing.T) {
			_, storage := newErrataOrderingObserver(t)
			errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID(fmt.Sprintf("%064x", 993))}
			require.NoError(t, storage.recordErrataCommitted(errata, 100))
			storage.errataMu.Lock()
			started := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				close(started)
				if voterResult {
					done <- storage.recordErrataVoterResult(errata, true, nil)
				} else {
					done <- storage.recordErrataCommitted(errata, 101)
				}
			}()
			<-started
			early := false
			select {
			case <-done:
				early = true
			case <-time.After(30 * time.Millisecond):
			}
			storage.errataMu.Unlock()
			require.False(t, early, "every tombstone writer must serialize with local recovery completion")
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("writer remained blocked after unlock")
			}
		})
	}
}

func TestLocalHistoryDoesNotBroadenNetworkBarrier(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	item := errataTestDeckItem(t, common.XMRChain, 994)
	item.BlockHeight, item.BlockHash = 100, "A"
	old := errataOrderingTxIn(common.XMRChain, 100, 20, item)
	o.onDeck[TxInKey(old)] = old
	require.NoError(t, storage.AddOrUpdateTx(old))
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")))
	errata := types.ErrataTx{Chain: common.XMRChain, TxID: common.TxID(item.Tx)}
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 140, Txs: []types.ErrataTx{errata}}))
	tombstone, err := storage.getErrataTombstone(common.XMRChain, item.Tx)
	require.NoError(t, err)
	require.Equal(t, []int64{140}, tombstone.OrphanHeights, "only network-reported heights become hash-independent network barriers")
	replacement := item.Copy()
	replacement.BlockHash = "B"
	fresh := errataOrderingTxIn(common.XMRChain, 100, 10, replacement)
	require.NoError(t, storage.AddOrUpdateTx(fresh))
	txs, invalid, err := o.getThorchainTxIns(fresh, true, 110)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	admitted, err := storage.admitXMRObservation(txs[0])
	require.NoError(t, err)
	require.True(t, admitted)
}

func TestCommitAfterLocalHistoryRetainsOutboxHint(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	id := common.TxID(fmt.Sprintf("%064x", 995))
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, id.String(), 100, "A")))
	require.NoError(t, storage.recordLocalErrataCommitted(common.ErrataTx{Chain: common.XMRChain, Id: id}, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_REVERTED))
	record, found, err := storage.getPersistedErrataLocked(types.ErrataTx{Chain: common.XMRChain, TxID: id})
	require.NoError(t, err)
	require.True(t, found, "local-only history is not evidence that the terminal errata outbox already existed")
	require.True(t, record.Committed)
}

func TestFailedRecoveryCompletionRemainsDurableAfterReopen(t *testing.T) {
	path := t.TempDir()
	store, err := NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	o := &Observer{logger: log.Logger, storage: store, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn)}
	var pending []types.ObservationOccurrence
	accepted := 0
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, reobserve: func(occurrence types.ObservationOccurrence) error {
		require.Equal(t, pending[0], occurrence)
		accepted++
		return nil
	}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, hashedErrataItem(t, "completion-write-failure", 100, "A"))
	o.onDeck[TxInKey(deck)] = deck
	require.NoError(t, store.AddOrUpdateTx(deck))
	block := localInvalidationBlock(t, common.XMRChain, "completion-write-failure", 100, "A")
	block.Reobserve = true
	require.NoError(t, o.filterLegacyErrataTx(block))
	pending, err = store.PendingLocalReobservations()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	// Startup reconstructs the in-memory retry from the durable obligation;
	// the storage-only cleanup call above does not enqueue runtime work.
	require.NoError(t, o.restoreDeck())
	require.Len(t, o.pendingLocalReobservations, 1)
	require.NoError(t, store.Close())
	o.drainLocalReobservations()
	require.Equal(t, 1, accepted, "scanner acceptance alone must not complete Observer's failed DB write")
	require.Len(t, o.pendingLocalReobservations, 1)
	store, err = NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	restarted := &Observer{logger: log.Logger, storage: store, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: o.chains}
	require.NoError(t, restarted.restoreDeck())
	require.Len(t, restarted.pendingLocalReobservations, 1)
	restarted.drainLocalReobservations()
	require.Equal(t, 2, accepted, "restart must retry the scanner handoff idempotently")
	require.Empty(t, restarted.pendingLocalReobservations)
	after, err := store.PendingLocalReobservations()
	require.NoError(t, err)
	require.Empty(t, after)
	tombstone, err := store.getErrataTombstone(common.XMRChain, "completion-write-failure")
	require.NoError(t, err)
	require.True(t, tombstone.blocksTxInItem(deck, deck.TxArray[0]), "finishing the rescan handoff cannot revive the old occurrence")
	outbox, err := store.GetPendingErrata()
	require.NoError(t, err)
	require.Empty(t, outbox)
}

func TestFailedTombstoneWritersRetainRecoveryUntilRetry(t *testing.T) {
	for _, operation := range []string{"committed", "voter"} {
		t.Run(operation, func(t *testing.T) {
			o, store := newErrataOrderingObserver(t)
			deck := errataOrderingTxIn(common.XMRChain, 100, 10, hashedErrataItem(t, "tombstone-write-failure", 100, "A"))
			o.onDeck[TxInKey(deck)] = deck
			require.NoError(t, store.AddOrUpdateTx(deck))
			block := localInvalidationBlock(t, common.XMRChain, "tombstone-write-failure", 100, "A")
			block.Reobserve = true
			require.NoError(t, o.filterLegacyErrataTx(block))
			errata := common.ErrataTx{Chain: common.XMRChain, Id: "tombstone-write-failure"}
			if operation == "voter" {
				require.NoError(t, store.recordErrataCommitted(errata, 500))
			}
			before, err := store.getErrataTombstone(common.XMRChain, errata.Id.String())
			require.NoError(t, err)
			apply := func() error {
				if operation == "committed" {
					return store.recordErrataCommitted(errata, 500)
				}
				return store.recordErrataVoterResult(errata, true, nil)
			}
			store.beforeErrataWrite = func() error { return errors.New("injected tombstone fsync refusal") }
			require.ErrorContains(t, apply(), "injected tombstone fsync refusal")
			after, err := store.getErrataTombstone(common.XMRChain, errata.Id.String())
			require.NoError(t, err)
			require.Equal(t, before, after)
			pending, err := store.PendingLocalReobservations()
			require.NoError(t, err)
			require.Len(t, pending, 1, "failed terminal write must not erase the rescan obligation")
			store.beforeErrataWrite = nil
			require.NoError(t, apply())
			after, err = store.getErrataTombstone(common.XMRChain, errata.Id.String())
			require.NoError(t, err)
			require.True(t, after.Committed)
			if operation == "voter" {
				require.True(t, after.isPermanentlyReverted())
			}
		})
	}
}

func TestXMRUnknownPayloadHistoryHoldsAfterObserverReopen(t *testing.T) {
	store, path := setupTestDB(t)
	t.Cleanup(func() { cleanupTestDB(t, store, path) })
	o := &Observer{logger: log.Logger, storage: store, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn)}
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, validate: func(context.Context, types.ObservationOccurrence) (types.ObservationValidation, error) {
		t.Error("unknown same-height signed history must be held before canonical proof can approve it")
		return types.ObservationValidation{}, errors.New("unexpected validation")
	}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	item := errataTestDeckItem(t, common.XMRChain, 945)
	item.BlockHeight, item.BlockHash = 100, "B"
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")))
	fresh := errataOrderingTxIn(common.XMRChain, 100, 20, item)
	require.NoError(t, o.processObservedTx(*fresh))
	require.NoError(t, store.Close())
	var err error
	store, err = NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	restarted := &Observer{logger: log.Logger, storage: store, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: o.chains, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr()}
	require.NoError(t, restarted.restoreDeck())
	txs, invalid, err := restarted.getThorchainTxIns(fresh, true, 120)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	_, err = restarted.validateCanonicalObservation(context.Background(), txs[0], nil)
	require.ErrorContains(t, err, "re-entry held", "a changed requirement cannot prove separation when the old signed deadline is unknown")
}

func TestMergedDeckUsesEachOccurrenceConfirmationRequirement(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			o, _ := newErrataOrderingObserver(t)
			o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
			client := &detailedReadinessClient{canonicalIntegrationClient: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}}
			o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
			short, long := legacyRecoveryItem(t, 110, "short"), legacyRecoveryItem(t, 100, "long")
			decks := []*types.TxIn{errataOrderingTxIn(common.XMRChain, 110, 10, short), errataOrderingTxIn(common.XMRChain, 100, 20, long)}
			if reverse {
				decks[0], decks[1] = decks[1], decks[0]
			}
			for _, deck := range decks {
				require.NoError(t, o.processObservedTx(*deck))
			}
			want := map[string]int64{strings.ToUpper(short.Tx): 10, strings.ToUpper(long.Tx): 20}
			client.detailed = func(_ context.Context, items []types.ObservationOccurrence) (types.ObservationReadiness, error) {
				for _, item := range items {
					require.Equal(t, want[strings.ToUpper(item.TxID.String())], item.ConfirmationRequired)
				}
				return types.ObservationReadiness{}, nil
			}
			require.Empty(t, o.prepareCanonicalDeck(context.Background(), o.snapshotDeck()))
			tip := int64(120)
			client.validate = func(_ context.Context, occurrence types.ObservationOccurrence) (types.ObservationValidation, error) {
				require.Equal(t, want[strings.ToUpper(occurrence.TxID.String())], occurrence.ConfirmationRequired)
				if tip < occurrence.Height+occurrence.ConfirmationRequired {
					return types.ObservationValidation{}, errors.New("not enough confirmations")
				}
				return types.ObservationValidation{Occurrence: occurrence, TipHash: "tip", Generation: client.generation}, nil
			}
			txs, invalid, err := o.getThorchainTxIns(o.onDeck[txInKey{chain: common.XMRChain, height: 120}], true, 120)
			require.NoError(t, err)
			require.Empty(t, invalid)
			require.Len(t, txs, 2)
			for _, tx := range txs {
				require.NoError(t, tx.Valid())
				proof, err := o.validateCanonicalObservation(context.Background(), tx, nil)
				require.NoError(t, err)
				if tx.Tx.ID.Equals(common.TxID(long.Tx)) {
					tip = 115
					_, err = o.validateCanonicalObservation(context.Background(), tx, nil)
					require.ErrorContains(t, err, "not enough confirmations")
					// A validation record written by the old implementation must not carry
					// the deck's first requirement into submission-time revalidation.
					proof.Occurrence.ConfirmationRequired = 10
					_, err = o.validateCanonicalObservation(context.Background(), tx, &proof)
					require.ErrorContains(t, err, "not enough confirmations")
					tip = 120
				}
			}
		})
	}
}

func TestMergedDeckRecoveryRetainsEachOccurrenceRequirement(t *testing.T) {
	for _, startup := range []bool{false, true} {
		t.Run(fmt.Sprint(startup), func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}}
			hash := "A"
			if startup {
				hash = ""
			}
			short, long := legacyRecoveryItem(t, 110, hash), legacyRecoveryItem(t, 100, hash)
			for _, deck := range []*types.TxIn{errataOrderingTxIn(common.XMRChain, 110, 10, short), errataOrderingTxIn(common.XMRChain, 100, 20, long)} {
				require.NoError(t, o.processObservedTx(*deck))
			}
			if startup {
				require.NoError(t, o.restoreDeck())
			} else {
				block := localInvalidationBlock(t, common.XMRChain, long.Tx, 100, hash)
				block.Reobserve = true
				require.NoError(t, o.filterLegacyErrataTx(block))
			}
			pending, err := storage.PendingLocalReobservations()
			require.NoError(t, err)
			requirements := make(map[common.TxID]int64)
			for _, occurrence := range pending {
				requirements[occurrence.TxID] = occurrence.ConfirmationRequired
			}
			require.Equal(t, int64(20), requirements[common.TxID(long.Tx)])
			if startup {
				require.Equal(t, int64(10), requirements[common.TxID(short.Tx)])
			}
		})
	}
}

func TestCanonicalValidationRejectsInvalidFinaliseHeight(t *testing.T) {
	o, _ := newErrataOrderingObserver(t)
	calls := 0
	client := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, validate: func(context.Context, types.ObservationOccurrence) (types.ObservationValidation, error) {
		calls++
		return types.ObservationValidation{}, nil
	}}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	tx := common.ObservedTx{Tx: common.Tx{ID: "bad-deadline", Chain: common.XMRChain}, BlockHeight: 99, FinaliseHeight: 99, XmrMinedHeight: 100}
	previous := types.ObservationValidation{Occurrence: types.ObservationOccurrence{Chain: common.XMRChain, TxID: tx.Tx.ID, Height: 100, BlockHash: "A"}}
	_, err := o.validateCanonicalObservation(context.Background(), tx, &previous)
	require.Error(t, err)
	require.Zero(t, calls, "a malformed deadline must be rejected before asking the daemon")
}

func legacyRecoveryItem(t *testing.T, height int64, hash string) *types.TxInItem {
	t.Helper()
	item := errataTestDeckItem(t, common.XMRChain, int(height))
	sender, err := randomXMRObservedPubKey(t).GetAddress(common.XMRChain)
	require.NoError(t, err)
	item.Sender, item.Memo, item.BlockHeight, item.BlockHash = sender.String(), "NOOP", height, hash
	item.SpentOutputRefs, item.AggregatorTargetLimit = nil, nil
	return item
}

type legacyRecoveryFixture struct {
	observer *Observer
	storage  *ObserverStorage
	client   *canonicalIntegrationClient
	item     *types.TxInItem
	original common.ObservedTx
	path     string
}

func newLegacyRecoveryFixture(t *testing.T, startup bool) *legacyRecoveryFixture {
	t.Helper()
	storage, path := setupTestDB(t)
	f := &legacyRecoveryFixture{storage: storage, path: path, client: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}, item: legacyRecoveryItem(t, 100, "")}
	t.Cleanup(func() { cleanupTestDB(t, f.storage, path) })
	f.observer = &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: map[common.Chain]chainclients.ChainClient{common.XMRChain: f.client}, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr()}
	legacy := errataOrderingTxIn(common.XMRChain, 100, 10, f.item)
	txs, invalid, err := f.observer.getThorchainTxIns(legacy, true, 110)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	require.NoError(t, txs[0].Valid())
	f.original = txs[0]
	if startup {
		require.NoError(t, storage.AddOrUpdateTx(legacy))
		require.NoError(t, f.observer.restoreDeck())
	}
	return f
}

func (f *legacyRecoveryFixture) reextract(t *testing.T, hash string) common.ObservedTx {
	t.Helper()
	item := f.item.Copy()
	item.BlockHash = hash
	txIn := types.TxIn{Chain: common.XMRChain, TxArray: []*types.TxInItem{item}}
	count, err := observationConfirmationCount(f.client, txIn)
	require.NoError(t, err)
	fresh := errataOrderingTxIn(common.XMRChain, item.BlockHeight, count, item)
	require.NoError(t, f.observer.processObservedTx(*fresh))
	txs, invalid, err := f.observer.getThorchainTxIns(fresh, true, item.BlockHeight+count)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, txs, 1)
	require.NoError(t, txs[0].Valid())
	return txs[0]
}

func (f *legacyRecoveryFixture) reopen(t *testing.T) {
	t.Helper()
	require.NoError(t, f.storage.Close())
	storage, err := NewObserverStorage(f.path, config.LevelDBOptions{})
	require.NoError(t, err)
	f.storage = storage
	f.observer = &Observer{logger: log.Logger, storage: storage, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: map[common.Chain]chainclients.ChainClient{common.XMRChain: f.client}, tssKeysignMetricMgr: metrics.NewTssKeysignMetricMgr()}
	require.NoError(t, f.observer.restoreDeck())
}

func assertLegacyMarker(t *testing.T, record orphanOccurrence, want bool) {
	t.Helper()
	data, err := json.Marshal(record)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Equal(t, want, fields["legacy_rebuild"] == true)
}

func TestStartupLegacyReuseSurvivesRestart(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	require.Len(t, tombstone.OrphanOccurrences, 1)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[0], true)
	fresh := f.reextract(t, strings.Repeat("b", 64))
	oldPayload, err := f.original.GetSignablePayloadWithInbound(true)
	require.NoError(t, err)
	freshPayload, err := fresh.GetSignablePayloadWithInbound(true)
	require.NoError(t, err)
	require.Equal(t, oldPayload, freshPayload, "the exception deliberately permits identical legacy signed content")
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
	f.reopen(t)
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
}

func TestStartupLegacyReuseRevokedBySameHeightOrphan(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	hash := strings.Repeat("b", 64)
	fresh := f.reextract(t, hash)
	_, err := f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
	block := localInvalidationBlock(t, common.XMRChain, f.item.Tx, 100, hash)
	block.Reobserve = true
	require.NoError(t, f.observer.filterLegacyErrataTx(block))
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	require.Len(t, tombstone.OrphanOccurrences, 2)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[0], true)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[1], false)
	replacement := f.reextract(t, strings.Repeat("c", 64))
	_, err = f.observer.validateCanonicalObservation(context.Background(), replacement, nil)
	require.ErrorContains(t, err, "re-entry held")
	f.reopen(t)
	_, err = f.observer.validateCanonicalObservation(context.Background(), replacement, nil)
	require.ErrorContains(t, err, "re-entry held")
}

func TestHashlessOrdinaryOrphanDoesNotGainLegacyReuse(t *testing.T) {
	f := newLegacyRecoveryFixture(t, false)
	require.NoError(t, f.observer.processObservedTx(*errataOrderingTxIn(common.XMRChain, 100, 10, f.item)))
	require.NoError(t, f.observer.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, f.item.Tx, 100, "")))
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[0], false)
	fresh := f.reextract(t, strings.Repeat("b", 64))
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorContains(t, err, "re-entry held")
	f.reopen(t)
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorContains(t, err, "re-entry held")
}

func TestStartupLegacyMarkerAndCleanupAreAtomic(t *testing.T) {
	f := newLegacyRecoveryFixture(t, false)
	require.NoError(t, f.storage.AddOrUpdateTx(errataOrderingTxIn(common.XMRChain, 100, 10, f.item)))
	f.storage.beforeErrataWrite = func() error { return errors.New("legacy fsync failed") }
	require.ErrorContains(t, f.observer.restoreDeck(), "legacy fsync failed")
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	require.Nil(t, tombstone)
	pending, err := f.storage.PendingLocalReobservations()
	require.NoError(t, err)
	require.Empty(t, pending)
	decks, err := f.storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, decks, 1)
	f.storage.beforeErrataWrite = nil
	require.NoError(t, f.observer.restoreDeck())
	f.reopen(t)
	tombstone, err = f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[0], true)
}

func TestStartupLegacyReuseStillRequiresCanonicalEvidence(t *testing.T) {
	for _, failure := range []error{errors.New("daemon unavailable"), errors.New("not enough confirmations"), types.ErrObservedTxOrphaned} {
		t.Run(failure.Error(), func(t *testing.T) {
			f := newLegacyRecoveryFixture(t, true)
			fresh := f.reextract(t, strings.Repeat("b", 64))
			f.client.validate = func(context.Context, types.ObservationOccurrence) (types.ObservationValidation, error) {
				return types.ObservationValidation{}, failure
			}
			_, err := f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
			require.ErrorIs(t, err, failure)
		})
	}
}

func TestStartupLegacyReuseNeverOverridesNetworkErrata(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	fresh := f.reextract(t, strings.Repeat("b", 64))
	_, err := f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
	block := types.ErrataBlock{Height: 100, Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID(f.item.Tx)}}}
	require.NoError(t, f.observer.filterErrataTx(block))
	admitted, err := f.storage.admitXMRObservation(fresh)
	require.NoError(t, err)
	require.False(t, admitted)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID(f.item.Tx)}
	require.NoError(t, f.storage.recordErrataCommitted(errata, 101))
	require.NoError(t, f.storage.recordErrataVoterResult(errata, true, nil))
	admitted, err = f.storage.admitXMRObservation(fresh)
	require.NoError(t, err)
	require.False(t, admitted)
}

func TestStartupLegacyReuseFailsClosedAcrossFailedOrphanWriteAndRestart(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	hashB, hashC := strings.Repeat("b", 64), strings.Repeat("c", 64)
	fresh := f.reextract(t, hashB)
	_, err := f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
	f.storage.beforeErrataWrite = func() error { return errors.New("orphan fsync failed") }
	require.ErrorContains(t, f.observer.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, f.item.Tx, 100, hashB)), "orphan fsync failed")
	require.NotEmpty(t, f.observer.onDeck, "failed cleanup must preserve the original anchor")
	f.reopen(t)
	f.client.validate = func(_ context.Context, occurrence types.ObservationOccurrence) (types.ObservationValidation, error) {
		if occurrence.BlockHash != hashC {
			return types.ObservationValidation{}, types.ErrObservedTxOrphaned
		}
		return types.ObservationValidation{Occurrence: occurrence, TipHash: "tip", Generation: f.client.generation}, nil
	}
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorIs(t, err, types.ErrObservedTxOrphaned)
	f.observer.drainLocalReobservations()
	replacement := f.reextract(t, hashC)
	_, err = f.observer.validateCanonicalObservation(context.Background(), replacement, nil)
	require.ErrorContains(t, err, "re-entry held")
}

func TestOrdinaryHashlessInvalidationRevokesExistingLegacyMarker(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	fresh := f.reextract(t, strings.Repeat("b", 64))
	_, err := f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.NoError(t, err)
	require.NoError(t, f.observer.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, f.item.Tx, 100, "")))
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	assertLegacyMarker(t, tombstone.OrphanOccurrences[0], false)
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorContains(t, err, "re-entry held")
}

func TestNetworkErrataAtDifferentHeightRevokesLegacyReuse(t *testing.T) {
	f := newLegacyRecoveryFixture(t, true)
	block := types.ErrataBlock{Height: 125, Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: common.TxID(f.item.Tx)}}}
	require.NoError(t, f.observer.filterErrataTx(block))
	fresh := f.reextract(t, strings.Repeat("b", 64))
	tombstone, err := f.storage.getErrataTombstone(common.XMRChain, f.item.Tx)
	require.NoError(t, err)
	require.False(t, tombstone.LocalOnly)
	require.Equal(t, int64(125), tombstone.OrphanHeight)
	require.True(t, tombstone.OrphanOccurrences[0].LegacyRebuild)
	// This height remains admissible: a same-height test would stop at the
	// admission fence and fail to exercise the final-payload policy independently.
	admitted, err := f.storage.admitXMRObservation(fresh)
	require.NoError(t, err)
	require.True(t, admitted)
	validations := 0
	f.client.validate = func(_ context.Context, occurrence types.ObservationOccurrence) (types.ObservationValidation, error) {
		validations++
		return types.ObservationValidation{Occurrence: occurrence, TipHash: "tip", Generation: f.client.generation}, nil
	}
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorContains(t, err, "re-entry held")
	require.Zero(t, validations, "a network tombstone revokes legacy reuse before canonical evidence can approve the payload")
	f.reopen(t)
	_, err = f.observer.validateCanonicalObservation(context.Background(), fresh, nil)
	require.ErrorContains(t, err, "re-entry held")
	require.Zero(t, validations, "restart must preserve the network policy fence")
}

func TestMergedDeckReadinessMakesPartialProgress(t *testing.T) {
	for _, chain := range []common.Chain{common.XMRChain, common.BTCChain, common.ETHChain} {
		t.Run(chain.String(), func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
			o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
			o.lastNodeStatus = stypes.NodeStatus_Active
			o.attestationGossip = &AttestationGossip{logger: log.Logger}
			pass := 0
			client := &detailedReadinessClient{canonicalIntegrationClient: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}}
			client.detailed = func(_ context.Context, items []types.ObservationOccurrence) (types.ObservationReadiness, error) {
				var uncertain []types.ObservationOccurrence
				for i, item := range items {
					require.Equal(t, int64(200), item.Height+item.ConfirmationRequired)
					// The bounded sweep cannot validate all 40 heights in one pass.
					if (pass == 0 && i < 8) || (pass > 0 && i >= 8) {
						uncertain = append(uncertain, item)
					}
				}
				return types.ObservationReadiness{Uncertain: uncertain}, nil
			}
			client.estimate = func(types.TxIn) (int64, error) {
				t.Fatal("a subset must not recalculate confirmation policy")
				return 0, nil
			}
			client.ready = func(deck types.TxIn) bool {
				require.Equal(t, int64(200), deck.TxArray[0].BlockHeight+deck.ConfirmationRequired, "the subset retains its original finalise height")
				return true
			}
			o.chains = map[common.Chain]chainclients.ChainClient{chain: client}
			deck := errataOrderingTxIn(chain, 100, 100)
			for i := 0; i < 40; i++ {
				item := errataTestDeckItem(t, chain, 1200+i)
				item.BlockHeight = int64(100 + i)
				item.BlockHash = fmt.Sprintf("%064x", i+1)
				deck.TxArray = append(deck.TxArray, item)
			}
			key := TxInKey(deck)
			o.onDeck[key] = deck
			require.NoError(t, storage.AddOrUpdateTx(deck))
			delivered := make(map[common.TxID]bool)
			send := func(txs common.ObservedTxs, _ bool) {
				for _, tx := range txs {
					require.True(t, tx.IsFinal())
					require.Equal(t, int64(200), tx.FinaliseHeight)
					delivered[tx.Tx.ID] = true
				}
			}
			o.sendObservedTxsFn = send
			o.sendDeck(context.Background())
			require.Len(t, delivered, 32)
			persisted, err := storage.GetOnDeckTxs()
			require.NoError(t, err)
			require.Len(t, persisted, 1)
			require.Len(t, persisted[0].TxArray, 40, "uncertain work must remain durable")
			// Rebuild all pending work as startup does, then validate the remaining block group.
			o.onDeck = make(map[txInKey]*types.TxIn)
			require.NoError(t, o.restoreDeck())
			pass++
			o.sendDeck(context.Background())
			require.Len(t, delivered, 40)
			require.Equal(t, int64(100), o.onDeck[key].ConfirmationRequired)
		})
	}
}

func TestMergedDeckReadinessMapsConversionFailuresToOriginalItems(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	o.thorchainBridge = &MockThorchainBridge2{nodeStatus: stypes.NodeStatus_Active}
	o.lastNodeStatus = stypes.NodeStatus_Active
	o.attestationGossip = &AttestationGossip{logger: log.Logger}
	client := &detailedReadinessClient{canonicalIntegrationClient: &canonicalIntegrationClient{mockChainClient: &mockChainClient{}, ready: func(types.TxIn) bool { return true }}}
	failAll := true
	client.detailed = func(_ context.Context, items []types.ObservationOccurrence) (types.ObservationReadiness, error) {
		if failAll {
			return types.ObservationReadiness{}, errors.New("tip unavailable")
		}
		return types.ObservationReadiness{Uncertain: items[:1]}, nil
	}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: client}
	uncertain, invalid, valid := errataTestDeckItem(t, common.XMRChain, 1300), errataTestDeckItem(t, common.XMRChain, 1301), errataTestDeckItem(t, common.XMRChain, 1302)
	uncertain.BlockHash, invalid.BlockHash, valid.BlockHash = "A", "B", "C"
	invalid.Tx = "invalid-txid"
	deck := errataOrderingTxIn(common.XMRChain, 100, 10, uncertain, invalid, valid)
	key := TxInKey(deck)
	o.onDeck[key] = deck
	require.NoError(t, storage.AddOrUpdateTx(deck))
	var delivered common.ObservedTxs
	o.sendObservedTxsFn = func(txs common.ObservedTxs, _ bool) { delivered = append(delivered, txs...) }
	o.sendDeck(context.Background())
	require.Empty(t, delivered, "a chain-wide error cannot approve a subset")
	failAll = false
	o.sendDeck(context.Background())
	require.Len(t, delivered, 1)
	require.Equal(t, common.TxID(strings.ToUpper(valid.Tx)), delivered[0].Tx.ID)
	require.Equal(t, []*types.TxInItem{uncertain, valid}, o.onDeck[key].TxArray, "conversion indices refer to the subset, not the original deck")
	persisted, err := storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Len(t, persisted, 1)
	require.Equal(t, []*types.TxInItem{uncertain, valid}, persisted[0].TxArray)
}

// seedLegacyErrataReceipt models durable pre-outcome state, not a new event.
// New UNSPECIFIED events must never create these delivered receipts.
func seedLegacyErrataReceipt(t *testing.T, o *Observer, er common.ErrataTx) error {
	t.Helper()
	o.storage.errataMu.Lock()
	err := o.storage.applyErrataBatch(types.ErrataBlock{
		Txs: []types.ErrataTx{{Chain: er.Chain, TxID: er.Id}},
	}, errataTombstoneUpdate{forceCommitted: true, completeOutbox: true}, nil)
	o.storage.errataMu.Unlock()
	if err != nil {
		return err
	}
	_, _ = o.reconcileCommittedXMRErrata()
	return nil
}

// A committed reversal must override private's same-height replacement exception
// even while the broader client quarantine remains unavailable.
func TestTerminalErrataRetainsPrivateOrphanHistoryWhileQuarantineRetries(t *testing.T) {
	o, reopen := newTerminalErrataObserver(t)
	o.tssKeysignMetricMgr = metrics.NewTssKeysignMetricMgr()
	item := errataTestDeckItem(t, common.XMRChain, 1400)
	item.BlockHeight, item.BlockHash = 100, "A"
	old := errataOrderingTxIn(common.XMRChain, 100, 20, item)
	o.onDeck[TxInKey(old)] = old
	require.NoError(t, o.storage.AddOrUpdateTx(old))
	require.NoError(t, o.filterLegacyErrataTx(localInvalidationBlock(t, common.XMRChain, item.Tx, 100, "A")))
	er := common.ErrataTx{Chain: common.XMRChain, Id: common.TxID(item.Tx)}
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 140, Txs: []types.ErrataTx{{Chain: er.Chain, TxID: er.Id}}}))
	replacement := item.Copy()
	replacement.BlockHash = "B"
	fresh := errataOrderingTxIn(common.XMRChain, 100, 10, replacement)
	o.onDeck[TxInKey(fresh)] = fresh
	require.NoError(t, o.storage.AddOrUpdateTx(fresh))
	observed, invalid, err := o.getThorchainTxIns(fresh, true, 110)
	require.NoError(t, err)
	require.Empty(t, invalid)
	require.Len(t, observed, 1)
	admitted, err := o.storage.admitXMRObservation(observed[0])
	require.NoError(t, err)
	require.True(t, admitted, "the replacement was admissible before terminal errata")
	before, err := o.storage.getErrataTombstone(er.Chain, er.Id.String())
	require.NoError(t, err)
	require.NotEmpty(t, before.OrphanOccurrences)
	fences := 0
	o.permanentErrataBroadcastBlockFn = func(common.ErrataTx) error { fences++; return nil }
	o.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error { return errors.New("scanner quarantine unavailable") }
	gossip, state := newTerminalErrataGossip(o, &er)
	commitTerminalErrataEvent(t, gossip, state, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_REVERTED)
	require.Equal(t, 1, fences)
	for _, att := range state.attestations {
		require.True(t, att.committed)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			reopen()
		}
		tombstone, readErr := o.storage.getErrataTombstone(er.Chain, er.Id.String())
		require.NoError(t, readErr)
		require.Equal(t, before.OrphanOccurrences, tombstone.OrphanOccurrences)
		require.Equal(t, before.OrphanHeights, tombstone.OrphanHeights)
		require.True(t, tombstone.hasCommittedRevertedOutcome())
		require.Nil(t, tombstone.VoterReverted, "terminal consensus and completed local quarantine are distinct")
		admitted, readErr = o.storage.admitXMRObservation(observed[0])
		require.NoError(t, readErr)
		require.False(t, admitted, "private replacement provenance must not bypass terminal errata")
		accepted, _, enforceErr := o.enforceErrataTombstones(fresh)
		require.NoError(t, enforceErr)
		require.Empty(t, accepted)
		pending, readErr := o.storage.getUnresolvedCommittedXMRErrata()
		require.NoError(t, readErr)
		require.Len(t, pending, 1, "local quarantine must remain retryable")
		outbox, readErr := o.storage.GetPendingErrata()
		require.NoError(t, readErr)
		require.Empty(t, outbox, "the terminal receipt completes consensus retry")
	}
	o.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error { return nil }
	unresolved, err := o.reconcileCommittedXMRErrata()
	require.NoError(t, err)
	require.Zero(t, unresolved)
	tombstone, err := o.storage.getErrataTombstone(er.Chain, er.Id.String())
	require.NoError(t, err)
	require.True(t, tombstone.isPermanentlyReverted())
	require.Equal(t, before.OrphanOccurrences, tombstone.OrphanOccurrences)
}
