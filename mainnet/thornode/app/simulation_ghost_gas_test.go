package app

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	storetypes "cosmossdk.io/store/types"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// TestGhostGas measures complete native transactions. This includes all
// contract-to-contract queries made while Credit resolves collateral or debt.
func TestGhostGas(t *testing.T) {
	accountPath := os.Getenv("RUJ_GHOST_ACCOUNT_WASM")
	vaultPath := os.Getenv("RUJ_GHOST_VAULT_WASM")
	creditPath := os.Getenv("RUJ_GHOST_CREDIT_WASM")
	if accountPath == "" && vaultPath == "" && creditPath == "" {
		t.Skip("set RUJ_GHOST_ACCOUNT_WASM, RUJ_GHOST_VAULT_WASM and RUJ_GHOST_CREDIT_WASM to run the optional benchmark")
	}
	require.NotEmpty(t, accountPath)
	require.NotEmpty(t, vaultPath)
	require.NotEmpty(t, creditPath)
	cases := []string{
		"vault-deposit-low", "vault-withdraw-low", "vault-borrow-low", "vault-repay-low",
		"vault-deposit-high", "vault-withdraw-high", "vault-borrow-high", "vault-repay-high",
		"credit-create", "credit-borrow", "credit-repay", "credit-withdraw", "credit-liquidate",
		"credit-read-stress", "credit-vaults-8-check", "credit-vaults-8-borrow", "credit-vaults-8-stress",
		"credit-fin-check-0", "credit-fin-check-1", "credit-fin-check-32", "credit-fin-check-64",
		"credit-fin-borrow-0", "credit-fin-borrow-1", "credit-fin-borrow-32", "credit-fin-borrow-64",
		"credit-fin-markets-4", "credit-fin-markets-8", "credit-fin-markets-8-stress",
	}
	selected := "," + os.Getenv("RUJ_GHOST_CASES") + ","
	runCount := 0
	for _, name := range cases {
		if selected != ",," && !strings.Contains(selected, ","+name+",") {
			continue
		}
		if strings.HasPrefix(name, "credit-fin-") && os.Getenv("RUJ_GHOST_FIN_WASM") == "" {
			continue
		}
		runCount++
		t.Run(name, func(t *testing.T) { runGhostGasCase(t, name) })
	}
	require.Positive(t, runCount, "no benchmark cases selected; FIN cases require RUJ_GHOST_FIN_WASM")
}

