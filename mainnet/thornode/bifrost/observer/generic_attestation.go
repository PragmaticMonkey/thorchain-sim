package observer

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"gitlab.com/thorchain/thornode/v3/common"
)

// AttestationStatePool is a sync.Pool for reusing AttestationState objects to reduce memory allocations.
type AttestationStatePool[T AttestableItem] struct {
	*sync.Pool
}

// NewAttestationStatePool creates a new AttestationStatePool
func NewAttestationStatePool[T AttestableItem]() *AttestationStatePool[T] {
	return &AttestationStatePool[T]{
		Pool: &sync.Pool{
			New: func() interface{} {
				return &AttestationState[T]{
					attestations: make([]attestationSentState, 0, 10), // Preallocate with small capacity
				}
			},
		},
	}
}

func (p *AttestationStatePool[T]) NewAttestationState(initialItem T) *AttestationState[T] {
	pooled := p.Get()
	state, ok := pooled.(*AttestationState[T])
	if !ok || pooled == nil || state == nil {
		state = &AttestationState[T]{
			attestations: make([]attestationSentState, 0, 10),
		}
	}

	// reset / initialise fields
	state.Item = initialItem
	state.attestations = state.attestations[:0]
	state.firstAttestationObserved = time.Now()
	state.initialAttestationsSent = time.Time{}
	state.quorumAttestationsSent = time.Time{}
	state.lastAttestationsSent = time.Time{}
	state.lastCommittedAttestation = time.Time{}
	state.spentRefsApplied = false
	state.spentRefsNextRetryAt = time.Time{}
	state.spentRefsRetryDelay = 0
	state.deliveryDone = nil

	return state
}

func (p *AttestationStatePool[T]) PutAttestationState(state *AttestationState[T]) {
	state.Item = *new(T)                         // Clear item
	state.attestations = state.attestations[:0]  // Clear attestations
	state.firstAttestationObserved = time.Time{} // Reset timestamps
	state.initialAttestationsSent = time.Time{}
	state.quorumAttestationsSent = time.Time{}
	state.lastAttestationsSent = time.Time{}
	state.lastCommittedAttestation = time.Time{}
	state.spentRefsApplied = false
	state.spentRefsNextRetryAt = time.Time{}
	state.spentRefsRetryDelay = 0
	// Return to pool
	p.Put(state)
}

// AttestableItem represents any data type that can be attested
type AttestableItem interface {
	// Marshal serializes the item for signature verification
	GetSignablePayload() ([]byte, error)

	// basic nil check, other validation if necessary
	IsValid() bool
}

// AttestMessage is an interface for messages containing an attestation
type AttestMessage interface {
	// GetAttestation returns the attestation from the message
	GetAttestation() *common.Attestation

	// GetSignablePayload returns the data that is signed for verification
	GetSignablePayload() ([]byte, error)
}

// Ensure all required types implement AttestableItem
var (
	_ AttestableItem = &attestableObservedTx{}
	_ AttestableItem = &common.NetworkFee{}
	_ AttestableItem = &common.Solvency{}
	_ AttestableItem = &common.ErrataTx{}
	_ AttestableItem = &common.PriceFeed{}
)

// ProcessAttestation processes an attestation message by checking for duplicates,
// verifying the signature against the payload, and adding it to the attestation state
func ProcessAttestation[T AttestMessage](attestations *[]attestationSentState, msg T) error {
	attestation := msg.GetAttestation()
	if attestation == nil {
		return fmt.Errorf("attestation is nil")
	}

	// Check for duplicates
	for _, item := range *attestations {
		if bytes.Equal(item.attestation.Signature, attestation.Signature) {
			// already have the signature, ignore
			return nil
		}
		if bytes.Equal(item.attestation.PubKey, attestation.PubKey) {
			// Unexpected: we should never have a different signature from the same pubkey for the same tx.
			return fmt.Errorf("signature already present for %s", attestation.PubKey)
		}
	}

	// Get the data to verify
	signBz, err := msg.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to get signable payload: %w", err)
	}

	// Verify the signature
	if err := verifySignature(signBz, attestation.Signature, attestation.PubKey); err != nil {
		return fmt.Errorf("signature verification failed for %s - %w", attestation.PubKey, err)
	}

	// Add the attestation
	*attestations = append(*attestations, attestationSentState{attestation: attestation, sent: false})
	return nil
}

// attestationSentState tracks an attestation and whether it has been sent
type attestationSentState struct {
	attestation *common.Attestation
	sent        bool
	committed   bool
}

