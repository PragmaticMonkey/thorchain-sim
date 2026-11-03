package monero

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"

	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"

	btypes "gitlab.com/thorchain/thornode/v3/bifrost/blockscanner/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/monero/sidecar"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	tssp "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

func TestScannerFetchTxsDetectsReorgAfterEmptyCatchupAndRestart(t *testing.T) {
	t.Parallel()
	sourceVault := testVaultPubKey(t, "scanner-reorg-source")
	sourceAddress, err := sourceVault.GetAddress(common.XMRChain)
	if err != nil {
		t.Fatalf("derive source address: %v", err)
	}
	replayedTxID := testXMRHash("scanner-reorg-replayed-observation")
	canonicalRelocatedTxID := testXMRHash("scanner-reorg-canonical-relocated")
	orphanedTxID := testXMRHash("scanner-reorg-orphaned-mempool")
	// ScannerState continuity validation requires 32-byte hex hashes, so these
	// fixtures must be canonical (the sibling no-common-ancestor test already is).
	h97 := testXMRHash("scanner-reorg-h97")
	h98 := testXMRHash("scanner-reorg-h98")
	h101 := testXMRHash("scanner-reorg-h101")
	new99 := testXMRHash("scanner-reorg-new99")
	new100 := testXMRHash("scanner-reorg-new100")
	old99 := testXMRHash("scanner-reorg-old99")
	old100 := testXMRHash("scanner-reorg-old100")

	blocks := map[int64]sidecar.ChainBlock{
		98:  withBlockHeader(98, defaultCoinbaseValue, h98, h97),
		99:  withBlockHeader(99, defaultCoinbaseValue, new99, h98),
		100: withBlockHeader(100, defaultCoinbaseValue, new100, new99),
		101: withBlockHeader(101, defaultCoinbaseValue, h101, new100),
	}
	nextHeight := uint64(101)
	lastHeight := uint64(100)
	resetEpoch := uint64(0)
	lastHash := old100
	// last_parent_hash is validated alongside last_block_hash whenever
	// last_height is set, so the fake must keep the pair consistent.
	lastParentHash := old99
	var rewindReq sidecar.ScannerRewindReq
	var syncReqs []sidecar.SyncReq

	frostServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/monero/chain/block/"):
			rawHeight := strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/")
			height, parseErr := strconv.ParseInt(rawHeight, 10, 64)
			if parseErr != nil {
				http.Error(w, "invalid height", http.StatusBadRequest)
				return
			}
			block, ok := blocks[height]
			if !ok {
				http.Error(w, "unknown height", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp(block))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/monero/chain/tx/"):
			path := strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/tx/")
			if strings.HasSuffix(path, "/exists") {
				_ = json.NewEncoder(w).Encode(sidecar.TxExistsResp{Exists: false})
				return
			}
			path = strings.TrimSuffix(path, "/location")
			path, _ = url.PathUnescape(path)
			if path != canonicalRelocatedTxID {
				http.Error(w, "transaction is not mined canonically", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(sidecar.CanonicalTxLocationResp{
				TxHash:       canonicalRelocatedTxID,
				Height:       97,
				BlockHash:    testXMRHash("scanner-reorg-relocated-block"),
				PreviousHash: testXMRHash("scanner-reorg-relocated-parent"),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/monero/scanner/state":
			_ = json.NewEncoder(w).Encode(sidecar.ScannerState{
				ResetEpoch:       resetEpoch,
				NextHeight:       &nextHeight,
				LastHeight:       &lastHeight,
				LastBlockHash:    lastHash,
				LastParentHash:   lastParentHash,
				StrictAfterReset: resetEpoch > 0,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/monero/scanner/rewind":
			if decodeErr := json.NewDecoder(r.Body).Decode(&rewindReq); decodeErr != nil {
				http.Error(w, decodeErr.Error(), http.StatusBadRequest)
				return
			}
			if rewindReq.ExpectedResetEpoch != resetEpoch ||
				rewindReq.ExpectedNextHeight != nextHeight ||
				rewindReq.TargetNextHeight != 99 ||
				rewindReq.AnchorHeight != 98 ||
				rewindReq.AnchorHash != h98 {
				http.Error(w, "invalid rewind request", http.StatusConflict)
				return
			}
			previous := nextHeight
			resetEpoch++
			nextHeight = 99
			lastHeight = 98
			lastHash = h98
			lastParentHash = h97
			_ = json.NewEncoder(w).Encode(sidecar.ScannerRewindResp{
				Rewound:            true,
				PreviousNextHeight: previous,
				NextHeight:         nextHeight,
				ResetEpoch:         resetEpoch,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/monero/scanner/sync":
			var req sidecar.SyncReq
			if decodeErr := json.NewDecoder(r.Body).Decode(&req); decodeErr != nil {
				http.Error(w, decodeErr.Error(), http.StatusBadRequest)
				return
			}
			syncReqs = append(syncReqs, req)
			if req.ResetEpoch == nil || *req.ResetEpoch != resetEpoch ||
				req.ExpectedNextHeight == nil || *req.ExpectedNextHeight != uint64(req.Height) ||
				uint64(req.Height) != nextHeight {
				http.Error(w, "scanner cursor mismatch", http.StatusConflict)
				return
			}
			blockAtHeight := blocks[req.Height]
			nextHeight = uint64(req.Height + 1)
			lastHeight = uint64(req.Height)
			lastHash = blockAtHeight.Hash
			lastParentHash = blockAtHeight.PreviousHash
			resp := sidecar.Transfers{}
			if req.Height == 99 {
				resp.Outgoing = []sidecar.Transfer{{
					TxID:                replayedTxID,
					Address:             testOutboundXMRDestination().String(),
					FromAddress:         sourceAddress.String(),
					VaultPubKey:         sourceVault.String(),
					Amount:              2 * moneroAtomicToThorchain,
					Fee:                 moneroAtomicToThorchain,
					Height:              99,
					Note:                "OUT:BTC:bc1qreplacement",
					Origin:              sidecar.OutgoingOriginLocalCombined,
					ObservationEligible: true,
				}}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer frostServer.Close()

	frostSigner, err := sidecar.NewClientWithEndpoint(
		config.BifrostChainConfiguration{SignerExpectedNetwork: "stagenet"},
		frostServer.URL,
	)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}

	memStorage := storage.NewMemStorage()
	db, err := leveldb.Open(memStorage, nil)
	if err != nil {
		t.Fatalf("open in-memory leveldb: %v", err)
	}
	defer func() { _ = db.Close() }()

	reorgStore := NewReorgStore(db)
	for _, meta := range []*reorgBlockMeta{
		{
			Height:               98,
			BlockHash:            h98,
			PreviousHash:         h97,
			CustomerTransactions: nil,
			ProvenanceComplete:   true,
		},
		{
			Height:               99,
			BlockHash:            old99,
			PreviousHash:         h98,
			CustomerTransactions: []string{canonicalRelocatedTxID},
			ProvenanceComplete:   true,
		},
		{
			Height:               100,
			BlockHash:            old100,
			PreviousHash:         old99,
			CustomerTransactions: []string{orphanedTxID},
			ProvenanceComplete:   true,
		},
	} {
		if setErr := reorgStore.Set(meta); setErr != nil {
			t.Fatalf("set reorg meta: %v", setErr)
		}
	}

	// A newly enrolled vault contributes no observations at the older vault's
	// already-scanned heights. Repeated catch-up must retain both the deposit
	// needing errata and the transaction needing a relocation watch.
	for attempt := 0; attempt < 2; attempt++ {
		for _, delta := range []*reorgBlockMeta{
			{Height: 99, BlockHash: old99, PreviousHash: h98, ProvenanceComplete: true},
			{Height: 100, BlockHash: old100, PreviousHash: old99, ProvenanceComplete: true},
		} {
			next := scannerCatchupMarker{StartHeight: delta.Height + 1, TargetHeight: 100, AnchorHeight: delta.Height, AnchorHash: delta.BlockHash}
			if err = reorgStore.CheckpointCatchup(next, delta, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	completed := scannerCatchupMarker{StartHeight: 101, TargetHeight: 100, AnchorHeight: 100, AnchorHash: old100}
	if err = reorgStore.ClearCompletedCatchupMarker(completed); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = leveldb.Open(memStorage, nil)
	if err != nil {
		t.Fatal(err)
	}
	reorgStore = NewReorgStore(db)

	scanner := NewScanner(
		log.Logger,
		frostSigner,
		&scannerMemoBridge{},
		common.XMRChain,
		common.EmptyPubKey,
		72,
	)
	scanner.SetReorgStore(reorgStore)
	scanner.SetLocalSignedTxHandler(func(string) (bool, error) { return false, nil })
	scanner.SetClaimQuarantineHandler(func(string) error { return nil })
	errataQueue := make(chan stypes.ErrataBlock, 2)
	scanner.SetErrataQueue(errataQueue)
	acknowledgeLocalInvalidations(t, scanner)
	defer close(errataQueue)
	storedErrata := make(chan stypes.ErrataBlock, 2)
	go func() {
		for errata := range errataQueue {
			if errata.OnStored != nil {
				errata.OnStored()
			}
			storedErrata <- errata
		}
	}()

	txIn, err := scanner.FetchTxs(101, 101)
	if err != nil {
		t.Fatalf("fetch txs: %v", err)
	}
	if len(txIn.TxArray) != 1 || txIn.TxArray[0].Tx != replayedTxID || txIn.TxArray[0].BlockHeight != 99 {
		t.Fatalf("expected replacement-height observation to be returned, got %#v", txIn.TxArray)
	}
	if amount := txIn.TxArray[0].Coins.GetCoin(common.XMRAsset).Amount.Uint64(); amount != 2 {
		t.Fatalf("replacement observation was handed off more than once: amount=%d", amount)
	}
	if got := []int64{syncReqs[0].Height, syncReqs[1].Height, syncReqs[2].Height}; !reflect.DeepEqual(got, []int64{99, 100, 101}) {
		t.Fatalf("expected bounded ascending replacement replay then current block, got %v", got)
	}
	if nextHeight != 102 || resetEpoch != 1 {
		t.Fatalf("expected scanner to advance without stalling, epoch=%d next=%d", resetEpoch, nextHeight)
	}

	select {
	case errata := <-storedErrata:
		if errata.Height != 100 {
			t.Fatalf("expected errata height 100, got %d", errata.Height)
		}
		expected := []stypes.ErrataTx{{
			TxID:  common.TxID(orphanedTxID),
			Chain: common.XMRChain,
		}}
		if !reflect.DeepEqual(errata.Txs, expected) {
			t.Fatalf("unexpected errata txs: %#v", errata.Txs)
		}
	default:
		t.Fatal("expected errata for dropped tx")
	}

	select {
	case extra := <-storedErrata:
		t.Fatalf("did not expect second errata block: %#v", extra)
	default:
	}

	watches, err := reorgStore.ListRelocationWatches(0)
	if err != nil || len(watches) != 1 || watches[0].TxID != canonicalRelocatedTxID ||
		watches[0].OriginalHeight != 99 || watches[0].LocationHeight != 97 {
		t.Fatalf("retained transaction did not reach relocation handling: %#v err=%v", watches, err)
	}

	meta100, err := reorgStore.Get(100)
	if err != nil {
		t.Fatalf("get meta 100: %v", err)
	}
	if meta100 == nil || meta100.BlockHash != new100 || meta100.PreviousHash != new99 {
		t.Fatalf("unexpected updated meta 100: %#v", meta100)
	}
	meta99, err := reorgStore.Get(99)
	if err != nil {
		t.Fatalf("get meta 99: %v", err)
	}
	if meta99 == nil || meta99.BlockHash != new99 || meta99.PreviousHash != h98 {
		t.Fatalf("unexpected updated meta 99: %#v", meta99)
	}
}

func TestScannerReorgWithoutCommonAncestorFailsClosed(t *testing.T) {
	old98 := testXMRHash("no-ancestor-old98")
	old99 := testXMRHash("no-ancestor-old99")
	old100 := testXMRHash("no-ancestor-old100")
	new98 := testXMRHash("no-ancestor-new98")
	new99 := testXMRHash("no-ancestor-new99")
	new100 := testXMRHash("no-ancestor-new100")
	new101 := testXMRHash("no-ancestor-new101")
	blocks := map[int64]sidecar.ChainBlock{
		99:  withBlockHeader(99, defaultCoinbaseValue, new99, new98),
		100: withBlockHeader(100, defaultCoinbaseValue, new100, new99),
		101: withBlockHeader(101, defaultCoinbaseValue, new101, new100),
	}
	continuity := newTestScannerContinuity(101)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if continuity.handle(t, w, r) {
			return
		}
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/v1/monero/chain/block/") {
			http.NotFound(w, r)
			return
		}
		height, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		if err != nil {
			http.Error(w, "invalid height", http.StatusBadRequest)
			return
		}
		block, ok := blocks[height]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp(block))
	}))
	defer server.Close()

	client, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{
		SignerExpectedNetwork: "mocknet",
	}, server.URL)
	if err != nil {
		t.Fatalf("new signer client: %v", err)
	}
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatalf("open leveldb: %v", err)
	}
	defer db.Close()
	store := NewReorgStore(db)
	for _, meta := range []*reorgBlockMeta{
		{Height: 99, BlockHash: old99, PreviousHash: old98},
		{Height: 100, BlockHash: old100, PreviousHash: old99},
	} {
		if err = store.Set(meta); err != nil {
			t.Fatalf("set metadata: %v", err)
		}
	}

	scanner := NewScanner(log.Logger, client, nil, common.XMRChain, common.EmptyPubKey, 2)
	scanner.SetReorgStore(store)
	_, err = scanner.FetchTxs(101, 101)
	if err == nil || !strings.Contains(err.Error(), "no common ancestor") {
		t.Fatalf("expected no-common-ancestor failure, got %v", err)
	}
	meta, err := store.Get(100)
	if err != nil || meta == nil || meta.BlockHash != old100 {
		t.Fatalf("old metadata must remain intact, meta=%#v err=%v", meta, err)
	}
}

func withBlockHeader(height int64, reward uint64, hash, prevHash string) sidecar.ChainBlock {
	return sidecar.ChainBlock{
		Height:       height,
		Reward:       reward,
		Hash:         hash,
		PreviousHash: prevHash,
	}
}

// A reorg replay derives orphan errata by diffing recorded metadata against the
// canonical replacement. When metadata is missing for a replaced height the loop
// skips it, which is correct only when nothing still depends on that height:
// PruneBefore and Delete both refuse to drop metadata that an unacknowledged
// receipt, catch-up anchor, or relocation watch still needs. A hole underneath
// outstanding work therefore cannot come from ordinary retention, and silently
// skipping it would drop that height's orphan errata. It must fail closed.
func TestScannerReorgFailsClosedOnMetadataHoleWithOutstandingWork(t *testing.T) {
	h97 := testXMRHash("contiguity-h97")
	h98 := testXMRHash("contiguity-h98")
	new99 := testXMRHash("contiguity-new99")
	new100 := testXMRHash("contiguity-new100")
	new101 := testXMRHash("contiguity-new101")
	old99 := testXMRHash("contiguity-old99")
	old100 := testXMRHash("contiguity-old100")

	blocks := map[int64]sidecar.ChainBlock{
		98:  withBlockHeader(98, defaultCoinbaseValue, h98, h97),
		99:  withBlockHeader(99, defaultCoinbaseValue, new99, h98),
		100: withBlockHeader(100, defaultCoinbaseValue, new100, new99),
		101: withBlockHeader(101, defaultCoinbaseValue, new101, new100),
	}
	continuity := newTestScannerContinuity(101)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if continuity.handle(t, w, r) {
			return
		}
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/v1/monero/chain/block/") {
			http.NotFound(w, r)
			return
		}
		height, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		if err != nil {
			http.Error(w, "invalid height", http.StatusBadRequest)
			return
		}
		block, ok := blocks[height]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp(block))
	}))
	defer server.Close()

	client, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{
		SignerExpectedNetwork: "mocknet",
	}, server.URL)
	if err != nil {
		t.Fatalf("new signer client: %v", err)
	}
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatalf("open leveldb: %v", err)
	}
	defer db.Close()
	store := NewReorgStore(db)

	// 98 is the common ancestor, 100 is stale so the fork is discovered, and 99
	// is the hole: no metadata at all, but an unacknowledged observation receipt
	// still references it. PutObservationReceipt writes only the receipt key, so
	// height 99 keeps outstanding work with no metadata behind it.
	for _, meta := range []*reorgBlockMeta{
		{Height: 98, BlockHash: h98, PreviousHash: h97},
		{Height: 100, BlockHash: old100, PreviousHash: old99},
	} {
		if err = store.Set(meta); err != nil {
			t.Fatalf("set metadata: %v", err)
		}
	}
	if err = store.PutObservationReceipt(
		&reorgBlockMeta{Height: 99, BlockHash: old99, PreviousHash: h98},
		[]*stypes.TxInItem{scannerReceiptItem("contiguity-outstanding", 99)},
	); err != nil {
		t.Fatalf("seed outstanding receipt: %v", err)
	}
	if meta, metaErr := store.Get(99); metaErr != nil || meta != nil {
		t.Fatalf("height 99 must be a metadata hole, got meta=%#v err=%v", meta, metaErr)
	}

	scanner := NewScanner(log.Logger, client, nil, common.XMRChain, common.EmptyPubKey, 72)
	scanner.SetReorgStore(store)

	_, err = scanner.FetchTxs(101, 101)
	if err == nil || !strings.Contains(err.Error(), "work is still outstanding") {
		t.Fatalf("metadata hole under outstanding work must fail closed, got %v", err)
	}
	if !strings.Contains(err.Error(), "99") {
		t.Fatalf("failure must name the offending height, got %v", err)
	}

	// Fail-closed means fail-clean: the stale metadata must survive for
	// inspection rather than being half-replaced by the aborted replay.
	meta100, metaErr := store.Get(100)
	if metaErr != nil || meta100 == nil || meta100.BlockHash != old100 {
		t.Fatalf("aborted replay must not publish canonical metadata: meta=%#v err=%v", meta100, metaErr)
	}
}

