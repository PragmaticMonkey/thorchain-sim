package thorchain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/blang/semver"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

// migrateObservationLinkID indexes outbound votes for a migration. A MIGRATE memo
// carries no inbound hash, so its votes get no observed link of their own; this
// key (chain and memo height) lets the stale-migrate check find them.
func migrateObservationLinkID(chain common.Chain, height int64) common.TxID {
	sum := sha256.Sum256([]byte(fmt.Sprintf("MIGRATE-OBSERVATION/%s/%d", chain, height)))
	return common.TxID(strings.ToUpper(hex.EncodeToString(sum[:])))
}

// migrateObservationMatchesTxOut reports whether an observed migration spends
// toi: same source vault and destination, and the scheduled coin (or, for the gas
// asset, the scheduled coin plus gas within its MaxGas). It mirrors the match
// MigrateHandler applies when the observation reaches consensus. The observation
// may be one node's, so its amounts are never added together.
func migrateObservationMatchesTxOut(tx common.Tx, toi TxOutItem) bool {
	if !tx.Chain.Equals(toi.Chain) || !toi.InHash.Equals(common.BlankTxID) || !tx.ToAddress.Equals(toi.ToAddress) {
		return false
	}
	sourcePubKey, err := txOutSourcePubKey(toi)
	if err != nil {
		return false
	}
	fromAddress, err := sourcePubKey.GetAddress(toi.Chain)
	if err != nil || !fromAddress.Equals(tx.FromAddress) {
		return false
	}
	if tx.Coins.Contains(toi.Coin) {
		return true
	}
	asset := toi.Chain.GetGasAsset()
	if !toi.Coin.Asset.Equals(asset) {
		return false
	}
	maxGas := toi.MaxGas.ToCoins().GetCoin(asset).Amount
	intendToSpend := toi.Coin.Amount.Add(maxGas)
	observedAmount := tx.Coins.GetCoin(asset).Amount
	observedGas := tx.Gas.ToCoins().GetCoin(asset).Amount
	return observedGas.LTE(maxGas) && observedAmount.LTE(intendToSpend) &&
		intendToSpend.Sub(observedAmount).Equal(observedGas)
}

// migrateVoteMatches reports whether obs is a vote for the migration toi
// scheduled at height. The memo is checked before any amounts.
func migrateVoteMatches(version semver.Version, obs common.ObservedTx, toi TxOutItem, height int64) bool {
	if !txOutPubKeyMatchesObserved(toi.Chain, obs.ObservedPubKey, toi) {
		return false
	}
	memo, err := ParseMemo(version, obs.Tx.Memo)
	if err != nil || !memo.IsType(TxMigrate) || memo.GetBlockHeight() != height {
		return false
	}
	if toi.Chain == common.XMRChain && len(obs.SpentOutputRefs) == 0 {
		return false
	}
	return migrateObservationMatchesTxOut(obs.Tx, toi)
}

// migrateVoterShowsBroadcast reports whether voter is evidence that toi was
// broadcast: its outbound reached consensus, or a majority of the source vault's
// members voted for it. For XMR those votes must name the same spent outputs.
func migrateVoterShowsBroadcast(version semver.Version, vault Vault, voter ObservedTxVoter, toi TxOutItem, height int64) bool {
	if (voter.Height > 0 || voter.FinalisedHeight > 0) && migrateVoteMatches(version, voter.Tx, toi, height) {
		return true
	}
	// Votes for one outbound count together only when they name the same
	// spent outputs.
	signersByRefs := make(map[string]map[string]bool)
	for _, obs := range voter.Txs {
		if !migrateVoteMatches(version, obs, toi, height) {
			continue
		}
		key := spentOutputRefsKey(obs.SpentOutputRefs)
		if signersByRefs[key] == nil {
			signersByRefs[key] = make(map[string]bool)
		}
		for _, signer := range obs.GetSigners() {
			signersByRefs[key][signer.String()] = true
		}
	}
	// analyze-ignore(map-iteration) - any qualifying group gives the same answer
	for _, signers := range signersByRefs {
		if migrateVoteHasVaultMajority(vault, signers) {
			return true
		}
	}
	return false
}

