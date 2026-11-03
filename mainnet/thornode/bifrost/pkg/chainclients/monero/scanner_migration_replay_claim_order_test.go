package monero

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/monero/sidecar"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

type replayClaimOrderMigration struct {
	txID     string
	height   int64
	origin   string
	observed common.ObservedTx
	proof    sidecar.Transfer
}

// newReplayClaimOrderFixture builds two migrations of one retiring vault, as
// on stagenet: an older round already committed on THORChain, which the
// committed catch-up keeps re-importing, and a new round that only the
// combiners voted for.
func newReplayClaimOrderFixture(t *testing.T) (*Scanner, *authenticatedInternalInboundReplayStore, common.PubKey, common.PubKey, replayClaimOrderMigration, replayClaimOrderMigration) {
	t.Helper()
	source, destination, _, voter, _ := testXMRCatchupMigration(t, "claim-order")
	build := func(label string, height int64, origin string) replayClaimOrderMigration {
		txID := testXMRHash(label + "-spend")
		ref := testXMROutputRef(label+"-input", 0, txID)
		tx := voter.Tx.Tx
		tx.ID = common.TxID(txID)
		tx.Memo = "MIGRATE:" + strings.TrimPrefix(label, "round-")
		observed := common.NewObservedTx(tx, height, source, height)
		observed.XmrTxKey = voter.Tx.XmrTxKey
		observed.SpentOutputRefs = []common.OutputRef{*ref}
		return replayClaimOrderMigration{
			txID: txID, height: height, origin: origin, observed: observed,
			proof: sidecar.Transfer{
				TxID: txID, TxKey: voter.Tx.XmrTxKey, VaultPubKey: source.String(),
				FromAddress: tx.FromAddress.String(), Address: tx.ToAddress.String(),
				Amount: 2 * moneroAtomicToThorchain, Fee: moneroAtomicToThorchain,
				Height: uint64(height), Note: tx.Memo, Origin: origin,
				ObservationEligible: origin != sidecar.OutgoingOriginChainCommitted,
				SpentOutputRefs: []sidecar.SpentRef{{
					TxHash: ref.TxHash, OutputIndex: ref.OutputIndex, KeyImage: ref.KeyImage, SpendTxHash: txID,
				}},
			},
		}
	}
	committed := build("round-1689659", 100, sidecar.OutgoingOriginChainCommitted)
	pending := build("round-1731094", 150, sidecar.OutgoingOriginVaultCertified)
	byTx := map[string]replayClaimOrderMigration{committed.txID: committed, pending.txID: pending}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/monero/vaults/register" {
			_ = json.NewEncoder(w).Encode(testRegisterVaultResponse(201))
			return
		}
		if r.URL.Path == "/v1/monero/outputs/mark-observed" {
			var req sidecar.MarkObservedReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			m, ok := byTx[req.TxHash]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(m.proof)
			return
		}
		for txID, m := range byTx {
			if r.URL.Path == "/v1/monero/chain/tx/"+txID+"/location" {
				_ = json.NewEncoder(w).Encode(sidecar.CanonicalTxLocationResp{
					TxHash: txID, Height: m.height,
					BlockHash: testXMRHash(txID + "-block"), PreviousHash: testXMRHash(txID + "-parent"),
				})
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	signer, err := sidecar.NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	require.NoError(t, err)
	scanner, store, _ := newXMRCatchupReplayScanner(t, signer, source, destination)
	scanner.setCurrentHeight(200)
	return scanner, store, source, destination, committed, pending
}

func replayClaimOrderAck(items []*stypes.TxInItem) {
	for _, item := range items {
		item.OnObservedTxStored()
	}
}

// A 5-member source vault where 3 members combined: the combiners vote from
// their own scan, so observation quorum (4 of 5) needs a non-combiner. That
// node gets the spend only through the source-vault certificate import, which
// enrolls a durable replay. The replay must be claimed on the next scan even
// while the committed catch-up keeps re-enrolling an older round.
func TestNonCombinerMigrationReplayIsClaimedAheadOfCommittedCatchup(t *testing.T) {
	scanner, store, source, destination, committed, pending := newReplayClaimOrderFixture(t)

	// Committed catch-up enrolled the older round first.
	queued, err := scanner.EnqueueAuthenticatedInternalInboundReplay(committed.observed, false)
	require.NoError(t, err)
	require.True(t, queued)
	// The certificate import for the new round arrives.
	queued, err = scanner.EnqueueAuthenticatedInternalInboundReplay(pending.observed, true)
	require.NoError(t, err)
	require.True(t, queued)

	items, claims, err := scanner.replayAuthenticatedInternalInbounds(201, 201)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, normalizeTxID(pending.txID), claims[0].Record.TxID,
		"the older committed round must not take the one claim per scan")
	require.Len(t, items, 2, "the non-combiner must replay its own source and destination observations")
	require.True(t, items[0].ObservedVaultPubKey.Equals(destination))
	require.True(t, items[1].ObservedVaultPubKey.Equals(source))
	require.Equal(t, pending.observed.Tx.Memo, items[1].Memo)
	require.NotEmpty(t, items[1].SpentOutputRefs)
	replayClaimOrderAck(items)

	items, claims, err = scanner.replayAuthenticatedInternalInbounds(202, 202)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, normalizeTxID(committed.txID), claims[0].Record.TxID)
	require.Len(t, items, 1, "a committed pairing proof never creates a source vote")
	replayClaimOrderAck(items)
	count, err := store.Count()
	require.NoError(t, err)
	require.Zero(t, count)
}

// Before the fix the outbox claimed strictly by lowest height, and the
// committed catch-up re-enrolled every committed round each tick after its
// replay was acknowledged. The oldest round then held the claim forever.
func TestCommittedCatchupChurnCannotStarveNewerMigrationReplay(t *testing.T) {
	scanner, store, _, _, committed, pending := newReplayClaimOrderFixture(t)

	queued, err := scanner.EnqueueAuthenticatedInternalInboundReplay(committed.observed, false)
	require.NoError(t, err)
	require.True(t, queued)
	items, claims, err := scanner.replayAuthenticatedInternalInbounds(201, 201)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, normalizeTxID(committed.txID), claims[0].Record.TxID)
	replayClaimOrderAck(items)

	// Even enrolled as committed-only, the newer round must be reached:
	// re-enrolling the delivered older round is a no-op for a while.
	queued, err = scanner.EnqueueAuthenticatedInternalInboundReplay(pending.observed, false)
	require.NoError(t, err)
	require.True(t, queued)
	for tick := 0; tick < 3; tick++ {
		queued, err = scanner.EnqueueAuthenticatedInternalInboundReplay(committed.observed, false)
		require.NoError(t, err)
		require.False(t, queued, "a delivered committed replay must not be re-enrolled by catch-up")
	}
	items, claims, err = scanner.replayAuthenticatedInternalInbounds(202, 202)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.Equal(t, normalizeTxID(pending.txID), claims[0].Record.TxID)
	replayClaimOrderAck(items)
	count, err := store.Count()
	require.NoError(t, err)
	require.Zero(t, count)

	// A pre-consensus import is never suppressed by an earlier delivery.
	queued, err = scanner.EnqueueAuthenticatedInternalInboundReplay(committed.observed, true)
	require.NoError(t, err)
	require.True(t, queued)
}
