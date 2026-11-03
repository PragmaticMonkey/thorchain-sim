package observer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ebifrost "gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

type durableObserverTestClient struct {
	mockChainClient
	err    error
	calls  int
	during func(types.TxInItem)
}

func (c *durableObserverTestClient) GetChain() common.Chain { return common.XMRChain }

func (c *durableObserverTestClient) OnObservedTxInDurable(item types.TxInItem, _ int64) error {
	c.calls++
	if c.during != nil {
		c.during(item)
	}
	return c.err
}

func TestObserverWaitsForDurableChainCallbackBeforeDeckMutation(t *testing.T) {
	storage, err := NewObserverStorage(filepath.Join(t.TempDir(), "observer"), config.LevelDBOptions{})
	if err != nil {
		t.Fatalf("open observer storage: %v", err)
	}
	defer storage.Close()

	client := &durableObserverTestClient{}
	observer := &Observer{
		logger:  zerolog.Nop(),
		chains:  map[common.Chain]chainclients.ChainClient{common.XMRChain: client},
		onDeck:  make(map[txInKey]*types.TxIn),
		lock:    &sync.Mutex{},
		storage: storage,
	}
	txID := common.TxID("3d8ad5e2a238d4a64e3a9b8994bdbee22cdd2af8dcf4484dfaadd5cc4f19be2d")
	inboundID := "0b12ab7c106c00572e5a5d4905bfa693f07248bb035bbc28b688cec23fb52122"
	coins := common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(25)))
	deck := &types.TxIn{
		Chain:                common.XMRChain,
		ConfirmationRequired: 10,
		TxArray: []*types.TxInItem{{
			BlockHeight:         100,
			Tx:                  txID.String(),
			Memo:                "OUT:" + inboundID,
			Sender:              "vault-source",
			To:                  "recipient",
			Coins:               coins,
			ObservedVaultPubKey: common.EmptyPubKey,
		}},
	}
	key := TxInKey(deck)
	observer.onDeck[key] = deck
	if err = storage.AddOrUpdateTx(deck); err != nil {
		t.Fatalf("persist observer deck: %v", err)
	}
	committed := common.ObservedTx{
		Tx: common.Tx{
			ID:          txID,
			Chain:       common.XMRChain,
			FromAddress: common.Address("vault-source"),
			ToAddress:   common.Address("recipient"),
			Coins:       coins,
			Memo:        "OUT:" + inboundID,
		},
		BlockHeight:    100,
		XmrMinedHeight: 100,
		FinaliseHeight: 110,
		ObservedPubKey: common.EmptyPubKey,
	}

	client.err = errors.New("claim db unavailable")
	observer.handleObservedTxCommitted(committed, false)
	if observer.onDeck[key].TxArray[0].CommittedUnFinalised {
		t.Fatal("observer marked item committed after durable callback failure")
	}
	persisted, err := storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 1 || persisted[0].TxArray[0].CommittedUnFinalised {
		t.Fatalf("durable callback failure mutated stored deck: deck=%#v err=%v", persisted, err)
	}

	client.err = nil
	observer.handleObservedTxCommitted(committed, false)
	if !observer.onDeck[key].TxArray[0].CommittedUnFinalised {
		t.Fatal("observer did not persist committed-unfinalized state after callback success")
	}

	final := committed
	final.BlockHeight = final.FinaliseHeight
	client.err = errors.New("final tombstone unavailable")
	client.during = func(item types.TxInItem) {
		if item.CommittedUnFinalised {
			t.Error("final callback retained committed-unfinalized flag")
		}
		if _, ok := observer.onDeck[key]; !ok {
			t.Error("observer deleted deck before durable final callback")
		}
	}
	observer.handleObservedTxCommitted(final, false)
	if _, ok := observer.onDeck[key]; !ok {
		t.Fatal("observer deleted deck after durable final callback failure")
	}

	client.err = nil
	observer.handleObservedTxCommitted(final, false)
	if _, ok := observer.onDeck[key]; ok {
		t.Fatal("observer retained deck after durable final callback and storage deletion succeeded")
	}
	persisted, err = storage.GetOnDeckTxs()
	if err != nil || len(persisted) != 0 {
		t.Fatalf("finalized deck remained in storage: deck=%#v err=%v", persisted, err)
	}
}

