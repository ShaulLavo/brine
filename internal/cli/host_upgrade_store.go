package cli

import (
	"encoding/json"
	"errors"

	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/spf13/cobra"
)

// newHostUpgradeStoreCmd stages a migrated copy of the enrolled control store
// beside the live one. A host upgrade runs it as the runner under its fence,
// and unfinished operations refuse it with their IDs.
func newHostUpgradeStoreCmd(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "upgrade-store", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if deps.HostStageUpgradeStore == nil {
			return result.New(result.DispatchOperationRefused, nil)
		}
		err := deps.HostStageUpgradeStore(cmd.Context())
		var unfinished *store.UnfinishedError
		if errors.As(err, &unfinished) {
			return result.UpgradeError(result.UpgradeRefused, err, result.UpgradeDiagnostics{Step: hostupgrade.StepFence, Operations: unfinished.Operations})
		}
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), struct{}{}))
	}}
}
