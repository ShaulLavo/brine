package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/transport"
	"github.com/spf13/cobra"
)

type OperationClient interface {
	Call(context.Context, transport.Target, dispatch.Request) (result.Envelope, error)
}
type OperationRunner interface {
	Run(context.Context, string) error
}

type operationFlags struct{ target, configDir string }

func (f *operationFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.target, "target", "", "Pinned target name")
	cmd.Flags().StringVar(&f.configDir, "config-dir", "", "Private client target directory")
}
func (f operationFlags) validSelection() bool {
	return transport.ValidTargetName(f.target) && strings.IndexFunc(f.configDir, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) < 0
}
func (f operationFlags) call(ctx context.Context, deps Dependencies, op string, args any) (result.Envelope, error) {
	if !f.validSelection() {
		return result.Envelope{}, result.New(result.InvalidUsage, nil)
	}
	target, err := f.loadTarget(deps)
	if err != nil {
		return result.Envelope{}, err
	}
	dir, err := f.targetsDir()
	if err != nil {
		return result.Envelope{}, err
	}
	client := operationClientFor(deps, filepath.Join(dir, "pins"))
	requestID, err := randomOperationKey()
	if err != nil {
		return result.Envelope{}, err
	}
	raw, err := json.Marshal(args)
	defer clear(raw)
	if err != nil {
		return result.Envelope{}, err
	}
	return client.Call(ctx, target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: op, RequestID: requestID, Args: raw})
}
func loadOperationTarget(dir, name string) (transport.Target, error) {
	target, err := transport.LoadTarget(filepath.Join(dir, name+".json"))
	if err != nil {
		return transport.Target{}, err
	}
	if target.Name != name {
		return transport.Target{}, result.New(result.TransportInvalidTarget, nil)
	}
	return target, nil
}
func randomOperationKey() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes[:]), nil
}
func newApplyCmd(machine *bool, deps Dependencies) *cobra.Command {
	return newAcceptanceCmd(machine, deps, "apply")
}
func newResolveCmd(machine *bool, deps Dependencies) *cobra.Command {
	return newAcceptanceCmd(machine, deps, "resolve")
}
func newAcceptanceCmd(machine *bool, deps Dependencies, verb string) *cobra.Command {
	var flags operationFlags
	var key string
	argument, description := "PLAN_ID", "Accept a plan for detached execution on the target"
	valid := jobs.ValidPlanID
	if verb == "resolve" {
		argument, description = "OPERATION_ID", "Resolve deployment recovery; SQLite tasks use brine archive sqlite resolve"
		valid = jobs.ValidID
	}
	cmd := &cobra.Command{Use: verb + " " + argument + " --target NAME", Short: description, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !valid(args[0]) || !transport.ValidTargetName(flags.target) || (key != "" && !jobs.ValidID(key)) {
			return result.New(result.InvalidUsage, nil)
		}
		if cmd.Flags().Changed("idempotency-key") && key == "" {
			return result.New(result.InvalidUsage, nil)
		}
		var keyErr error
		key, keyErr = acceptanceKey(deps, key)
		if keyErr != nil {
			return keyErr
		}
		var accepted jobs.Accepted
		var err error
		if verb == "resolve" {
			accepted, err = requestAcceptance(cmd.Context(), deps, flags, verb, dispatch.ResolveArgs{OperationID: args[0], IdempotencyKey: key})
		} else {
			accepted, err = acceptPlan(cmd.Context(), deps, flags, args[0], key)
		}
		if err != nil {
			return err
		}
		if *machine {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), accepted))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Accepted operation %s. Check with %s.\n", accepted.OperationID, flags.command("status", "--operation", accepted.OperationID))
		return err
	}}
	flags.register(cmd)
	cmd.Flags().StringVar(&key, "idempotency-key", "", "Reuse this key to recover the same operation after a lost response")
	return cmd
}
func acceptanceKey(deps Dependencies, key string) (string, error) {
	if key != "" {
		return key, nil
	}
	key, err := randomOperationKey()
	if err != nil {
		return "", err
	}
	// Generated keys are safe correlation IDs, not request values or secrets.
	if _, err := fmt.Fprintf(deps.Stderr, "idempotency_key=%s\n", key); err != nil {
		return "", result.New(result.InternalError, err)
	}
	return key, nil
}

func acceptPlan(ctx context.Context, deps Dependencies, f operationFlags, planID, key string) (jobs.Accepted, error) {
	if !jobs.ValidPlanID(planID) || !jobs.ValidID(key) {
		return jobs.Accepted{}, result.New(result.InvalidUsage, nil)
	}
	return requestAcceptance(ctx, deps, f, "apply", dispatch.ApplyArgs{PlanID: planID, IdempotencyKey: key})
}

