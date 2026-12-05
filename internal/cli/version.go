package cli

import (
	"encoding/json"
	"fmt"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

func newVersionCmd(jsonOutput *bool, version string, deps Dependencies) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Show the CLI version and the source it was built from",
		Long:  "Show the CLI version and its source identity: the version plus the Git revision it was built from. A build without a revision stamp or from a modified tree claims no source.",
		RunE: func(cmd *cobra.Command, args []string) error {
			identity := buildsource.FromSettings(version, deps.BuildSettings)
			if *jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), identity))
			}
			source := "unknown (" + identity.Unclaimed() + ")"
			if identity.Source != nil {
				source = *identity.Source
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "brine %s\nsource %s\n", version, source)
			return err
		},
	}
}
