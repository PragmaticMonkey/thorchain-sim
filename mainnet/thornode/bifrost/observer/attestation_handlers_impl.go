package observer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	tctypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/constants"
	memo "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const (
	// priceFeedsUpdateDelay allows incoming price feeds to collect into a batch.
	priceFeedsUpdateDelay = time.Millisecond * 100
	// attestationDeliveryTimeout bounds each attestation RPC to Thornode and
	// sets the delay before retrying a failed price-feed batch.
	attestationDeliveryTimeout = time.Second
)

// handleObservedTxAttestation bypasses active-set admission for trusted
// package-internal tests. Production ingress must use
// handleActiveObservedTxAttestation.
func (s *AttestationGossip) handleObservedTxAttestation(ctx context.Context, tx common.AttestTx) {
	s.handleObservedTxAttestationInternal(ctx, tx, false, false)
}

// handleActiveObservedTxAttestation is the ordinary production ingress. The
// active-set read lock stays held through insertion and quorum evaluation so a
// concurrent churn either happens entirely before or entirely after this vote.
func (s *AttestationGossip) handleActiveObservedTxAttestation(ctx context.Context, tx common.AttestTx) {
	s.handleObservedTxAttestationInternal(ctx, tx, true, false)
}

// handleObservedTxAttestationInternal takes the XMR errata barrier reader
// before the active-set read lock, so a vote waiting behind durable cleanup
// does not delay churn. queue gossips the local attestation once local
// handling has released both locks.
func (s *AttestationGossip) handleObservedTxAttestationInternal(ctx context.Context, tx common.AttestTx, active, queue bool) {
	deliveryCtx := ctx
	releaseBarrier := func() {}
	if tx.ObsTx.Tx.Chain.Equals(common.XMRChain) {
		s.xmrErrataBarrier.RLock()
		releaseBarrier = s.xmrErrataBarrier.RUnlock
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, xmrAttestationTimeout(s.config.PeerTimeout))
		defer cancel()
	}
	releaseBarrier = sync.OnceFunc(releaseBarrier)
	defer releaseBarrier()

	activeValidatorCount, releaseMembership := 0, func() {}
	if active {
		count, ok := s.lockActiveAttestation(tx.Attestation)
		if !ok {
			releaseBarrier()
			if queue {
				s.enqueueObservedTxAttestation(tx)
			}
			return
		}
		activeValidatorCount, releaseMembership = count, s.avMu.RUnlock
	} else {
		activeValidatorCount = s.activeValidatorCount()
	}
	s.handleObservedTxAttestationWithValidatorCount(ctx, deliveryCtx, tx, activeValidatorCount, releaseMembership, releaseBarrier, queue)
}