func newCommittedRetryObserver(t *testing.T, path string, client *durableObserverTestClient) (*Observer, *ObserverStorage) {
	t.Helper()
	store, err := NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	o := &Observer{logger: zerolog.Nop(), storage: store, lock: &sync.Mutex{}, onDeck: make(map[txInKey]*types.TxIn), chains: map[common.Chain]chainclients.ChainClient{common.XMRChain: client}, thorchainBridge: failingActiveValidatorBridge{}, attestationGossip: &AttestationGossip{logger: zerolog.Nop()}}
	return o, store
}

func committedRetryDeck(t *testing.T, o *Observer, final bool) (common.ObservedTx, txInKey) {
	t.Helper()
	item := &types.TxInItem{BlockHeight: 100, BlockHash: strings.Repeat("a", 64), Tx: strings.Repeat("3", 64), Memo: "OUT:" + strings.Repeat("4", 64), Sender: "source", To: "recipient", Coins: common.NewCoins(common.NewCoin(common.XMRAsset, cosmos.NewUint(25)))}
	deck := &types.TxIn{Chain: common.XMRChain, ConfirmationRequired: 10, TxArray: []*types.TxInItem{item}}
	key := TxInKey(deck)
	o.onDeck[key] = deck
	require.NoError(t, o.storage.AddOrUpdateTx(deck))
	tx := common.ObservedTx{Tx: common.Tx{ID: common.TxID(item.Tx), Chain: common.XMRChain, FromAddress: common.Address(item.Sender), ToAddress: common.Address(item.To), Coins: item.Coins, Memo: item.Memo}, BlockHeight: 100, FinaliseHeight: 110, XmrMinedHeight: 100}
	if final {
		tx.BlockHeight = tx.FinaliseHeight
	}
	return tx, key
}

func deliverCommittedRetryEvent(t *testing.T, o *Observer, tx common.ObservedTx) (*AttestationGossip, txKey) {
	t.Helper()
	attestation := &common.Attestation{PubKey: []byte("this-node"), Signature: []byte("accepted-signature")}
	key, err := observedTxKey(tx, false, false)
	require.NoError(t, err)
	ag := &AttestationGossip{logger: zerolog.Nop(), pubKey: attestation.PubKey, observedTxs: map[txKey]*AttestationState[*attestableObservedTx]{key: {Item: &attestableObservedTx{ObservedTx: &tx}, attestations: []attestationSentState{{attestation: attestation, sent: true}}}}}
	ag.SetObserverHandleObservedTxCommitted(o)
	payload, err := (&common.QuorumTx{ObsTx: tx, Attestations: []*common.Attestation{attestation}}).Marshal()
	require.NoError(t, err)
	ag.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: payload})
	return ag, key
}

func TestCommittedEventRetryRunsWithoutAnotherQuorumOrActiveMembership(t *testing.T) {
	for _, final := range []bool{false, true} {
		t.Run(map[bool]string{false: "non-final", true: "final"}[final], func(t *testing.T) {
			client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
			o, store := newCommittedRetryObserver(t, t.TempDir(), client)
			tx, key := committedRetryDeck(t, o, final)
			writes := 0
			store.beforeSyncTxWrite = func() error { writes++; return nil }
			ag, _ := deliverCommittedRetryEvent(t, o, tx)
			require.Equal(t, 1, client.calls)
			require.Equal(t, 1, writes, "one durable receipt must precede the failed callback")
			require.Contains(t, o.onDeck, key)
			clear(ag.observedTxs) // Churn or gossip expiry cannot own this retry.
			client.err = nil
			o.sendDeck(context.Background()) // Active-set lookup deliberately fails.
			require.Equal(t, 2, client.calls, "heartbeat must retry the accepted callback without a second event")
			require.Equal(t, 2, writes, "retry reuses the receipt and only syncs the completion batch")
			persisted, err := store.GetOnDeckTxs()
			require.NoError(t, err)
			if final {
				require.NotContains(t, o.onDeck, key)
				require.Empty(t, persisted)
			} else {
				require.True(t, o.onDeck[key].TxArray[0].CommittedUnFinalised)
				require.True(t, persisted[0].TxArray[0].CommittedUnFinalised)
			}
			o.sendDeck(context.Background())
			require.Equal(t, 2, client.calls, "completed work must not call the client again")
		})
	}
}

