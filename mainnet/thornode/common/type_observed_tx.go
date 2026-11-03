package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

const (
	MaxXMRSpentOutputRefs = 32
	xmrTxKeyHexLength     = 64
)

// ObservedTxs a list of ObservedTx
type ObservedTxs []ObservedTx

// NewObservedTx create a new instance of ObservedTx
func NewObservedTx(tx Tx, height int64, pk PubKey, finalisedHeight int64) ObservedTx {
	return ObservedTx{
		Tx:             tx,
		Status:         Status_incomplete,
		BlockHeight:    height,
		ObservedPubKey: pk,
		FinaliseHeight: finalisedHeight,
	}
}

// Valid check whether the observed tx represent valid information
func (m *ObservedTx) Valid() error {
	if err := m.Tx.Valid(); err != nil {
		return err
	}
	// Memo should not be empty, but it can't be checked here, because a
	// message failed validation will be rejected by THORNode.
	// Thus THORNode can't refund customer accordingly , which will result fund lost
	if m.BlockHeight <= 0 {
		return errors.New("block height can't be zero")
	}
	if m.ObservedPubKey.IsEmpty() {
		return errors.New("observed pool pubkey is empty")
	}
	if m.FinaliseHeight <= 0 {
		return errors.New("finalise block height can't be zero")
	}
	if err := ValidateSpentOutputRefs(m.Tx.Chain, m.Tx.ID, m.SpentOutputRefs); err != nil {
		return err
	}
	if err := ValidateXMRTxKey(m.Tx.Chain, m.XmrTxKey); err != nil {
		return err
	}
	if err := ValidateSolNonceUpdate(m.Tx.Chain, m.SolNonce); err != nil {
		return err
	}
	// Zero remains valid for pre-mining outbound observations. Inbound
	// admission and height-scoped decisions require CanonicalMinedHeight.
	if m.XmrMinedHeight != 0 {
		if _, err := m.CanonicalMinedHeight(); err != nil {
			return err
		}
	}
	return nil
}

// CanonicalMinedHeight resolves the location used by height-scoped errata.
// Finalization rewrites BlockHeight, so XMR must carry its original location.
// An absent/zero field is unavailable, never a fallback to the rewritten height.
func (m ObservedTx) CanonicalMinedHeight() (int64, error) {
	if !m.Tx.Chain.UsesHeightScopedErrata() {
		if m.XmrMinedHeight != 0 {
			return 0, errors.New("xmr mined height is only valid for XMR observed txs")
		}
		if m.BlockHeight <= 0 {
			return 0, errors.New("canonical mined height must be positive")
		}
		return m.BlockHeight, nil
	}
	if m.XmrMinedHeight <= 0 {
		return 0, errors.New("xmr canonical mined height is unavailable")
	}
	if m.BlockHeight <= 0 || m.FinaliseHeight <= 0 || m.BlockHeight > m.FinaliseHeight {
		return 0, errors.New("xmr observed and finalization heights are invalid")
	}
	if m.XmrMinedHeight > m.BlockHeight {
		return 0, errors.New("xmr mined height exceeds the reported observation height")
	}
	if !m.IsFinal() && m.XmrMinedHeight != m.BlockHeight {
		return 0, errors.New("non-final xmr observation must report its block height as the mined height")
	}
	return m.XmrMinedHeight, nil
}

func ValidateXMRTxKey(chain Chain, txKey string) error {
	txKey = strings.TrimSpace(txKey)
	if txKey == "" {
		return nil
	}
	if !chain.Equals(XMRChain) {
		return errors.New("xmr tx key is only valid for XMR observed txs")
	}
	if len(txKey) != xmrTxKeyHexLength {
		return fmt.Errorf("xmr tx key must be %d hex characters", xmrTxKeyHexLength)
	}
	for _, c := range txKey {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return errors.New("xmr tx key must be hex")
		}
	}
	return nil
}