func (s *AttestationGossip) handleObservedTxAttestationWithValidatorCount(
	ctx, deliveryCtx context.Context,
	tx common.AttestTx,
	activeValidatorCount int,
	releaseMembership func(),
	releaseBarrier func(),
	queue bool,
) {
	releaseMembership = sync.OnceFunc(releaseMembership)
	defer releaseMembership()
	obsTx := tx.ObsTx

	k, err := observedTxKey(obsTx, tx.Inbound, tx.AllowFutureObservation)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to derive observed tx key")
		return
	}

	// The XMR barrier reader is held by the caller, so durable cleanup cannot
	// run between this admission check and insertion.
	s.mu.Lock()
	admitted := ctx.Err() == nil &&
		(!(obsTx.Tx.Chain.Equals(common.XMRChain) || (s.observationValidationRequired != nil && s.observationValidationRequired(obsTx.Tx.Chain))) || s.admitXMRObservationLocked(obsTx, tx.Inbound))
	s.mu.Unlock()
	if !admitted {
		return
	}

	state, err := addAttestationToState(
		&s.mu,
		s.observedTxs,
		s.observedTxsPool,
		k,
		&attestableObservedTx{ObservedTx: &obsTx, inbound: tx.Inbound},
		tx.Attestation,
	)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to add attestation")
		releaseMembership()
		releaseBarrier()
		if queue {
			s.enqueueObservedTxAttestation(tx)
		}
		return
	}
	// This is the map-owned observation every attestation in state was verified
	// against. Keep using that stable representative below instead of later
	// envelope or unsigned routing data.
	attestedObsTx := *state.Item.ObservedTx

	// Candidate XMR spent-ref imports are authorized after releasing the state
	// lock. The authorization path may query thornode and the eventual import
	// calls the sidecar, neither of which should run while this mutex is held.
	var maybeApplySpentRefs *common.ObservedTx
	var maybeApplySpentRefsAttestations []*common.Attestation
	var maybeApplySpentRefsPayloadHash [sha256.Size]byte
	var maybeApplySpentRefsPayloadBound bool
	isXMROutboundWithRefs := attestedObsTx.Tx.Chain.Equals(common.XMRChain) && !tx.Inbound &&
		len(attestedObsTx.SpentOutputRefs) > 0 && len(attestedObsTx.SpentOutputRefs) <= common.MaxXMRSpentOutputRefs
	if isXMROutboundWithRefs && !state.spentRefsApplied {
		// Do not set spentRefsApplied here. A peer attestation is only a
		// candidate until it passes the XMR-specific authority checks below; an
		// unauthorized peer must not suppress a later authorized import.
		// Bind the import candidate to the state item whose payload every stored
		// signature was verified against. The payload hash already covers every
		// canonical signed field; the stored item also keeps this later async work
		// independent of the latest envelope and unsigned routing data.
		cp := attestedObsTx
		if payload, payloadErr := state.Item.GetSignablePayload(); payloadErr == nil {
			maybeApplySpentRefs = &cp
			maybeApplySpentRefsPayloadHash = sha256.Sum256(payload)
			maybeApplySpentRefsPayloadBound = true
		} else {
			s.logger.Error().Err(payloadErr).Msg("skip xmr spent refs: fail to bind attestation payload")
		}
		// Every entry in this state signed the same exact observation/ref set.
		// Copy while holding the state lock so the authorization step can count
		// a stable source-vault certificate after the lock is released.
		maybeApplySpentRefsAttestations = state.VerifiedAttestationsCopy()
	}

	// Observation quorum is independent of the keysign committee. Even future
	// outbound observations must match thornode's active-validator quorum check.
	attestationCount := state.AttestationCount()
	hasSuperMajority := types.HasSuperMajority(attestationCount, activeValidatorCount)

	// If we have a supermajority, send to thornode
	if hasSuperMajority {
		s.logger.Debug().Msgf("has supermajority: %d/%d", attestationCount, activeValidatorCount)
	} else {
		s.logger.Debug().Msgf("observed tx attestation received - %s, id: %s, inbound: %t, final: %t, quorum: %d/%d",
			k.Chain, k.ID, k.Inbound, attestedObsTx.IsFinal(), attestationCount, activeValidatorCount)
	}
	state.mu.Unlock()
	// Thornode delivery and XMR certificate authorization may block. Both are
	// outside ordinary vote admission and must not delay active-set churn.
	releaseMembership()
	releaseBarrier()
	if hasSuperMajority {
		// Canonical evidence is fetched outside the admission locks. Delivery
		// reacquires the errata barrier only for its final checks and send.
		s.deliverObservedTxAttestations(deliveryCtx, k, true)
	}
	if queue {
		s.enqueueObservedTxAttestation(tx)
	}
	// Spent-reference authorization/import uses separate recovery checks and
	// must not extend this observation delivery critical section.
	if maybeApplySpentRefsPayloadBound {
		maybeApplySpentRefsAttestations = s.mergeHistoricalXMRCertificateAttestations(
			maybeApplySpentRefsPayloadHash,
			maybeApplySpentRefsAttestations,
		)
	}

	var applySpentRefs *spentOutputRefsImport
	var onApplySpentRefsOutcome func(applied bool)
	if maybeApplySpentRefs != nil && maybeApplySpentRefsPayloadBound && s.observerApplySpentOutputRefs != nil {
		wireMemo, authorized := s.shouldApplyXMRSpentRefsFromAttestations(*maybeApplySpentRefs, maybeApplySpentRefsAttestations)
		if !authorized {
			return
		}
		s.mu.Lock()
		liveState, ok := s.observedTxs[k]
		conflictKey := xmrSpentRefsConflictKeyFor(*maybeApplySpentRefs)
		identity := xmrSpentRefsIdentity(maybeApplySpentRefs.SpentOutputRefs)
		if ok {
			// Re-acquire locks in the normal global-then-state order. The
			// authorization path above can block on thornode, so the originally
			// captured state may have been pruned and returned to the pool.
			liveState.mu.Lock()
		}
		s.mu.Unlock()

		if ok {
			livePayloadMatches := false
			if liveState.Item != nil {
				if livePayload, payloadErr := liveState.Item.GetSignablePayload(); payloadErr == nil {
					livePayloadMatches = sha256.Sum256(livePayload) == maybeApplySpentRefsPayloadHash
				}
			}
			if livePayloadMatches && !liveState.spentRefsApplied {
				// Only the currently indexed state bucket may be marked applied,
				// and only after the sidecar confirms import success. Retryable or
				// terminal failures must leave the opportunity open for a later
				// authorized peer attestation, and must release the conflict-map
				// entry so a differing authorized set is not pinned out.
				applySpentRefs = &spentOutputRefsImport{
					Tx:       *maybeApplySpentRefs,
					WireMemo: wireMemo,
				}
				onApplySpentRefsOutcome = func(applied bool) {
					if applied {
						s.markXMRSpentRefsApplied(k, maybeApplySpentRefsPayloadHash)
						s.markHistoricalXMRSpentRefCertificateApplied(maybeApplySpentRefsPayloadHash)
					}
					s.resolveAuthorizedXMRSpentRefs(conflictKey, identity, applied)
				}
			}
			liveState.mu.Unlock()
		}
		if applySpentRefs == nil {
			// Authorization reserves the exact conflict identity. If the captured
			// state was pruned/replaced before admission completed, release that
			// reservation so a later exact certificate can retry.
			s.resolveAuthorizedXMRSpentRefs(conflictKey, identity, false)
		}
	}

	// Apply XMR spent output refs after all authorization and state bookkeeping.
	// This seeds the sidecar only; it does not add a local attestation.
	if applySpentRefs != nil && s.observerApplySpentOutputRefs != nil {
		s.applySpentRefsAsync(*applySpentRefs, onApplySpentRefsOutcome)
	}
}

