package observer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/libp2p/go-libp2p-core/network"
	"github.com/rs/zerolog"

	"gitlab.com/thorchain/thornode/v3/bifrost/p2p"
	tctypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
)

// AttestObservedTx creates and broadcasts an attestation for an observed transaction
func (s *AttestationGossip) AttestObservedTx(ctx context.Context, obsTx *common.ObservedTx, inbound, allowFutureObservation bool) error {
	return s.attestObservedTx(ctx, obsTx, inbound, allowFutureObservation, false)
}

func (s *AttestationGossip) attestObservedTx(ctx context.Context, obsTx *common.ObservedTx, inbound, allowFutureObservation, historicalOnly bool) error {
	if obsTx == nil {
		return fmt.Errorf("observed tx is nil")
	}
	isActive := s.isActiveValidator(s.host.ID())
	if historicalOnly && isActive {
		// The node-status poll and the gossip active-set refresh are independent.
		// Never acknowledge a historical handoff via non-durable ordinary gossip.
		return fmt.Errorf("historical XMR handoff is waiting for node status to agree with gossip membership")
	}

	signBz, err := obsTx.GetSignablePayloadWithInbound(inbound)
	if err != nil {
		return fmt.Errorf("fail to marshal tx sign payload: %w", err)
	}

	var validation *tctypes.ObservationValidation
	if s.requiresObservationValidation(*obsTx, inbound) {
		if s.observationValidator == nil || s.observationGeneration == nil {
			return fmt.Errorf("canonical observation verifier is unavailable")
		}
		proof, validationErr := s.observationValidator(ctx, *obsTx, nil)
		if validationErr != nil {
			return validationErr
		}
		if !validObservationProof(*obsTx, proof) || proof.Generation != s.observationGeneration(obsTx.Tx.Chain) {
			return fmt.Errorf("canonical observation evidence changed before signing: %w", tctypes.ErrObservedTxOrphaned)
		}
		validation = &proof
	}
	signature, err := s.privKey.Sign(signBz)
	if err != nil {
		return fmt.Errorf("fail to sign tx sign payload: %w", err)
	}

	msg := common.AttestTx{
		ObsTx:                  *obsTx,
		Inbound:                inbound,
		AllowFutureObservation: allowFutureObservation,
		Attestation: &common.Attestation{
			PubKey:    s.pubKey,
			Signature: signature,
		},
	}
	if !isActive {
		if !obsTx.Tx.Chain.Equals(common.XMRChain) || inbound || len(obsTx.SpentOutputRefs) == 0 {
			return fmt.Errorf("skipping attest observed tx: not active")
		}
		// A churned-out member may still certify a spend by a source vault it
		// historically controlled. Keep this out of observedTxs and the ordinary
		// batch protocol: it is a source-vault certificate share, never an active
		// validator observation vote.
		if s.certificateObserver == nil || s.certificateObserver.storage == nil {
			return fmt.Errorf("historical XMR certificate durable storage is unavailable")
		}
		_, canonical, err := s.validateHistoricalXMRSpentRefCertificate(msg, "")
		if err != nil {
			return err
		}
		// Transfer ownership before Observer acknowledges the scanner. Only the
		// durable producer worker transmits this payload.
		return s.certificateObserver.storage.savePendingXMRCertificate(canonical)
	}

	if validation == nil && !inbound && obsTx.Tx.Chain.Equals(common.XMRChain) {
		outboundRecord, admissionErr := s.localOutboundOccurrence(*obsTx)
		if admissionErr != nil {
			return admissionErr
		}
		validation = outboundRecord
	}
	if validation != nil {
		s.observationValidationMu.Lock()
		if validation.Generation != s.observationGeneration(obsTx.Tx.Chain) {
			s.observationValidationMu.Unlock()
			return fmt.Errorf("canonical observation generation changed before publication: %w", tctypes.ErrObservedTxOrphaned)
		}
		if s.observationValidations == nil {
			s.observationValidations = make(map[[sha256.Size]byte]tctypes.ObservationValidation)
		}
		s.observationValidations[sha256.Sum256(signBz)] = *validation
		s.observationValidationMu.Unlock()
	}
	// Handle the attestation locally first
	s.logger.Debug().Msg("handling attestation locally")
	// Keep local delivery independent of bucket compatibility. Enqueue validates
	// the outgoing payload and rechecks durable XMR admission after local handling.
	s.handleObservedTxAttestationInternal(ctx, msg, true, true)

	return nil
}