func TestSameHeightReorgObservationAmount(t *testing.T) {
	for _, tc := range []struct {
		name         string
		outputs      int
		noReorg      bool
		restart      bool
		freshExtra   bool
		receiptExtra bool
		feeChange    bool
	}{
		{name: "replacement payment", outputs: 1},
		{name: "identical outputs still aggregate", outputs: 2},
		{name: "restart after journal commit", outputs: 2, restart: true},
		{name: "new observation on rescan", outputs: 2, freshExtra: true},
		{name: "saved observation absent from rescan", outputs: 2, receiptExtra: true},
		{name: "ordinary exact replay control", outputs: 2, noReorg: true},
		{name: "fee estimate changes after rejected handoff", outputs: 1, feeChange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault, address := testVaultPubKeyAndAddress(t)
			signer := &churnSigner{next: 1004, vault: vault, address: address}
			txID := testXMRHash("same-height-replacement")
			extraID := testXMRHash("same-height-extra")
			oldHash := testXMRHash("same-height-old-block")
			var scans atomic.Int64
			var feeRate atomic.Uint64
			feeRate.Store(1000)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.feeChange && r.URL.Path == "/v1/monero/fee-rate" {
					_ = json.NewEncoder(w).Encode(sidecar.FeeRate{FeeRatePerWeight: feeRate.Load()})
					return
				}
				if r.URL.Path == "/v1/monero/scanner/state" {
					signer.mu.Lock()
					defer signer.mu.Unlock()
					last := signer.next - 1
					hash := testBlockHash(int64(last))
					if !tc.noReorg && signer.epoch == 0 {
						hash = oldHash
					}
					_ = json.NewEncoder(w).Encode(sidecar.ScannerState{
						NextHeight: &signer.next, ResetEpoch: signer.epoch, LastHeight: &last,
						LastBlockHash: hash, LastParentHash: testBlockHash(int64(last) - 1),
						StrictAfterReset: signer.epoch > 0,
					})
					return
				}
				if r.URL.Path != "/v1/monero/scanner/sync" {
					signer.serveHTTP(w, r)
					return
				}
				// Keep the authenticated cursor/epoch checks and exact-last-block
				// replay behavior of the signer fixture, replacing only its results.
				recorder := httptest.NewRecorder()
				signer.serveHTTP(recorder, r)
				if recorder.Code != http.StatusOK {
					http.Error(w, recorder.Body.String(), recorder.Code)
					return
				}
				scan := scans.Add(1)
				if tc.restart && scan == 2 {
					// Reorg replay and replacement journal are durable, but Fetch
					// fails before any observation can reach Observer.
					http.Error(w, "exact replay response unavailable", http.StatusServiceUnavailable)
					return
				}
				transfers := sidecar.Transfers{}
				for range tc.outputs {
					transfers.Incoming = append(transfers.Incoming, sidecar.Transfer{
						TxID: txID, Height: 1003, Address: address.String(), VaultPubKey: vault.String(),
						Amount: 3 * moneroAtomicToThorchain, Note: "ADD:XMR.XMR",
					})
				}
				if (tc.freshExtra && scan > 1) || (tc.receiptExtra && scan == 1) {
					transfers.Incoming = append(transfers.Incoming, sidecar.Transfer{
						TxID: extraID, Height: 1003, Address: address.String(), VaultPubKey: vault.String(),
						Amount: 4 * moneroAtomicToThorchain, Note: "ADD:XMR.XMR",
					})
				}
				_ = json.NewEncoder(w).Encode(transfers)
			}))
			defer server.Close()

			dir := t.TempDir()
			db, err := leveldb.OpenFile(dir, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			store := NewReorgStore(db)
			require.NoError(t, store.Set(&reorgBlockMeta{
				Height: 1002, BlockHash: testBlockHash(1002), PreviousHash: testBlockHash(1001),
				ProvenanceComplete: true,
			}))
			journalHash := oldHash
			if tc.noReorg {
				journalHash = testBlockHash(1003)
			}
			require.NoError(t, store.Set(&reorgBlockMeta{
				Height: 1003, BlockHash: journalHash, PreviousHash: testBlockHash(1002),
				ProvenanceComplete: true,
			}))
			scanner, _ := newChurnScanner(t, server.URL, store, vault)
			txIn, err := scanner.FetchTxs(1003, 1003)
			if tc.restart {
				require.ErrorContains(t, err, "status 503")
				meta, metaErr := store.Get(1003)
				require.NoError(t, metaErr)
				require.Equal(t, testBlockHash(1003), meta.BlockHash)
				claims, receiptErr := store.ListObservationReceipts()
				require.NoError(t, receiptErr)
				require.Len(t, claims, 1)
				require.NoError(t, db.Close())
				db, err = leveldb.OpenFile(dir, nil)
				require.NoError(t, err)
				store = NewReorgStore(db)
				scanner, _ = newChurnScanner(t, server.URL, store, vault)
				txIn, err = scanner.FetchTxs(1003, 1003)
			}
			require.NoError(t, err)
			assertAmounts := func(got stypes.TxIn) {
				t.Helper()
				expected := map[string]uint64{txID: uint64(3 * tc.outputs)}
				if tc.freshExtra || tc.receiptExtra {
					expected[extraID] = 4
				}
				require.Len(t, got.TxArray, len(expected))
				for _, item := range got.TxArray {
					amount, ok := expected[item.Tx]
					require.True(t, ok, "unexpected transaction %s", item.Tx)
					require.Equal(t, amount, item.Coins.GetCoin(common.XMRAsset).Amount.Uint64(),
						"a complete observation must not be added to its own durable receipt")
				}
			}
			assertAmounts(txIn)
			if tc.feeChange {
				require.Len(t, txIn.TxArray[0].Gas, 1)
				require.Equal(t, uint64(1000), txIn.TxArray[0].Gas[0].Amount.Uint64())
			}
			marker, err := store.GetCatchupMarker()
			require.NoError(t, err)
			require.Nil(t, marker, "this path must be covered without a catch-up marker")
			if !tc.noReorg {
				for _, item := range txIn.TxArray {
					require.NotNil(t, item.OnObservedTxRejected)
					item.OnObservedTxRejected(errors.New("observer storage unavailable"))
				}
				claims, receiptErr := store.ListObservationReceipts()
				require.NoError(t, receiptErr)
				require.Len(t, claims, 1, "rejected handoff must retain the receipt")
				if tc.feeChange {
					feeRate.Store(5000)
				}
				txIn, err = scanner.FetchTxs(1003, 1003)
				require.NoError(t, err)
				assertAmounts(txIn)
				if tc.feeChange {
					require.Len(t, txIn.TxArray[0].Gas, 1)
					require.Equal(t, uint64(5000), txIn.TxArray[0].Gas[0].Amount.Uint64(),
						"the fresh scan's fee estimate takes precedence over the receipt")
				}
				for _, item := range txIn.TxArray {
					require.NotNil(t, item.OnObservedTxStored)
					item.OnObservedTxStored()
					if tc.feeChange {
						item.OnObservedTxStored()
					}
				}
				claims, receiptErr = store.ListObservationReceipts()
				require.NoError(t, receiptErr)
				require.Empty(t, claims, "stored handoff must acknowledge the receipt")
			}
			signer.mu.Lock()
			defer signer.mu.Unlock()
			if tc.noReorg {
				require.Empty(t, signer.rewinds)
			} else {
				require.Equal(t, []uint64{1003}, signer.rewinds, "retry must use the committed journal")
			}
		})
	}
}