func TestCommittedEventRetrySurvivesReopenAndFinalSupersedesNonFinal(t *testing.T) {
	path := t.TempDir()
	client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
	o, store := newCommittedRetryObserver(t, path, client)
	tx, _ := committedRetryDeck(t, o, false)
	deliverCommittedRetryEvent(t, o, tx)
	final := tx
	final.BlockHeight = final.FinaliseHeight
	final.Status = 1
	final.Signers = []string{"credited-observer"}
	deliverCommittedRetryEvent(t, o, final)
	require.NoError(t, store.Close())
	restoredClient := &durableObserverTestClient{during: func(item types.TxInItem) {
		require.False(t, item.CommittedUnFinalised, "a stale non-final retry cannot follow the final event")
	}}
	restarted, reopened := newCommittedRetryObserver(t, path, restoredClient)
	require.NoError(t, restarted.restoreDeck())
	restarted.sendDeck(context.Background())
	require.Equal(t, 1, restoredClient.calls, "startup must reconstruct the latest committed stage")
	require.Empty(t, restarted.onDeck)
	persisted, err := reopened.GetOnDeckTxs()
	require.NoError(t, err)
	require.Empty(t, persisted)
	restarted.sendDeck(context.Background())
	require.Equal(t, 1, restoredClient.calls)
}

func TestCommittedEventRetrySurvivesCompletionDatabaseFailure(t *testing.T) {
	path := t.TempDir()
	client := &durableObserverTestClient{}
	o, store := newCommittedRetryObserver(t, path, client)
	tx, key := committedRetryDeck(t, o, true)
	client.during = func(types.TxInItem) { require.NoError(t, store.Close()) }
	deliverCommittedRetryEvent(t, o, tx)
	require.Contains(t, o.onDeck, key, "failed Observer completion cannot advance memory")
	restoredClient := &durableObserverTestClient{}
	restarted, reopened := newCommittedRetryObserver(t, path, restoredClient)
	require.NoError(t, restarted.restoreDeck())
	restarted.sendDeck(context.Background())
	require.Equal(t, 1, restoredClient.calls, "a callback accepted before Observer's failed completion remains retryable")
	require.Empty(t, restarted.onDeck)
	persisted, err := reopened.GetOnDeckTxs()
	require.NoError(t, err)
	require.Empty(t, persisted)
}

func TestCommittedEventRetryKeepsReplacementOccurrence(t *testing.T) {
	for _, height := range []int64{100, 105} {
		t.Run(fmt.Sprintf("height-%d", height), func(t *testing.T) {
			client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
			o, store := newCommittedRetryObserver(t, t.TempDir(), client)
			tx, key := committedRetryDeck(t, o, true)
			deliverCommittedRetryEvent(t, o, tx)
			replacement := o.onDeck[key].TxArray[0].Copy()
			replacement.BlockHeight, replacement.BlockHash = height, strings.Repeat("b", 64)
			require.NoError(t, o.filterLegacyErrataTx(types.ErrataBlock{LocalOnly: true, Height: 100, BlockHash: strings.Repeat("a", 64), Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: tx.Tx.ID}}}))
			fresh := &types.TxIn{Chain: common.XMRChain, Filtered: true, ConfirmationRequired: 110 - height, TxArray: []*types.TxInItem{replacement}}
			require.NoError(t, o.processObservedTx(*fresh))
			require.Contains(t, o.onDeck, key, "fixture must admit the replacement before exercising retry")
			client.err = nil
			client.during = func(item types.TxInItem) {
				require.Equal(t, int64(100), item.BlockHeight)
				require.Equal(t, strings.Repeat("a", 64), item.BlockHash)
			}
			o.sendDeck(context.Background())
			require.Equal(t, 2, client.calls, "retry owns the accepted original item, not its replacement")
			require.Equal(t, replacement, o.onDeck[key].TxArray[0])
			persisted, err := store.GetOnDeckTxs()
			require.NoError(t, err)
			require.Len(t, persisted, 1)
			require.Equal(t, replacement, persisted[0].TxArray[0])
		})
	}
}

