package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/drop"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/spf13/cobra"
)

func newDropCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	cmd := &cobra.Command{Use: "drop", Short: "Prepare immutable private static drops and manage planned operations"}
	cmd.AddCommand(newDropUploadCmd(deps, modes), newDropCreateCmd(deps, modes), newDropSubmitCmd(deps, modes, false), newDropSubmitCmd(deps, modes, true))
	for _, action := range []drop.Action{drop.Keep, drop.Expire, drop.Delete, drop.Publish, drop.Share, drop.RevokeShare} {
		cmd.AddCommand(newDropActionCmd(deps, modes, action))
	}
	return cmd
}
func newDropCreateCmd(deps Dependencies, modes *machineModes) *cobra.Command {
	var f nativeTaskFlags
	var name string
	var keep, spa, apply bool
	cmd := &cobra.Command{Use: "create PATH --target NAME", Short: "Upload and seal private static content before a reviewed create", Args: cobra.ExactArgs(1)}
	cmd.RunE = func(cmd *cobra.Command, args []string) (runErr error) {
		if err := f.prepareKey(cmd); err != nil {
			return err
		}
		packet, err := packDrop(args[0])
		if err != nil {
			return err
		}
		token, tokenHash, err := dropCapability()
		if err != nil {
			return err
		}
		call := func(ctx context.Context, op string, input any) (result.Envelope, error) {
			return f.operation.call(ctx, deps, op, input)
		}
		response, err := call(cmd.Context(), "drop_upload_plan", dispatch.DropUploadPlanArgs{FileName: packet.fileName, Format: packet.format, InputBytes: int64(len(packet.bytes)), InputSHA256: dropHash(packet.bytes), TokenSHA256: tokenHash, Name: name, Keep: keep, SPA: spa})
		if err != nil {
			return err
		}
		planned, ok := response.Data.(dispatch.DropPlanResult)
		if !ok {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "upload_plan_id=%s\n", planned.PlanID); err != nil {
			return err
		}
		response, err = call(cmd.Context(), "drop_upload_apply", dispatch.DropUploadApplyArgs{PlanID: planned.PlanID, IdempotencyKey: f.key})
		if err != nil {
			return err
		}
		accepted, ok := response.Data.(jobs.Accepted)
		if !ok {
			return result.New(result.TransportInvalidResponse, nil)
		}
		defer locateDropAcceptance(&runErr, accepted)
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "operation_id=%s\n", accepted.OperationID); err != nil {
			return err
		}
		if err = awaitDropUpload(cmd.Context(), call, accepted.OperationID); err != nil {
			return err
		}
		if err = sendDropChunks(cmd.Context(), call, accepted.OperationID, packet.bytes); err != nil {
			return err
		}
		value, err := f.operation.waitTask(cmd.Context(), deps, accepted, ops.DropUploadPrepare, false)
		if err != nil {
			return err
		}
		receipt, ok := value.(ops.DropPreparationReceipt)
		if !ok || receipt.OperationID != accepted.OperationID || receipt.PlanID != planned.PlanID || receipt.UploadID != accepted.OperationID {
			return result.New(result.TransportInvalidResponse, nil)
		}
		response, err = call(cmd.Context(), "drop_plan", drop.PlanRequest{Action: drop.Create, UploadID: drop.UploadID(accepted.OperationID), Keep: keep, SPA: spa, TokenSHA256: tokenHash})
		if err != nil {
			return err
		}
		plan, ok := response.Data.(dispatch.DropPlanResult)
		if !ok {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if plan.Zone != planned.Zone {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if !apply {
			return printDropValue(cmd, modes, struct {
				Plan        dispatch.DropPlanResult `json:"plan"`
				Name        drop.Name               `json:"name"`
				Incarnation drop.IncarnationID      `json:"incarnation"`
				PrivateLink string                  `json:"private_link"`
			}{plan, receipt.Name, receipt.Incarnation, "https://brine." + plan.Zone + "/o/" + token + "#" + string(receipt.Name)})
		}
		value, err = submitDrop(cmd, deps, f.operation, plan.PlanID, strings.TrimPrefix(dropHash([]byte("drop-create\x00"+f.key)), "sha256:"), false)
		if err != nil {
			return err
		}
		created, ok := value.(drop.Receipt)
		if !ok || created.Action != drop.Create || created.Incarnation != receipt.Incarnation {
			return result.New(result.TransportInvalidResponse, nil)
		}
		return printDropValue(cmd, modes, struct {
			Receipt     drop.Receipt `json:"receipt"`
			PrivateLink string       `json:"private_link"`
		}{created, "https://brine." + plan.Zone + "/o/" + token + "#" + string(created.Name)})
	}
	registerDropFlags(&f, cmd)
	cmd.Flags().StringVar(&name, "name", "", "Never-used custom DNS label")
	cmd.Flags().BoolVar(&keep, "keep", false, "Pin the drop until explicitly expired")
	cmd.Flags().BoolVar(&spa, "spa", false, "Serve index.html for extensionless missing paths")
	cmd.Flags().BoolVar(&apply, "apply", false, "Submit the create plan after preparation")
	return cmd
}
func printDropValue(cmd *cobra.Command, modes *machineModes, value any) error {
	return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), value))
}
func newDropSubmitCmd(deps Dependencies, modes *machineModes, resolve bool) *cobra.Command {
	var f nativeTaskFlags
	verb, arg := "apply", "PLAN_ID"
	if resolve {
		verb, arg = "resolve", "OPERATION_ID"
	}
	cmd := &cobra.Command{Use: verb + " " + arg + " --target NAME", Short: "Submit exact drop task input to the durable job engine", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := f.prepareKey(cmd); err != nil {
			return err
		}
		value, err := submitDrop(cmd, deps, f.operation, args[0], f.key, resolve, f.noWait)
		if err != nil {
			return err
		}
		return printDropValue(cmd, modes, value)
	}}
	registerDropFlags(&f, cmd)
	cmd.Flags().BoolVar(&f.noWait, "no-wait", false, "Return the accepted operation without waiting for task input or completion")
	return cmd
}
func submitDrop(cmd *cobra.Command, deps Dependencies, f operationFlags, id, key string, resolve bool, noWait ...bool) (any, error) {
	op, kind, input := "drop_apply", ops.DropApply, any(dispatch.DropApplyArgs{PlanID: id, IdempotencyKey: key})
	if resolve {
		op, kind, input = "drop_resolve", ops.DropResolve, dispatch.DropResolveArgs{OperationID: id, IdempotencyKey: key}
	}
	response, err := f.call(cmd.Context(), deps, op, input)
	if err != nil {
		return nil, err
	}
	accepted, ok := response.Data.(jobs.Accepted)
	if !ok {
		return nil, result.New(result.TransportInvalidResponse, nil)
	}
	if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "operation_id=%s\n", accepted.OperationID); err != nil {
		return nil, err
	}
	value, err := f.waitTask(cmd.Context(), deps, accepted, kind, len(noWait) > 0 && noWait[0])
	if err != nil {
		return nil, err
	}
	if !resolve && !(len(noWait) > 0 && noWait[0]) {
		r, ok := value.(drop.Receipt)
		if !ok || r.PlanID != id {
			return nil, result.New(result.TransportInvalidResponse, nil)
		}
	}
	return value, nil
}
func newDropActionCmd(deps Dependencies, modes *machineModes, action drop.Action) *cobra.Command {
	var f nativeTaskFlags
	var incarnation, grant string
	var ttl time.Duration
	var apply bool
	cmd := &cobra.Command{Use: strings.ReplaceAll(string(action), "_", "-") + " NAME --incarnation ID --target NAME", Short: "Plan a mutation of one exact drop incarnation", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := f.prepareKey(cmd); err != nil {
			return err
		}
		r, token, err := dropActionRequest(action, args[0], incarnation, grant, ttl)
		if err != nil {
			return err
		}
		response, err := f.operation.call(cmd.Context(), deps, "drop_plan", r)
		if err != nil {
			return err
		}
		p, ok := response.Data.(dispatch.DropPlanResult)
		if !ok {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if !apply {
			return printDropActionPlan(cmd, modes, action, p, args[0], token)
		}
		value, err := submitDrop(cmd, deps, f.operation, p.PlanID, f.key, false)
		if err != nil {
			return err
		}
		received, ok := value.(drop.Receipt)
		if !ok || received.Action != action || received.Name != r.Name || received.Incarnation != r.Incarnation {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if action == drop.Share {
			return printDropValue(cmd, modes, struct {
				Receipt  any    `json:"receipt"`
				ViewLink string `json:"view_link"`
			}{value, "https://" + args[0] + "." + p.Zone + "/.brine/redeem/" + token})
		}
		return printDropValue(cmd, modes, value)
	}}
	registerDropFlags(&f, cmd)
	cmd.Flags().StringVar(&incarnation, "incarnation", "", "Exact immutable incarnation")
	cmd.Flags().BoolVar(&apply, "apply", false, "Submit the planned operation")
	if action == drop.Share {
		cmd.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "View grant lifetime")
	}
	if action == drop.RevokeShare {
		cmd.Flags().StringVar(&grant, "grant", "", "Exact view grant ID")
	}
	return cmd
}

