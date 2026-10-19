package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/CosmWasm/wasmd/x/wasm/keeper/testdata"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func TestSimulationInstantiate2AndExistingBankTransfersDiscardState(t *testing.T) {
	app, parent := simulationFixture(t)
	owner := rujiraSimulationAddress("counterfactual-owner")
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("rune", 100))))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(parent, thortypes.ModuleName, owner, sdk.NewCoins(sdk.NewInt64Coin("rune", 100))))
	path := filepath.Join(t.TempDir(), "candidate.wasm")
	require.NoError(t, os.WriteFile(path, testdata.HackatomContractWasm(), 0600))
	init, err := json.Marshal(map[string]string{"verifier": owner.String(), "beneficiary": owner.String()})
	require.NoError(t, err)
	request := SimulationRequest{Instantiations: []SimulationInstantiation{{Ref: "candidate", Creator: owner.String(), Admin: owner.String(), WasmPath: path, Label: "counterfactual", Salt: "stable-local-salt", Msg: init, Funds: sdk.NewCoins(sdk.NewInt64Coin("rune", 10))}}, Transfers: []SimulationTransfer{{From: owner.String(), To: "$candidate", Amount: sdk.NewCoins(sdk.NewInt64Coin("rune", 20))}}, Contract: "$candidate", Msg: json.RawMessage(`{"verifier":{}}`), Balances: []string{owner.String(), "$candidate"}}
	before := simulationStateDigest(app, parent)
	first, err := app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	second, err := app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	require.Equal(t, first.Aliases, second.Aliases)
	address, err := sdk.AccAddressFromBech32(first.Aliases["$candidate"])
	require.NoError(t, err)
	require.Nil(t, app.WasmKeeper.GetContractInfo(parent, address))
	require.Equal(t, "30", first.Balances[address.String()].AmountOf("rune").String())
	require.Equal(t, "70", first.Balances[owner.String()].AmountOf("rune").String())
	require.Equal(t, "100", app.BankKeeper.GetBalance(parent, owner, "rune").Amount.String())
	require.Equal(t, []string{"store_code", "instantiate2", "transfer"}, []string{first.Preparations[0].Kind, first.Preparations[1].Kind, first.Preparations[2].Kind})
	require.NotEmpty(t, first.Preparations[0].Checksum)
	require.Equal(t, before, simulationStateDigest(app, parent))
	require.Equal(t, "$candidate", request.Contract)
	require.Equal(t, "$candidate", request.Balances[1])
	request.Transfers[0].Amount = sdk.NewCoins(sdk.NewInt64Coin("rune", 1000))
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "insufficient")
	require.Equal(t, before, simulationStateDigest(app, parent))
	request.Transfers[0].Amount = sdk.NewCoins(sdk.NewInt64Coin("rune", 20))
	app.ThorchainKeeper.SetMimir(parent, "HaltWasmGlobal", 1)
	restricted := simulationStateDigest(app, parent)
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "wasm halted")
	require.Equal(t, restricted, simulationStateDigest(app, parent))
	request.PolicyOverrides = []SimulationPolicyOverride{{Mimir: "HaltWasmGlobal", Value: 0, Reason: "Declared local governance counterfactual; no live policy changes"}}
	unhalted, err := app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	require.Len(t, unhalted.PolicyOverrides, 1)
	require.EqualValues(t, 1, unhalted.PolicyOverrides[0].OriginalValue)
	require.EqualValues(t, 0, unhalted.PolicyOverrides[0].Value)
	require.Equal(t, restricted, simulationStateDigest(app, parent))
	request.PolicyOverrides[0].Reason = ""
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "explicitly explained")
	request.PolicyOverrides = nil
	app.ThorchainKeeper.SetMimir(parent, "HaltWasmGlobal", 0)
	app.ThorchainKeeper.SetMimir(parent, "WasmPermissionless", 0)
	restricted = simulationStateDigest(app, parent)
	_, err = app.SimulateOnContext(parent, false, request)
	require.Error(t, err)
	require.Equal(t, restricted, simulationStateDigest(app, parent))
}