func TestCommittedEventRetryDoesNotAcknowledgeFailedReceiptWrite(t *testing.T) {
	client := &durableObserverTestClient{}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	tx, key := committedRetryDeck(t, o, true)
	store.beforeSyncTxWrite = func() error { return errors.New("receipt write failed") }
	ag, gossipKey := deliverCommittedRetryEvent(t, o, tx)
	require.Zero(t, client.calls, "save the retry receipt before invoking the durable callback")
	require.False(t, ag.observedTxs[gossipKey].attestations[0].committed, "failed receipt handoff must not acknowledge local completion")
	require.Contains(t, o.onDeck, key)
	store.beforeSyncTxWrite = nil
	o.sendDeck(context.Background())
	require.Equal(t, 1, client.calls)
	require.NotContains(t, o.onDeck, key)
}

func TestCommittedEventRetryPermanentReversalSupersedesCallback(t *testing.T) {
	client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	tx, _ := committedRetryDeck(t, o, true)
	deliverCommittedRetryEvent(t, o, tx)
	errata := common.ErrataTx{Chain: common.XMRChain, Id: tx.Tx.ID}
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 100, Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: tx.Tx.ID}}}))
	require.NoError(t, store.recordErrataCommitted(errata, 500))
	require.NoError(t, store.recordErrataVoterResult(errata, true, nil))
	client.err = nil
	o.sendDeck(context.Background())
	require.Equal(t, 1, client.calls, "do not replay accepted work after THORNode permanently reverses it")
	pending, err := store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCommittedEventRetryBoundsPassAndAdvancesPastFailures(t *testing.T) {
	client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	var failedID string
	for i := 1; i <= 25; i++ {
		tx, key := committedRetryDeck(t, o, true)
		item := o.onDeck[key].TxArray[0]
		item.Tx = fmt.Sprintf("%064x", i)
		tx.Tx.ID = common.TxID(item.Tx)
		require.NoError(t, store.AddOrUpdateTx(o.onDeck[key]))
		deliverCommittedRetryEvent(t, o, tx)
		if i == 1 {
			failedID = item.Tx
		}
	}
	pending, err := store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Len(t, pending, 25)
	client.during = func(item types.TxInItem) {
		client.err = nil
		if item.Tx == failedID {
			client.err = errors.New("one persistent failure")
		}
	}
	for i := 0; i < 4; i++ {
		before := client.calls
		o.sendDeck(context.Background())
		require.LessOrEqual(t, client.calls-before, 16, "a heartbeat has a bounded callback batch")
	}
	pending, err = store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Len(t, pending, 1, "one failed job cannot block the other accepted events")
	require.Equal(t, failedID, pending[0].Item.Tx)
}

