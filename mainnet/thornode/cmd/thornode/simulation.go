package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/spf13/cobra"
	"gitlab.com/thorchain/thornode/v3/app"
)

func simulationCommand() *cobra.Command {
	root := &cobra.Command{Use: "sim", Short: "Run disposable local WASM queries and real EndBlock scenarios"}
	query := &cobra.Command{
		Use: "query ADDRESS[:/absolute/file.wasm] JSON", Args: cobra.ExactArgs(2),
		Short: "Query local WASM against a synced contract's existing address and storage",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !json.Valid([]byte(args[1])) {
				return fmt.Errorf("invalid query JSON")
			}
			return runSimulationCommand(cmd, app.SimulationQueryPath, app.SimulationRequest{Contract: args[0], Msg: json.RawMessage(args[1])})
		},
	}
	replay := &cobra.Command{
		Use: "endblock REQUEST.json|-", Args: cobra.ExactArgs(1),
		Short: "Replay actual scheduler and EndBlock handlers on discarded snapshot state",
		RunE: func(cmd *cobra.Command, args []string) error {
			var data []byte
			var err error
			if args[0] == "-" {
				data, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), (1<<20)+1))
			} else {
				data, err = os.ReadFile(args[0])
			}
			if err != nil {
				return err
			}
			if len(data) > 1<<20 {
				return fmt.Errorf("request exceeds 1 MiB")
			}
			var request app.SimulationRequest
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				return err
			}
			return runSimulationCommand(cmd, app.SimulationEndBlockPath, request)
		},
	}
	for _, command := range []*cobra.Command{query, replay} {
		flags.AddQueryFlagsToCmd(command)
		command.Flags().StringArray("override", nil, "Address:/absolute/file.wasm override (repeatable)")
		command.Flags().Uint64("gas-limit", 0, "SDK gas ceiling (default 100 million)")
		command.Flags().Int("repeat", 1, "Repeat against the first selected snapshot height")
	}
	root.AddCommand(query, replay)
	return root
}
func runSimulationCommand(cmd *cobra.Command, path string, request app.SimulationRequest) error {
	ctx, err := client.GetClientQueryContext(cmd)
	if err != nil {
		return err
	}
	overrides, err := cmd.Flags().GetStringArray("override")
	if err != nil {
		return err
	}
	request.Overrides = append(request.Overrides, overrides...)
	gasLimit, err := cmd.Flags().GetUint64("gas-limit")
	if err != nil {
		return err
	}
	if gasLimit > 0 {
		request.GasLimit = gasLimit
	}
	repeat, err := cmd.Flags().GetInt("repeat")
	if err != nil {
		return err
	}
	if repeat < 1 || repeat > 1000 {
		return fmt.Errorf("repeat must be 1..1000")
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	for i := 0; i < repeat; i++ {
		response, height, err := ctx.QueryWithData(path, data)
		if err != nil {
			return err
		}
		ctx = ctx.WithHeight(height)
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, response, "", "  "); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), pretty.String()); err != nil {
			return err
		}
	}
	return nil
}