// AttestationState is a generic attestation state for any attestable item
type AttestationState[T AttestableItem] struct {
	// The item being attested
	Item T

	// List of attestations that have been collected
	attestations []attestationSentState

	// Timing information
	firstAttestationObserved time.Time
	initialAttestationsSent  time.Time
	quorumAttestationsSent   time.Time
	lastAttestationsSent     time.Time
	lastCommittedAttestation time.Time

	// spentRefsApplied tracks whether XMR spent output refs have been
	// successfully applied to the sidecar for this tx. Failed imports are left
	// retryable so later peer attestations can recover transient sidecar races.
	spentRefsApplied bool
	// Ordinary XMR observation reconciliation uses a per-state schedule so a
	// failed or sub-quorum item cannot repeat Thornode RPCs on every tick.
	spentRefsNextRetryAt time.Time
	spentRefsRetryDelay  time.Duration

	// deliveryDone is non-nil while one goroutine owns snapshot-to-mark
	// delivery. Other deliveries wait without holding membership or state locks,
	// then resnapshot only evidence that remains unsent.
	deliveryDone chan struct{}
	mu           sync.Mutex
}

// AddAttestation adds a new attestation to the state
func (s *AttestationState[T]) AddAttestation(attestation *common.Attestation) error {
	if !s.Item.IsValid() {
		return fmt.Errorf("item is not valid")
	}
	if attestation == nil {
		return fmt.Errorf("attestation is nil")
	}

	for _, item := range s.attestations {
		if bytes.Equal(item.attestation.Signature, attestation.Signature) {
			// already have the signature, ignore
			return nil
		}
		if bytes.Equal(item.attestation.PubKey, attestation.PubKey) {
			// Unexpected: we should never have a different signature from the same pubkey for the same item
			return fmt.Errorf("signature already present for %s", attestation.PubKey)
		}
	}

	// Get the marshaled data for signature verification
	signBz, err := s.Item.GetSignablePayload()
	if err != nil {
		return fmt.Errorf("fail to marshal item: %w", err)
	}

	// Verify the signature
	if err := verifySignature(signBz, attestation.Signature, attestation.PubKey); err != nil {
		return fmt.Errorf("signature verification failed for %x - %w", attestation.PubKey, err)
	}

	// Add the attestation
	s.attestations = append(s.attestations, attestationSentState{attestation: attestation, sent: false})
	return nil
}

// UnsentAttestations returns all attestations that have not been sent
func (s *AttestationState[T]) UnsentAttestations() []*common.Attestation {
	unsent := make([]*common.Attestation, 0)
	for _, item := range s.attestations {
		if !item.sent {
			unsent = append(unsent, &common.Attestation{
				PubKey:    append([]byte(nil), item.attestation.PubKey...),
				Signature: append([]byte(nil), item.attestation.Signature...),
			})
		}
	}
	return unsent
}

// AttestationsCopy returns a deep copy of all uncommitted attestations.
func (s *AttestationState[T]) AttestationsCopy() []*common.Attestation {
	atts := make([]*common.Attestation, 0, len(s.attestations))
	for _, item := range s.attestations {
		if item.committed {
			// skip committed attestations
			continue
		}
		atts = append(atts, &common.Attestation{
			PubKey:    append([]byte(nil), item.attestation.PubKey...),
			Signature: append([]byte(nil), item.attestation.Signature...),
		})
	}
	return atts
}

// VerifiedAttestationsCopy returns deep copies of every verified attestation,
// including committed shares. Use it for proof and authority checks, not
// delivery bookkeeping. The caller must hold the state lock.
func (s *AttestationState[T]) VerifiedAttestationsCopy() []*common.Attestation {
	atts := make([]*common.Attestation, 0, len(s.attestations))
	for _, item := range s.attestations {
		atts = append(atts, &common.Attestation{
			PubKey:    append([]byte(nil), item.attestation.PubKey...),
			Signature: append([]byte(nil), item.attestation.Signature...),
		})
	}
	return atts
}

// UnsentCount returns the number of attestations that have not been sent
func (s *AttestationState[T]) UnsentCount() int {
	count := 0
	for _, item := range s.attestations {
		if !item.sent {
			count++
		}
	}
	return count
}

// AttestationCount returns the total number of attestations
func (s *AttestationState[T]) AttestationCount() int {
	return len(s.attestations)
}

