package cli

import (
	"context"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

// Explicit continuation commands keep a lost submission or chunk response from
// turning into a second preparation. They never auto-resubmit or auto-resolve.
func newDropUploadCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	cmd := &cobra.Command{Use: "upload", Short: "Resume an exact journaled upload without creating another one"}
	cmd.AddCommand(newDropUploadApplyCmd(deps, modes), newDropUploadSendCmd(deps, modes))
	return cmd
}
func newDropUploadApplyCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	var f nativeTaskFlags
	cmd := &cobra.Command{Use: "apply PLAN_ID --target NAME", Short: "Accept the reported upload plan and return its operation ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := f.prepareKey(cmd); err != nil {
			return err
		}
		response, err := f.operation.call(cmd.Context(), deps, "drop_upload_apply", dispatch.DropUploadApplyArgs{PlanID: args[0], IdempotencyKey: f.key})
		if err != nil {
			return err
		}
		accepted, ok := response.Data.(jobs.Accepted)
		if !ok {
			return result.New(result.TransportInvalidResponse, nil)
		}
		return printDropValue(cmd, modes, accepted)
	}}
	registerDropFlags(&f, cmd)
	return cmd
}
func newDropUploadSendCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	var f operationFlags
	cmd := &cobra.Command{Use: "send OPERATION_ID PATH --target NAME", Short: "Send deterministic chunks to the original upload or its explicit resolver", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		status, err := readOperationPage(cmd.Context(), deps, f, args[0], 0)
		if err != nil {
			return err
		}
		if status.Operation.Kind != ops.DropUploadPrepare && status.Operation.Kind != ops.DropResolve {
			return result.New(result.InvalidUsage, nil)
		}
		if status.Operation.State.IsTerminal() {
			return printTerminalDropUpload(cmd, modes, status)
		}
		packet, err := packDrop(args[1])
		if err != nil {
			return err
		}
		call := func(ctx context.Context, op string, input any) (result.Envelope, error) {
			return f.call(ctx, deps, op, input)
		}
		progress, err := call(cmd.Context(), "drop_upload_status", dispatch.DropUploadStatusArgs{OperationID: args[0]})
		if err != nil {
			return err
		}
		ready, ok := progress.Data.(dispatch.DropUploadProgress)
		if !ok || ready.OperationID != args[0] {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if err = sendPendingDropUpload(cmd.Context(), call, args[0], packet.bytes, ready.State); err != nil {
			return err
		}
		value, err := f.waitTask(cmd.Context(), deps, jobs.Accepted{Status: "accepted", OperationID: args[0]}, status.Operation.Kind, false)
		if err != nil {
			return err
		}
		return printDropValue(cmd, modes, value)
	}}
	f.register(cmd)
	return cmd
}

func printTerminalDropUpload(cmd *cobra.Command, modes *machineModes, status jobs.Status) error {
	value, err := terminalTaskResult(status)
	if err != nil {
		return err
	}
	if _, ok := value.(ops.DropPreparationReceipt); !ok {
		return result.New(result.InvalidUsage, nil)
	}
	return printDropValue(cmd, modes, value)
}

func sendPendingDropUpload(ctx context.Context, call func(context.Context, string, any) (result.Envelope, error), id string, packet []byte, state string) error {
	if state == "prepared" {
		return nil
	}
	if err := awaitDropUpload(ctx, call, id); err != nil {
		return err
	}
	return sendDropChunks(ctx, call, id, packet)
}