// This is admission provenance, not a canonical proof or a new outbound
// confirmation policy. Only the local signing path can produce the record.
func (s *AttestationGossip) localOutboundOccurrence(tx common.ObservedTx) (*tctypes.ObservationValidation, error) {
	if s.observationGeneration == nil || tx.XmrMinedHeight <= 0 {
		return nil, nil
	}
	if retained := s.localAdmissionRecord(tx, false); retained != nil {
		return retained, nil
	}
	s.xmrErrataBarrier.RLock()
	defer s.xmrErrataBarrier.RUnlock()
	generation := s.observationGeneration(tx.Tx.Chain)
	s.mu.Lock()
	storage := s.observerStorage
	s.mu.Unlock()
	occurrence, err := storage.localMinedObservation(tx)
	if err != nil || occurrence == nil {
		return nil, err
	}
	return &tctypes.ObservationValidation{Occurrence: *occurrence, Generation: generation}, nil
}

// The payload hash includes direction. A retained outbound occurrence can never
// authorize an inbound payload, and peer imports cannot manufacture this record.
func (s *AttestationGossip) localAdmissionRecord(tx common.ObservedTx, inbound bool) *tctypes.ObservationValidation {
	if s.observationGeneration == nil {
		return nil
	}
	payload, err := tx.GetSignablePayloadWithInbound(inbound)
	if err != nil {
		return nil
	}
	s.observationValidationMu.Lock()
	record, found := s.observationValidations[sha256.Sum256(payload)]
	s.observationValidationMu.Unlock()
	if !found || record.Generation != s.observationGeneration(tx.Tx.Chain) ||
		!record.Occurrence.Chain.Equals(tx.Tx.Chain) || !record.Occurrence.TxID.Equals(tx.Tx.ID) ||
		(tx.Tx.Chain.UsesHeightScopedErrata() && record.Occurrence.Height != tx.XmrMinedHeight) || record.Occurrence.Height <= 0 || record.Occurrence.BlockHash == "" {
		return nil
	}
	if inbound && (!tx.IsFinal() || !validObservationProof(tx, record)) {
		return nil
	}
	return &record
}

func closeStream(logger zerolog.Logger, stream network.Stream) {
	if err := stream.Close(); err != nil {
		logger.Error().Err(err).Msg("fail to close stream")
	}
	go func() {
		// Give some time for the remote side to process
		// NOTE: remove this after upgrading to libp2p v0.12.0+, because
		// then Close() will close both write and read sides of the stream.
		// In v0.11.0, it only closes the write side.
		time.Sleep(10 * time.Second)
		if err := stream.Reset(); err != nil {
			logger.Error().Err(err).Msg("fail to reset stream after delay")
		}
	}()
}

// AttestNetworkFee creates and broadcasts an attestation for a network fee
func (s *AttestationGossip) AttestNetworkFee(ctx context.Context, networkFee common.NetworkFee) error {
	if !s.isActiveValidator(s.host.ID()) {
		return fmt.Errorf("skipping attest network fee: not active")
	}

	signBz, err := networkFee.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to marshal network fee sign payload: %w", err)
	}

	signature, err := s.privKey.Sign(signBz)
	if err != nil {
		return fmt.Errorf("fail to sign network fee sign payload: %w", err)
	}

	msg := common.AttestNetworkFee{
		NetworkFee: &networkFee,
		Attestation: &common.Attestation{
			PubKey:    s.pubKey,
			Signature: signature,
		},
	}

	// Handle the attestation locally first
	s.logger.Debug().Msg("handling attestation locally")
	s.handleActiveNetworkFeeAttestation(ctx, msg)

	s.batcher.AddNetworkFee(msg)

	return nil
}

