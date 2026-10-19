package types

import sdk "github.com/cosmos/cosmos-sdk/types"

type simulationObserverKey struct{}

// SimulationExecution is process-local diagnostic data; it is never persisted.
type SimulationExecution struct {
	Sender  string `json:"sender"`
	Msg     []byte `json:"msg"`
	Error   string `json:"error,omitempty"`
	GasUsed uint64 `json:"gas_used"`
}

func WithSimulationObserver(ctx sdk.Context, observer func(SimulationExecution)) sdk.Context {
	return ctx.WithValue(simulationObserverKey{}, observer)
}
func ObserveSimulationExecution(ctx sdk.Context, sender string, msg []byte, err error, gas uint64) {
	observer, ok := ctx.Value(simulationObserverKey{}).(func(SimulationExecution))
	if !ok {
		return
	}
	result := SimulationExecution{Sender: sender, Msg: append([]byte(nil), msg...), GasUsed: gas}
	if err != nil {
		result.Error = err.Error()
	}
	observer(result)
}
