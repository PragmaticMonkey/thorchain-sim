package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/CosmWasm/wasmd/x/wasm/keeper/testdata"
	vmtypes "github.com/CosmWasm/wasmvm/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

func TestSimulationUploadedCodeMigrationUsesGenuineMetadata(t *testing.T) {
	app, parent := simulationFixture(t)
	owner, verifier, wrongAdmin := rujiraSimulationAddress("upload-owner"), rujiraSimulationAddress("new-verifier"), rujiraSimulationAddress("wrong-admin")
	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	oldID, _, err := permission.Create(parent, owner, testdata.HackatomContractWasm(), nil)
	require.NoError(t, err)
	init, err := json.Marshal(map[string]string{"verifier": owner.String(), "beneficiary": owner.String()})
	require.NoError(t, err)
	contract, _, err := permission.Instantiate(parent, oldID, owner, owner, init, "real-migration", nil)
	require.NoError(t, err)
	reflectID, _, err := permission.Create(parent, owner, testdata.ReflectContractWasm(), nil)
	require.NoError(t, err)
	reflector, _, err := permission.Instantiate(parent, reflectID, owner, nil, []byte(`{}`), "metadata-query", nil)
	require.NoError(t, err)
	funds := sdk.NewCoins(sdk.NewInt64Coin("rune", 42))
	require.NoError(t, app.BankKeeper.MintCoins(parent, thortypes.ModuleName, funds))
	require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(parent, thortypes.ModuleName, contract, funds))
	code := append(append([]byte(nil), testdata.HackatomContractWasm()...), []byte{0, 2, 1, 'x'}...)
	checksum := sha256.Sum256(code)
	path := filepath.Join(t.TempDir(), "actual-upload.wasm")
	require.NoError(t, os.WriteFile(path, code, 0600))
	migrate, err := json.Marshal(map[string]string{"verifier": verifier.String()})
	require.NoError(t, err)
	request := SimulationRequest{
		Uploads:    []SimulationUpload{{Ref: "candidate", Uploader: owner.String(), WasmPath: path}},
		Migrations: []SimulationMigration{{Contract: contract.String(), CurrentCodeID: oldID, CodeRef: "candidate", Msg: migrate}},
		Contract:   contract.String(), Msg: json.RawMessage(`{"verifier":{}}`), Balances: []string{contract.String()},
	}
	originalRequest, err := json.Marshal(request)
	require.NoError(t, err)
	before := simulationStateDigest(app, parent)
	result, err := app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	require.Empty(t, result.Overrides, "migration runs stored uploaded bytecode, without an address override")
	newID := result.CodeRefs["candidate"]
	require.Greater(t, newID, oldID)
	require.Contains(t, string(result.Data), verifier.String())
	require.Equal(t, funds, result.Balances[contract.String()])
	require.Len(t, result.Preparations, 2)
	require.Equal(t, "store_code", result.Preparations[0].Kind)
	require.Equal(t, "migrate", result.Preparations[1].Kind)
	require.Equal(t, hex.EncodeToString(checksum[:]), result.Preparations[0].Checksum)
	require.Equal(t, result.Preparations[0].Checksum, result.Preparations[1].Checksum)
	require.Equal(t, newID, result.Preparations[1].CodeID)
	require.Nil(t, app.WasmKeeper.GetCodeInfo(parent, newID))
	require.Equal(t, oldID, app.WasmKeeper.GetContractInfo(parent, contract).CodeID)
	require.Equal(t, before, simulationStateDigest(app, parent))
	afterRequest, err := json.Marshal(request)
	require.NoError(t, err)
	require.Equal(t, originalRequest, afterRequest)

	chainQuery := func(query *vmtypes.WasmQuery) json.RawMessage {
		encoded, err := json.Marshal(testdata.ReflectQueryMsg{Chain: &testdata.ChainQuery{Request: &vmtypes.QueryRequest{Wasm: query}}})
		require.NoError(t, err)
		return encoded
	}
	request.Contract = reflector.String()
	request.Msg = chainQuery(&vmtypes.WasmQuery{ContractInfo: &vmtypes.ContractInfoQuery{ContractAddr: contract.String()}})
	request.AfterQueries = []SimulationCall{{Contract: reflector.String(), Msg: chainQuery(&vmtypes.WasmQuery{CodeInfo: &vmtypes.CodeInfoQuery{CodeID: newID}})}}
	metadata, err := app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	require.Equal(t, newID, metadata.CodeRefs["candidate"])
	var chain testdata.ChainResponse
	require.NoError(t, json.Unmarshal(metadata.Data, &chain))
	var contractInfo vmtypes.ContractInfoResponse
	require.NoError(t, json.Unmarshal(chain.Data, &contractInfo))
	require.Equal(t, newID, contractInfo.CodeID, "ordinary WASM ContractInfo sees the migrated real code ID")
	require.NoError(t, json.Unmarshal(metadata.QueryResults[0], &chain))
	var codeInfo vmtypes.CodeInfoResponse
	require.NoError(t, json.Unmarshal(chain.Data, &codeInfo))
	require.Equal(t, newID, codeInfo.CodeID)
	require.Equal(t, checksum[:], []byte(codeInfo.Checksum), "ordinary WASM CodeInfo sees the genuine stored checksum")
	require.Equal(t, before, simulationStateDigest(app, parent))

	request.Migrations[0].Admin = wrongAdmin.String()
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "unauthorized")
	require.Equal(t, before, simulationStateDigest(app, parent))
	request.Migrations[0].Admin = ""
	request.Migrations[0].CodeRef = "missing"
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "unknown code_ref")
	require.Equal(t, before, simulationStateDigest(app, parent))
	request.Migrations[0].CodeRef = "candidate"
	request.Migrations[0].CodeID = newID
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "choose code_id or code_ref")
	require.Equal(t, before, simulationStateDigest(app, parent))
	request.Migrations[0].CodeID = 0
	request.Uploads = append(request.Uploads, request.Uploads[0])
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "duplicate upload ref")
	require.Equal(t, before, simulationStateDigest(app, parent))
	request.Uploads = request.Uploads[:1]
	app.ThorchainKeeper.SetMimir(parent, "HaltWasmGlobal", 1)
	halted := simulationStateDigest(app, parent)
	_, err = app.SimulateOnContext(parent, false, request)
	require.ErrorContains(t, err, "wasm halted")
	require.Equal(t, halted, simulationStateDigest(app, parent))
	request.PolicyOverrides = []SimulationPolicyOverride{{Mimir: "HaltWasmGlobal", Value: 0, Reason: "Explicit local-only hypothetical governance unhalt"}}
	_, err = app.SimulateOnContext(parent, false, request)
	require.NoError(t, err)
	require.Equal(t, halted, simulationStateDigest(app, parent))
}