// AttestSolvency creates and broadcasts an attestation for a solvency proof
func (s *AttestationGossip) AttestSolvency(ctx context.Context, solvency common.Solvency) error {
	if !s.isActiveValidator(s.host.ID()) {
		return fmt.Errorf("skipping attest solvency: not active")
	}

	signBz, err := solvency.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to marshal solvency sign payload: %w", err)
	}

	signature, err := s.privKey.Sign(signBz)
	if err != nil {
		return fmt.Errorf("fail to sign solvency sign payload: %w", err)
	}

	msg := common.AttestSolvency{
		Solvency: &solvency,
		Attestation: &common.Attestation{
			PubKey:    s.pubKey,
			Signature: signature,
		},
	}

	// Handle the attestation locally first
	s.logger.Debug().Msg("handling attestation locally")
	s.handleActiveSolvencyAttestation(ctx, msg)

	s.batcher.AddSolvency(msg)

	return nil
}

// AttestErrata creates and broadcasts an attestation for an errata transaction
func (s *AttestationGossip) AttestErrata(ctx context.Context, errata common.ErrataTx) error {
	// XMR durable retries only retransmit evidence: initial cleanup belongs
	// to Observer. Preserve the legacy one-shot TxID cleanup for other chains.
	if !errata.Chain.Equals(common.XMRChain) {
		s.mu.Lock()
		for k := range s.observedTxs {
			if k.Chain.Equals(errata.Chain) && k.ID.Equals(errata.Id) {
				delete(s.observedTxs, k)
			}
		}
		s.mu.Unlock()
	}

	if !s.isActiveValidator(s.host.ID()) {
		return fmt.Errorf("skipping attest errata tx: not active")
	}

	signBz, err := errata.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to marshal errata sign payload: %w", err)
	}

	signature, err := s.privKey.Sign(signBz)
	if err != nil {
		return fmt.Errorf("fail to sign errata sign payload: %w", err)
	}

	msg := common.AttestErrataTx{
		ErrataTx: &errata,
		Attestation: &common.Attestation{
			PubKey:    s.pubKey,
			Signature: signature,
		},
	}

	// Handle the attestation locally first
	s.logger.Debug().Msg("handling attestation locally")
	// AttestErrata is invoked by the Observer's durable pending-tombstone
	// outbox. Unlike peer gossip, that retry source may re-arm an identical
	// uncommitted vote after the configured throttle interval.
	s.handlePendingErrataAttestation(ctx, msg)

	s.batcher.AddErrataTx(msg)

	return nil
}

// removeObservedTxsForErrata is the volatile half of initial cleanup. XMR
// callers hold the writer barrier; orphanHeight zero purges a permanent TxID.
//
// Finalization rewrites BlockHeight, so this height-scoped cleanup must ship
// with canonical mined-height checks in cleanup, batch purging and admission:
// https://gitlab.com/thorchain/thornode/-/merge_requests/5065.
// Economic XMR activity may predate that change. Deployment must also handle
// existing observations and voters without mined-height metadata.
func (s *AttestationGossip) removeObservedTxsForErrata(errata common.ErrataTx, orphanHeight int64, localOnly ...bool) {
	s.mu.Lock()
	for k, state := range s.observedTxs {
		if !k.Chain.Equals(errata.Chain) || !k.ID.Equals(errata.Id) {
			continue
		}

		if len(localOnly) > 0 && localOnly[0] && k.Chain.Equals(common.XMRChain) && !k.Inbound && k.AllowFutureObservation && state != nil && state.Item != nil && state.Item.ObservedTx != nil && state.Item.ObservedTx.XmrMinedHeight == 0 {
			continue
		}
		if errata.Chain.Equals(common.XMRChain) && orphanHeight > 0 &&
			state != nil && state.Item != nil && state.Item.ObservedTx != nil {
			// Retain only a proven different location; unavailable metadata
			// cannot establish that this queued observation survived the reorg.
			minedHeight, err := state.Item.ObservedTx.CanonicalMinedHeight()
			if err == nil && minedHeight != orphanHeight {
				continue
			}
		}
		// Do not pool detached state: an unrelated-chain handler may still
		// own it. XMR readers are excluded by the cleanup writer.
		delete(s.observedTxs, k)
	}
	s.mu.Unlock()
	if s.batcher != nil {
		s.batcher.removeObservedTxsForErrata(errata, orphanHeight, localOnly...)
	}
}

