package cli

import (
	"encoding/json"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

// newHostUpgradeStoreCmd stages a migrated copy of the enrolled control store
// beside the live one. A host upgrade runs it as the runner under its fence.
func newHostUpgradeStoreCmd(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "upgrade-store", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if deps.HostStageUpgradeStore == nil {
			return result.New(result.DispatchOperationRefused, nil)
		}
		if err := deps.HostStageUpgradeStore(cmd.Context()); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), struct{}{}))
	}}
}
