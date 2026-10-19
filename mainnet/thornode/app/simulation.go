package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// SimulationCall injects a contract call into discarded state. Sender authorization
// is intentionally selected by the caller; this does not broadcast a transaction.
type SimulationCall struct {
	Contract string          `json:"contract"`
	Sender   string          `json:"sender,omitempty"`
	Msg      json.RawMessage `json:"msg"`
	Funds    sdk.Coins       `json:"funds,omitempty"`
}
type SimulationRequest struct {
	Overrides       []string         `json:"overrides,omitempty"`
	Contract        string           `json:"contract,omitempty"`
	Msg             json.RawMessage  `json:"msg,omitempty"`
	ScheduleHeight  *int64           `json:"schedule_height,omitempty"`
	ExecutionHeight int64            `json:"execution_height,omitempty"`
	BlockTime       *time.Time       `json:"block_time,omitempty"`
	GasLimit        uint64           `json:"gas_limit,omitempty"`
	Executions      []SimulationCall `json:"executions,omitempty"`
	Schedules       []SimulationCall `json:"schedules,omitempty"`
	AfterQueries    []SimulationCall `json:"after_queries,omitempty"`
	Balances        []string         `json:"balances,omitempty"`
}
type SimulationResult struct {
	NativeGasUsed    uint64                               `json:"native_gas_used"`
	ScheduledGasUsed uint64                               `json:"scheduled_gas_used"`
	Scheduled        []schedulertypes.SimulationExecution `json:"scheduled,omitempty"`
	Diagnostics      string                               `json:"diagnostics,omitempty"`
	SnapshotHeight   int64                                `json:"snapshot_height"`
	ExecutionHeight  int64                                `json:"execution_height"`
	BlockTime        time.Time                            `json:"block_time"`
	Overrides        []wasmkeeper.SimulationCode          `json:"overrides"`
	Data             json.RawMessage                      `json:"data,omitempty"`
	QueryResults     []json.RawMessage                    `json:"query_results,omitempty"`
	Events           sdk.Events                           `json:"events"`
	QueueBefore      []*thortypes.MsgSwap                 `json:"queue_before,omitempty"`
	QueueAfter       []*thortypes.MsgSwap                 `json:"queue_after,omitempty"`
	Balances         map[string]sdk.Coins                 `json:"balances,omitempty"`
	GasUsed          uint64                               `json:"gas_used"`
	PrepareNanos     int64                                `json:"prepare_nanos"`
	ExecutionNanos   int64                                `json:"execution_nanos"`
}

// Query adds only explicitly enabled developer endpoints. Every normal query
// and every consensus entrypoint retains the upstream path.
func (app *THORChainApp) Query(c context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path != SimulationQueryPath && req.Path != SimulationEndBlockPath {
		return app.BaseApp.Query(c, req)
	}
	if !app.simulationEnabled {
		return &abci.ResponseQuery{Code: 1, Log: "simulation queries disabled; start with --sim-enable"}, nil
	}
	app.simulationMu.Lock()
	defer app.simulationMu.Unlock()
	result, err := app.simulationQuery(req)
	if err != nil {
		return &abci.ResponseQuery{Code: 1, Log: err.Error(), Height: req.Height}, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &abci.ResponseQuery{Value: encoded, Height: result.SnapshotHeight}, nil
}

func (app *THORChainApp) simulationQuery(req *abci.RequestQuery) (result *SimulationResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			err = fmt.Errorf("simulation panic: %v", recovered)
		}
	}()
	if len(req.Data) > 1<<20 {
		return nil, fmt.Errorf("simulation request exceeds 1 MiB")
	}
	var request SimulationRequest
	decoder := json.NewDecoder(bytes.NewReader(req.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return nil, err
	}
	ctx, err := app.CreateQueryContext(req.Height, false)
	if err != nil {
		return nil, err
	}
	return app.SimulateOnContext(ctx, req.Path == SimulationEndBlockPath, request)
}

// SimulateOnContext runs real message/scheduler/EndBlock handlers on a disposable
// cache and fresh native managers. It never writes the parent cache or commits.
// It deliberately does NOT set THORChain's CtxSimulationMode, which changes queue
// discovery and settlement. This is an EndBlock scenario, not signed-tx replay.
func (app *THORChainApp) SimulateOnContext(parent sdk.Context, endBlock bool, request SimulationRequest) (*SimulationResult, error) {
	prepareStart := time.Now()
	ctx, _ := parent.CacheContext()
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
	var manifest []wasmkeeper.SimulationCode
	var cleanup func()
	var err error
	ctx, manifest, cleanup, err = app.WasmKeeper.NewSimulationContext(ctx, specs, app.simulationCacheDir)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	mgr := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	if err := mgr.LoadManagerIfNecessary(ctx); err != nil {
		return nil, err
	}
	mgr.GasMgr().BeginBlock()
	ctx = thorchain.WithSimulationManager(ctx, mgr)
	result := &SimulationResult{SnapshotHeight: snapshotHeight, ExecutionHeight: ctx.BlockHeight(), BlockTime: ctx.BlockTime(), Overrides: manifest}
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
	result.PrepareNanos = time.Since(prepareStart).Nanoseconds()
	executionStart := time.Now()
	gasBefore := ctx.GasMeter().GasConsumed()
	if !endBlock {
		address, err := simulationAddress(request.Contract)
		if err != nil {
			return nil, err
		}
		result.Data, err = app.WasmKeeper.QuerySmart(ctx, address, request.Msg)
		if err != nil {
			return nil, err
		}
	} else {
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
			_, err = wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper).Execute(execCtx, address, sender, call.Msg, call.Funds)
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
	result.Diagnostics = diagnostics.String()
	result.Events = ctx.EventManager().Events()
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
