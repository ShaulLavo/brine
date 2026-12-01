package cli

import (
	"fmt"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

type taskFlags struct {
	operation operationFlags
	key       string
	noWait    bool
}

func (f *taskFlags) register(cmd *cobra.Command) {
	f.operation.register(cmd)
	cmd.Flags().StringVar(&f.key, "idempotency-key", "", "Reuse the reported key to recover the same operation after a lost response")
	cmd.Flags().BoolVar(&f.noWait, "no-wait", false, "Return the accepted operation ID without waiting for verification")
}

func (f *taskFlags) prepareKey(cmd *cobra.Command) error {
	if !f.operation.validSelection() || cmd.Flags().Changed("idempotency-key") && f.key == "" || f.key != "" && !data.ValidID(f.key) {
		return result.New(result.InvalidUsage, nil)
	}
	if f.key != "" {
		return nil
	}
	key, err := randomOperationKey()
	if err != nil {
		return err
	}
	f.key = key
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "idempotency_key=%s\n", key); err != nil {
		return result.New(result.InternalError, err)
	}
	return nil
}