// Local delivery must not depend on merging into a bucket whose key omits
// signed fields such as memo and gas. Verify the outgoing envelope itself even
// if AddAttestation accepted a duplicate signature for a different envelope.
// Call after releasing the state lock and XMR reader: AddObservedTx rechecks
// durable admission under the queue mutex, so concurrent cleanup still wins.
func (s *AttestationGossip) enqueueObservedTxAttestation(tx common.AttestTx) {
	if s.batcher == nil || tx.Attestation == nil {
		return
	}
	payload, err := tx.ObsTx.GetSignablePayloadWithInbound(tx.Inbound)
	if err != nil {
		s.logger.Error().Err(err).Msg("skip local observation gossip: fail to marshal payload")
		return
	}
	if err = verifySignature(payload, tx.Attestation.Signature, tx.Attestation.PubKey); err != nil {
		s.logger.Error().Err(err).Msg("skip local observation gossip: invalid signature")
		return
	}
	s.batcher.AddObservedTx(tx)
}

// markXMRSpentRefsApplied flips the latch only on the live state bucket after
// the sidecar confirms import success. This avoids marking a pruned or reused
// AttestationState captured before the async import completed.
func (s *AttestationGossip) markXMRSpentRefsApplied(k txKey, expectedPayloadHash [sha256.Size]byte) {
	s.mu.Lock()
	liveState, ok := s.observedTxs[k]
	if ok {
		liveState.mu.Lock()
	}
	s.mu.Unlock()

	if !ok {
		return
	}
	if liveState.Item == nil {
		liveState.mu.Unlock()
		return
	}
	livePayload, err := liveState.Item.GetSignablePayload()
	if err != nil || sha256.Sum256(livePayload) != expectedPayloadHash {
		liveState.mu.Unlock()
		return
	}
	liveState.spentRefsApplied = true
	liveState.mu.Unlock()
}

func (s *AttestationGossip) deliverObservedTxAttestations(
	ctx context.Context,
	key txKey,
	isQuorum bool,
) {
	if key.Chain.Equals(common.XMRChain) {
		var cancel context.CancelFunc
		budget := max(constants.ThorchainBlockTime, s.canonicalReadinessBudget(key.Chain)+attestationDeliveryTimeout)
		if s.config.PeerTimeout > 0 {
			budget = min(budget, s.config.PeerTimeout)
		}
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	deliverAttestationState(ctx, &s.mu, s.observedTxs, key, isQuorum, func(item *attestableObservedTx, attestations []*common.Attestation) bool {
		return s.sendObservedTxAttestationsToThornode(
			ctx,
			*item.ObservedTx,
			attestations,
			key.Inbound,
			key.AllowFutureObservation,
			func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				live, ok := s.observedTxs[key]
				return ok && live.Item == item
			},
		)
	})
}

// admitXMRObservationLocked is shared by local, peer, and state-transfer
// admission and export filtering. The caller holds mu to read observerStorage.
func (s *AttestationGossip) admitXMRObservationLocked(tx common.ObservedTx, inbound bool) bool {
	return s.admitXMRObservationIn(s.observerStorage, tx, inbound)
}

// admitXMRObservation is for callers not holding mu. Only the storage pointer
// needs mu; xmrErrataBarrier orders admission against cleanup.
func (s *AttestationGossip) admitXMRObservation(tx common.ObservedTx, inbound bool) bool {
	s.mu.Lock()
	storage := s.observerStorage
	s.mu.Unlock()
	return s.admitXMRObservationIn(storage, tx, inbound)
}