func TestCommittedEventRetryIgnoresEventsWithoutOurAttestation(t *testing.T) {
	client := &durableObserverTestClient{}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	tx, key := committedRetryDeck(t, o, true)
	ag := &AttestationGossip{logger: zerolog.Nop(), pubKey: []byte("this-node")}
	ag.SetObserverHandleObservedTxCommitted(o)
	payload, err := (&common.QuorumTx{ObsTx: tx, Attestations: []*common.Attestation{{PubKey: []byte("other-node")}}}).Marshal()
	require.NoError(t, err)
	ag.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: payload})
	o.sendDeck(context.Background())
	require.Zero(t, client.calls)
	require.Contains(t, o.onDeck, key)
	pending, err := store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCommittedEventRetrySerializesDuplicateEventsAndHeartbeat(t *testing.T) {
	client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	tx, _ := committedRetryDeck(t, o, true)
	deliverCommittedRetryEvent(t, o, tx)
	client.err = nil
	var group sync.WaitGroup
	for i := 0; i < 32; i++ {
		group.Add(1)
		go func(retry bool) {
			defer group.Done()
			if retry {
				o.sendDeck(context.Background())
			} else {
				require.NoError(t, o.acceptObservedTxCommitted(tx, false))
			}
		}(i%2 == 0)
	}
	group.Wait()
	require.Equal(t, 2, client.calls, "one initial failure and one successful replay; duplicates cannot repeat completion")
	require.Empty(t, o.onDeck)
	pending, err := store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCommittedEventRetryMissingXMRClientWaitsForAvailability(t *testing.T) {
	client := &durableObserverTestClient{err: errors.New("temporary claim failure")}
	o, store := newCommittedRetryObserver(t, t.TempDir(), client)
	tx, key := committedRetryDeck(t, o, true)
	deliverCommittedRetryEvent(t, o, tx)
	delete(o.chains, common.XMRChain)
	o.sendDeck(context.Background())
	require.Contains(t, o.onDeck, key)
	pending, err := store.PendingCommittedObservations()
	require.NoError(t, err)
	require.Len(t, pending, 1, "absence of the XMR client cannot acknowledge its duplicate-payment guard")
	client.err = nil
	o.chains[common.XMRChain] = client
	o.sendDeck(context.Background())
	require.Equal(t, 2, client.calls)
	require.Empty(t, o.onDeck)
}

type ordinaryCommittedCallbackClient struct {
	mockChainClient
	items []types.TxInItem
}

func (c *ordinaryCommittedCallbackClient) OnObservedTxIn(item types.TxInItem, _ int64) {
	c.items = append(c.items, item)
}

func TestCommittedEventOrdinaryChainsKeepAsynchronousStorage(t *testing.T) {
	for _, chain := range []common.Chain{common.BTCChain, common.ETHChain} {
		for _, supported := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s-supported-%t", chain, supported), func(t *testing.T) {
				o, store := newCommittedRetryObserver(t, t.TempDir(), &durableObserverTestClient{})
				client := &ordinaryCommittedCallbackClient{}
				clear(o.chains)
				if supported {
					o.chains[chain] = client
				}
				item := &types.TxInItem{BlockHeight: 100, BlockHash: strings.Repeat("a", 64), Tx: strings.Repeat("3", 64), Sender: "source", To: "recipient", Coins: common.NewCoins(common.NewCoin(chain.GetGasAsset(), cosmos.NewUint(25)))}
				deck := &types.TxIn{Chain: chain, ConfirmationRequired: 10, TxArray: []*types.TxInItem{item}}
				key := TxInKey(deck)
				o.onDeck[key] = deck
				require.NoError(t, store.AddOrUpdateTx(deck))
				writes := 0
				store.beforeSyncTxWrite = func() error { writes++; return nil }
				tx := common.ObservedTx{Tx: common.Tx{ID: common.TxID(item.Tx), Chain: chain, FromAddress: common.Address(item.Sender), ToAddress: common.Address(item.To), Coins: item.Coins}, BlockHeight: 100, FinaliseHeight: 110}
				require.NoError(t, o.acceptObservedTxCommitted(tx, false))
				require.True(t, o.onDeck[key].TxArray[0].CommittedUnFinalised)
				tx.BlockHeight = tx.FinaliseHeight
				require.NoError(t, o.acceptObservedTxCommitted(tx, false))
				require.NotContains(t, o.onDeck, key)
				stored, err := store.GetOnDeckTxs()
				require.NoError(t, err)
				require.Empty(t, stored)
				pending, err := store.PendingCommittedObservations()
				require.NoError(t, err)
				require.Empty(t, pending)
				require.Empty(t, o.pendingCommittedObservations)
				if supported {
					require.Len(t, client.items, 2)
					require.True(t, client.items[0].CommittedUnFinalised)
				} else {
					require.Empty(t, client.items)
				}
				require.Zero(t, writes, "ordinary non-final and final events must not use the synchronous retry journal")
			})
		}
	}
}