func TestCanonicalValidationDetectsMissedOrphanAndCoalescesBlockReads(t *testing.T) {
	hashA, hashB := testXMRHash("reorg-block-A"), testXMRHash("reorg-block-B")
	tipA, tipB := testXMRHash("reorg-tip-A"), testXMRHash("reorg-tip-B")
	blockHash, tipHash := hashA, tipA
	blockReads := 0
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "daemon unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/v1/monero/chain/height":
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 110})
		case "/v1/monero/chain/block/110":
			_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 110, Hash: tipHash, PreviousHash: testXMRHash("reorg-parent")})
		case "/v1/monero/chain/block/100":
			blockReads++
			_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 100, Hash: blockHash, PreviousHash: testXMRHash("reorg-old-parent")})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	verifier, supported := any(c).(stypes.ObservationValidator)
	require.True(t, supported, "XMR must provide the canonical gate, not only height arithmetic")
	occurrence := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(testXMRHash("reorg-deposit")), Height: 100, BlockHash: hashA, ConfirmationRequired: 10}
	proof, err := verifier.ValidateObservation(context.Background(), occurrence)
	require.NoError(t, err)
	require.Equal(t, occurrence, proof.Occurrence)
	require.Equal(t, tipA, proof.TipHash)
	_, err = verifier.ValidateObservation(context.Background(), occurrence)
	require.NoError(t, err)
	require.Equal(t, 1, blockReads, "observations sharing a block must share its hash lookup")
	c.cfg.BlockScanner.BlockHeightDiscoverBackoff = time.Nanosecond
	_, err = verifier.ValidateObservation(context.Background(), occurrence)
	require.NoError(t, err)
	require.Equal(t, 2, blockReads, "expired canonical cache must fetch the block again")
	// No scanner orphan notification is delivered. A same-height replacement
	// changes the current tip and must invalidate the previous cache approval.
	blockHash, tipHash = hashB, tipB
	_, err = verifier.ValidateObservation(context.Background(), occurrence)
	require.ErrorIs(t, err, stypes.ErrObservedTxOrphaned)
	require.Greater(t, verifier.ObservationGeneration(), proof.Generation)
	fail = true
	occurrence.BlockHash = hashB
	_, err = verifier.ValidateObservation(context.Background(), occurrence)
	require.Error(t, err)
	require.NotErrorIs(t, err, stypes.ErrObservedTxOrphaned, "transport errors do not prove a conflict")
}

