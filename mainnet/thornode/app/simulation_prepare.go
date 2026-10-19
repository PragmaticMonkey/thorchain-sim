package app

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
)

// SimulationPolicyOverride is a declared counterfactual, never governance authority.
type SimulationPolicyOverride struct {
	Mimir  string `json:"mimir"`
	Value  int64  `json:"value"`
	Reason string `json:"reason"`
}
type SimulationPolicyChange struct {
	SimulationPolicyOverride
	OriginalValue int64 `json:"original_value"`
}

// SimulationUpload stores code with the actual native authorization checks.
// References select genuine newly stored CodeInfo; they never replace metadata.
type SimulationUpload struct {
	Ref      string `json:"ref"`
	Uploader string `json:"uploader"`
	WasmPath string `json:"wasm_path"`
}

// SimulationInstantiation uses real upload and Instantiate2 keeper paths.
// Uploaded bytes and every resulting account/code/storage write are discarded.
type SimulationInstantiation struct {
	Ref      string          `json:"ref"`
	Creator  string          `json:"creator"`
	Uploader string          `json:"uploader,omitempty"`
	Admin    string          `json:"admin,omitempty"`
	CodeID   uint64          `json:"code_id,omitempty"`
	WasmPath string          `json:"wasm_path,omitempty"`
	Label    string          `json:"label"`
	Salt     string          `json:"salt"`
	FixMsg   bool            `json:"fix_msg,omitempty"`
	Msg      json.RawMessage `json:"msg"`
	Funds    sdk.Coins       `json:"funds,omitempty"`
}
type SimulationTransfer struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	Amount sdk.Coins `json:"amount"`
}

