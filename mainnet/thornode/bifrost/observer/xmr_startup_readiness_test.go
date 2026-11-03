package observer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	check "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
)

func TestXMRStartupMissingClientKeepsOtherChainsAvailable(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	er := common.ErrataTx{Chain: common.XMRChain, Id: "historical-reversal"}
	require.NoError(t, storage.applyCommittedErrata(er, nil))
	require.NoError(t, storage.recordErrataVoterResult(er, true, nil))
	before, err := storage.db.Get([]byte(errataTombstoneKey(er.Chain, er.Id.String())), nil)
	require.NoError(t, err)
	btc := &errataStartOrderChain{}
	o.chains = map[common.Chain]chainclients.ChainClient{common.BTCChain: btc}
	o.permanentErrataQuarantineFn = nil

	// The old startup path fails here before starting even BTC. The new path
	// keeps the same durable quarantine evidence but defers only its consumer.
	require.ErrorContains(t, o.replayPermanentErrataQuarantines(), "XMR chain client is unavailable")
	deferred, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, deferred)
	require.True(t, o.IsChainClientStarted(common.BTCChain))
	require.False(t, o.IsChainClientStarted(common.XMRChain))
	o.startDeferredXMRChain(context.Background()) // No configured XMR client: no retry loop.
	after, err := storage.db.Get([]byte(errataTombstoneKey(er.Chain, er.Id.String())), nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestXMRStartupWithoutHistoryStartsImmediately(t *testing.T) {
	o, _ := newErrataOrderingObserver(t)
	xmr, btc := &errataStartOrderChain{}, &errataStartOrderChain{}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: xmr, common.BTCChain: btc}
	o.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		t.Fatal("clean startup should not need quarantine")
		return nil
	}
	deferred, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.False(t, deferred)
	require.True(t, o.IsChainClientStarted(common.XMRChain))
	require.Equal(t, 1, btc.starts)
	o.stopStartedChainClients()
	require.False(t, o.IsChainClientStarted(common.XMRChain))
}

func TestXMRStartupRestoresCompletedQuarantineAfterRestart(t *testing.T) {
	path := t.TempDir()
	storage, err := NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	er := common.ErrataTx{Chain: common.XMRChain, Id: "completed-before-restart"}
	require.NoError(t, storage.applyCommittedErrata(er, nil))
	require.NoError(t, storage.recordErrataVoterResult(er, true, nil))
	require.NoError(t, storage.Close())
	storage, err = NewObserverStorage(path, config.LevelDBOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	xmr, btc := &errataStartOrderChain{}, &errataStartOrderChain{}
	o := &Observer{
		logger: zerolog.Nop(), storage: storage, lock: &sync.Mutex{},
		onDeck: make(map[txInKey]*types.TxIn), stopChan: make(chan struct{}),
		chains: map[common.Chain]chainclients.ChainClient{common.XMRChain: xmr, common.BTCChain: btc},
	}
	replayed := false
	o.permanentErrataQuarantineFn = func(restored common.ErrataTx, _ int64) error {
		require.Equal(t, er, restored)
		require.False(t, o.IsChainClientStarted(common.XMRChain))
		require.True(t, o.IsChainClientStarted(common.BTCChain))
		replayed = true
		return nil
	}
	deferred, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, deferred)
	o.startDeferredXMRChain(context.Background())
	require.True(t, replayed, "completed history must still restore the client stores on restart")
	require.True(t, o.IsChainClientStarted(common.XMRChain))
	o.stopStartedChainClients()
}

func TestXMRStartupSharedStorageCorruptionRemainsFatal(t *testing.T) {
	for _, value := range []string{"{broken", `{"chain":"XMR","tx_id":"different-key","generation":1}`} {
		t.Run(value, func(t *testing.T) {
			o, storage := newErrataOrderingObserver(t)
			btc := &errataStartOrderChain{}
			o.chains = map[common.Chain]chainclients.ChainClient{common.BTCChain: btc}
			require.NoError(t, storage.db.Put([]byte(errataTombstoneKey(common.XMRChain, "corrupt")), []byte(value), nil))
			require.Error(t, o.Start(context.Background()))
			require.Zero(t, btc.starts)
		})
	}
}