// linkMigrateVote links a MIGRATE outbound vote under its chain and memo height
// once the outbound is evidence for a pending migration at that height, so the
// stale-migrate check can find it before consensus. The link is read every
// block while a migration is held. Admitting only outbounds a majority of the
// source vault's members (or consensus) stand behind keeps fabricated votes from
// growing it or from crowding out the real outbound.
func linkMigrateVote(ctx cosmos.Context, mgr Manager, voter ObservedTxVoter, tx common.ObservedTx, height int64) {
	k := mgr.Keeper()
	txOut, err := k.GetTxOut(ctx, height)
	if err != nil {
		ctx.Logger().Error("fail to get migrate tx out", "height", height, "error", err)
		return
	}
	for _, toi := range txOut.TxArray {
		if !toi.OutHash.IsEmpty() || !migrateVoteMatches(mgr.GetVersion(), tx, toi, height) {
			continue
		}
		vault, err := k.GetVault(ctx, toi.VaultPubKey)
		if err != nil {
			ctx.Logger().Error("fail to get migrate source vault", "pubkey", toi.VaultPubKey, "error", err)
			continue
		}
		if migrateVoterShowsBroadcast(mgr.GetVersion(), vault, voter, toi, height) {
			k.SetObservedLink(ctx, migrateObservationLinkID(tx.Tx.Chain, height), tx.Tx.ID)
			return
		}
	}
}

// migrateOutboundObserved reports whether a stale migration has evidently been
// broadcast: a linked outbound reached consensus, or a majority of the source
// vault's members voted for one matching outbound. Such a migration must not be
// replaced: its inputs are spent, and a fresh migration of the same funds can
// never be signed. An outbound already recorded as the OutHash of another item
// in blockOut (e.g. an identical same-height migration it completed) is not
// evidence for toi.
//
// Sign-time votes are cast right after the broadcast and look final on chain, so
// a majority shows the tx was broadcast, not that it mined. The caller bounds
// how long this can hold a migration.
func migrateOutboundObserved(ctx cosmos.Context, mgr Manager, vault Vault, blockOut *TxOut, toi TxOutItem, height int64) bool {
	k := mgr.Keeper()
	for _, hash := range k.GetObservedLink(ctx, migrateObservationLinkID(toi.Chain, height)) {
		if migrateOutboundMatchedOther(blockOut, hash) {
			continue
		}
		voter, err := k.GetObservedTxOutVoter(ctx, hash)
		if err != nil {
			ctx.Logger().Error("fail to get migrate outbound voter", "hash", hash, "error", err)
			continue
		}
		if migrateVoterShowsBroadcast(mgr.GetVersion(), vault, voter, toi, height) {
			return true
		}
	}
	return false
}

// migrateOutboundMatchedOther reports whether hash is already the OutHash of an
// item in blockOut.
func migrateOutboundMatchedOther(blockOut *TxOut, hash common.TxID) bool {
	if blockOut == nil {
		return false
	}
	for _, item := range blockOut.TxArray {
		if item.OutHash.Equals(hash) {
			return true
		}
	}
	return false
}

// migrateVoteHasVaultMajority reports whether signers are more than half of the
// vault's members. It is self-contained so the hold does not depend on the
// slasher's vote-counting helpers, which change independently.
func migrateVoteHasVaultMajority(vault Vault, signers map[string]bool) bool {
	count := 0
	for _, member := range vault.Membership {
		pk, err := common.NewPubKey(member)
		if err != nil {
			continue
		}
		addr, err := pk.GetAddress(common.THORChain)
		if err != nil {
			continue
		}
		if signers[addr.String()] {
			count++
		}
	}
	// strictly more than half: an even split is not a majority
	return count*2 > len(vault.Membership)
}

func spentOutputRefsKey(refs []common.OutputRef) string {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, common.SpentOutputRefIdentity(ref))
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}
