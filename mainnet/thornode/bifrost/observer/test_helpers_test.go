package observer

import (
	"testing"

	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

func setupMocknetThorConfig() {
	cfg := cosmos.GetConfig()
	cfg.SetBech32PrefixForAccount("tthor", "tthorpub")
	cfg.SetBech32PrefixForValidator("tthorv", "tthorvpub")
	cfg.SetBech32PrefixForConsensusNode("tthorc", "tthorcpub")
	cfg.SetCoinType(cmd.THORChainCoinType)
	cfg.SetPurpose(cmd.THORChainCoinPurpose)
}

func mustObservedTxKey(t testing.TB, obsTx common.ObservedTx, inbound, allowFutureObservation bool) txKey {
	t.Helper()
	key, err := observedTxKey(obsTx, inbound, allowFutureObservation)
	if err != nil {
		t.Fatalf("derive observed tx key: %v", err)
	}
	return key
}