// ShouldSendLate determines if late attestations should be sent
func (s *AttestationState[T]) ShouldSendLate(minTimeBetweenAttestations time.Duration) bool {
	if s.UnsentCount() == 0 {
		// nothing to send
		return false
	}

	if !s.lastAttestationsSent.IsZero() && time.Since(s.lastAttestationsSent) > minTimeBetweenAttestations {
		// we have sent attestations before, and it's been long enough to send again
		return true
	}

	if s.initialAttestationsSent.IsZero() && time.Since(s.firstAttestationObserved) > minTimeBetweenAttestations {
		// we haven't sent any attestations yet, and it's been long enough to send the first batch
		return true
	}

	return false
}

// ExpiredAfterQuorum determines if the attestation state can be pruned
func (s *AttestationState[T]) ExpiredAfterQuorum(lateObserveTimeout, nonQuorumTimeout time.Duration) bool {
	if observed, ok := any(s.Item).(*attestableObservedTx); ok && observed != nil && observed.ObservedTx != nil &&
		!observed.inbound && observed.Tx.Chain.Equals(common.XMRChain) && len(observed.SpentOutputRefs) > 0 && !s.spentRefsApplied {
		// Delivery or commitment does not complete source-vault authorization.
		// Ordinary shares are not archived in the historical certificate store,
		// so retain pending proof through retries, with an absolute lifetime that
		// later sends and commits cannot extend.
		return time.Since(s.firstAttestationObserved) > nonQuorumTimeout
	}

	nonQuorumSince := s.lastAttestationsSent
	if nonQuorumSince.IsZero() {
		nonQuorumSince = s.firstAttestationObserved
	}
	if !nonQuorumSince.IsZero() && time.Since(nonQuorumSince) > nonQuorumTimeout {
		// Bound states that never delivered as well as stale delivered states.
		// After this timeout, a Bifrost restart is required to re-share evidence,
		// matching the documented NonQuorumTimeout recovery contract. This also
		// covers legacy empty and churn-pruned states.
		return true
	}

	allAttestationsCommitted := true
	for _, item := range s.attestations {
		if !item.committed {
			allAttestationsCommitted = false
			break
		}
	}

	if allAttestationsCommitted && !s.lastCommittedAttestation.IsZero() && time.Since(s.lastCommittedAttestation) > lateObserveTimeout {
		// all attestations have been committed to the chain, and it's been too long since the last one
		return true
	}

	if s.quorumAttestationsSent.IsZero() {
		// we haven't reached quorum yet, so we can't expire
		return false
	}

	if time.Since(s.quorumAttestationsSent) > lateObserveTimeout {
		// we have reached quorum, but it's been too long. Stop tracking this item.
		return true
	}

	return false
}

// addAttestationToState returns a locked state containing attestation. A new
// state's first signature is verified before taking the map lock, then the
// complete state is published atomically. Concurrent first inserts may repeat
// verification, but independent buckets are never serialized on signature
// work and invalid evidence is never published.
func addAttestationToState[K comparable, T AttestableItem](
	statesMu *sync.Mutex,
	states map[K]*AttestationState[T],
	pool *AttestationStatePool[T],
	key K,
	item T,
	attestation *common.Attestation,
) (*AttestationState[T], error) {
	// Keep the established-state fast path: duplicate detection happens before
	// signature verification, and verification holds only the per-state lock.
	statesMu.Lock()
	state, ok := states[key]
	if ok {
		state.mu.Lock()
		statesMu.Unlock()
		if err := state.AddAttestation(attestation); err != nil {
			state.mu.Unlock()
			return nil, err
		}
		return state, nil
	}
	statesMu.Unlock()

	// The candidate is private, so its state lock may be held while validating
	// without participating in the published global-to-state lock order.
	candidate := pool.NewAttestationState(item)
	candidate.mu.Lock()
	if err := candidate.AddAttestation(attestation); err != nil {
		candidate.mu.Unlock()
		pool.PutAttestationState(candidate)
		return nil, err
	}

	statesMu.Lock()
	state, ok = states[key]
	if !ok {
		states[key] = candidate
		statesMu.Unlock()
		return candidate, nil
	}
	state.mu.Lock()
	statesMu.Unlock()
	candidate.mu.Unlock()
	pool.PutAttestationState(candidate)

	// Another goroutine won publication. Add to that live state; an identical
	// replay exits at duplicate detection without a second signature check.
	if err := state.AddAttestation(attestation); err != nil {
		state.mu.Unlock()
		return nil, err
	}
	return state, nil
}

