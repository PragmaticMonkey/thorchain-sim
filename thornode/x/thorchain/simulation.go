package thorchain

import (
	"context"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

type simulationManagerKey struct{}

// WithSimulationManager selects disposable managers for routed native messages
// and contract queries. Normal consensus contexts never contain this key.
func WithSimulationManager(ctx sdk.Context, mgr *Mgrs) sdk.Context {
	return ctx.WithValue(simulationManagerKey{}, mgr)
}
func simulationManager(ctx context.Context) (*Mgrs, bool) {
	mgr, ok := ctx.Value(simulationManagerKey{}).(*Mgrs)
	return mgr, ok
}
func (ms msgServer) manager(ctx context.Context) Manager {
	if mgr, ok := simulationManager(ctx); ok {
		return mgr
	}
	return ms.mgr
}
func (s *queryServer) simulationServer(ctx context.Context) *queryServer {
	if mgr, ok := simulationManager(ctx); ok && mgr != s.mgr {
		clone := *s
		clone.mgr, clone.initOnce = mgr, nil
		return &clone
	}
	return s
}