func TestHashlessLegacyOccurrenceNeedsCanonicalRescan(t *testing.T) {
	c := &Client{chain: common.XMRChain, scanner: NewScanner(log.Logger, nil, nil, common.XMRChain, common.EmptyPubKey, 100)}
	verifier, supported := any(c).(stypes.ObservationValidator)
	require.True(t, supported)
	_, err := verifier.ValidateObservation(context.Background(), stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "legacy", Height: 100, ConfirmationRequired: 10})
	require.ErrorIs(t, err, stypes.ErrObservedTxOrphaned)
}

func TestCanonicalValidationHonorsCallerDeadline(t *testing.T) {
	hash := testXMRHash("reorg-deadline")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/monero/chain/height" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 110})
			return
		}
		height, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: height, Hash: hash})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = c.ValidateObservation(ctx, stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "deadline", Height: 100, BlockHash: hash, ConfirmationRequired: 10})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 250*time.Millisecond, "canonical RPCs must not hold gossip until the HTTP client's larger timeout")
}

func TestDurableRescanRewindsBeforeFetchingNewBlocks(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	require.NoError(t, store.RequestObservationRescan(100, "original-A"))
	scanner := NewScanner(log.Logger, nil, nil, common.XMRChain, common.EmptyPubKey, 100)
	scanner.SetReorgStore(store)
	_, err = scanner.FetchTxs(120, 120)
	var rewind *btypes.RewindRequiredError
	require.ErrorAs(t, err, &rewind)
	require.Equal(t, int64(100), rewind.NextHeight)
	// The scanner may crash before BlockScanner persists its lower cursor.
	// The request remains readable and is redriven after reconstruction.
	request, err := NewReorgStore(db).ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, request)
	require.Equal(t, int64(100), request.Height)
}