func requestAcceptance(ctx context.Context, deps Dependencies, f operationFlags, verb string, args any) (jobs.Accepted, error) {
	response, err := f.call(ctx, deps, verb, args)
	if err != nil {
		return jobs.Accepted{}, err
	}
	accepted, ok := response.Data.(jobs.Accepted)
	if !response.OK || !ok || accepted.Status != "accepted" || !jobs.ValidID(accepted.OperationID) {
		return jobs.Accepted{}, result.New(result.TransportInvalidResponse, nil)
	}
	return accepted, nil
}

func readOperationPage(ctx context.Context, deps Dependencies, f operationFlags, id string, cursor uint64) (jobs.Status, error) {
	if !jobs.ValidID(id) {
		return jobs.Status{}, result.New(result.InvalidUsage, nil)
	}
	response, err := f.call(ctx, deps, "operation", dispatch.OperationArgs{OperationID: id, AfterCursor: cursor})
	if err != nil {
		return jobs.Status{}, err
	}
	if !response.OK {
		if response.Error == nil || !result.KnownCode(response.Error.Code) {
			return jobs.Status{}, result.New(result.TransportInvalidResponse, nil)
		}
		return jobs.Status{}, result.New(response.Error.Code, nil)
	}
	status, ok := response.Data.(jobs.Status)
	if !ok {
		return jobs.Status{}, result.New(result.TransportInvalidResponse, nil)
	}
	if err := checkOperationPage(id, cursor, status); err != nil {
		return jobs.Status{}, err
	}
	return status, nil
}

func checkOperationPage(id string, cursor uint64, status jobs.Status) error {
	if status.Operation.ID != id {
		return result.New(result.TransportInvalidResponse, nil)
	}
	previous := cursor
	for _, event := range status.Events {
		if event.Sequence <= previous {
			return result.New(result.TransportInvalidResponse, nil)
		}
		previous = event.Sequence
	}
	if status.NextCursor != previous {
		return result.New(result.TransportInvalidResponse, nil)
	}
	return nil
}

func newOperationStatusCmd(machine *bool, modes *machineModes, deps Dependencies) *cobra.Command {
	var flags operationFlags
	var id string
	var cursor uint64
	cmd := &cobra.Command{Use: "status [APP] --target NAME", Short: "Read app releases and health, or poll an operation", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("operation") && cmd.Flags().Changed("after-cursor") {
			return result.New(result.InvalidUsage, nil)
		}
		if !cmd.Flags().Changed("operation") {
			return appStatus(cmd, deps, flags, *modes, args)
		}
		if len(args) != 0 {
			return result.New(result.InvalidUsage, nil)
		}
		if !jobs.ValidID(id) || !transport.ValidTargetName(flags.target) {
			return result.New(result.InvalidUsage, nil)
		}
		status, err := readOperationPage(cmd.Context(), deps, flags, id, cursor)
		if err != nil {
			return err
		}
		if *machine {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Success(cmd.CommandPath(), status))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Operation %s: %s\nEvents: %d; next cursor: %d\n", id, status.Operation.State, len(status.Events), status.NextCursor)
		if err != nil {
			return err
		}
		if r := status.ResolvedBy; r != nil {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "Resolved by %s: %s\n", r.ID, r.State); err != nil {
				return err
			}
		}
		guidance := recoveryGuidance(flags, status.Operation, status.Events, cursor == 0 && len(status.Events) < jobs.EventPageLimit)
		if guidance != "" && (status.ResolvedBy == nil || status.ResolvedBy.State != ops.Succeeded) {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), guidance)
		}
		return err
	}}
	flags.register(cmd)
	cmd.Flags().StringVar(&id, "operation", "", "Accepted operation ID")
	cmd.Flags().Uint64Var(&cursor, "after-cursor", 0, "Return events after this sequence number")
	return cmd
}
func newHostRunOpCmd(deps Dependencies) *cobra.Command {
	return &cobra.Command{Use: "run-op OPERATION_ID", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		uid := deps.HostUID
		if uid == nil {
			uid = os.Geteuid
		}
		if uid() == 0 {
			return result.New(result.DispatchRootRefused, nil)
		}
		if !jobs.ValidID(args[0]) {
			return result.New(result.InvalidUsage, nil)
		}
		if deps.HostOperationRunner == nil {
			return result.New(result.DependencyMissing, nil)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), systemd.JobRuntimeLimit)
		defer cancel()
		return deps.HostOperationRunner.Run(ctx, args[0])
	}}
}

// targetsDir is the private client target directory: --config-dir, or the
// user configuration directory's brine/targets.
func (f operationFlags) targetsDir() (string, error) {
	if f.configDir != "" {
		return f.configDir, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "brine", "targets"), nil
}

func (f operationFlags) loadTarget(deps Dependencies) (transport.Target, error) {
	dir, err := f.targetsDir()
	if err != nil {
		return transport.Target{}, err
	}
	load := deps.LoadOperationTarget
	if load == nil {
		load = loadOperationTarget
	}
	target, err := load(dir, f.target)
	if err != nil {
		return transport.Target{}, err
	}
	return target, nil
}