func (s *AttestationGossip) admitXMRObservationIn(storage *ObserverStorage, tx common.ObservedTx, inbound bool) bool {
	local := s.localAdmissionRecord(tx, inbound)
	var occurrence *tctypes.ObservationOccurrence
	if local != nil {
		occurrence = &local.Occurrence
	}
	admitted, err := storage.admitObservationWithLocalOccurrence(tx, inbound, occurrence)
	if err != nil {
		s.logger.Error().Err(err).Msg("reject xmr observation: errata storage read failed")
		return false
	}
	if admitted && local != nil {
		// Enqueue holds the batch lock, not the cleanup reader. Reject a record
		// revoked or replaced while the database check was in flight.
		current := s.localAdmissionRecord(tx, inbound)
		return current != nil && *current == *local
	}
	return admitted
}

// Cap XMR admission, quorum submission and live batch context budgets.
// A peer batch shares one context budget across its attempts. Shared mutex
// acquisition and mux Close/Reset are not strictly bounded by this duration,
// so it does not guarantee an end-to-end scanner acknowledgement deadline.
func xmrAttestationTimeout(configured time.Duration) time.Duration {
	if configured <= 0 || configured > constants.ThorchainBlockTime {
		return constants.ThorchainBlockTime
	}
	return configured
}

// sendObservedTxAttestationsToThornode sends a stable evidence snapshot via gRPC.
func (s *AttestationGossip) sendObservedTxAttestationsToThornode(
	ctx context.Context,
	tx common.ObservedTx,
	attestations []*common.Attestation,
	inbound, allowFutureObservation bool,
	liveChecks ...func() bool,
) bool {
	if inbound && tx.Tx.Chain.Equals(common.XMRChain) && !tx.IsFinal() {
		// S22a delays the target-vault credit until the final migration observation.
		// Source observations still follow the existing outbound delivery path,
		// including instant broadcasts and spent-output certificates. Early source
		// debit/retirement and recovery of accepted accounting remain unresolved.
		// Check here to cover peer votes, state transfer and late retries too.
		// Like the handler, treat the memo as MIGRATE even if its height is invalid.
		parsed, _ := memo.ParseMemo(common.LatestVersion, tx.Tx.Memo)
		if parsed.IsType(memo.TxMigrate) {
			return false
		}
	}
	prepared, err := s.prepareCanonicalSubmission(ctx, tx, inbound)
	if err != nil {
		s.logger.Debug().Err(err).Str("txid", tx.Tx.ID.String()).Msg("hold observation: canonical proof unavailable")
		return false
	}
	if tx.Tx.Chain.Equals(common.XMRChain) {
		waitCtx, cancel := context.WithTimeout(ctx, s.canonicalReadinessBudget(tx.Tx.Chain))
		defer cancel()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for !s.xmrErrataBarrier.TryRLock() {
			select {
			case <-waitCtx.Done():
				s.logger.Debug().Str("txid", tx.Tx.ID.String()).Msg("hold observation: cleanup barrier wait expired")
				return false
			case <-ticker.C:
			}
			if !s.canonicalSubmissionStillEligible(tx, prepared) {
				return false
			}
		}
		defer s.xmrErrataBarrier.RUnlock()
		if ctx.Err() != nil || !s.admitXMRObservation(tx, inbound) {
			return false
		}
	}
	for _, eligible := range liveChecks {
		if !eligible() {
			return false
		}
	}
	if !s.canonicalSubmissionStillEligible(tx, prepared) {
		return false
	}
	if prepared.required && time.Since(prepared.current.TipCheckedAt) > 50*time.Millisecond {
		if s.observationTipValidator == nil {
			return false
		}
		refreshCtx, cancel := context.WithTimeout(ctx, min(attestationDeliveryTimeout, s.canonicalReadinessBudget(tx.Tx.Chain)))
		err = s.observationTipValidator(refreshCtx, tx, prepared.current)
		cancel()
		if err != nil {
			s.logger.Debug().Err(err).Str("txid", tx.Tx.ID.String()).Msg("hold observation: canonical tip refresh failed")
			return false
		}
	}
	// The proof can expire or be invalidated during the tip refresh.
	for _, eligible := range liveChecks {
		if !eligible() {
			return false
		}
	}
	if ctx.Err() != nil || (tx.Tx.Chain.Equals(common.XMRChain) && !s.admitXMRObservation(tx, inbound)) || !s.canonicalSubmissionStillEligible(tx, prepared) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, attestationDeliveryTimeout)
	defer cancel()

	// Send via gRPC to thornode
	if _, err := s.grpcClient.SendQuorumTx(ctx, &common.QuorumTx{
		ObsTx:                  tx,
		Attestations:           attestations,
		Inbound:                inbound,
		AllowFutureObservation: allowFutureObservation,
	}); err != nil {
		s.logger.Error().Err(err).Msg("fail to send quorum tx")
		return false
	}

	s.logger.Info().Msgf("sent quorum tx to thornode - %s, id: %s, inbound: %t, final: %t, attestations: %d",
		tx.Tx.Chain, tx.Tx.ID, inbound, tx.IsFinal(), len(attestations))
	return true
}