// AttestPriceFeed creates and broadcasts an attestation for a price feed
func (s *AttestationGossip) AttestPriceFeed(ctx context.Context, priceFeed common.PriceFeed) error {
	if !s.isActiveValidator(s.host.ID()) {
		return fmt.Errorf("skipping attest price feed: not active")
	}

	signBz, err := priceFeed.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to marshal price feed sign payload: %w", err)
	}

	signature, err := s.privKey.Sign(signBz)
	if err != nil {
		return fmt.Errorf("fail to sign price feed sign payload: %w", err)
	}

	msg := common.AttestPriceFeed{
		PriceFeed: &priceFeed,
		Attestation: &common.Attestation{
			PubKey:    s.pubKey,
			Signature: signature,
		},
	}

	// Handle the attestation locally first
	s.logger.Debug().Msg("handling attestation locally")
	s.handleActivePriceFeedAttestation(ctx, msg)

	s.batcher.AddPriceFeed(msg)
	s.batcher.sendBatches(ctx, true)

	return nil
}

// handleStreamAttestationState handles incoming observed transaction streams
func (s *AttestationGossip) handleStreamAttestationState(stream network.Stream) {
	remotePeer := stream.Conn().RemotePeer()

	logger := s.logger.With().Str("remote_peer", remotePeer.String()).Logger()
	logger.Debug().Msg("reading attestation state message")

	defer closeStream(logger, stream)

	// Read and process the message
	data, err := p2p.ReadStreamWithBuffer(stream)
	if err != nil {
		if err != io.EOF {
			logger.Error().Err(err).Msg("fail to read payload from stream")
		}
		return
	}

	// Check message type and handle accordingly
	if len(data) == 0 {
		logger.Error().Msg("empty payload")
		return
	}

	// Handle based on prefix
	switch {
	case data[0] == prefixSendState[0]:
		// Send state request
		if len(data) != 1 {
			logger.Error().Msg("unexpected payload length for send state request")
			return
		}
		logger.Debug().Msg("handling send state request")
		s.sendAttestationState(stream)

	case data[0] == prefixBatchBegin[0]:

		s.stateInitMu.Lock()
		if s.stateInitPeers == nil {
			// we are not asking for attestation state
			s.stateInitMu.Unlock()
			s.logger.Warn().Msg("skipping attestation state stream, not asking for it")
			err := p2p.WriteStreamWithBuffer([]byte("error: not asking for attestation state"), stream)
			if err != nil {
				logger.Error().Err(err).Msgf("fail to write error reply to peer: %s", remotePeer)
			}
			return
		}
		_, ok := s.stateInitPeers[remotePeer]
		s.stateInitMu.Unlock()
		if !ok {
			// unauthorized peer
			s.logger.Warn().Msg("skipping attestation state stream from unexpected peer")
			err := p2p.WriteStreamWithBuffer([]byte("error: unauthorized peer for attestation state"), stream)
			if err != nil {
				logger.Error().Err(err).Msgf("fail to write error reply to peer: %s", remotePeer)
			}
			return
		}

		// Batched state transmission
		logger.Debug().Msg("handling batched attestation state")
		err := s.receiveBatchedAttestationState(stream, data[1:])
		if err != nil {
			logger.Error().Err(err).Msg("failed to receive batched attestation state")
		}

	default:
		logger.Error().Msgf("unknown message type: %d", data[0])
		err := p2p.WriteStreamWithBuffer([]byte("error: unknown message type"), stream)
		if err != nil {
			logger.Error().Err(err).Msgf("fail to write error reply to peer: %s", remotePeer)
		}
	}
}

