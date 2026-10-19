package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"cosmossdk.io/log"
	storetypes "cosmossdk.io/store/types"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	schedulertypes "gitlab.com/thorchain/thornode/v3/x/scheduler/types"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const SimulationQueryPath = "/rujira.sim/v1/query"
const SimulationEndBlockPath = "/rujira.sim/v1/endblock"
const SimulationSequencePath = "/rujira.sim/v1/sequence"

type SimulationSequenceRequest struct {
	Steps []SimulationRequest `json:"steps"`
}
type SimulationSequenceResult struct {
	SnapshotHeight int64               `json:"snapshot_height"`
	Steps          []*SimulationResult `json:"steps"`
}
type simulationSequenceState struct {
	codes    map[string][]byte
	aliases  map[string]string
	codeRefs map[string]uint64
}

// SimulationCall injects a contract call into discarded state. Sender authorization
// is intentionally selected by the caller; this does not broadcast a transaction.
type SimulationCall struct {
	Contract string          `json:"contract"`
	Sender   string          `json:"sender,omitempty"`
	Msg      json.RawMessage `json:"msg"`
	Funds    sdk.Coins       `json:"funds,omitempty"`
}

// SimulationMigration preserves native admin/code permissions. CodeRef selects
// a genuine code upload from this discarded request; overrides remain separate.
type SimulationMigration struct {
	Contract      string          `json:"contract"`
	Admin         string          `json:"admin,omitempty"`
	CurrentCodeID uint64          `json:"current_code_id,omitempty"`
	CodeID        uint64          `json:"code_id,omitempty"`
	CodeRef       string          `json:"code_ref,omitempty"`
	Msg           json.RawMessage `json:"msg"`
}
type SimulationPreparationResult struct {
	Ref           string    `json:"ref,omitempty"`
	From          string    `json:"from,omitempty"`
	Path          string    `json:"path,omitempty"`
	Checksum      string    `json:"checksum,omitempty"`
	Amount        sdk.Coins `json:"amount,omitempty"`
	Kind          string    `json:"kind"`
	Contract      string    `json:"contract"`
	Admin         string    `json:"admin,omitempty"`
	CurrentCodeID uint64    `json:"current_code_id,omitempty"`
	CodeID        uint64    `json:"code_id,omitempty"`
	GasUsed       uint64    `json:"gas_used"`
	Data          []byte    `json:"data,omitempty"`
}
type SimulationNativeProbe struct {
	Path string `json:"path"`
	Data []byte `json:"data,omitempty"`
}
type SimulationNativeProbeResult struct {
	SimulationNativeProbe
	Response []byte `json:"response,omitempty"`
	Error    string `json:"error,omitempty"`
	GasUsed  uint64 `json:"gas_used"`
}
type SimulationRequest struct {
	Uploads         []SimulationUpload         `json:"uploads,omitempty"`
	NativeProbes    []SimulationNativeProbe    `json:"native_probes,omitempty"`
	PolicyOverrides []SimulationPolicyOverride `json:"policy_overrides,omitempty"`
	Instantiations  []SimulationInstantiation  `json:"instantiations,omitempty"`
	Transfers       []SimulationTransfer       `json:"transfers,omitempty"`
	Migrations      []SimulationMigration      `json:"migrations,omitempty"`
	Sudos           []SimulationCall           `json:"sudos,omitempty"`
	Overrides       []string                   `json:"overrides,omitempty"`
	Contract        string                     `json:"contract,omitempty"`
	Msg             json.RawMessage            `json:"msg,omitempty"`
	ScheduleHeight  *int64                     `json:"schedule_height,omitempty"`
	ExecutionHeight int64                      `json:"execution_height,omitempty"`
	BlockTime       *time.Time                 `json:"block_time,omitempty"`
	GasLimit        uint64                     `json:"gas_limit,omitempty"`
	Executions      []SimulationCall           `json:"executions,omitempty"`
	Schedules       []SimulationCall           `json:"schedules,omitempty"`
	AfterQueries    []SimulationCall           `json:"after_queries,omitempty"`
	Balances        []string                   `json:"balances,omitempty"`
}
type SimulationResult struct {
	CodeRefs           map[string]uint64                       `json:"code_refs,omitempty"`
	NativeProbeResults []SimulationNativeProbeResult           `json:"native_probe_results,omitempty"`
	NativeQueries      []wasmkeeper.SimulationNativeQueryTrace `json:"native_queries,omitempty"`
	PolicyOverrides    []SimulationPolicyChange                `json:"policy_overrides,omitempty"`
	Aliases            map[string]string                       `json:"aliases,omitempty"`
	WasmCalls          []wasmkeeper.SimulationCallTrace        `json:"wasm_calls,omitempty"`
	PreparationGasUsed uint64                                  `json:"preparation_gas_used"`
	PreparationEvents  sdk.Events                              `json:"preparation_events,omitempty"`
	Preparations       []SimulationPreparationResult           `json:"preparations,omitempty"`
	NativeGasUsed      uint64                                  `json:"native_gas_used"`
	ScheduledGasUsed   uint64                                  `json:"scheduled_gas_used"`
	Scheduled          []schedulertypes.SimulationExecution    `json:"scheduled,omitempty"`
	Diagnostics        string                                  `json:"diagnostics,omitempty"`
	SnapshotHeight     int64                                   `json:"snapshot_height"`
	ExecutionHeight    int64                                   `json:"execution_height"`
	BlockTime          time.Time                               `json:"block_time"`
	Overrides          []wasmkeeper.SimulationCode             `json:"overrides"`
	Data               json.RawMessage                         `json:"data,omitempty"`
	QueryResults       []json.RawMessage                       `json:"query_results,omitempty"`
	Events             sdk.Events                              `json:"events"`
	QueueBefore        []*thortypes.MsgSwap                    `json:"queue_before,omitempty"`
	QueueAfter         []*thortypes.MsgSwap                    `json:"queue_after,omitempty"`
	Balances           map[string]sdk.Coins                    `json:"balances,omitempty"`
	GasUsed            uint64                                  `json:"gas_used"`
	PrepareNanos       int64                                   `json:"prepare_nanos"`
	ExecutionNanos     int64                                   `json:"execution_nanos"`
}