// handleNetworkFeeAttestation bypasses active-set admission for trusted
// package-internal tests. Production ingress must use
// handleActiveNetworkFeeAttestation.
func (s *AttestationGossip) handleNetworkFeeAttestation(ctx context.Context, anf common.AttestNetworkFee) {
	s.handleNetworkFeeAttestationWithValidatorCount(ctx, anf, s.activeValidatorCount(), func() {})
}

func (s *AttestationGossip) handleActiveNetworkFeeAttestation(ctx context.Context, anf common.AttestNetworkFee) {
	activeValidatorCount, ok := s.lockActiveAttestation(anf.Attestation)
	if !ok {
		return
	}
	s.handleNetworkFeeAttestationWithValidatorCount(ctx, anf, activeValidatorCount, s.avMu.RUnlock)
}

func (s *AttestationGossip) handleNetworkFeeAttestationWithValidatorCount(
	ctx context.Context,
	anf common.AttestNetworkFee,
	activeValidatorCount int,
	releaseMembership func(),
) {
	releaseMembership = sync.OnceFunc(releaseMembership)
	defer releaseMembership()
	if anf.NetworkFee == nil {
		s.logger.Error().Msg("fail to add network fee attestation: network fee is nil")
		return
	}
	// Use the network fee as the map key
	k := *anf.NetworkFee

	state, err := addAttestationToState(&s.mu, s.networkFees, s.networkFeesPool, k, anf.NetworkFee, anf.Attestation)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to add attestation")
		return
	}
	attestationCount := state.AttestationCount()
	hasSuperMajority := types.HasSuperMajority(attestationCount, activeValidatorCount)

	// If we have a supermajority, send to thornode
	if hasSuperMajority {
		s.logger.Debug().Msgf("has supermajority: %d/%d", attestationCount, activeValidatorCount)
	} else {
		s.logger.Debug().Msgf("network fee attestation received - %s, height: %d, quorum: %d/%d",
			k.Chain, k.Height, attestationCount, activeValidatorCount)
	}
	state.mu.Unlock()
	releaseMembership()
	if hasSuperMajority {
		s.deliverNetworkFeeAttestations(ctx, k, true)
	}
}

func (s *AttestationGossip) deliverNetworkFeeAttestations(ctx context.Context, key common.NetworkFee, isQuorum bool) {
	deliverAttestationState(ctx, &s.mu, s.networkFees, key, isQuorum, func(networkFee *common.NetworkFee, attestations []*common.Attestation) bool {
		return s.sendNetworkFeeAttestationsToThornode(ctx, *networkFee, attestations)
	})
}

// sendNetworkFeeAttestationsToThornode sends a stable evidence snapshot via gRPC.
func (s *AttestationGossip) sendNetworkFeeAttestationsToThornode(ctx context.Context, networkFee common.NetworkFee, attestations []*common.Attestation) bool {
	ctx, cancel := context.WithTimeout(ctx, attestationDeliveryTimeout)
	defer cancel()

	// Send via gRPC to thornode
	if _, err := s.grpcClient.SendQuorumNetworkFee(ctx, &common.QuorumNetworkFee{
		NetworkFee:   &networkFee,
		Attestations: attestations,
	}); err != nil {
		s.logger.Error().Err(err).Msg("fail to send quorum network fee")
		return false
	}

	s.logger.Info().Msgf("sent quorum network fee to thornode - %s, height: %d, attestations: %d",
		networkFee.Chain, networkFee.Height, len(attestations))
	return true
}

// handleSolvencyAttestation bypasses active-set admission for trusted
// package-internal tests. Production ingress must use
// handleActiveSolvencyAttestation.
func (s *AttestationGossip) handleSolvencyAttestation(ctx context.Context, ats common.AttestSolvency) {
	s.handleSolvencyAttestationWithValidatorCount(ctx, ats, s.activeValidatorCount(), func() {})
}