// JSON aliases are exact string substitutions, never source-code interpolation.
// Unknown aliases fail instead of becoming unchecked addresses.
func simulationResolveJSON(input json.RawMessage, aliases map[string]string) (json.RawMessage, error) {
	if len(aliases) == 0 || len(input) == 0 {
		return input, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	changed := false
	var visit func(any) (any, error)
	visit = func(v any) (any, error) {
		switch item := v.(type) {
		case string:
			if strings.HasPrefix(item, "$") {
				address, ok := aliases[item]
				if !ok {
					return nil, fmt.Errorf("unknown simulation alias %s", item)
				}
				changed = true
				return address, nil
			}
		case []any:
			for i, child := range item {
				next, err := visit(child)
				if err != nil {
					return nil, err
				}
				item[i] = next
			}
		case map[string]any:
			for key, child := range item {
				next, err := visit(child)
				if err != nil {
					return nil, err
				}
				item[key] = next
			}
		}
		return v, nil
	}
	value, err := visit(value)
	if err != nil {
		return nil, err
	}
	if !changed {
		return input, nil
	}
	return json.Marshal(value)
}
func simulationResolveAddress(value string, aliases map[string]string) (string, error) {
	if !strings.HasPrefix(value, "$") {
		return value, nil
	}
	resolved, ok := aliases[value]
	if !ok {
		return "", fmt.Errorf("unknown simulation alias %s", value)
	}
	return resolved, nil
}
func simulationResolveRequest(request SimulationRequest, aliases map[string]string) (SimulationRequest, error) {
	var err error
	request.Migrations = append([]SimulationMigration(nil), request.Migrations...)
	request.Sudos = append([]SimulationCall(nil), request.Sudos...)
	request.Executions = append([]SimulationCall(nil), request.Executions...)
	request.Schedules = append([]SimulationCall(nil), request.Schedules...)
	request.AfterQueries = append([]SimulationCall(nil), request.AfterQueries...)
	request.Balances = append([]string(nil), request.Balances...)
	request.Contract, err = simulationResolveAddress(request.Contract, aliases)
	if err != nil {
		return request, err
	}
	request.Msg, err = simulationResolveJSON(request.Msg, aliases)
	if err != nil {
		return request, err
	}
	for i := range request.Migrations {
		migration := &request.Migrations[i]
		migration.Contract, err = simulationResolveAddress(migration.Contract, aliases)
		if err != nil {
			return request, err
		}
		migration.Admin, err = simulationResolveAddress(migration.Admin, aliases)
		if err != nil {
			return request, err
		}
		migration.Msg, err = simulationResolveJSON(migration.Msg, aliases)
		if err != nil {
			return request, err
		}
	}
	for _, calls := range [][]SimulationCall{request.Sudos, request.Executions, request.Schedules, request.AfterQueries} {
		for i := range calls {
			calls[i].Contract, err = simulationResolveAddress(calls[i].Contract, aliases)
			if err != nil {
				return request, err
			}
			calls[i].Sender, err = simulationResolveAddress(calls[i].Sender, aliases)
			if err != nil {
				return request, err
			}
			calls[i].Msg, err = simulationResolveJSON(calls[i].Msg, aliases)
			if err != nil {
				return request, err
			}
		}
	}
	for i, value := range request.Balances {
		request.Balances[i], err = simulationResolveAddress(value, aliases)
		if err != nil {
			return request, err
		}
	}
	return request, nil
}

func (app *THORChainApp) prepareSimulationInstances(ctx sdk.Context, manager thorchain.Manager, request SimulationRequest, result *SimulationResult) (SimulationRequest, error) {
	for index, policy := range request.PolicyOverrides {
		if policy.Mimir != "HaltWasmGlobal" || strings.TrimSpace(policy.Reason) == "" {
			return request, fmt.Errorf("only an explicitly explained HaltWasmGlobal counterfactual policy override is supported")
		}
		if index > 0 {
			return request, fmt.Errorf("duplicate policy override")
		}
		original, err := app.ThorchainKeeper.GetMimir(ctx, policy.Mimir)
		if err != nil {
			return request, err
		}
		app.ThorchainKeeper.SetMimir(ctx, policy.Mimir, policy.Value)
		result.PolicyOverrides = append(result.PolicyOverrides, SimulationPolicyChange{SimulationPolicyOverride: policy, OriginalValue: original})
	}
	aliases := maps.Clone(result.Aliases)
	if aliases == nil {
		aliases = map[string]string{}
	}
	uploads := map[string][]byte{}
	// Read every local file before preparation, preserving immutable bytes across
	// uploads and instantiations that reference the same path.
	readCode := func(path string) error {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("wasm_path must be absolute")
		}
		if _, exists := uploads[path]; exists {
			return nil
		}
		if len(uploads)+len(result.Overrides) >= 16 {
			return fmt.Errorf("at most 16 local code files per request")
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		code, readErr := io.ReadAll(io.LimitReader(file, int64(wasmtypes.MaxWasmSize)+1))
		closeErr := file.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(code) > wasmtypes.MaxWasmSize {
			return fmt.Errorf("upload exceeds maximum WASM size")
		}
		uploads[path] = code
		return nil
	}
	for _, upload := range request.Uploads {
		if err := readCode(upload.WasmPath); err != nil {
			return request, err
		}
	}
	for _, instance := range request.Instantiations {
		if (instance.CodeID == 0) == (instance.WasmPath == "") {
			return request, fmt.Errorf("instantiate %s: choose exactly one code_id or wasm_path", instance.Ref)
		}
		if instance.WasmPath != "" {
			if err := readCode(instance.WasmPath); err != nil {
				return request, err
			}
		}
	}
	permission := manager.WasmManager()
	codeRefs := maps.Clone(result.CodeRefs)
	if codeRefs == nil {
		codeRefs = map[string]uint64{}
	}
	for index, upload := range request.Uploads {
		if upload.Ref == "" || strings.ContainsAny(upload.Ref, "$:/ \t\r\n") {
			return request, fmt.Errorf("upload ref must be a nonempty simple name")
		}
		if _, exists := codeRefs[upload.Ref]; exists {
			return request, fmt.Errorf("duplicate upload ref %s", upload.Ref)
		}
		uploader, err := sdk.AccAddressFromBech32(upload.Uploader)
		if err != nil {
			return request, err
		}
		store := wasmtypes.MsgStoreCode{Sender: upload.Uploader, WASMByteCode: uploads[upload.WasmPath]}
		if err = store.ValidateBasic(); err != nil {
			return request, err
		}
		before := ctx.GasMeter().GasConsumed()
		codeID, checksum, err := permission.StoreCode(wasmtypes.WithTXCounter(ctx, uint32(index)), uploader, store.WASMByteCode)
		if err != nil {
			return request, fmt.Errorf("store_code %s: %w", upload.Ref, err)
		}
		codeRefs[upload.Ref] = codeID
		result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "store_code", Ref: upload.Ref, From: upload.Uploader, CodeID: codeID, Path: upload.WasmPath, Checksum: hex.EncodeToString(checksum), GasUsed: ctx.GasMeter().GasConsumed() - before})
	}
	result.CodeRefs = codeRefs
	for index, instance := range request.Instantiations {
		if instance.Ref == "" || strings.ContainsAny(instance.Ref, "$:/ ") {
			return request, fmt.Errorf("instantiate ref must be a nonempty simple name")
		}
		alias := "$" + instance.Ref
		if _, exists := aliases[alias]; exists {
			return request, fmt.Errorf("duplicate simulation ref %s", instance.Ref)
		}
		creatorString, err := simulationResolveAddress(instance.Creator, aliases)
		if err != nil {
			return request, err
		}
		creator, err := sdk.AccAddressFromBech32(creatorString)
		if err != nil {
			return request, err
		}
		adminString, err := simulationResolveAddress(instance.Admin, aliases)
		if err != nil {
			return request, err
		}
		var admin sdk.AccAddress
		if adminString != "" {
			admin, err = sdk.AccAddressFromBech32(adminString)
			if err != nil {
				return request, err
			}
		}
		prepCtx := wasmtypes.WithTXCounter(ctx, uint32(len(request.Uploads)+index))
		codeID := instance.CodeID
		if instance.WasmPath != "" {
			uploaderString := instance.Uploader
			if uploaderString == "" {
				uploaderString = creatorString
			}
			uploaderString, err = simulationResolveAddress(uploaderString, aliases)
			if err != nil {
				return request, err
			}
			uploader, err := sdk.AccAddressFromBech32(uploaderString)
			if err != nil {
				return request, err
			}
			store := wasmtypes.MsgStoreCode{Sender: uploaderString, WASMByteCode: uploads[instance.WasmPath]}
			if err = store.ValidateBasic(); err != nil {
				return request, err
			}
			gas := ctx.GasMeter().GasConsumed()
			var checksum []byte
			codeID, checksum, err = permission.StoreCode(prepCtx, uploader, store.WASMByteCode)
			if err != nil {
				return request, fmt.Errorf("store_code %s: %w", instance.Ref, err)
			}
			result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "store_code", Ref: instance.Ref, From: uploaderString, CodeID: codeID, Path: instance.WasmPath, Checksum: hex.EncodeToString(checksum), GasUsed: ctx.GasMeter().GasConsumed() - gas})
		}
		msg, err := simulationResolveJSON(instance.Msg, aliases)
		if err != nil {
			return request, err
		}
		instantiate := wasmtypes.MsgInstantiateContract2{Sender: creatorString, Admin: adminString, CodeID: codeID, Label: instance.Label, Salt: []byte(instance.Salt), FixMsg: instance.FixMsg, Msg: wasmtypes.RawContractMessage(msg), Funds: instance.Funds}
		if err = instantiate.ValidateBasic(); err != nil {
			return request, err
		}
		gas := ctx.GasMeter().GasConsumed()
		address, data, err := permission.InstantiateContract2(prepCtx, codeID, creator, admin, msg, instance.Label, instance.Funds, []byte(instance.Salt), instance.FixMsg)
		if err != nil {
			return request, fmt.Errorf("instantiate2 %s: %w", instance.Ref, err)
		}
		aliases[alias] = address.String()
		result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "instantiate2", Ref: instance.Ref, From: creatorString, Contract: address.String(), Admin: adminString, CodeID: codeID, Amount: instance.Funds, GasUsed: ctx.GasMeter().GasConsumed() - gas, Data: data})
	}
	result.Aliases = aliases
	for index, transfer := range request.Transfers {
		from, err := simulationResolveAddress(transfer.From, aliases)
		if err != nil {
			return request, err
		}
		to, err := simulationResolveAddress(transfer.To, aliases)
		if err != nil {
			return request, err
		}
		msg := &banktypes.MsgSend{FromAddress: from, ToAddress: to, Amount: transfer.Amount}
		gas := ctx.GasMeter().GasConsumed()
		// The actual native send handler checks coin validity, module restrictions,
		// chain halt and source balances. It cannot mint or forgive any debt.
		_, err = thorchain.NewSendHandler(manager).Run(wasmtypes.WithTXCounter(ctx, uint32(len(request.Uploads)+len(request.Instantiations)+index)), msg)
		if err != nil {
			return request, fmt.Errorf("transfer %d: %w", index, err)
		}
		result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "transfer", From: from, Contract: to, Amount: transfer.Amount, GasUsed: ctx.GasMeter().GasConsumed() - gas})
	}
	return simulationResolveRequest(request, aliases)
}