func TestCommittedEventRetryReplaysOldOccurrenceAfterRelocatedFinal(t *testing.T) {
	path := t.TempDir()
	client := &durableObserverTestClient{}
	o, store := newCommittedRetryObserver(t, path, client)
	old, oldKey := committedRetryDeck(t, o, false)
	// The callback succeeds; only Observer's receipt removal fails.
	client.during = func(types.TxInItem) {
		store.beforeSyncTxWrite = func() error { return errors.New("receipt removal failed") }
	}
	require.NoError(t, o.acceptObservedTxCommitted(old, false))
	store.beforeSyncTxWrite = nil
	client.during = nil
	require.Len(t, o.pendingCommittedObservations, 1)
	replacement := o.onDeck[oldKey].TxArray[0].Copy()
	replacement.BlockHeight = 105
	replacement.BlockHash = strings.Repeat("b", 64)
	require.NoError(t, o.filterLegacyErrataTx(types.ErrataBlock{LocalOnly: true, Height: 100, BlockHash: strings.Repeat("a", 64), Txs: []types.ErrataTx{{Chain: common.XMRChain, TxID: old.Tx.ID}}}))
	require.NoError(t, o.processObservedTx(types.TxIn{Chain: common.XMRChain, Filtered: true, ConfirmationRequired: 10, TxArray: []*types.TxInItem{replacement}}))
	final := old
	final.XmrMinedHeight = 105
	final.FinaliseHeight = 115
	final.BlockHeight = 115
	client.during = func(item types.TxInItem) {
		require.False(t, item.CommittedUnFinalised)
		require.Equal(t, int64(105), item.BlockHeight)
	}
	require.NoError(t, o.acceptObservedTxCommitted(final, false))
	require.Empty(t, o.onDeck)
	require.NoError(t, store.Close())
	// Receipt replay is at least once. The chain store must make this old callback harmless.
	restoredClient := &durableObserverTestClient{during: func(item types.TxInItem) {
		require.True(t, item.CommittedUnFinalised)
		require.Equal(t, int64(100), item.BlockHeight)
		require.Equal(t, strings.Repeat("a", 64), item.BlockHash)
	}}
	restarted, reopened := newCommittedRetryObserver(t, path, restoredClient)
	require.NoError(t, restarted.restoreDeck())
	require.Len(t, restarted.pendingCommittedObservations, 1)
	restarted.retryCommittedObservations(context.Background())
	require.Equal(t, 1, restoredClient.calls)
	require.Empty(t, restarted.onDeck)
	pending, err := reopened.PendingCommittedObservations()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestCommittedReceiptCorruptionStopsStartupWithoutDiscardingWork(t *testing.T) {
	for _, kind := range []string{"json", "item", "mined-height", "key"} {
		t.Run(kind, func(t *testing.T) {
			path := t.TempDir()
			o, store := newCommittedRetryObserver(t, path, &durableObserverTestClient{err: errors.New("pending callback")})
			tx, _ := committedRetryDeck(t, o, true)
			require.NoError(t, o.acceptObservedTxCommitted(tx, false))
			records, err := store.PendingCommittedObservations()
			require.NoError(t, err)
			require.Len(t, records, 1)
			record := records[0]
			key, err := committedObservationKey(record.Tx, record.AllowFutureObservation)
			require.NoError(t, err)
			switch kind {
			case "item":
				record.Item.Tx = "other"
			case "mined-height":
				record.Item.BlockHeight++
			case "key":
				key += "-mismatch"
			}
			data, err := json.Marshal(record)
			require.NoError(t, err)
			if kind == "json" {
				data = []byte("{broken")
			}
			require.NoError(t, store.db.Put([]byte(key), data, nil))
			require.NoError(t, store.Close())
			restarted, reopened := newCommittedRetryObserver(t, path, &durableObserverTestClient{})
			btc := &canonicalIntegrationClient{mockChainClient: &mockChainClient{}}
			restarted.chains[common.BTCChain] = btc
			require.ErrorContains(t, restarted.Start(context.Background()), "restore observer deck")
			require.False(t, btc.startedWithBinding, "a corrupt receipt stops startup before any configured chain begins")
			require.False(t, restarted.IsChainClientStarted(common.XMRChain))
			require.False(t, restarted.IsChainClientStarted(common.BTCChain))
			got, err := reopened.db.Get([]byte(key), nil)
			require.NoError(t, err)
			require.Equal(t, data, got, "failed startup must preserve the receipt for recovery")
			require.Empty(t, restarted.pendingCommittedObservations, "partial receipt recovery must never start retrying")
		})
	}
}