func TestLateRescanCompletionCannotClearNewRequest(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	require.NoError(t, store.RequestObservationRescan(100, "A"))
	first, err := store.ObservationRescan()
	require.NoError(t, err)
	require.NoError(t, store.RequestObservationRescan(100, "B"))
	require.NoError(t, store.CompleteObservationRescan(*first))
	current, err := store.ObservationRescan()
	require.NoError(t, err)
	require.Equal(t, "B", current.OriginalHash)
	require.NoError(t, store.CompleteObservationRescan(*current))
	current, err = store.ObservationRescan()
	require.NoError(t, err)
	require.Nil(t, current)
}

func TestOrphanPushWaitsForDurableAckBeforePoolProbe(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(strconv.FormatBool(reject), func(t *testing.T) {
			probes := make(chan struct{}, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				probes <- struct{}{}
				if strings.HasSuffix(r.URL.Path, "/exists") {
					_ = json.NewEncoder(w).Encode(sidecar.TxExistsResp{Exists: true})
				} else {
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
			require.NoError(t, err)
			db, err := leveldb.Open(storage.NewMemStorage(), nil)
			require.NoError(t, err)
			defer db.Close()
			scanner := NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)
			scanner.SetReorgStore(NewReorgStore(db))
			scanner.SetLocalSignedTxHandler(func(string) (bool, error) { return false, nil })
			queue := make(chan stypes.ErrataBlock, 1)
			scanner.SetErrataQueue(queue)
			scanner.errataDeliveryTimeout = time.Second
			txID, hash := testXMRHash("reorg-orphan-push"), testXMRHash("reorg-original-block")
			result := make(chan error, 1)
			go func() {
				result <- scanner.emitReorgErrata(&reorgBlockMeta{Height: 100, BlockHash: hash, CustomerTransactions: []string{txID}, ProvenanceComplete: true}, nil)
			}()
			var block stypes.ErrataBlock
			select {
			case block = <-queue:
			case <-probes:
				t.Fatal("pool probe ran before durable local invalidation")
			case <-time.After(2 * time.Second):
				t.Fatal("no local invalidation handoff")
			}
			require.True(t, block.LocalOnly)
			require.Equal(t, hash, block.BlockHash)
			require.Len(t, block.Txs, 1)
			require.Empty(t, probes)
			if reject {
				block.OnRejected(errors.New("injected durable write failure"))
			} else {
				block.OnStored()
			}
			err = <-result
			watches, watchErr := scanner.reorgStore.ListRelocationWatches(10)
			require.NoError(t, watchErr)
			if reject {
				require.Error(t, err)
				require.Empty(t, watches)
				require.Empty(t, probes)
			} else {
				require.NoError(t, err)
				require.Len(t, watches, 1)
				require.True(t, watches[0].LocallyInvalidated)
				require.Equal(t, hash, watches[0].OriginalBlockHash)
				require.Empty(t, queue, "one local handoff per old block")
			}
		})
	}
}

func TestReceiptCarriesOriginalHashIntoPendingItem(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	hash := testXMRHash("reorg-receipt-anchor")
	meta := &reorgBlockMeta{Height: 100, BlockHash: hash, PreviousHash: testXMRHash("reorg-receipt-parent")}
	item := &stypes.TxInItem{BlockHeight: 100, Tx: testXMRHash("reorg-receipt-tx"), Memo: "deposit"}
	require.NoError(t, store.Set(meta))
	require.NoError(t, store.PutObservationReceipt(meta, []*stypes.TxInItem{item}))
	scanner := NewScanner(log.Logger, nil, nil, common.XMRChain, common.EmptyPubKey, 100)
	scanner.SetReorgStore(store)
	claims, err := scanner.canonicalObservationReceipts()
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, hash, claims[0].entry.Items[0].BlockHash)
	require.NoError(t, store.AckObservationReceipts(claims, nil), "enriching local items must retain the original CAS token")
}

func TestChainInvalidationRejectsInFlightCanonicalResult(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	hash := testXMRHash("reorg-inflight")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/monero/chain/height" {
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 110})
			return
		}
		h, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		if h == 100 {
			close(entered)
			<-resume
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: h, Hash: hash})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	result := make(chan error, 1)
	go func() {
		_, err := c.ValidateObservation(context.Background(), stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "inflight", Height: 100, BlockHash: hash, ConfirmationRequired: 10})
		result <- err
	}()
	<-entered
	c.InvalidateObservationView()
	close(resume)
	require.Error(t, <-result)
	c.observationCacheMu.Lock()
	require.Empty(t, c.observationCache)
	c.observationCacheMu.Unlock()
}

func TestReadinessCannotUseSpeculativeScannerHeight(t *testing.T) {
	scanner := NewScanner(log.Logger, nil, nil, common.XMRChain, common.EmptyPubKey, 100)
	scanner.setCurrentHeight(110)
	c := &Client{scanner: scanner}
	txIn := stypes.TxIn{Chain: common.XMRChain, ConfirmationRequired: 10, TxArray: []*stypes.TxInItem{{BlockHeight: 100, Tx: "pending"}}}
	require.False(t, c.ConfirmationCountReady(txIn), "without a committed cursor, fetched height is not delivery readiness")
	c.blockScanner = committedTestScanner(t, 109)
	require.False(t, c.ConfirmationCountReady(txIn))
	c.blockScanner = committedTestScanner(t, 110)
	require.True(t, c.ConfirmationCountReady(txIn), "the actual committed cursor releases a mature occurrence")
}

func TestEmptyReplacementDrainsOldReceiptOnlyAfterLocalAck(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	old := &reorgBlockMeta{Height: 100, BlockHash: testXMRHash("reorg-old-receipt"), PreviousHash: testXMRHash("reorg-parent")}
	txID := testXMRHash("reorg-old-receipt-tx")
	require.NoError(t, store.Set(old))
	require.NoError(t, store.PutObservationReceipt(old, []*stypes.TxInItem{{BlockHeight: 100, BlockHash: old.BlockHash, Tx: txID}}))
	replacement := &reorgBlockMeta{Height: 100, BlockHash: testXMRHash("reorg-empty-replacement"), PreviousHash: old.PreviousHash}
	require.NoError(t, store.SetBatch([]*reorgBlockMeta{replacement}))
	scanner := NewScanner(log.Logger, nil, nil, common.XMRChain, common.EmptyPubKey, 100)
	scanner.SetReorgStore(store)
	queue := make(chan stypes.ErrataBlock, 1)
	scanner.SetErrataQueue(queue)
	done, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		select {
		case block := <-queue:
			if !block.LocalOnly || block.BlockHash != old.BlockHash {
				t.Error("wrong orphan receipt handoff")
			}
			block.OnStored()
		case <-stop:
		}
	}()
	claims, err := scanner.canonicalObservationReceipts()
	close(stop)
	<-done
	require.NoError(t, err)
	require.Empty(t, claims)
	remaining, err := store.ListObservationReceipts()
	require.NoError(t, err)
	require.Empty(t, remaining, "an empty canonical replacement must not strand an orphan receipt")
}