func (s *AttestationGossip) handleActiveSolvencyAttestation(ctx context.Context, ats common.AttestSolvency) {
	activeValidatorCount, ok := s.lockActiveAttestation(ats.Attestation)
	if !ok {
		return
	}
	s.handleSolvencyAttestationWithValidatorCount(ctx, ats, activeValidatorCount, s.avMu.RUnlock)
}

func (s *AttestationGossip) handleSolvencyAttestationWithValidatorCount(
	ctx context.Context,
	ats common.AttestSolvency,
	activeValidatorCount int,
	releaseMembership func(),
) {
	releaseMembership = sync.OnceFunc(releaseMembership)
	defer releaseMembership()
	if ats.Solvency == nil {
		s.logger.Error().Msg("fail to add solvency attestation: solvency is nil")
		return
	}
	// Calculate the hash for the solvency to use as key
	k, err := ats.Solvency.Hash()
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to hash solvency")
		return
	}
	// Id is signed but excluded from Hash. A different non-empty Id must not
	// claim the canonical report's bucket, including a case-only difference.
	// Empty Id retains GetSignablePayload's existing canonicalization behavior.
	if !ats.Solvency.Id.IsEmpty() && ats.Solvency.Id != k {
		s.logger.Error().Msg("reject solvency attestation with non-canonical id")
		return
	}

	state, err := addAttestationToState(&s.mu, s.solvencies, s.solvenciesPool, k, ats.Solvency, ats.Attestation)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to add attestation")
		return
	}
	attestationCount := state.AttestationCount()
	hasSuperMajority := types.HasSuperMajority(attestationCount, activeValidatorCount)

	// If we have a supermajority, send to thornode
	if hasSuperMajority {
		s.logger.Debug().Msgf("has supermajority: %d/%d", attestationCount, activeValidatorCount)
	} else {
		s.logger.Debug().Msgf("solvency attestation received - %s, height: %d, quorum: %d/%d",
			ats.Solvency.Chain, ats.Solvency.Height, attestationCount, activeValidatorCount)
	}
	state.mu.Unlock()
	releaseMembership()
	if hasSuperMajority {
		s.deliverSolvencyAttestations(ctx, k, true)
	}
}

func (s *AttestationGossip) deliverSolvencyAttestations(ctx context.Context, key common.TxID, isQuorum bool) {
	deliverAttestationState(ctx, &s.mu, s.solvencies, key, isQuorum, func(solvency *common.Solvency, attestations []*common.Attestation) bool {
		return s.sendSolvencyAttestationsToThornode(ctx, *solvency, attestations)
	})
}

// sendSolvencyAttestationsToThornode sends a stable evidence snapshot via gRPC.
func (s *AttestationGossip) sendSolvencyAttestationsToThornode(ctx context.Context, solvency common.Solvency, attestations []*common.Attestation) bool {
	ctx, cancel := context.WithTimeout(ctx, attestationDeliveryTimeout)
	defer cancel()

	// Send via gRPC to thornode
	if _, err := s.grpcClient.SendQuorumSolvency(ctx, &common.QuorumSolvency{
		Solvency:     &solvency,
		Attestations: attestations,
	}); err != nil {
		s.logger.Error().Err(err).Msg("fail to send quorum solvency")
		return false
	}

	s.logger.Info().Msgf("sent quorum solvency to thornode - %s, height: %d, coins: %s, pubkey: %s, attestations: %d",
		solvency.Chain, solvency.Height, solvency.Coins.String(), solvency.PubKey.String(), len(attestations))
	return true
}

// handleErrataAttestation bypasses active-set admission for trusted
// package-internal tests. Production ingress must use
// handleActiveErrataAttestation.
func (s *AttestationGossip) handleErrataAttestation(ctx context.Context, aet common.AttestErrataTx) {
	s.handleErrataAttestationWithRetry(ctx, aet, false, s.activeValidatorCount(), func() {})
}

func (s *AttestationGossip) handleActiveErrataAttestation(ctx context.Context, aet common.AttestErrataTx) {
	activeValidatorCount, ok := s.lockActiveAttestation(aet.Attestation)
	if !ok {
		return
	}
	s.handleErrataAttestationWithRetry(ctx, aet, false, activeValidatorCount, s.avMu.RUnlock)
}

// handlePendingErrataAttestation is the local durable-outbox path. It alone
// may make an identical, previously sent errata vote sendable again; peer
// duplicates and every other attestation type retain their existing behavior.
func (s *AttestationGossip) handlePendingErrataAttestation(ctx context.Context, aet common.AttestErrataTx) {
	activeValidatorCount, ok := s.lockActiveAttestation(aet.Attestation)
	if !ok {
		return
	}
	s.handleErrataAttestationWithRetry(ctx, aet, true, activeValidatorCount, s.avMu.RUnlock)
}