// Query adds only explicitly enabled developer endpoints. Every normal query
// and every consensus entrypoint retains the upstream path.
func (app *THORChainApp) Query(c context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path != SimulationQueryPath && req.Path != SimulationEndBlockPath && req.Path != SimulationSequencePath {
		return app.BaseApp.Query(c, req)
	}
	if !app.simulationEnabled {
		return &abci.ResponseQuery{Code: 1, Log: "simulation queries disabled; start with --sim-enable"}, nil
	}
	app.simulationMu.Lock()
	defer app.simulationMu.Unlock()
	result, height, err := app.simulationQuery(req)
	if err != nil {
		return &abci.ResponseQuery{Code: 1, Log: err.Error(), Height: req.Height}, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &abci.ResponseQuery{Value: encoded, Height: height}, nil
}

func (app *THORChainApp) simulationQuery(req *abci.RequestQuery) (result any, height int64, err error) {
	height = req.Height
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			err = fmt.Errorf("simulation panic: %v", recovered)
		}
	}()
	if len(req.Data) > 1<<20 {
		return nil, height, fmt.Errorf("simulation request exceeds 1 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(req.Data))
	decoder.DisallowUnknownFields()
	var single SimulationRequest
	var sequence SimulationSequenceRequest
	if req.Path == SimulationSequencePath {
		err = decoder.Decode(&sequence)
	} else {
		err = decoder.Decode(&single)
	}
	if err != nil {
		return nil, height, err
	}
	ctx, err := app.CreateQueryContext(req.Height, false)
	if err != nil {
		return nil, height, err
	}
	height = ctx.BlockHeight()
	if req.Path == SimulationSequencePath {
		steps, err := app.SimulateSequenceOnContext(ctx, sequence.Steps)
		return &SimulationSequenceResult{SnapshotHeight: height, Steps: steps}, height, err
	}
	result, err = app.SimulateOnContext(ctx, req.Path == SimulationEndBlockPath, single)
	return result, height, err
}

// SimulateOnContext runs real message/scheduler/EndBlock handlers on a disposable
// cache and fresh native managers. It never writes the parent cache or commits.
// It deliberately does NOT set THORChain's CtxSimulationMode, which changes queue
// discovery and settlement. This is an EndBlock scenario, not signed-tx replay.
func (app *THORChainApp) SimulateOnContext(parent sdk.Context, endBlock bool, request SimulationRequest) (*SimulationResult, error) {
	return app.simulateOnContext(parent, endBlock, request, false, nil)
}

// SimulateSequenceOnContext commits each scenario only into one outer cache,
// then discards that cache. It models later-height reconciliation without
// committing any application state or broadcasting any selected execution.
func (app *THORChainApp) SimulateSequenceOnContext(parent sdk.Context, requests []SimulationRequest) ([]*SimulationResult, error) {
	if len(requests) == 0 || len(requests) > 100 {
		return nil, fmt.Errorf("sequence requires 1..100 EndBlocks")
	}
	sequence, _ := parent.CacheContext()
	results := make([]*SimulationResult, 0, len(requests))
	replay := &simulationSequenceState{codes: map[string][]byte{}}
	for index, request := range requests {
		if request.ExecutionHeight != 0 && request.ExecutionHeight != sequence.BlockHeight()+1 {
			return nil, fmt.Errorf("sequence step %d must execute the next consecutive height", index)
		}
		if request.BlockTime != nil && !request.BlockTime.After(sequence.BlockTime()) {
			return nil, fmt.Errorf("sequence step %d block time must advance", index)
		}
		result, err := app.simulateOnContext(sequence, true, request, true, replay)
		if err != nil {
			return nil, fmt.Errorf("sequence step %d: %w", index, err)
		}
		results = append(results, result)
		sequence = sequence.WithBlockHeight(result.ExecutionHeight).WithBlockTime(result.BlockTime)
	}
	return results, nil
}

func (app *THORChainApp) simulateOnContext(parent sdk.Context, endBlock bool, request SimulationRequest, retainInParentCache bool, replay *simulationSequenceState) (*SimulationResult, error) {
	prepareStart := time.Now()
	ctx, commit := parent.CacheContext()
	diagnostics := simulationLog{remaining: 256 << 10}
	ctx = ctx.WithEventManager(sdk.NewEventManager()).WithLogger(log.NewLogger(&diagnostics)).WithIsCheckTx(false).WithExecMode(sdk.ExecModeFinalize)
	snapshotHeight := ctx.BlockHeight()
	if endBlock {
		height := request.ExecutionHeight
		if height == 0 {
			height = snapshotHeight + 1
		}
		if height < snapshotHeight {
			return nil, fmt.Errorf("execution height cannot precede snapshot height")
		}
		ctx = ctx.WithBlockHeight(height)
		if request.BlockTime == nil {
			ctx = ctx.WithBlockTime(ctx.BlockTime().Add(time.Duration(height-snapshotHeight) * 6 * time.Second))
		}
	}
	if request.BlockTime != nil {
		ctx = ctx.WithBlockTime(request.BlockTime.UTC())
	}
	gasLimit := request.GasLimit
	if gasLimit == 0 {
		gasLimit = 100_000_000
	}
	if gasLimit > 1_000_000_000 {
		return nil, fmt.Errorf("simulation gas limit exceeds 1 billion SDK gas")
	}
	ctx = ctx.WithGasMeter(storetypes.NewGasMeter(gasLimit)).WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
	specs := append([]string(nil), request.Overrides...)
	for _, call := range append(append(append([]SimulationCall{{Contract: request.Contract}}, request.Executions...), request.Schedules...), request.AfterQueries...) {
		if call.Contract == "" {
			continue
		}
		_, path, err := wasmkeeper.ParseSimulationContract(call.Contract)
		if err != nil {
			return nil, err
		}
		if path != "" {
			specs = append(specs, call.Contract)
		}
	}
	if len(request.Uploads)+len(request.Migrations)+len(request.Sudos)+len(request.Instantiations)+len(request.Transfers)+len(request.PolicyOverrides) > 64 {
		return nil, fmt.Errorf("at most 64 preparation actions per request")
	}
	for _, migration := range request.Migrations {
		_, path, err := wasmkeeper.ParseSimulationContract(migration.Contract)
		if err != nil {
			return nil, err
		}
		if path != "" {
			specs = append(specs, migration.Contract)
		}
	}
	for _, sudo := range request.Sudos {
		_, path, err := wasmkeeper.ParseSimulationContract(sudo.Contract)
		if err != nil {
			return nil, err
		}
		if path != "" {
			specs = append(specs, sudo.Contract)
		}
	}
	var manifest []wasmkeeper.SimulationCode
	var cleanup func()
	var err error
	ctx, manifest, cleanup, err = app.WasmKeeper.NewSimulationContext(ctx, specs, app.simulationCacheDir)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if replay != nil {
		if err := app.WasmKeeper.ImportSimulationCodes(ctx, replay.codes); err != nil {
			return nil, err
		}
	}
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	if err := mgr.LoadManagerIfNecessary(ctx); err != nil {
		return nil, err
	}
	mgr.GasMgr().BeginBlock()
	ctx = thorchain.WithSimulationManager(ctx, mgr)
	result := &SimulationResult{SnapshotHeight: snapshotHeight, ExecutionHeight: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), Overrides: manifest}
	if replay != nil {
		result.Aliases = maps.Clone(replay.aliases)
		result.CodeRefs = maps.Clone(replay.codeRefs)
	}
	ctx = schedulertypes.WithSimulationObserver(ctx, func(execution schedulertypes.SimulationExecution) {
		result.Scheduled = append(result.Scheduled, execution)
	})
	nativeModule := thorchain.NewAppModule(mgr, false, true)
	query := thorchain.NewQueryServerImpl(mgr, app.txConfig, cosmos.KeybaseStore{})
	if endBlock {
		before, err := query.SwapQueue(ctx, &thortypes.QuerySwapQueueRequest{})
		if err != nil {
			return nil, err
		}
		result.QueueBefore = before.SwapQueue
	}
	request, err = app.prepareSimulationInstances(ctx, mgr, request, result)
	if err != nil {
		return nil, err
	}
	permission := mgr.WasmManager()
	for index, migration := range request.Migrations {
		address, err := simulationAddress(migration.Contract)
		if err != nil {
			return nil, err
		}
		info := app.WasmKeeper.GetContractInfo(ctx, address)
		if info == nil {
			return nil, fmt.Errorf("migration %d: contract not found", index)
		}
		if migration.CurrentCodeID != 0 && migration.CurrentCodeID != info.CodeID {
			return nil, fmt.Errorf("migration %d: current code ID is %d, expected %d", index, info.CodeID, migration.CurrentCodeID)
		}
		admin := migration.Admin
		if admin == "" {
			admin = info.Admin
		}
		if admin == "" {
			return nil, fmt.Errorf("migration %d: contract has no admin", index)
		}
		caller, err := sdk.AccAddressFromBech32(admin)
		if err != nil {
			return nil, err
		}
		codeID := migration.CodeID
		if migration.CodeRef != "" {
			if codeID != 0 {
				return nil, fmt.Errorf("migration %d: choose code_id or code_ref", index)
			}
			var found bool
			codeID, found = result.CodeRefs[migration.CodeRef]
			if !found {
				return nil, fmt.Errorf("migration %d: unknown code_ref %s", index, migration.CodeRef)
			}
		}
		if codeID == 0 {
			codeID = info.CodeID
		}
		gasBefore := ctx.GasMeter().GasConsumed()
		data, err := permission.MigrateContract(wasmtypes.WithTXCounter(ctx, uint32(index)), address, caller, codeID, migration.Msg)
		if err != nil {
			return nil, fmt.Errorf("migration %d (%s): %w", index, address, err)
		}
		codeInfo := app.WasmKeeper.GetCodeInfo(ctx, codeID)
		result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "migrate", Ref: migration.CodeRef, Contract: address.String(), Admin: admin, CurrentCodeID: info.CodeID, CodeID: codeID, Checksum: hex.EncodeToString(codeInfo.CodeHash), GasUsed: ctx.GasMeter().GasConsumed() - gasBefore, Data: data})
	}
	for index, sudo := range request.Sudos {
		if sudo.Sender != "" || len(sudo.Funds) != 0 {
			return nil, fmt.Errorf("sudo preparation has no sender or funds")
		}
		address, err := simulationAddress(sudo.Contract)
		if err != nil {
			return nil, err
		}
		gasBefore := ctx.GasMeter().GasConsumed()
		info := app.WasmKeeper.GetContractInfo(ctx, address)
		if info == nil || info.Admin == "" {
			return nil, fmt.Errorf("sudo preparation requires an existing contract admin")
		}
		admin, err := sdk.AccAddressFromBech32(info.Admin)
		if err != nil {
			return nil, err
		}
		data, err := permission.SudoContract(wasmtypes.WithTXCounter(ctx, uint32(len(request.Migrations)+index)), address, admin, sudo.Msg)
		if err != nil {
			return nil, fmt.Errorf("sudo %d (%s): %w", index, address, err)
		}
		result.Preparations = append(result.Preparations, SimulationPreparationResult{Kind: "sudo", Contract: address.String(), Admin: info.Admin, GasUsed: ctx.GasMeter().GasConsumed() - gasBefore, Data: data})
	}
	result.PreparationGasUsed = ctx.GasMeter().GasConsumed()
	result.PreparationEvents = append(sdk.Events(nil), ctx.EventManager().Events()...)
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	result.PrepareNanos = time.Since(prepareStart).Nanoseconds()
	executionStart := time.Now()
	gasBefore := ctx.GasMeter().GasConsumed()
	if !endBlock {
		address, err := simulationAddress(request.Contract)
		if err != nil {
			return nil, err
		}
		if len(request.NativeProbes) > 64 {
			return nil, fmt.Errorf("at most 64 native query probes")
		}
		if len(request.NativeProbes) > 0 {
			for _, probe := range request.NativeProbes {
				before := ctx.GasMeter().GasConsumed()
				data, queryErr := app.WasmKeeper.SimulationGRPCQuery(ctx, address, probe.Path, probe.Data)
				observation := SimulationNativeProbeResult{SimulationNativeProbe: probe, Response: data, GasUsed: ctx.GasMeter().GasConsumed() - before}
				if queryErr != nil {
					observation.Error = queryErr.Error()
				}
				result.NativeProbeResults = append(result.NativeProbeResults, observation)
			}
		} else {
			result.Data, err = app.WasmKeeper.QuerySmart(ctx, address, request.Msg)
			if err != nil {
				return nil, err
			}
		}
	} else {
		if len(request.NativeProbes) > 0 {
			return nil, fmt.Errorf("native probes require the simulation-query endpoint")
		}
		for i, call := range request.Executions {
			address, err := simulationAddress(call.Contract)
			if err != nil {
				return nil, err
			}
			sender, err := sdk.AccAddressFromBech32(call.Sender)
			if err != nil {
				return nil, err
			}
			// A transient tx counter models transaction-context contract calls;
			// scheduler execution below uses the original context without it.
			execCtx := wasmtypes.WithTXCounter(ctx, uint32(i))
			_, err = mgr.WasmManager().ExecuteContract(execCtx, address, sender, call.Msg, call.Funds)
			if err != nil {
				return nil, fmt.Errorf("pre-EndBlock execution %d: %w", i, err)
			}
		}
		for _, call := range request.Schedules {
			address, err := simulationAddress(call.Contract)
			if err != nil {
				return nil, err
			}
			if len(call.Funds) != 0 {
				return nil, fmt.Errorf("scheduled calls cannot carry funds")
			}
			scheduleHeight := snapshotHeight
			if request.ScheduleHeight != nil {
				scheduleHeight = *request.ScheduleHeight
			}
			if scheduleHeight >= ctx.BlockHeight() {
				return nil, fmt.Errorf("mainnet schedule_height must precede execution_height")
			}
			if err := app.SchedulerKeeper.AddMsg(ctx.WithBlockHeight(scheduleHeight), schedulertypes.MsgScheduleExecuteContract{Sender: address.String(), After: 0, Msg: call.Msg}); err != nil {
				return nil, err
			}
		}
		// Copy the manager registry, replacing only native ephemeral managers.
		// Native routed calls/queries select that same instance through context.
		manager := *app.ModuleManager
		manager.Modules = make(map[string]any, len(app.ModuleManager.Modules))
		for name, module := range app.ModuleManager.Modules {
			manager.Modules[name] = module
		}
		manager.Modules[thortypes.ModuleName] = nativeModule
		endBlockResult, err := manager.EndBlock(ctx)
		if err != nil {
			return nil, err
		}
		// ModuleManager uses its own event manager; retain its returned events.
		for _, event := range endBlockResult.Events {
			ctx.EventManager().EmitEvent(sdk.Event(event))
		}
		after, err := query.SwapQueue(ctx, &thortypes.QuerySwapQueueRequest{})
		if err != nil {
			return nil, err
		}
		result.QueueAfter = after.SwapQueue
	}
	result.ExecutionNanos = time.Since(executionStart).Nanoseconds()
	result.NativeGasUsed = ctx.GasMeter().GasConsumed() - gasBefore
	for _, execution := range result.Scheduled {
		result.ScheduledGasUsed += execution.GasUsed
	}
	result.GasUsed = result.NativeGasUsed + result.ScheduledGasUsed
	for _, call := range request.AfterQueries {
		address, err := simulationAddress(call.Contract)
		if err != nil {
			return nil, err
		}
		data, err := app.WasmKeeper.QuerySmart(ctx, address, call.Msg)
		if err != nil {
			return nil, err
		}
		result.QueryResults = append(result.QueryResults, json.RawMessage(data))
	}
	result.Balances = make(map[string]sdk.Coins, len(request.Balances))
	for _, address := range request.Balances {
		parsed, err := sdk.AccAddressFromBech32(address)
		if err != nil {
			return nil, err
		}
		result.Balances[address] = app.BankKeeper.GetAllBalances(ctx, parsed)
	}
	result.NativeQueries = app.WasmKeeper.SimulationNativeTrace(ctx)
	result.WasmCalls = app.WasmKeeper.SimulationTrace(ctx)
	result.Diagnostics = diagnostics.String()
	result.Events = ctx.EventManager().Events()
	if retainInParentCache {
		for checksum, code := range app.WasmKeeper.CreatedSimulationCodes(ctx) {
			replay.codes[checksum] = code
		}
		if len(replay.codes) > 16 {
			return nil, fmt.Errorf("sequence exceeds 16 distinct uploaded code checksums")
		}
		replay.aliases = maps.Clone(result.Aliases)
		replay.codeRefs = maps.Clone(result.CodeRefs)
		commit()
	}
	return result, nil
}

// Discard excess diagnostics without changing the handlers' logging behavior.
type simulationLog struct {
	bytes.Buffer
	remaining int
}

func (b *simulationLog) Write(data []byte) (int, error) {
	length := len(data)
	if len(data) > b.remaining {
		data = data[:b.remaining]
	}
	_, _ = b.Buffer.Write(data)
	b.remaining -= len(data)
	return length, nil
}

func simulationAddress(spec string) (sdk.AccAddress, error) {
	address, _, err := wasmkeeper.ParseSimulationContract(spec)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(address)
}