func TestXMRStartupRetriesReplayAndChecksNewReceipts(t *testing.T) {
	o, storage := newErrataOrderingObserver(t)
	o.stopChan = make(chan struct{})
	completed := common.ErrataTx{Chain: common.XMRChain, Id: "completed"}
	first := common.ErrataTx{Chain: common.XMRChain, Id: "first-pending"}
	late := common.ErrataTx{Chain: common.XMRChain, Id: "late-pending"}
	require.NoError(t, storage.applyCommittedErrata(completed, nil))
	require.NoError(t, storage.recordErrataVoterResult(completed, true, nil))
	require.NoError(t, storage.applyCommittedErrata(first, nil))
	xmr, btc := &errataStartOrderChain{}, &errataStartOrderChain{}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: xmr, common.BTCChain: btc}
	deferred, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, deferred)
	require.True(t, o.IsChainClientStarted(common.BTCChain))
	require.False(t, o.IsChainClientStarted(common.XMRChain))

	firstFailure := make(chan struct{})
	replayed, applied := 0, 0
	o.permanentErrataQuarantineFn = func(er common.ErrataTx, _ int64) error {
		if o.IsChainClientStarted(common.XMRChain) {
			return errors.New("XMR started before quarantine completed")
		}
		if er == completed {
			replayed++
			if replayed == 1 {
				close(firstFailure)
				return errors.New("temporary quarantine failure")
			}
		} else {
			applied++
			if er == first {
				// Not in the reconciliation snapshot: the final readiness check
				// must keep XMR stopped for another pass.
				return storage.applyCommittedErrata(late, nil)
			}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); o.startDeferredXMRChain(ctx) }()
	t.Cleanup(func() { cancel(); <-done; o.stopStartedChainClients() })
	select {
	case <-firstFailure:
	case <-time.After(time.Second):
		t.Fatal("quarantine replay did not start")
	}
	require.False(t, o.IsChainClientStarted(common.XMRChain))
	select {
	case <-done:
	case <-time.After(4 * constants.ThorchainBlockTime):
		t.Fatal("quarantine recovery did not complete")
	}
	require.True(t, o.IsChainClientStarted(common.XMRChain))
	require.Equal(t, 2, replayed, "successful historical replay should not repeat on every pending-receipt pass")
	require.Equal(t, 2, applied, "new receipt must be applied before readiness")
	require.Equal(t, 1, xmr.starts)
	for _, er := range []common.ErrataTx{completed, first, late} {
		tombstone, readErr := storage.getErrataTombstone(er.Chain, er.Id.String())
		require.NoError(t, readErr)
		require.True(t, tombstone.isPermanentlyReverted())
	}
}

func (s *ObserverSuite) TestXMRStartupJoinsQuarantineBeforeStorageClose(c *check.C) {
	pkm, err := pubkeymanager.NewPubKeyManager(s.bridge, s.metrics)
	c.Assert(err, check.IsNil)
	xmr := &errataStartOrderChain{}
	o, err := NewObserver(pkm, map[common.Chain]chainclients.ChainClient{common.XMRChain: xmr},
		s.bridge, s.metrics, c.MkDir(), metrics.NewTssKeysignMetricMgr(), nil, "")
	c.Assert(err, check.IsNil)
	er := common.ErrataTx{Chain: common.XMRChain, Id: "startup-stop"}
	c.Assert(o.storage.applyCommittedErrata(er, nil), check.IsNil)
	c.Assert(o.storage.recordErrataVoterResult(er, true, nil), check.IsNil)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	o.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		close(entered)
		<-release
		_, readErr := o.storage.getErrataTombstones()
		return readErr
	}
	o.wg.Add(1)
	go func() { defer o.wg.Done(); o.startDeferredXMRChain(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		c.Fatal("quarantine replay did not start")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- o.Stop() }()
	<-o.stopChan
	select {
	case <-stopDone:
		c.Fatal("Stop closed storage before quarantine finished")
	default:
	}
	_, err = o.storage.getErrataTombstones()
	c.Assert(err, check.IsNil)
	releaseOnce.Do(func() { close(release) })
	c.Assert(<-stopDone, check.IsNil)
	c.Assert(xmr.starts, check.Equals, 0)
	_, err = o.storage.getErrataTombstones()
	c.Assert(err, check.NotNil)
}

func TestXMRStartupNoApplicableReceiptStartsAfterRestartWithoutREST(t *testing.T) {
	o, reopen := newTerminalErrataObserver(t)
	er := common.ErrataTx{Chain: common.XMRChain, Id: "never-observed-before-errata"}
	require.NoError(t, o.filterErrataTx(types.ErrataBlock{Height: 100, Txs: []types.ErrataTx{{Chain: er.Chain, TxID: er.Id}}}))
	gossip, state := newTerminalErrataGossip(o, &er)
	commitTerminalErrataEvent(t, gossip, state, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION)
	for _, att := range state.attestations {
		require.True(t, att.committed)
	}
	reopen()
	o.stopChan = make(chan struct{})
	xmr, btc := &errataStartOrderChain{}, &errataStartOrderChain{}
	o.chains = map[common.Chain]chainclients.ChainClient{common.XMRChain: xmr, common.BTCChain: btc}
	// There is deliberately no bridge: startup cannot query an observed voter.
	o.thorchainBridge = nil
	o.permanentErrataQuarantineFn = func(common.ErrataTx, int64) error {
		t.Error("no-applicable outcome must not quarantine the transaction")
		return errors.New("unexpected quarantine")
	}
	t.Cleanup(o.stopStartedChainClients)
	deferred, err := o.startRestoredChainClients()
	require.NoError(t, err)
	require.True(t, deferred)
	require.True(t, o.IsChainClientStarted(common.BTCChain))
	require.False(t, o.IsChainClientStarted(common.XMRChain))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	o.startDeferredXMRChain(ctx)
	require.True(t, o.IsChainClientStarted(common.XMRChain), "terminal no-applicable receipt must clear the actual startup gate without REST")
	require.Equal(t, 1, xmr.starts)
	pending, err := o.storage.getUnresolvedCommittedXMRErrata()
	require.NoError(t, err)
	require.Empty(t, pending)
	tombstone, err := o.storage.getErrataTombstone(er.Chain, er.Id.String())
	require.NoError(t, err)
	require.Equal(t, common.ErrataTxOutcome_ERRATA_TX_OUTCOME_NO_APPLICABLE_OBSERVATION, tombstone.Outcome)
	require.NotNil(t, tombstone.VoterReverted)
	require.False(t, *tombstone.VoterReverted)
}