func (s *AttestationGossip) handleErrataAttestationWithRetry(
	ctx context.Context,
	aet common.AttestErrataTx,
	retryPending bool,
	activeValidatorCount int,
	releaseMembership func(),
) {
	releaseMembership = sync.OnceFunc(releaseMembership)
	defer releaseMembership()
	if aet.ErrataTx == nil {
		s.logger.Error().Msg("fail to add errata attestation: errata tx is nil")
		return
	}
	// Use the errata tx as the map key
	k := *aet.ErrataTx

	state, err := addAttestationToState(&s.mu, s.errataTxs, s.errataTxsPool, k, aet.ErrataTx, aet.Attestation)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to add attestation")
		return
	}
	if retryPending && rearmPendingErrataAttestations(state, s.config.MinTimeBetweenAttestations) {
		s.logger.Debug().
			Str("chain", k.Chain.String()).
			Str("txid", k.Id.String()).
			Msg("re-arming uncommitted errata attestations for durable retry")
	}

	attestationCount := state.AttestationCount()
	hasSuperMajority := types.HasSuperMajority(attestationCount, activeValidatorCount)

	// If we have a supermajority, send to thornode
	if hasSuperMajority {
		s.logger.Debug().Msgf("has supermajority: %d/%d", attestationCount, activeValidatorCount)
	} else {
		s.logger.Debug().Msgf("errata attestation received - %s, id: %s, quorum: %d/%d",
			k.Chain, k.Id, attestationCount, activeValidatorCount)
	}
	state.mu.Unlock()
	releaseMembership()
	if hasSuperMajority {
		s.deliverErrataAttestations(ctx, k, true)
	}
}

// rearmPendingErrataAttestations runs with state.mu held. A successful gRPC
// submission is not a terminal receipt: if no committed-quorum event arrives,
// the durable Observer outbox must be able to submit the vote again. Committed
// attestations are never re-armed.
func rearmPendingErrataAttestations(
	state *AttestationState[*common.ErrataTx],
	minTimeBetweenAttestations time.Duration,
) bool {
	if state.lastAttestationsSent.IsZero() ||
		time.Since(state.lastAttestationsSent) < minTimeBetweenAttestations {
		return false
	}

	rearmed := false
	for i := range state.attestations {
		if state.attestations[i].sent && !state.attestations[i].committed {
			state.attestations[i].sent = false
			rearmed = true
		}
	}
	return rearmed
}

func (s *AttestationGossip) deliverErrataAttestations(ctx context.Context, key common.ErrataTx, isQuorum bool) {
	deliverAttestationState(ctx, &s.mu, s.errataTxs, key, isQuorum, func(errata *common.ErrataTx, attestations []*common.Attestation) bool {
		return s.sendErrataAttestationsToThornode(ctx, *errata, attestations)
	})
}

// sendErrataAttestationsToThornode sends a stable evidence snapshot via gRPC.
func (s *AttestationGossip) sendErrataAttestationsToThornode(ctx context.Context, errata common.ErrataTx, attestations []*common.Attestation) bool {
	ctx, cancel := context.WithTimeout(ctx, attestationDeliveryTimeout)
	defer cancel()

	// Send via gRPC to thornode
	if _, err := s.grpcClient.SendQuorumErrataTx(ctx, &common.QuorumErrataTx{
		ErrataTx:     &errata,
		Attestations: attestations,
	}); err != nil {
		s.logger.Error().Err(err).Msg("fail to send quorum errata")
		return false
	}

	s.logger.Info().Msgf("sent quorum errata to thornode - %s - ID: %s - attestations: %d", errata.Chain, errata.Id, len(attestations))
	return true
}

// handlePriceFeedAttestation bypasses active-set admission for trusted
// package-internal tests. Production ingress must use
// handleActivePriceFeedAttestation.
func (s *AttestationGossip) handlePriceFeedAttestation(ctx context.Context, apf common.AttestPriceFeed) {
	if apf.PriceFeed == nil || apf.Attestation == nil {
		s.logger.Error().Msg("fail to add price feed attestation: message is incomplete")
		return
	}
	// Use the pubkey as key
	k := hex.EncodeToString(apf.Attestation.PubKey)

	// Get the marshaled data for signature verification
	signBz, err := apf.PriceFeed.GetSignablePayload()
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to get signable payload")
		return
	}

	// Verify the signature
	att := apf.Attestation
	err = verifySignature(signBz, att.Signature, att.PubKey)
	if err != nil {
		s.logger.Error().Err(err).Msgf("signature verification failed for %x", att.PubKey)
		return
	}

	// We don't collect multiple attestations for price feeds, rather want
	// to store the most recent price we received for every node
	s.mu.Lock()
	defer s.mu.Unlock()

	state, ok := s.priceFeeds[k]
	if !ok || state.Item.Time < apf.PriceFeed.Time {
		// Set new attestation state
		state = s.priceFeedsPool.NewAttestationState(apf.PriceFeed)
		state.attestations = []attestationSentState{
			{attestation: apf.Attestation, sent: false},
		}
		s.priceFeeds[k] = state

		// we received an updated price feed, start delay to maybe collect
		// more updated values before sending them to thornode
		if s.priceFeedsDelay.IsRunning() {
			return
		}

		s.priceFeedsDelay.Start()
		go s.flushPriceFeeds(ctx)
	}
}