// deliverAttestationState snapshots the item and unsent evidence together,
// performs delivery without holding shared locks, then marks only that exact
// evidence sent if the same key is still live.
func deliverAttestationState[K comparable, T AttestableItem](
	ctx context.Context,
	statesMu *sync.Mutex,
	states map[K]*AttestationState[T],
	key K,
	isQuorum bool,
	deliver func(T, []*common.Attestation) bool,
) {
	for {
		if ctx.Err() != nil {
			return
		}
		statesMu.Lock()
		state, ok := states[key]
		if ok {
			state.mu.Lock()
		}
		statesMu.Unlock()
		if !ok {
			return
		}

		if pending := state.deliveryDone; pending != nil {
			state.mu.Unlock()
			select {
			case <-pending:
			case <-ctx.Done():
				return
			}
			continue
		}

		done := make(chan struct{})
		state.deliveryDone = done
		defer close(done)
		item := state.Item
		unsent := state.UnsentAttestations()
		if len(unsent) == 0 {
			// A serialized non-quorum delivery may already have sent all of the
			// evidence. Preserve the later quorum classification without sending
			// an empty batch.
			if isQuorum && state.quorumAttestationsSent.IsZero() && !state.lastAttestationsSent.IsZero() {
				state.quorumAttestationsSent = time.Now()
			}
			state.deliveryDone = nil
			state.mu.Unlock()
			return
		}
		state.mu.Unlock()

		delivered := deliver(item, unsent)
		if delivered {
			statesMu.Lock()
			liveState, live := states[key]
			if live {
				liveState.mu.Lock()
			}
			statesMu.Unlock()
			if live {
				liveState.MarkAttestationsSentSubset(unsent, isQuorum)
				liveState.mu.Unlock()
			}
		}

		// Pruning never pools a state removed during delivery. Its owner keeps
		// this pointer alive until release, after which it can be garbage collected.
		state.mu.Lock()
		if state.deliveryDone == done {
			state.deliveryDone = nil
		}
		state.mu.Unlock()
		return
	}
}

func (s *AttestationState[T]) State() string {
	return fmt.Sprintf("sent: %d, total: %d post-quorum: %t", s.UnsentCount(), len(s.attestations), !s.quorumAttestationsSent.IsZero())
}

// MarkAttestationsSent marks all attestations as sent and updates timestamps
func (s *AttestationState[T]) MarkAttestationsSent(isQuorum bool) {
	all := make([]*common.Attestation, 0, len(s.attestations))
	for _, item := range s.attestations {
		all = append(all, item.attestation)
	}
	s.MarkAttestationsSentSubset(all, isQuorum)
}

// MarkAttestationsSentSubset marks only evidence included in a successful
// unlocked delivery. The state may have received additional votes meanwhile.
func (s *AttestationState[T]) MarkAttestationsSentSubset(sent []*common.Attestation, isQuorum bool) {
	// AddAttestation rejects duplicate signatures, so a signature uniquely
	// identifies evidence within one state bucket.
	sentSet := make(map[string]struct{}, len(sent))
	for _, attestation := range sent {
		if attestation == nil {
			continue
		}
		sentSet[string(attestation.Signature)] = struct{}{}
	}
	if len(sentSet) == 0 {
		return
	}

	matched := false
	marked := false
	for i := range s.attestations {
		attestation := s.attestations[i].attestation
		if attestation == nil {
			continue
		}
		if _, ok := sentSet[string(attestation.Signature)]; ok {
			matched = true
			if !s.attestations[i].sent {
				s.attestations[i].sent = true
				marked = true
			}
		}
	}
	if !matched {
		return
	}

	timestamp := time.Now()
	if marked {
		s.lastAttestationsSent = timestamp
		if s.initialAttestationsSent.IsZero() {
			s.initialAttestationsSent = timestamp
		}
	}
	if isQuorum && s.quorumAttestationsSent.IsZero() {
		s.quorumAttestationsSent = timestamp
	}
}

func (s *AttestationState[T]) MarkAttestationsCommitted(commitedAtts []*common.Attestation) {
	sigSet := make(map[string]struct{}, len(commitedAtts))
	for _, c := range commitedAtts {
		sigSet[string(c.Signature)] = struct{}{}
	}
	for i := range s.attestations {
		if _, ok := sigSet[string(s.attestations[i].attestation.Signature)]; ok {
			s.attestations[i].committed = true
		}
	}

	s.lastCommittedAttestation = time.Now()
}

// verifySignature verifies that a signature is valid for a specific public key and data
var verifySignature = func(signBz []byte, signature []byte, attester []byte) error {
	pub := secp256k1.PubKey{Key: attester}
	if !pub.VerifySignature(signBz, signature) {
		return fmt.Errorf("signature verification failed")
	}
	return nil
}