func (s *AttestationGossip) handleStreamBatchedAttestations(stream network.Stream) {
	remotePeer := stream.Conn().RemotePeer()
	logger := s.logger.With().Str("remote_peer", remotePeer.String()).Logger()

	defer closeStream(logger, stream)

	if !s.isActiveValidator(remotePeer) {
		logger.Debug().Msg("skipping batched attestation from non-active validator")
		if err := p2p.WriteStreamWithBuffer([]byte(p2p.StreamMsgDone), stream); err != nil {
			logger.Error().Err(err).Msgf("fail to write reply to peer: %s", remotePeer)
		}
		return
	}

	sem, err := s.peerMgr.acquire(remotePeer)
	if err != nil {
		logger.Error().Err(err).Msgf("fail to acquire semaphore for peer: %s", remotePeer)
		if err = p2p.WriteStreamWithBuffer([]byte(p2p.StreamMsgDone), stream); err != nil {
			logger.Error().Err(err).Msgf("fail to write reply to peer: %s", remotePeer)
		}
		return
	}
	defer s.peerMgr.release(sem)

	logger.Debug().Msg("reading batched attestations message")

	// Read batch data
	data, err := p2p.ReadStreamWithBuffer(stream)
	if err != nil {
		if err != io.EOF {
			logger.Error().Err(err).Msg("fail to read payload from stream")
		}
		return
	}

	// Send acknowledgment
	if err := p2p.WriteStreamWithBuffer([]byte(p2p.StreamMsgDone), stream); err != nil {
		logger.Error().Err(err).Msg("fail to write acknowledgment")
		return
	}

	if len(data) == 0 {
		logger.Error().Msg("empty payload")
		return
	}

	// Unmarshal batch
	var batch common.AttestationBatch
	if err := batch.Unmarshal(data); err != nil {
		logger.Error().Err(err).Msg("fail to unmarshal attestation batch")
		return
	}

	// slight tolerance above max
	max := s.batcher.getMaxBatchSize()

	// Process each attestation in the batch
	for i, tx := range batch.AttestTxs {
		if int64(i) >= max {
			logger.Error().Msgf("tx batch size %d exceeds max size %d", len(batch.AttestTxs), max)
			break
		}
		if tx == nil {
			logger.Error().Msgf("tx is nil at index %d", i)
			continue
		}
		s.handleActiveObservedTxAttestation(context.Background(), *tx)
	}

	for i, nf := range batch.AttestNetworkFees {
		if int64(i) >= max {
			logger.Error().Msgf("net fee batch size %d exceeds max size %d", len(batch.AttestNetworkFees), max)
			break
		}
		if nf == nil {
			logger.Error().Msgf("network fee is nil at index %d", i)
			continue
		}
		s.handleActiveNetworkFeeAttestation(context.Background(), *nf)
	}

	for i, solvency := range batch.AttestSolvencies {
		if int64(i) >= max {
			logger.Error().Msgf("solvency batch size %d exceeds max size %d", len(batch.AttestSolvencies), max)
			break
		}
		if solvency == nil {
			logger.Error().Msgf("solvency is nil at index %d", i)
			continue
		}
		s.handleActiveSolvencyAttestation(context.Background(), *solvency)
	}

	for i, errata := range batch.AttestErrataTxs {
		if int64(i) >= max {
			logger.Error().Msgf("errata batch size %d exceeds max size %d", len(batch.AttestErrataTxs), max)
			break
		}
		if errata == nil {
			logger.Error().Msgf("errata is nil at index %d", i)
			continue
		}
		s.handleActiveErrataAttestation(context.Background(), *errata)
	}

	for i, priceFeed := range batch.AttestPriceFeeds {
		if int64(i) >= max {
			logger.Error().Msgf("price feed size %d exceeds max size %d", len(batch.AttestPriceFeeds), max)
			break
		}
		if priceFeed == nil {
			logger.Error().Msgf("price feed is nil at index %d", i)
			continue
		}
		s.handleActivePriceFeedAttestation(context.Background(), *priceFeed)
	}
}

func (s *AttestationGossip) requiresObservationValidation(tx common.ObservedTx, inbound bool) bool {
	if !inbound || !tx.IsFinal() {
		return false
	}
	if s.observationValidationRequired == nil {
		return tx.Tx.Chain.Equals(common.XMRChain)
	}
	return s.observationValidationRequired(tx.Tx.Chain)
}

func validObservationProof(tx common.ObservedTx, proof tctypes.ObservationValidation) bool {
	return proof.Occurrence.Chain.Equals(tx.Tx.Chain) && proof.Occurrence.TxID.Equals(tx.Tx.ID) &&
		proof.Occurrence.Height > 0 && (!tx.Tx.Chain.UsesHeightScopedErrata() || proof.Occurrence.Height == tx.XmrMinedHeight) && proof.Occurrence.BlockHash != "" && proof.TipHash != ""
}

// allowCanonicalSubmission is the common gate for peer votes, state transfer,
// locally completed quorums and delayed retries. Peer signatures never create
// the local validation record, even when they contain this node's public key.
type canonicalSubmission struct {
	key            [sha256.Size]byte
	local, current tctypes.ObservationValidation
	required       bool
}

func (s *AttestationGossip) canonicalReadinessBudget(chain common.Chain) time.Duration {
	if s.observationReadinessBudget != nil {
		if budget := s.observationReadinessBudget(chain); budget > 0 {
			return budget
		}
	}
	return 2 * time.Second
}