func runGhostGasCase(t *testing.T, caseName string) {
	const usdc = "eth-usdc-0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	const btc = "btc-btc"
	readCode := func(name string) []byte {
		code, err := os.ReadFile(os.Getenv(name))
		require.NoError(t, err, name)
		return code
	}
	app, ctx := simulationFixture(t)
	ctx = ctx.WithChainID("thorchain-1").WithBlockHeight(28_618_201)
	require.NoError(t, app.ThorchainKeeper.SetPrice(ctx, thortypes.OraclePrice{Symbol: "BTC", Price: "2"}))
	require.NoError(t, app.ThorchainKeeper.SetPrice(ctx, thortypes.OraclePrice{Symbol: "USDC", Price: "1"}))
	nodes, err := app.ThorchainKeeper.ListActiveValidators(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, nodes)
	for _, node := range nodes {
		node.Version = "3.21.0"
		require.NoError(t, app.ThorchainKeeper.SetNodeAccount(ctx, node))
	}
	managers := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec,
		runtime.NewKVStoreService(app.keys[thortypes.StoreKey]), app.BankKeeper,
		app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper)
	require.NoError(t, managers.LoadManagerIfNecessary(ctx))
	ctx = thorchain.WithSimulationManager(ctx, managers)
	permission := wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper)
	owner := rujiraSimulationAddress("ghost-perf-owner")
	borrower := rujiraSimulationAddress("ghost-perf-borrower")
	fund := func(to sdk.AccAddress, denomination string, amount int64) {
		coins := sdk.NewCoins(sdk.NewInt64Coin(denomination, amount))
		require.NoError(t, app.BankKeeper.MintCoins(ctx, thortypes.ModuleName, coins))
		require.NoError(t, app.BankKeeper.SendCoinsFromModuleToAccount(ctx, thortypes.ModuleName, to, coins))
	}
	fund(owner, usdc, 100_000_000)
	fund(owner, btc, 100_000_000)
	accountID, _, err := permission.Create(ctx, owner, readCode("RUJ_GHOST_ACCOUNT_WASM"), nil)
	require.NoError(t, err)
	vaultID, _, err := permission.Create(ctx, owner, readCode("RUJ_GHOST_VAULT_WASM"), nil)
	require.NoError(t, err)
	creditID, _, err := permission.Create(ctx, owner, readCode("RUJ_GHOST_CREDIT_WASM"), nil)
	require.NoError(t, err)
	marshal := func(value any) []byte {
		result, err := json.Marshal(value)
		require.NoError(t, err)
		return result
	}
	vaultInit := map[string]any{
		"denom": usdc,
		"interest": map[string]string{
			"target_utilization": "0.85", "base_rate": "0", "step1": "0.05", "step2": "0.95",
		},
		"receipt": map[string]any{
			"description": "USDC Ghost Vault shares", "display": "gUSDC",
			"name": "USDC Ghost Vault shares", "symbol": "gUSDC", "uri": nil, "uri_hash": nil,
		},
		"fee": "0.1", "fee_address": owner.String(),
	}
	vault, _, err := permission.Instantiate(ctx, vaultID, owner, owner, marshal(vaultInit), "ghost-perf-vault", nil)
	require.NoError(t, err)
	creditInit := map[string]any{
		"code_id": accountID, "fee_liquidation": "0.01", "fee_liquidator": "0.005",
		"fee_address": owner.String(), "liquidation_max_slip": "0.3",
		"liquidation_threshold": "1", "adjustment_threshold": "0.9",
		"full_liquidation_threshold": "500000",
	}
	credit, _, err := permission.Instantiate(ctx, creditID, owner, owner, marshal(creditInit), "ghost-perf-credit", nil)
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_collateral": map[string]any{"denom": usdc, "collateralization_ratio": "0.7"}}))
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_collateral": map[string]any{"denom": btc, "collateralization_ratio": "0.7"}}))
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_vault": map[string]any{"address": vault.String()}}))
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(ctx, vault, marshal(map[string]any{"set_borrower": map[string]any{"contract": credit.String(), "limit": "100000000"}}))
	require.NoError(t, err)
	_, err = app.WasmKeeper.Sudo(ctx, vault, marshal(map[string]any{"set_borrower": map[string]any{"contract": borrower.String(), "limit": "100000000"}}))
	require.NoError(t, err)
	if strings.HasPrefix(caseName, "credit-vaults-8-") {
		for _, asset := range []struct{ denom, symbol string }{
			{"eth-eth", "ETH"}, {"ltc-ltc", "LTC"}, {"doge-doge", "DOGE"},
			{"zec-zec", "ZEC"}, {"sol-sol", "SOL"}, {"bch-bch", "BCH"}, {"avax-avax", "AVAX"},
		} {
			require.NoError(t, app.ThorchainKeeper.SetPrice(ctx, thortypes.OraclePrice{Symbol: asset.symbol, Price: "1"}))
			init := map[string]any{}
			for k, v := range vaultInit {
				init[k] = v
			}
			init["denom"] = asset.denom
			init["receipt"] = map[string]any{
				"description": asset.symbol + " Ghost Vault shares", "display": "g" + asset.symbol,
				"name": asset.symbol + " Ghost Vault shares", "symbol": "g" + asset.symbol,
				"uri": nil, "uri_hash": nil,
			}
			extra, _, err := permission.Instantiate(ctx, vaultID, owner, owner, marshal(init), "ghost-perf-"+asset.denom, nil)
			require.NoError(t, err)
			_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_collateral": map[string]any{"denom": asset.denom, "collateralization_ratio": "0.7"}}))
			require.NoError(t, err)
			_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_vault": map[string]any{"address": extra.String()}}))
			require.NoError(t, err)
			_, err = app.WasmKeeper.Sudo(ctx, extra, marshal(map[string]any{"set_borrower": map[string]any{"contract": credit.String(), "limit": "100000000"}}))
			require.NoError(t, err)
		}
		t.Log("GHOST_FIXTURE vaults=8")
	}
	exec := func(contract, sender sdk.AccAddress, msg any, funds sdk.Coins) error {
		_, err := permission.Execute(ctx, contract, sender, marshal(msg), funds)
		return err
	}
	deposit := func(amount int64) error {
		return exec(vault, owner, map[string]any{"deposit": map[string]any{"callback": nil}}, sdk.NewCoins(sdk.NewInt64Coin(usdc, amount)))
	}
	borrow := func(amount int64) error {
		return exec(vault, borrower, map[string]any{"market": map[string]any{"borrow": map[string]any{"amount": fmt.Sprint(amount), "callback": nil, "delegate": nil}}}, nil)
	}
	receipt := "x/ghost-vault/" + usdc
	measure := func(contract, sender sdk.AccAddress, msg any, funds sdk.Coins) {
		measured := ctx.WithGasMeter(storetypes.NewGasMeter(100_000_000))
		start := time.Now()
		_, err := permission.Execute(wasmtypes.WithTXCounter(measured, 1), contract, sender, marshal(msg), funds)
		gas := measured.GasMeter().GasConsumed()
		t.Logf("GHOST_GAS case=%s gas=%d elapsed_ns=%d outcome=%v", caseName, gas, time.Since(start).Nanoseconds(), err)
		require.NoError(t, err)
	}
	if len(caseName) >= 6 && caseName[:6] == "vault-" {
		require.NoError(t, deposit(10_000_000))
		if len(caseName) >= 5 && caseName[len(caseName)-4:] == "high" {
			require.NoError(t, borrow(8_000_000))
		}
		ctx = ctx.WithBlockTime(ctx.BlockTime().Add(24 * time.Hour)).WithBlockHeight(ctx.BlockHeight() + 1)
		switch caseName {
		case "vault-deposit-low", "vault-deposit-high":
			measure(vault, owner, map[string]any{"deposit": map[string]any{"callback": nil}}, sdk.NewCoins(sdk.NewInt64Coin(usdc, 1_000_000)))
		case "vault-withdraw-low", "vault-withdraw-high":
			measure(vault, owner, map[string]any{"withdraw": map[string]any{"callback": nil}}, sdk.NewCoins(sdk.NewInt64Coin(receipt, 500_000)))
		case "vault-borrow-low", "vault-borrow-high":
			measure(vault, borrower, map[string]any{"market": map[string]any{"borrow": map[string]any{"amount": "1000000", "callback": nil, "delegate": nil}}}, nil)
		case "vault-repay-low", "vault-repay-high":
			if caseName == "vault-repay-low" {
				require.NoError(t, borrow(1_000_000))
			}
			measure(vault, borrower, map[string]any{"market": map[string]any{"repay": map[string]any{"delegate": nil}}}, sdk.NewCoins(sdk.NewInt64Coin(usdc, 500_000)))
		}
		return
	}
	require.NoError(t, deposit(10_000_000))
	create := map[string]any{"create": map[string]any{"salt": "AA==", "label": "perf", "tag": "perf"}}
	if caseName == "credit-create" {
		measure(credit, owner, create, nil)
		return
	}
	require.NoError(t, exec(credit, owner, create, nil))
	var accounts struct {
		Accounts []struct {
			Account string `json:"account"`
		} `json:"accounts"`
	}
	response, err := app.WasmKeeper.QuerySmart(ctx, credit, marshal(map[string]any{"accounts": map[string]any{"owner": owner.String(), "tag": nil}}))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(response, &accounts))
	require.Len(t, accounts.Accounts, 1)
	account, err := sdk.AccAddressFromBech32(accounts.Accounts[0].Account)
	require.NoError(t, err)
	require.NoError(t, app.BankKeeper.SendCoins(ctx, owner, account, sdk.NewCoins(sdk.NewInt64Coin(btc, 6_000))))
	measureReadBatch := func() {
		var total uint64
		start := time.Now()
		for i := 0; i < 32; i++ {
			measured := ctx.WithGasMeter(storetypes.NewGasMeter(100_000_000))
			_, err := permission.Execute(wasmtypes.WithTXCounter(measured, uint32(i+1)), credit, owner,
				marshal(map[string]any{"check_account": map[string]any{"addr": account.String()}}), nil)
			require.NoError(t, err)
			total += measured.GasMeter().GasConsumed()
		}
		t.Logf("GHOST_GAS case=%s count=32 total_gas=%d elapsed_ns=%d outcome=<nil>", caseName, total, time.Since(start).Nanoseconds())
	}
	if strings.HasPrefix(caseName, "credit-fin-") {
		require.NoError(t, app.BankKeeper.SendCoins(ctx, owner, account, sdk.NewCoins(sdk.NewInt64Coin(usdc, 20_000))))
		finID, _, err := permission.Create(ctx, owner, readCode("RUJ_GHOST_FIN_WASM"), nil)
		require.NoError(t, err)
		finInit := map[string]any{
			"denoms": []string{btc, usdc}, "oracles": []string{"BTC", "USDC"},
			"market_makers": []string{}, "arb_market_makers": []any{},
			"commits": []any{}, "arb_commits": []any{}, "tick": 8,
			"range_delta": "0.05", "range_min": "1",
			"fee_taker": "0.0015", "fee_maker": "0.00075", "fee_range": "0.00025",
			"fee_address": owner.String(),
		}
		fin, _, err := permission.Instantiate(ctx, finID, owner, owner, marshal(finInit), "ghost-perf-fin", nil)
		require.NoError(t, err)
		var positionCount, marketCount int
		_, err = fmt.Sscanf(caseName, "credit-fin-check-%d", &positionCount)
		if err != nil {
			_, err = fmt.Sscanf(caseName, "credit-fin-borrow-%d", &positionCount)
		}
		if err != nil {
			_, err = fmt.Sscanf(caseName, "credit-fin-markets-%d", &marketCount)
			positionCount = marketCount
		}
		require.NoError(t, err)
		if positionCount > 0 {
			_, err = app.WasmKeeper.Sudo(ctx, credit, marshal(map[string]any{"set_fin_code_id": map[string]any{"code_id": finID, "approved": true}}))
			require.NoError(t, err)
			place := func(market sdk.AccAddress, msg any, funds sdk.Coins) {
				_, err := permission.Execute(ctx, market, account, marshal(msg), funds)
				require.NoError(t, err)
			}
			register := func(market sdk.AccAddress) {
				require.NoError(t, exec(credit, owner, map[string]any{"register_collateral": map[string]any{"account": account.String(), "source": map[string]any{"fin": map[string]any{"contract": market.String()}}}}, nil))
			}
			if marketCount > 0 {
				for i := 0; i < marketCount; i++ {
					market := fin
					if i > 0 {
						market, _, err = permission.Instantiate(ctx, finID, owner, owner, marshal(finInit), fmt.Sprintf("ghost-perf-fin-%d", i), nil)
						require.NoError(t, err)
					}
					place(market, map[string]any{"order": []any{[]any{[]any{"base", map[string]any{"fixed": "2.2"}, "10"}}, nil}}, sdk.NewCoins(sdk.NewInt64Coin(btc, 10)))
					register(market)
				}
			} else {
				place(fin, map[string]any{"order": []any{[]any{[]any{"base", map[string]any{"fixed": "2.2"}, "100"}}, nil}}, sdk.NewCoins(sdk.NewInt64Coin(btc, 100)))
				if positionCount >= 4 {
					place(fin, map[string]any{"order": []any{[]any{[]any{"quote", map[string]any{"oracle": 0}, "50"}}, nil}}, sdk.NewCoins(sdk.NewInt64Coin(usdc, 50)))
					for _, rangeConfig := range []map[string]string{
						{"low": "1.5", "high": "2.5", "spread": "0.005", "fee": "0.001"},
						{"low": "1.6", "high": "2.4", "spread": "0.01", "fee": "0.002"},
					} {
						place(fin, map[string]any{"range": map[string]any{"create": map[string]any{"config": rangeConfig, "slippage": nil}}}, sdk.NewCoins(sdk.NewInt64Coin(btc, 200), sdk.NewInt64Coin(usdc, 400)))
					}
				}
				for i := 4; i < positionCount; i++ {
					price := fmt.Sprintf("2.%04d", 3000+i)
					place(fin, map[string]any{"order": []any{[]any{[]any{"base", map[string]any{"fixed": price}, "10"}}, nil}}, sdk.NewCoins(sdk.NewInt64Coin(btc, 10)))
				}
				register(fin)
			}
		}
		accountState, err := app.WasmKeeper.QuerySmart(ctx, credit, marshal(map[string]any{"account": account.String()}))
		require.NoError(t, err)
		var parsed struct {
			Collaterals []struct {
				Collateral map[string]json.RawMessage `json:"collateral"`
			} `json:"collaterals"`
		}
		require.NoError(t, json.Unmarshal(accountState, &parsed))
		found := 0
		for _, item := range parsed.Collaterals {
			if raw, ok := item.Collateral["external"]; ok {
				var external struct {
					Positions int `json:"positions"`
				}
				require.NoError(t, json.Unmarshal(raw, &external))
				found += external.Positions
			}
		}
		require.Equal(t, positionCount, found)
		t.Logf("GHOST_FIN_FIXTURE case=%s positions=%d markets=%d", caseName, found, max(1, marketCount))
		if strings.HasSuffix(caseName, "-stress") {
			measureReadBatch()
			return
		}
		if strings.Contains(caseName, "-check-") || marketCount > 0 {
			measure(credit, owner, map[string]any{"check_account": map[string]any{"addr": account.String()}}, nil)
		} else {
			measure(credit, owner, map[string]any{"account": map[string]any{"addr": account.String(), "msgs": []any{map[string]any{"borrow": map[string]any{"denom": usdc, "amount": "1000"}}}}}, nil)
		}
		return
	}
	accountMsg := func(msgs ...any) map[string]any {
		return map[string]any{"account": map[string]any{"addr": account.String(), "msgs": msgs}}
	}
	if caseName == "credit-vaults-8-check" {
		measure(credit, owner, map[string]any{"check_account": map[string]any{"addr": account.String()}}, nil)
		return
	}
	borrowCredit := map[string]any{"borrow": map[string]any{"denom": usdc, "amount": "1000"}}
	if caseName == "credit-borrow" || caseName == "credit-vaults-8-borrow" {
		measure(credit, owner, accountMsg(borrowCredit), nil)
		return
	}
	require.NoError(t, exec(credit, owner, accountMsg(borrowCredit), nil))
	switch caseName {
	case "credit-repay":
		measure(credit, owner, accountMsg(map[string]any{"repay": map[string]any{"denom": usdc, "amount": "500"}}), nil)
	case "credit-withdraw":
		measure(credit, owner, accountMsg(map[string]any{"send": map[string]any{"to_address": owner.String(), "funds": []any{map[string]string{"denom": btc, "amount": "1000"}}}}), nil)
	case "credit-liquidate":
		require.NoError(t, exec(credit, owner, accountMsg(map[string]any{"send": map[string]any{"to_address": owner.String(), "funds": []any{map[string]string{"denom": usdc, "amount": "1000"}}}}), nil))
		require.NoError(t, app.ThorchainKeeper.SetPrice(ctx, thortypes.OraclePrice{Symbol: "BTC", Price: "0.1"}))
		fund(account, usdc, 600)
		measure(credit, borrower, map[string]any{"liquidate": map[string]any{"addr": account.String(), "msgs": []any{map[string]any{"repay": usdc}}}}, nil)
	case "credit-read-stress":
		measureReadBatch()
	case "credit-vaults-8-stress":
		measureReadBatch()
	}
}
