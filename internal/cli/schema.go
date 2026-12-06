package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/spf13/cobra"
)

func newSchemaCmd(modes *machineModes) *cobra.Command {
	var database string
	cmd := &cobra.Command{Use: "schema <brine.toml> --database NAME", Short: "Write the derived initializer JSON for review", Args: offlineSpecArg, RunE: func(cmd *cobra.Command, args []string) error {
		raw, err := readOfflineInput(args[0], dispatch.RequestLimit/2)
		if err != nil {
			return err
		}
		app, err := parseClientSpec(cmd.Context(), args[0], raw, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		for _, initializer := range app.Initializers {
			if string(initializer.Definition.Database) != database {
				continue
			}
			artifact, raw, err := initializer.Artifact()
			if err != nil {
				return err
			}
			if modes.enabled() {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), struct {
					Artifact data.SchemaArtifact `json:"artifact"`
					Bytes    string              `json:"bytes"`
				}{artifact, string(raw)}))
			}
			_, err = cmd.OutOrStdout().Write(raw)
			return err
		}
		return result.New(result.InvalidUsage, nil)
	}}
	cmd.Flags().StringVar(&database, "database", "", "Declared database whose initializer to export")
	return cmd
}

func printSchemaArtifacts(w io.Writer, artifacts []data.SchemaArtifact) error {
	for _, artifact := range artifacts {
		if _, err := fmt.Fprintf(w, "Schema initializer %s: %s (marker %s)\n", artifact.Definition.Database, artifact.Digest, artifact.Definition.Marker); err != nil {
			return err
		}
	}
	return nil
}

func parseClientSpec(ctx context.Context, filename string, raw []byte, diagnostics io.Writer) (spec.App, error) {
	app, err := spec.ParseFile(ctx, filename, raw)
	return app, wrapClientSpecError(err, diagnostics)
}

func parseClientBuildSpec(ctx context.Context, filename string, raw []byte, diagnostics io.Writer) (spec.ClientApp, error) {
	parsed, err := spec.ParseClientFile(ctx, filename, raw)
	return parsed, wrapClientSpecError(err, diagnostics)
}

func wrapClientSpecError(err error, diagnostics io.Writer) error {
	var schemaError *data.SchemaError
	if !errors.As(err, &schemaError) {
		return specRefusal(err)
	}
	// A failed diagnostic write must not replace the refusal's code and exit.
	if _, writeErr := fmt.Fprintln(diagnostics, schemaError); writeErr != nil {
		err = errors.Join(err, writeErr)
	}
	return specRefusal(err)
}

// specRefusal keeps the parser's field, reason and problem on a refused spec.
// The parser owns those strings; other parse failures stay invalid usage.
func specRefusal(err error) error {
	if err == nil {
		return nil
	}
	var refused *spec.Error
	if !errors.As(err, &refused) {
		return result.New(result.InvalidUsage, err)
	}
	return result.SpecError(err, result.SpecDiagnostics{Field: refused.Field, Reason: refused.Code, Problem: refused.Message})
}