func TestPreparationDetectsImmatureOrphanWithoutApprovingFinality(t *testing.T) {
	original, replacement := testXMRHash("immature-A"), testXMRHash("immature-B")
	blockHash := replacement
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/monero/chain/height" {
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 101})
			return
		}
		height, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		hash := testXMRHash("immature-tip")
		if height == 100 {
			hash = blockHash
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: height, Hash: hash})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	client := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	occurrence := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "immature", Height: 100, BlockHash: original, ConfirmationRequired: 17}
	preparer, ok := any(client).(interface {
		PrepareObservationReadiness(context.Context, []stypes.ObservationOccurrence) ([]stypes.ObservationOccurrence, error)
	})
	require.True(t, ok, "maturity must not hide a known orphan from the deck preparation pass")
	orphaned, err := preparer.PrepareObservationReadiness(context.Background(), []stypes.ObservationOccurrence{occurrence})
	require.ErrorIs(t, err, stypes.ErrObservedTxOrphaned)
	require.Equal(t, []stypes.ObservationOccurrence{occurrence}, orphaned)
	occurrence.BlockHash = replacement
	orphaned, err = preparer.PrepareObservationReadiness(context.Background(), []stypes.ObservationOccurrence{occurrence})
	require.NoError(t, err)
	require.Empty(t, orphaned)
	_, err = client.ValidateObservation(context.Background(), occurrence)
	require.Error(t, err, "detection evidence must not bypass the new occurrence's maturity requirement")
}

func committedTestScanner(t *testing.T, height int64) *blockscanner.BlockScanner {
	t.Helper()
	store, err := blockscanner.NewBlockScannerStorageWithScanPosSync(t.TempDir(), config.LevelDBOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetScanPos(height))
	scanner, err := blockscanner.NewBlockScanner(config.BifrostBlockScannerConfiguration{ChainID: common.XMRChain, StartBlockHeight: height}, store, failClosedTestMetrics(t), &confirmationBridge{}, nil)
	require.NoError(t, err)
	return scanner
}

func TestDetailedPreparationIsolatesFailureAndSharesTipReads(t *testing.T) {
	hash := testXMRHash("batch-good")
	heightCalls, blockCalls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/monero/chain/height" {
			heightCalls++
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 140})
			return
		}
		h, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		if h == 100 {
			http.Error(w, "one block unavailable", 500)
			return
		}
		if h != 140 {
			blockCalls++
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: h, Hash: hash})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	client := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	pending := []stypes.ObservationOccurrence{{Chain: common.XMRChain, TxID: "bad", Height: 100, BlockHash: hash, ConfirmationRequired: 10}, {Chain: common.XMRChain, TxID: "good-a", Height: 120, BlockHash: hash, ConfirmationRequired: 10}, {Chain: common.XMRChain, TxID: "good-b", Height: 121, BlockHash: hash, ConfirmationRequired: 10}}
	preparer, ok := any(client).(interface {
		PrepareObservationReadinessDetailed(context.Context, []stypes.ObservationOccurrence) (stypes.ObservationReadiness, error)
	})
	require.True(t, ok)
	result, err := preparer.PrepareObservationReadinessDetailed(context.Background(), pending)
	require.NoError(t, err, "a block-local failure is not a failure of the shared tip view")
	require.Empty(t, result.Orphaned)
	require.Equal(t, pending[:1], result.Uncertain)
	require.Equal(t, 2, heightCalls, "one before/after tip pair covers the whole batch")
	require.Equal(t, 2, blockCalls, "each successful distinct pending block is read once")
}

func TestDeepRescanDefersRecoveryWithoutStoppingForwardFetch(t *testing.T) {
	for _, cursorFailure := range []bool{false, true} {
		t.Run(strconv.FormatBool(cursorFailure), func(t *testing.T) {
			storePath := t.TempDir()
			db, err := leveldb.OpenFile(storePath, nil)
			require.NoError(t, err)
			store := NewReorgStore(db)
			require.NoError(t, store.RequestObservationRescan(100, "original-A"))
			forwardCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/monero/scanner/state":
					if cursorFailure {
						http.Error(w, "cursor unavailable", http.StatusServiceUnavailable)
					} else {
						next := uint64(500)
						_ = json.NewEncoder(w).Encode(sidecar.ScannerState{NextHeight: &next})
					}
				case "/v1/monero/chain/block/500":
					forwardCalls++
					http.Error(w, "forward retry", http.StatusServiceUnavailable)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
			require.NoError(t, err)
			scanner := NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 288)
			scanner.SetReorgStore(store)
			_, err = scanner.FetchTxs(500, 500)
			require.Error(t, err)
			var rewind *btypes.RewindRequiredError
			var stop *btypes.ScannerRecoveryRequiredError
			require.False(t, errors.As(err, &rewind))
			require.False(t, errors.As(err, &stop))
			active, readErr := store.ObservationRescan()
			require.NoError(t, readErr)
			if cursorFailure {
				require.NotNil(t, active)
				require.Zero(t, forwardCalls)
			} else {
				require.Nil(t, active)
				require.Equal(t, 1, forwardCalls)
			}
			require.NoError(t, db.Close())
			db, err = leveldb.OpenFile(storePath, nil)
			require.NoError(t, err)
			defer db.Close()
			store = NewReorgStore(db)
			deferred, err := store.DeferredObservationRescan()
			require.NoError(t, err)
			if cursorFailure {
				require.Nil(t, deferred)
			} else {
				require.NotNil(t, deferred)
				require.Equal(t, int64(100), deferred.Request.Height)
				require.Equal(t, "original-A", deferred.Request.OriginalHash)
				require.NotEmpty(t, deferred.Reason)
				require.NoError(t, store.RequestObservationRescan(450, "new-B"))
				active, err = store.ObservationRescan()
				require.NoError(t, err)
				require.Equal(t, int64(450), active.Height)
			}
		})
	}
}

func TestRescanGenerationSurvivesCompletionAndDeferral(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	require.NoError(t, store.RequestObservationRescan(100, "A"))
	old, err := store.ObservationRescan()
	require.NoError(t, err)
	require.NoError(t, store.CompleteObservationRescan(*old))
	require.NoError(t, store.RequestObservationRescan(100, "A"))
	require.NoError(t, store.CompleteObservationRescan(*old))
	fresh, err := store.ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Greater(t, fresh.Generation, old.Generation)
	require.NoError(t, store.DeferObservationRescan(*old, "old completion"))
	fresh, err = store.ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NoError(t, store.DeferObservationRescan(*fresh, "outside window"))
	require.NoError(t, store.RequestObservationRescan(100, "A"))
	require.NoError(t, store.CompleteObservationRescan(*fresh))
	current, err := store.ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, current)
	require.Greater(t, current.Generation, fresh.Generation)
}

func TestDetailedPreparationRejectsChangedView(t *testing.T) {
	for _, change := range []string{"tip-replacement", "generation"} {
		t.Run(change, func(t *testing.T) {
			var c *Client
			tipReads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/monero/chain/height":
					_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 140})
				case "/v1/monero/chain/block/140":
					tipReads++
					hash := testXMRHash("tip-A")
					if change == "tip-replacement" && tipReads > 1 {
						hash = testXMRHash("tip-B")
					}
					_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 140, Hash: hash})
				case "/v1/monero/chain/block/100":
					if change == "generation" {
						c.InvalidateObservationView()
					}
					_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 100, Hash: testXMRHash("original")})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
			require.NoError(t, err)
			c = &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 288)}
			before := c.ObservationGeneration()
			result, err := c.PrepareObservationReadinessDetailed(context.Background(), []stypes.ObservationOccurrence{{Chain: common.XMRChain, TxID: "changed-view", Height: 100, BlockHash: testXMRHash("original"), ConfirmationRequired: 10}})
			require.Error(t, err)
			require.Empty(t, result)
			require.Empty(t, c.observationCache)
			require.Greater(t, c.ObservationGeneration(), before)
		})
	}
}

