package cli

import (
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/spf13/cobra"
)

func newHostInitStoreCmd(deps Dependencies) *cobra.Command {
	var check, inspect bool
	var undo string
	cmd := &cobra.Command{
		Use: "init-store", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHostInitStore(cmd, deps, check, inspect, undo)
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&check, "check", false, "Verify the enrolled control store is initialized")
	flags.BoolVar(&inspect, "inspect", false, "Read the enrollment store identity")
	flags.StringVar(&undo, "undo-proof", "", "Retire the untouched store proven owned by enrollment")
	cmd.MarkFlagsMutuallyExclusive("check", "inspect", "undo-proof")
	return cmd
}

func runHostInitStore(cmd *cobra.Command, deps Dependencies, check, inspect bool, undo string) error {
	if deps.HostInitializeStore == nil || deps.HostInspectStore == nil || deps.HostUndoStore == nil {
		return result.New(result.DispatchOperationRefused, nil)
	}
	ctx := cmd.Context()
	switch {
	case inspect:
		proof, err := deps.HostInspectStore(ctx)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(proof)
	case cmd.Flags().Changed("undo-proof"):
		var proof store.BootstrapProof
		if len(undo) == 0 || len(undo) > 4096 || strictjson.DecodeExact([]byte(undo), &proof) != nil {
			return result.New(result.InvalidUsage, nil)
		}
		body, err := json.Marshal(proof)
		if err != nil || string(body) != undo {
			return result.New(result.InvalidUsage, nil)
		}
		return deps.HostUndoStore(ctx, proof)
	default:
		return deps.HostInitializeStore(ctx, check)
	}
}
