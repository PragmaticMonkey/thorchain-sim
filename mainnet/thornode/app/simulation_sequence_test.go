package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/CosmWasm/wasmd/x/wasm/keeper/testdata"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func TestSimulationSequenceCarriesGenuineUploadsAndRunsEveryNativeEndBlock(t *testing.T) {
	app, parent := simulationFixture(t)
	owner, verifier := rujiraSimulationAddress("sequence-upload-owner"), rujiraSimulationAddress("sequence-verifier")
	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	oldID, _, err := permission.Create(parent, owner, testdata.HackatomContractWasm(), nil)
	require.NoError(t, err)
	init, err := json.Marshal(map[string]string{"verifier": owner.String(), "beneficiary": owner.String()})
	require.NoError(t, err)
	contract, _, err := permission.Instantiate(parent, oldID, owner, owner, init, "existing-sequence-contract", nil)
	require.NoError(t, err)
	pool := thorchain.NewPool()
	pool.Asset, pool.Status, pool.Decimals = common.BTCAsset, thortypes.PoolStatus_Available, 8
	pool.BalanceRune, pool.BalanceAsset, pool.LPUnits = cosmos.NewUint(100_000_000_000), cosmos.NewUint(100_000_000_000), cosmos.NewUint(100_000_000_000)
	require.NoError(t, app.ThorchainKeeper.SetPool(parent, pool))
	runeFunds := sdk.NewCoins(sdk.NewInt64Coin("rune", 1_000_000_000_000))
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, runeFunds))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToModule(parent, thortypes.ModuleName, thorchain.AsgardName, runeFunds))
	runeFunds = sdk.NewCoins(sdk.NewInt64Coin("rune", 100_000_100))
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, runeFunds))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(parent, thortypes.ModuleName, owner, runeFunds))
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	require.NoError(t, mgr.LoadManagerIfNecessary(parent))
	deposit := thortypes.NewMsgDeposit(common.Coins{common.NewCoin(common.RuneAsset(), cosmos.NewUint(20_000_000))}, "=:BTC-BTC:"+owner.String()+":0/1/1", owner)
	_, err = thorchain.NewDepositHandler(mgr).Run(parent, deposit)
	require.NoError(t, err)
	code := append(append([]byte(nil), testdata.HackatomContractWasm()...), []byte{0, 2, 1, 'x'}...)
	path := filepath.Join(t.TempDir(), "sequence-created.wasm")
	require.NoError(t, os.WriteFile(path, code, 0600))
	migrate, err := json.Marshal(map[string]string{"verifier": verifier.String()})
	require.NoError(t, err)
	first := SimulationRequest{
		Uploads:        []SimulationUpload{{Ref: "new_code", Uploader: owner.String(), WasmPath: path}},
		Instantiations: []SimulationInstantiation{{Ref: "deployed", Creator: owner.String(), WasmPath: path, Label: "new-sequence-instance", Salt: "sequence-seed", Msg: init, Funds: sdk.NewCoins(sdk.NewInt64Coin("rune", 42))}},
		Migrations:     []SimulationMigration{{Contract: contract.String(), CurrentCodeID: oldID, CodeRef: "new_code", Msg: migrate}},
		Balances:       []string{owner.String(), "$deployed"},
		AfterQueries:   []SimulationCall{{Contract: contract.String(), Msg: json.RawMessage(`{"verifier":{}}`)}},
	}
	second := SimulationRequest{
		Balances:     []string{owner.String(), "$deployed"},
		AfterQueries: []SimulationCall{{Contract: contract.String(), Msg: json.RawMessage(`{"verifier":{}}`)}, {Contract: "$deployed", Msg: json.RawMessage(`{"verifier":{}}`)}},
	}
	before := simulationStateDigest(app, parent)
	results, err := app.SimulateSequenceOnContext(parent, []SimulationRequest{first, second})
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.EqualValues(t, 101, results[0].ExecutionHeight)
	require.EqualValues(t, 102, results[1].ExecutionHeight)
	require.Len(t, results[0].QueueBefore, 1)
	require.Empty(t, results[0].QueueAfter, "the intervening real native EndBlock must run")
	require.Empty(t, results[1].QueueBefore)
	require.Positive(t, results[0].Balances[owner.String()].AmountOf("btc-btc").Sign())
	require.Equal(t, results[0].Balances[owner.String()], results[1].Balances[owner.String()])
	require.Equal(t, results[0].CodeRefs, results[1].CodeRefs)
	require.Equal(t, results[0].Aliases, results[1].Aliases)
	require.Contains(t, string(results[1].QueryResults[0]), verifier.String(), "later VM executes actual earlier migrated code")
	require.Contains(t, string(results[1].QueryResults[1]), owner.String(), "later VM executes actual newly instantiated code")
	require.Equal(t, "42", results[1].Balances[results[0].Aliases["$deployed"]].AmountOf("rune").String())
	require.Nil(t, app.WasmKeeper.GetCodeInfo(parent, results[0].CodeRefs["new_code"]))
	require.Equal(t, oldID, app.WasmKeeper.GetContractInfo(parent, contract).CodeID)
	require.Equal(t, before, simulationStateDigest(app, parent))
	second.ExecutionHeight = 103
	_, err = app.SimulateSequenceOnContext(parent, []SimulationRequest{first, second})
	require.ErrorContains(t, err, "next consecutive height")
	require.Equal(t, before, simulationStateDigest(app, parent))
	err = app.WasmKeeper.ImportSimulationCodes(parent, map[string][]byte{})
	require.ErrorContains(t, err, "private simulation context")
}

func TestSimulationSequenceEndpointRequiresExplicitEnablement(t *testing.T) {
	app, _ := simulationFixture(t)
	response, err := app.Query(t.Context(), &abci.RequestQuery{Path: SimulationSequencePath, Data: []byte(`{"steps":[{}]}`)})
	require.NoError(t, err)
	require.NotZero(t, response.Code)
	require.Contains(t, response.Log, "disabled")
}