// Regressions for canonical evidence, rescan recovery and client shutdown.
func TestPinsCanonicalEvidenceBackend(t *testing.T) {
	orphan := testXMRHash("review-orphan-A")
	tipB := testXMRHash("review-tip-B")
	var fallbackReads atomic.Int32
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/monero/chain/block/100" {
			http.NotFound(w, r)
			return
		}
		fallbackReads.Add(1)
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: 100, Hash: orphan, PreviousHash: testXMRHash("review-parent-A")})
	}))
	defer signer.Close()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Height int64 `json:"height"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		switch req.Method {
		case "get_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"height": 111, "top_block_hash": tipB}})
		case "get_block":
			if req.Params.Height == 100 {
				http.Error(w, "selective direct lookup failure", 503)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"block_header": map[string]any{"height": 110, "hash": tipB, "prev_hash": testXMRHash("review-parent-B")}}})
		default:
			http.Error(w, "unexpected method", 400)
		}
	}))
	defer daemon.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{RPCHost: daemon.URL}, signer.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	occurrence := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(testXMRHash("review-deposit")), Height: 100, BlockHash: orphan, ConfirmationRequired: 10}
	proof, err := c.ValidateObservation(context.Background(), occurrence)
	require.Error(t, err, "a failed direct block read must not use another backend inside the proof")
	require.Empty(t, proof.TipHash)
	require.Equal(t, int32(0), fallbackReads.Load())
}

func TestDeferredMinimumPreservesLaterRescan(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	require.NoError(t, store.RequestObservationRescan(450, testXMRHash("review-450")))
	require.NoError(t, store.RequestObservationRescan(100, testXMRHash("review-100")))
	request, err := store.ObservationRescan()
	require.NoError(t, err)
	require.Equal(t, int64(100), request.Height)
	require.NoError(t, store.DeferObservationRescan(*request, "outside 288-block rewind window"))
	active, err := store.ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, active, "the eligible height 450 must remain scheduled")
	require.Equal(t, int64(450), active.Height)
	deferred, err := store.DeferredObservationRescan()
	require.NoError(t, err)
	require.Equal(t, int64(100), deferred.Request.Height)
}

func TestReadinessKeepsProgressWithinDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(20 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/v1/monero/chain/height" {
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 200})
			return
		}
		h, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: h, Hash: testXMRHash(strconv.FormatInt(h, 10))})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	// More lookups than fit in the budget, with enough slack that a slow race
	// runner still has time for some lookups after its first tip read.
	pending := make([]stypes.ObservationOccurrence, 40)
	for i := range pending {
		h := int64(100 + i)
		pending[i] = stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(testXMRHash(strconv.Itoa(i))), Height: h, BlockHash: testXMRHash(strconv.FormatInt(h, 10)), ConfirmationRequired: 10}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	result, err := c.PrepareObservationReadinessDetailed(ctx, pending)
	require.NoError(t, err, "reserve time for the final tip check instead of discarding the whole batch")
	require.Empty(t, result.Orphaned)
	require.NotEmpty(t, result.Uncertain)
	require.Less(t, len(result.Uncertain), len(pending), "at least one checked occurrence must progress")
}

func TestFloorIneligibleRescanAllowsForwardFetch(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	defer db.Close()
	store := NewReorgStore(db)
	require.NoError(t, store.RequestObservationRescan(100, "A"))
	forward := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/monero/scanner/state":
			next := uint64(120)
			_ = json.NewEncoder(w).Encode(sidecar.ScannerState{NextHeight: &next})
		case "/v1/monero/chain/block/120":
			forward++
			http.Error(w, "forward retry", 503)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	scanner := NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 288)
	scanner.SetReorgStore(store)
	floored, ok := any(scanner).(interface{ SetObservationRescanFloor(int64) })
	require.True(t, ok, "scanner must share the configured previous-height floor")
	floored.SetObservationRescanFloor(100)
	_, err = scanner.FetchTxs(120, 120)
	require.Error(t, err)
	var rewind *btypes.RewindRequiredError
	require.False(t, errors.As(err, &rewind))
	require.Equal(t, 1, forward)
	deferred, err := store.DeferredObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, deferred)
}

func TestAtomicTipCountsAndHashValidation(t *testing.T) {
	for _, bad := range []string{"valid", "empty", "short", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"} {
		label := bad
		if label == "" {
			label = "valid"
		}
		t.Run(label, func(t *testing.T) {
			var calls atomic.Int32
			headerHash := testXMRHash("rpc-count-block")
			tipHash := testXMRHash("rpc-count-tip")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var req struct {
					Method string `json:"method"`
					Params struct {
						Height int64 `json:"height"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Method == "get_info" {
					hash := tipHash
					if n%2 == 0 {
						hash = strings.ToUpper(hash)
					}
					if bad != "valid" {
						hash = bad
						if bad == "empty" {
							hash = ""
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"height": 111, "top_block_hash": hash}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"block_header": map[string]any{"height": req.Params.Height, "hash": func() string {
					if req.Params.Height == 110 {
						return tipHash
					}
					return headerHash
				}()}}})
			}))
			defer server.Close()
			sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{RPCHost: server.URL}, server.URL)
			require.NoError(t, err)
			c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
			occurrence := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "counted", Height: 100, BlockHash: headerHash, ConfirmationRequired: 10}
			proof, err := c.ValidateObservation(context.Background(), occurrence)
			if bad != "valid" {
				require.Error(t, err)
				require.NotErrorIs(t, err, stypes.ErrObservedTxOrphaned)
				require.Equal(t, int32(1), calls.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, tipHash, proof.TipHash)
			require.Equal(t, int32(3), calls.Load())
			_, err = c.ValidateObservation(context.Background(), occurrence)
			require.NoError(t, err)
			require.Equal(t, int32(5), calls.Load(), "cached block uses only two fresh atomic tip reads")
		})
	}
}