func (s *AttestationGossip) prepareCanonicalSubmission(ctx context.Context, tx common.ObservedTx, inbound bool) (canonicalSubmission, error) {
	prepared := canonicalSubmission{required: s.requiresObservationValidation(tx, inbound)}
	if !prepared.required {
		return prepared, nil
	}
	if s.observationValidator == nil || s.observationGeneration == nil {
		return prepared, fmt.Errorf("canonical verifier unavailable")
	}
	payload, err := tx.GetSignablePayloadWithInbound(inbound)
	if err != nil {
		return prepared, err
	}
	prepared.key = sha256.Sum256(payload)
	s.observationValidationMu.Lock()
	local, found := s.observationValidations[prepared.key]
	s.observationValidationMu.Unlock()
	if !found {
		return prepared, fmt.Errorf("no local canonical validation")
	}
	prepared.local = local
	started := time.Now()
	checkCtx, cancel := context.WithTimeout(ctx, s.canonicalReadinessBudget(tx.Tx.Chain))
	defer cancel()
	current, err := s.observationValidator(checkCtx, tx, &local)
	superseded := local.Generation != s.observationGeneration(tx.Tx.Chain)
	if err == nil && (!validObservationProof(tx, current) || current.Occurrence != local.Occurrence || current.Generation != local.Generation || superseded) {
		superseded = true
		err = fmt.Errorf("canonical evidence superseded")
	}
	if err != nil {
		// A timeout says nothing about the occurrence. Preserve its local
		// provenance so a committed bucket can retry without a deck item.
		// This is not permission to send: every attempt still needs fresh proof.
		if superseded || errors.Is(err, tctypes.ErrObservedTxOrphaned) {
			s.observationValidationMu.Lock()
			if existing, ok := s.observationValidations[prepared.key]; ok && existing == local {
				delete(s.observationValidations, prepared.key)
			}
			s.observationValidationMu.Unlock()
		}
		return prepared, err
	}
	// Capability implementations supply their actual cache/evidence deadlines.
	// Older generic validators remain bounded by the start of this fresh check.
	if current.CheckedAt.IsZero() {
		current.CheckedAt = started
	}
	if current.TipCheckedAt.IsZero() {
		current.TipCheckedAt = time.Now()
	}
	if current.ExpiresAt.IsZero() {
		current.ExpiresAt = current.CheckedAt.Add(2 * time.Second)
	}
	prepared.current = current
	return prepared, nil
}

func (s *AttestationGossip) canonicalSubmissionStillEligible(tx common.ObservedTx, prepared canonicalSubmission) bool {
	if !prepared.required {
		return true
	}
	if !time.Now().Before(prepared.current.ExpiresAt) || prepared.current.Generation != s.observationGeneration(tx.Tx.Chain) {
		s.logger.Debug().Str("txid", tx.Tx.ID.String()).Msg("hold observation: evidence expired or generation changed")
		return false
	}
	s.observationValidationMu.Lock()
	local, found := s.observationValidations[prepared.key]
	s.observationValidationMu.Unlock()
	return found && local == prepared.local
}

// Kept for focused callers; production also checks admission and bucket identity
// under the cleanup barrier after the unlocked daemon proof.
func (s *AttestationGossip) allowCanonicalSubmission(ctx context.Context, tx common.ObservedTx, inbound bool) bool {
	prepared, err := s.prepareCanonicalSubmission(ctx, tx, inbound)
	return err == nil && s.canonicalSubmissionStillEligible(tx, prepared)
}

func (s *AttestationGossip) invalidateObservationValidations(chain common.Chain) {
	s.observationValidationMu.Lock()
	defer s.observationValidationMu.Unlock()
	for key, proof := range s.observationValidations {
		if proof.Occurrence.Chain.Equals(chain) {
			delete(s.observationValidations, key)
		}
	}
}

func (s *AttestationGossip) forgetObservationValidation(tx common.ObservedTx, inbound bool) {
	payload, err := tx.GetSignablePayloadWithInbound(inbound)
	if err != nil {
		return
	}
	s.observationValidationMu.Lock()
	delete(s.observationValidations, sha256.Sum256(payload))
	s.observationValidationMu.Unlock()
}