func registerDropFlags(f *nativeTaskFlags, cmd *cobra.Command) {
	f.operation.register(cmd)
	cmd.Flags().StringVar(&f.key, "idempotency-key", "", "Reuse the reported key to observe the same submitted operation")
}

func locateDropAcceptance(runErr *error, accepted jobs.Accepted) {
	if *runErr == nil {
		return
	}
	var located *acceptedTaskFailure
	if !errors.As(*runErr, &located) {
		*runErr = &acceptedTaskFailure{accepted: accepted, cause: *runErr}
	}
}

func dropActionRequest(action drop.Action, name, incarnation, grant string, ttl time.Duration) (drop.PlanRequest, string, error) {
	r := drop.PlanRequest{Action: action, Name: drop.Name(name), Incarnation: drop.IncarnationID(incarnation)}
	if action == drop.RevokeShare {
		r.GrantID = drop.GrantID(grant)
	}
	if action != drop.Share {
		return r, "", nil
	}
	token, hash, err := dropCapability()
	r.TokenSHA256, r.GrantTTL = hash, ttl
	return r, token, err
}

func printDropActionPlan(cmd *cobra.Command, modes *machineModes, action drop.Action, p dispatch.DropPlanResult, name, token string) error {
	if action != drop.Share {
		return printDropValue(cmd, modes, p)
	}
	return printDropValue(cmd, modes, struct {
		Plan     dispatch.DropPlanResult `json:"plan"`
		ViewLink string                  `json:"view_link"`
	}{p, "https://" + name + "." + p.Zone + "/.brine/redeem/" + token})
}