// One worker owns the delay through snapshot delivery and the pending-work
// check. Admission uses the same map lock, so an update either joins this
// worker's next batch or starts a new worker after it has stopped.
func (s *AttestationGossip) flushPriceFeeds(ctx context.Context) {
	timer := time.NewTimer(priceFeedsUpdateDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.priceFeedsDelay.Done()
			s.mu.Unlock()
			return
		case <-timer.C:
		}

		delivered := s.sendPriceFeedAttestationsToThornode(ctx)
		s.mu.Lock()
		if ctx.Err() != nil || len(s.priceFeeds) == 0 {
			s.priceFeedsDelay.Done()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		delay := priceFeedsUpdateDelay
		if !delivered {
			// Failed batches remain retryable, with at most one attempt per
			// second. Reconciliation expires stale feeds by their residence age.
			delay = attestationDeliveryTimeout
		}
		timer.Reset(delay)
	}
}

func (s *AttestationGossip) handleActivePriceFeedAttestation(ctx context.Context, apf common.AttestPriceFeed) {
	_, ok := s.lockActiveAttestation(apf.Attestation)
	if !ok {
		return
	}
	defer s.avMu.RUnlock()
	s.handlePriceFeedAttestation(ctx, apf)
}

// sendPriceFeedAttestationsToThornode sends price feed attestations
// to thornode via gRPC
//
// To avoid one endpoint call per node update, available price feeds are
// batched into a single request.
func (s *AttestationGossip) sendPriceFeedAttestationsToThornode(
	ctx context.Context,
) bool {
	type sentPriceFeed struct {
		key       string
		time      int64
		signature string
	}
	qpfb := common.QuorumPriceFeedBatch{
		QuorumPriceFeeds: []*common.QuorumPriceFeed{},
	}
	sent := make([]sentPriceFeed, 0)

	s.mu.Lock()
	// Each entry is one independent signer snapshot. The receiver aggregates by
	// signer, so map traversal order does not affect selection or quorum state.
	// Publication validates the item and attestation, and pooling occurs only
	// after map deletion, so every map-owned price-feed state is complete.
	for key, state := range s.priceFeeds {
		state.mu.Lock()
		attestation := state.attestations[0].attestation
		attestationCopy := &common.Attestation{
			PubKey:    append([]byte(nil), attestation.PubKey...),
			Signature: append([]byte(nil), attestation.Signature...),
		}
		qpfb.QuorumPriceFeeds = append(qpfb.QuorumPriceFeeds, &common.QuorumPriceFeed{
			PriceFeed:    state.Item,
			Attestations: []*common.Attestation{attestationCopy},
		})
		sent = append(sent, sentPriceFeed{
			key:       key,
			time:      state.Item.Time,
			signature: string(attestation.Signature),
		})
		state.mu.Unlock()
	}
	s.mu.Unlock()

	if len(qpfb.QuorumPriceFeeds) == 0 {
		return true
	}

	ctx, cancel := context.WithTimeout(ctx, attestationDeliveryTimeout)
	defer cancel()

	_, err := s.grpcClient.SendQuorumPriceFeedBatch(ctx, &qpfb)
	if err != nil {
		s.logger.Error().Err(err).Msg("fail to send price feed")
		return false
	}

	// Delete only the exact feeds in the successful snapshot. A newer price may
	// have arrived while the gRPC call was in flight.
	s.mu.Lock()
	for _, delivered := range sent {
		state, ok := s.priceFeeds[delivered.key]
		if !ok {
			continue
		}
		state.mu.Lock()
		matches := state.Item.Time == delivered.time &&
			string(state.attestations[0].attestation.Signature) == delivered.signature
		if matches {
			delete(s.priceFeeds, delivered.key)
		}
		state.mu.Unlock()
		if matches {
			s.priceFeedsPool.PutAttestationState(state)
		}
	}
	s.mu.Unlock()
	return true
}