func ValidateSpentOutputRefs(chain Chain, spendTxHash TxID, refs []OutputRef) error {
	if len(refs) == 0 {
		return nil
	}
	if !chain.Equals(XMRChain) {
		return errors.New("spent output refs are only valid for XMR observed txs")
	}
	if len(refs) > MaxXMRSpentOutputRefs {
		return fmt.Errorf("spent output refs exceeds max %d", MaxXMRSpentOutputRefs)
	}
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if strings.TrimSpace(ref.TxHash) == "" {
			return errors.New("spent output ref tx hash cannot be empty")
		}
		if strings.TrimSpace(ref.KeyImage) == "" {
			return errors.New("spent output ref key image cannot be empty")
		}
		if strings.TrimSpace(ref.SpendTxHash) == "" {
			return errors.New("spent output ref spend tx hash cannot be empty")
		}
		if !TxID(ref.SpendTxHash).Equals(spendTxHash) {
			return fmt.Errorf("spent output ref spend tx hash %s does not match observed tx %s", ref.SpendTxHash, spendTxHash)
		}
		key := spentOutputRefIdentity(ref)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate spent output ref: %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// OutputRefsFromPointers converts pointer-based API refs into consensus refs.
func OutputRefsFromPointers(refs []*OutputRef) []OutputRef {
	if len(refs) == 0 {
		return nil
	}

	outputRefs := make([]OutputRef, 0, len(refs))
	for _, ref := range refs {
		if ref == nil {
			outputRefs = append(outputRefs, OutputRef{})
			continue
		}
		outputRefs = append(outputRefs, *ref)
	}
	return outputRefs
}

// IsEmpty check whether the Tx is empty
func (m *ObservedTx) IsEmpty() bool {
	return m.Tx.IsEmpty()
}

// Equals compare two ObservedTx
func (m ObservedTx) Equals(tx2 ObservedTx) bool {
	if !m.Tx.EqualsEx(tx2.Tx) {
		return false
	}
	if !m.ObservedPubKey.Equals(tx2.ObservedPubKey) {
		return false
	}
	if m.BlockHeight != tx2.BlockHeight {
		return false
	}
	if m.FinaliseHeight != tx2.FinaliseHeight {
		return false
	}
	if !m.HasEquivalentCanonicalMinedHeight(tx2) {
		return false
	}
	if !m.HasEquivalentAggregator(tx2) {
		return false
	}
	if !spentOutputRefsEqual(m.SpentOutputRefs, tx2.SpentOutputRefs) {
		return false
	}
	if !m.HasEquivalentXMRTxKey(tx2) {
		return false
	}
	// A different attested durable-nonce value is a different vote entry, so the
	// nonce commit can count agreement per exact value. It is deliberately NOT part
	// of EqualsConsensus: nonce reporting must never affect outbound consensus.
	if !SolNonceUpdatesEqual(m.SolNonce, tx2.SolNonce) {
		return false
	}
	return true
}

// HasEquivalentAggregator compares the aggregator metadata that
// CommonOutboundTxHandler authorizes against. Both the voter's candidate
// partitioning (Equals) and the consensus tally (EqualsConsensus) must use it,
// or a first-inserted candidate can inherit quorum for metadata nobody voted for
// and a legitimate outbound gets slashed as unauthorized.
func (m ObservedTx) HasEquivalentAggregator(tx2 ObservedTx) bool {
	// Deterministic case-insensitive comparison, matching the convention at
	// x/thorchain/handler_common_outbound.go: this is the same consensus path and
	// must not disagree with the authorization check there.
	// The identical-string case is the overwhelmingly common one and is worth a
	// fast path: getConsensusTx tallies candidates in an O(n^2) loop and every
	// Byzantine node can add a candidate, while ToLower allocates for the
	// mixed-case checksummed addresses these fields normally hold. a == b
	// trivially implies ToLower(a) == ToLower(b), so semantics are unchanged.
	if !equalASCIIFold(m.Aggregator, tx2.Aggregator) {
		return false
	}
	if !equalASCIIFold(m.AggregatorTarget, tx2.AggregatorTarget) {
		return false
	}
	return aggregatorTargetLimit(m.AggregatorTargetLimit).Equal(aggregatorTargetLimit(tx2.AggregatorTargetLimit))
}

// equalASCIIFold reports whether a and b are equal under strings.ToLower, without
// allocating when they are already identical.
func equalASCIIFold(a, b string) bool {
	if a == b {
		return true
	}
	// nolint:staticcheck // SA6005: ToLower is intentionally used instead of EqualFold for determinism
	return strings.ToLower(a) == strings.ToLower(b)
}

// aggregatorTargetLimit treats an absent limit as zero, without mutating the
// caller. A non-nil pointer to a zero-value cosmos.Uint carries a nil big.Int
// (what an empty encoded field unmarshals to) and would panic in Equal, so it
// is treated as absent too -- these comparisons run inside observed-tx handlers
// where a panic halts the chain.
func aggregatorTargetLimit(u *cosmos.Uint) cosmos.Uint {
	if u == nil || u.IsNil() {
		return cosmos.ZeroUint()
	}
	return *u
}

func (m ObservedTx) HasEquivalentSpentOutputRefs(tx2 ObservedTx) bool {
	if !m.Tx.Chain.Equals(XMRChain) && !tx2.Tx.Chain.Equals(XMRChain) {
		return true
	}
	// Spent-output refs are supporting XMR metadata. Signers can provide them,
	// while non-signing observers may only have the tx key needed to validate
	// the outbound. Do not split consensus when one side lacks refs; still reject
	// conflicting non-empty ref sets.
	if len(m.SpentOutputRefs) == 0 || len(tx2.SpentOutputRefs) == 0 {
		return true
	}
	return spentOutputRefsEqual(m.SpentOutputRefs, tx2.SpentOutputRefs)
}

func (m ObservedTx) HasEquivalentXMRTxKey(tx2 ObservedTx) bool {
	if !m.Tx.Chain.Equals(XMRChain) && !tx2.Tx.Chain.Equals(XMRChain) {
		return true
	}
	return normalizeString(m.XmrTxKey) == normalizeString(tx2.XmrTxKey)
}

// HasEquivalentCanonicalMinedHeight keeps unavailable and valid locations in
// separate voter buckets, including gas-agnostic consensus comparisons. This
// consensus identity changes only at the scheduled v3.21 executable switch.
func (m ObservedTx) HasEquivalentCanonicalMinedHeight(tx2 ObservedTx) bool {
	if !m.Tx.Chain.UsesHeightScopedErrata() && !tx2.Tx.Chain.UsesHeightScopedErrata() {
		return true
	}
	return m.XmrMinedHeight == tx2.XmrMinedHeight
}

func (m ObservedTx) EqualsConsensus(tx2 ObservedTx) bool {
	return m.ObservedPubKey.Equals(tx2.ObservedPubKey) &&
		m.Tx.EqualsEx(tx2.Tx) &&
		m.HasEquivalentAggregator(tx2) &&
		m.HasEquivalentSpentOutputRefs(tx2) &&
		m.HasEquivalentXMRTxKey(tx2) &&
		m.HasEquivalentCanonicalMinedHeight(tx2)
}

func (m ObservedTx) EqualsConsensusIgnoreGas(tx2 ObservedTx) bool {
	return m.ObservedPubKey.Equals(tx2.ObservedPubKey) &&
		m.Tx.EqualsExIgnoreGas(tx2.Tx) &&
		m.HasEquivalentAggregator(tx2) &&
		m.HasEquivalentSpentOutputRefs(tx2) &&
		m.HasEquivalentXMRTxKey(tx2) &&
		m.HasEquivalentCanonicalMinedHeight(tx2)
}

// EqualsInboundObservationCredit allows legacy XMR observations without a mined
// height to receive slash-point credit alongside the same mined inbound. Both
// observations must accommodate the concrete height and have the same finality.
// This does not change stored heights, quorum identity, or errata matching.
func (m ObservedTx) EqualsInboundObservationCredit(tx2 ObservedTx) bool {
	if m.Tx.Chain.Equals(XMRChain) && tx2.Tx.Chain.Equals(XMRChain) {
		if m.XmrMinedHeight != 0 && tx2.XmrMinedHeight == 0 {
			m, tx2 = tx2, m
		}
		if m.XmrMinedHeight == 0 && tx2.XmrMinedHeight > 0 && m.IsFinal() == tx2.IsFinal() {
			m.XmrMinedHeight = tx2.XmrMinedHeight
			_, legacyErr := m.CanonicalMinedHeight()
			_, minedErr := tx2.CanonicalMinedHeight()
			if legacyErr != nil || minedErr != nil {
				return false
			}
		}
	}
	return m.EqualsConsensusIgnoreGas(tx2)
}

// EqualsOutboundObservationCredit matches observations for outbound slash-point
// credit only. Legacy non-final and final pre-mining XMR observations can match
// a valid mined one of the same finality, but two different concrete mining
// locations remain distinct. Consensus and gas correction stay strict.
func (m ObservedTx) EqualsOutboundObservationCredit(tx2 ObservedTx) bool {
	if !m.IsFinal() || !tx2.IsFinal() {
		return m.EqualsInboundObservationCredit(tx2)
	}
	// A final sign-time observation can precede the actual mined block, so it
	// cannot be validated with the borrowed height like a legacy non-final one.
	if m.Tx.Chain.Equals(XMRChain) && tx2.Tx.Chain.Equals(XMRChain) {
		// Normalize local copies so the pre-mining observation is on the left.
		if m.XmrMinedHeight != 0 && tx2.XmrMinedHeight == 0 {
			m, tx2 = tx2, m
		}
		if m.XmrMinedHeight == 0 && tx2.XmrMinedHeight > 0 &&
			m.BlockHeight > 0 && m.IsFinal() && tx2.IsFinal() {
			if _, err := tx2.CanonicalMinedHeight(); err == nil {
				m.XmrMinedHeight = tx2.XmrMinedHeight
			}
		}
	}
	return m.EqualsConsensusIgnoreGas(tx2)
}

func (m ObservedTx) AttestationUniqueHash() string {
	base := observedTxXMRMetadataUniqueHash(m.Tx.Hash(m.BlockHeight), m.Tx.Chain, m.XmrTxKey, m.SpentOutputRefs, m.XmrMinedHeight)
	return solNonceUniqueHash(base, m.Tx.Chain, m.SolNonce)
}

// IsFinal indicates whether ObserveTx is final.
func (m *ObservedTx) IsFinal() bool {
	return m.FinaliseHeight == m.BlockHeight
}

func (m *ObservedTx) GetOutHashes() TxIDs {
	txIDs := make(TxIDs, 0)
	for _, o := range m.OutHashes {
		txID, err := NewTxID(o)
		if err != nil {
			continue
		}
		txIDs = append(txIDs, txID)
	}
	return txIDs
}

// GetSigners return all the node address that had sign the tx
func (m *ObservedTx) GetSigners() []cosmos.AccAddress {
	addrs := make([]cosmos.AccAddress, 0)
	for _, a := range m.Signers {
		addr, err := cosmos.AccAddressFromBech32(a)
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}
	return addrs
}

// String implement fmt.Stringer
func (m *ObservedTx) String() string {
	return m.Tx.String()
}

// HasSigned - check if given address has signed
func (m *ObservedTx) HasSigned(signer cosmos.AccAddress) bool {
	for _, sign := range m.GetSigners() {
		if sign.Equals(signer) {
			return true
		}
	}
	return false
}

// Sign add the given node account to signers list
// if the given signer is already in the list, it will return false, otherwise true
func (m *ObservedTx) Sign(signer cosmos.AccAddress) bool {
	if m.HasSigned(signer) {
		return false
	}
	m.Signers = append(m.Signers, signer.String())
	return true
}

// SetDone check the ObservedTx status, update it's status to done if the outbound tx had been processed
func (m *ObservedTx) SetDone(hash TxID, numOuts int) {
	// As an Asset->RUNE affiliate fee could also be RUNE,
	// allow multiple blank TxID OutHashes.
	// SetDone is still expected to only be called once (per ObservedTx) for each.
	if !hash.Equals(BlankTxID) {
		for _, done := range m.GetOutHashes() {
			if done.Equals(hash) {
				return
			}
		}
	}
	m.OutHashes = append(m.OutHashes, hash.String())
	if m.IsDone(numOuts) {
		m.Status = Status_done
	}
}

// IsDone will only return true when the number of out hashes is larger or equals the input number
func (m *ObservedTx) IsDone(numOuts int) bool {
	return len(m.OutHashes) >= numOuts
}

// MarshalJSON marshal Status to JSON in string form
func (x Status) MarshalJSON() ([]byte, error) {
	return json.Marshal(x.String())
}

// UnmarshalJSON convert string form back to Status
func (x *Status) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if val, ok := Status_value[s]; ok {
		*x = Status(val)
		return nil
	}
	return fmt.Errorf("%s is not a valid status", s)
}

func (txs ObservedTxs) Contains(tx ObservedTx) bool {
	for _, item := range txs {
		if item.Equals(tx) {
			return true
		}
	}
	return false
}