func TestDifferentBlocksProgressThroughSharedToken(t *testing.T) {
	blocked, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Height int64 `json:"height"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "get_info" {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"height": 121, "top_block_hash": testXMRHash("contention-tip")}})
			return
		}
		if req.Params.Height == 100 {
			close(blocked)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"block_header": map[string]any{"height": req.Params.Height, "hash": testXMRHash(strconv.FormatInt(req.Params.Height, 10))}}})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{RPCHost: server.URL}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	completed := make(chan error, 2)
	validate := func(h int64) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := c.ValidateObservation(ctx, stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(strconv.FormatInt(h, 10)), Height: h, BlockHash: testXMRHash(strconv.FormatInt(h, 10)), ConfirmationRequired: 10})
		completed <- err
	}
	go validate(100)
	<-blocked
	go validate(101)
	close(release)
	for range 2 {
		select {
		case err := <-completed:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("distinct block validation starved behind shared token")
		}
	}
}

// A readiness sweep must yield between blocks so peer-triggered final delivery
// can prove its own occurrence within the same configured readiness budget.
func TestReadinessSweepYieldsToDelivery(t *testing.T) {
	const tip = int64(1000)
	firstBlock := make(chan struct{})
	var firstSeen atomic.Bool
	hashFor := func(h int64) string { return testXMRHash("sweep-yield-" + strconv.FormatInt(h, 10)) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/monero/chain/block/900" && firstSeen.CompareAndSwap(false, true) {
			close(firstBlock)
		}
		// Make block lookups slow; keep tip reads fast so this regression
		// isolates token contention rather than the ending-tip reserve.
		if strings.HasPrefix(r.URL.Path, "/v1/monero/chain/block/") && r.URL.Path != "/v1/monero/chain/block/1000" {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == "/v1/monero/chain/height" {
			_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: tip})
			return
		}
		h, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: h, Hash: hashFor(h)})
	}))
	defer server.Close()
	sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	c := &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}
	pending := make([]stypes.ObservationOccurrence, 40)
	for i := range pending {
		h := int64(900 + i)
		pending[i] = stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(hashFor(h)), Height: h, BlockHash: hashFor(h), ConfirmationRequired: 10}
	}
	type sweepResult struct {
		readiness stypes.ObservationReadiness
		err       error
	}
	sweepDone := make(chan sweepResult, 1)
	go func() {
		result, err := c.PrepareObservationReadinessDetailed(context.Background(), pending)
		sweepDone <- sweepResult{readiness: result, err: err}
	}()
	select {
	case <-firstBlock:
	case <-time.After(3 * time.Second):
		t.Fatal("readiness sweep did not reach its first block")
	}
	delivery := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: "delivery", Height: 950, BlockHash: hashFor(950), ConfirmationRequired: 10}
	proof, deliveryErr := c.ValidateObservation(context.Background(), delivery)
	var sweep sweepResult
	select {
	case sweep = <-sweepDone:
	case <-time.After(10 * time.Second):
		t.Fatal("readiness sweep did not release validation resources")
	}
	require.NoError(t, deliveryErr, "a backlog sweep must not consume another delivery's entire readiness budget")
	require.Equal(t, delivery, proof.Occurrence)
	if sweep.err != nil {
		// A delayed ending-tip read must hold the sweep without publishing
		// its unchecked view. It must not prevent the independent delivery.
		require.ErrorIs(t, sweep.err, context.DeadlineExceeded)
		c.observationCacheMu.Lock()
		var publishedSweepBlock bool
		for key := range c.observationCache {
			if key.height >= 900 && key.height < 940 {
				publishedSweepBlock = true
			}
		}
		c.observationCacheMu.Unlock()
		require.False(t, publishedSweepBlock, "a timed-out sweep must not publish block approvals")
		return
	}
	require.Empty(t, sweep.readiness.Orphaned)
	require.NotEmpty(t, sweep.readiness.Uncertain)
	require.Less(t, len(sweep.readiness.Uncertain), len(pending), "the sweep must also make progress")
}

func TestProductionClientReopenRetainsScannerRescan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/monero/info":
			_ = json.NewEncoder(w).Encode(failClosedSignerInfo())
		case "/v1/monero/sessions/clear":
			_ = json.NewEncoder(w).Encode(map[string]any{"cleared_sessions": 0, "status": "ok"})
		case "/v1/monero/scanner/state":
			writeTestScannerState(t, w, 121)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := failClosedChainConfig(server.URL, failClosedSignerNetwork)
	cfg.BlockScanner.DBPath = t.TempDir()
	cfg.BlockScanner.StartBlockHeight = 200
	cfg.BlockScanner.MaxReorgRescanBlocks = 100
	open := func() *Client {
		t.Helper()
		client, err := NewClient(nil, cfg, &tssp.TssServer{}, &failClosedBridge{}, failClosedTestMetrics(t))
		require.NoError(t, err)
		real, ok := client.(*Client)
		require.True(t, ok)
		t.Cleanup(real.Stop)
		return real
	}
	first := open()
	occurrence := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(testXMRHash("production-reopen")), Height: 100, BlockHash: testXMRHash("production-original"), ConfirmationRequired: 10}
	require.NoError(t, first.ReobserveOccurrence(occurrence))
	before, err := first.scanner.reorgStore.ObservationRescan()
	require.NoError(t, err)
	require.NotNil(t, before)
	first.Stop()
	require.Error(t, first.ReobserveOccurrence(stypes.ObservationOccurrence{Chain: common.XMRChain, Height: 150, BlockHash: testXMRHash("must-not-write-after-stop")}))

	reopened := open()
	after, err := reopened.scanner.reorgStore.ObservationRescan()
	require.NoError(t, err)
	require.Equal(t, before, after, "NewClient must reopen its own persisted scanner job")
	_, err = reopened.scanner.FetchTxs(120, 120)
	var rewind *btypes.RewindRequiredError
	require.ErrorAs(t, err, &rewind)
	require.Equal(t, int64(100), rewind.NextHeight)
	pending, err := reopened.scanner.reorgStore.ObservationRescan()
	require.NoError(t, err)
	require.Equal(t, before, pending, "requesting a rewind must not complete it before replay")
}

func TestCanonicalEvidenceIsIsolatedAcrossNodeViews(t *testing.T) {
	hashA, hashB := testXMRHash("node-view-A"), testXMRHash("node-view-B")
	makeNode := func(hash string, unavailable bool) (*Client, *atomic.Int64) {
		t.Helper()
		reads := &atomic.Int64{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if unavailable {
				http.Error(w, "node daemon unavailable", http.StatusServiceUnavailable)
				return
			}
			if r.URL.Path == "/v1/monero/chain/height" {
				_ = json.NewEncoder(w).Encode(sidecar.ChainHeightResp{Height: 110})
				return
			}
			h, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/monero/chain/block/"), 10, 64)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			blockHash := testXMRHash("tip-" + hash)
			if h == 100 {
				reads.Add(1)
				blockHash = hash
			}
			_ = json.NewEncoder(w).Encode(sidecar.ChainBlockResp{Height: h, Hash: blockHash})
		}))
		t.Cleanup(server.Close)
		sc, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
		require.NoError(t, err)
		return &Client{chain: common.XMRChain, sidecar: sc, scanner: NewScanner(log.Logger, sc, nil, common.XMRChain, common.EmptyPubKey, 100)}, reads
	}
	oldNode, oldReads := makeNode(hashA, false)
	canonicalNode, _ := makeNode(hashB, false)
	offlineNode, _ := makeNode(hashB, true)
	old := stypes.ObservationOccurrence{Chain: common.XMRChain, TxID: common.TxID(testXMRHash("different-node-views")), Height: 100, BlockHash: hashA, ConfirmationRequired: 10}
	oldProof, err := oldNode.ValidateObservation(context.Background(), old)
	require.NoError(t, err, "an old local daemon view can still approve the old block; this is the local evidence boundary")
	_, err = canonicalNode.ValidateObservation(context.Background(), old)
	require.ErrorIs(t, err, stypes.ErrObservedTxOrphaned)
	_, err = offlineNode.ValidateObservation(context.Background(), old)
	require.Error(t, err)
	require.NotErrorIs(t, err, stypes.ErrObservedTxOrphaned, "an outage is not conflicting-chain evidence")
	fresh := old
	fresh.BlockHash = hashB
	freshProof, err := canonicalNode.ValidateObservation(context.Background(), fresh)
	require.NoError(t, err)
	require.NotEqual(t, oldProof.EvidenceID, freshProof.EvidenceID)
	require.Equal(t, uint64(0), oldNode.ObservationGeneration(), "another node's mismatch must not mutate this node's local generation")
	_, err = oldNode.ValidateObservation(context.Background(), old)
	require.NoError(t, err)
	require.Equal(t, int64(1), oldReads.Load(), "each node owns its own cache and evidence")
}
