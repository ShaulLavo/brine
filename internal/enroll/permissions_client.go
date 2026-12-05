package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/transport"
)

type PermissionsClient struct{ Runner localexec.InputRunner }

const permissionsHostCommand = `if [ "$(id -u)" -eq 0 ]; then exec /usr/local/bin/brine host permissions --json; else exec sudo -n /usr/local/bin/brine host permissions --json; fi`

func (c PermissionsClient) Call(ctx context.Context, target transport.Target, configDir, admin string, request PermissionsRequest) (PermissionsResponse, error) {
	stdout, runErr, err := (adminHelper{Runner: c.Runner}).call(ctx, target, configDir, admin, permissionsHostCommand, func(identityKey []byte, hostKey string) ([]byte, error) {
		request.IdentityKey = identityKey
		request.HostKey = hostKey
		return json.Marshal(request)
	})
	if err != nil {
		return PermissionsResponse{}, err
	}
	response, err := decodePermissionsResponse(stdout, request)
	if err != nil {
		return PermissionsResponse{}, err
	}
	if runErr != nil {
		return PermissionsResponse{}, result.New(result.TransportFailure, errors.New("operator request outcome unknown; inspect permissions status with the same idempotency key"))
	}
	return response, nil
}

// adminHelper runs one fixed root helper over explicitly selected operator
// admin SSH, pinned to the enrolled host key, and binds the request to the
// enrollment's identity key. The request travels on stdin, never in argv.
type adminHelper struct{ Runner localexec.InputRunner }

// call returns the helper's stdout, the SSH run error (an unknown outcome when
// set) and a setup error that means nothing was sent.
func (c adminHelper) call(ctx context.Context, target transport.Target, configDir, admin, hostCommand string, encode func(identityKey []byte, hostKey string) ([]byte, error)) ([]byte, error, error) {
	if err := target.Validate(); err != nil {
		return nil, nil, err
	}
	if !adminDestination.MatchString(admin) {
		return nil, nil, result.New(result.InvalidUsage, nil)
	}
	key, err := clientKey(filepath.Join(configDir, target.Name+".identity-key"), false)
	if err != nil {
		return nil, nil, result.New(result.TransportInvalidTarget, err)
	}
	defer clear(key)
	pin, err := (transport.Client{KnownHostsDir: filepath.Join(configDir, "pins")}).PinnedHostFile(target)
	if err != nil {
		return nil, nil, err
	}
	raw, err := encode(key, target.PinnedHostKey)
	if err != nil {
		return nil, nil, err
	}
	defer clear(raw)
	includeFork := transport.SupportsForkAfterAuth(c.Runner, "ssh")
	var environment []string
	if agent := os.Getenv("SSH_AUTH_SOCK"); agent != "" {
		environment = []string{"SSH_AUTH_SOCK=" + agent}
	}
	runner := c.Runner
	if runner == nil {
		runner = localexec.ExecRunner{}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := localexec.Command{Path: "ssh", Args: adminHelperSSHArgs(admin, pin, hostCommand, includeFork), Stdin: raw, Env: environment, OutputLimit: dispatch.ResponseLimit}
	out, runErr := runner.RunInput(ctx, cmd)
	if runErr != nil && includeFork && transport.ConfirmUnsupportedForkAfterAuth(ctx, c.Runner, "ssh", runErr, out.Stderr) {
		cmd.Args = adminHelperSSHArgs(admin, pin, hostCommand, false)
		out, runErr = runner.RunInput(ctx, cmd)
	}
	return out.Stdout, runErr, nil
}

func adminHelperSSHArgs(admin, pin, hostCommand string, includeForkAfterAuth bool) []string {
	args := adminArgs(admin, includeForkAfterAuth)
	args = args[:len(args)-2]
	return append(args, "-o", "BatchMode=yes", "-o", "UserKnownHostsFile="+pin, "-o", "GlobalKnownHostsFile=none", "-o", "HostKeyAlias=brine-pin", "-o", "HostKeyAlgorithms=ssh-ed25519", "-o", "VerifyHostKeyDNS=no", "-o", "UpdateHostKeys=no", "-o", "CheckHostIP=no", "--", admin, hostCommand)
}

func decodePermissionsResponse(raw []byte, request PermissionsRequest) (PermissionsResponse, error) {
	invalid := func() (PermissionsResponse, error) {
		return PermissionsResponse{}, result.New(result.TransportInvalidResponse, nil)
	}
	data, err := decodeAdminEnvelope(raw, "brine host permissions")
	if err != nil {
		return PermissionsResponse{}, err
	}
	response, err := decodePermissionData(data, request.Action)
	if err != nil {
		return invalid()
	}
	if !validPermissionResponse(response, request) {
		return invalid()
	}
	return response, nil
}

// decodeAdminEnvelope strictly decodes one root helper's machine envelope and
// returns its data, or the helper's known error with its fixed message.
func decodeAdminEnvelope(raw []byte, command string) (json.RawMessage, error) {
	invalid := result.New(result.TransportInvalidResponse, nil)
	if len(raw) > dispatch.ResponseLimit {
		return nil, invalid
	}
	fields, err := strictjson.Object(raw, "schema_version", "command", "ok", "data", "error")
	if err != nil {
		return nil, invalid
	}
	version, err := strictjson.Value[int](fields["schema_version"])
	if err != nil || version != result.SchemaVersion {
		return nil, invalid
	}
	name, err := strictjson.Value[string](fields["command"])
	if err != nil || name != command {
		return nil, invalid
	}
	ok, err := strictjson.Value[bool](fields["ok"])
	if err != nil {
		return nil, invalid
	}
	if !ok {
		if !bytes.Equal(bytes.TrimSpace(fields["data"]), []byte("null")) {
			return nil, invalid
		}
		return nil, adminResponseError(fields["error"], command)
	}
	if !bytes.Equal(bytes.TrimSpace(fields["error"]), []byte("null")) {
		return nil, invalid
	}
	return fields["data"], nil
}

func adminResponseError(raw []byte, command string) error {
	var failure result.MachineError
	invalid := result.New(result.TransportInvalidResponse, nil)
	fields, err := strictjson.Object(raw, "code", "message", "retryable")
	if err != nil {
		return invalid
	}
	failure.Code, err = strictjson.Value[result.Code](fields["code"])
	if err != nil || !result.KnownCode(failure.Code) {
		return invalid
	}
	failure.Message, err = strictjson.Value[string](fields["message"])
	if err != nil {
		return invalid
	}
	failure.Retryable, err = strictjson.Value[bool](fields["retryable"])
	if err != nil {
		return invalid
	}
	domain := result.New(failure.Code, nil)
	expected := result.Failure(command, domain).Error
	if failure.Message != expected.Message || failure.Retryable != expected.Retryable {
		return invalid
	}
	return domain
}

func validPermissionResponse(response PermissionsResponse, request PermissionsRequest) bool {
	switch request.Action {
	case "show":
		return response.PolicyHash != "" && response.Permissions != nil && response.Plan == nil && response.Operation == nil
	case "plan":
		return response.Plan != nil && validPermissionPlanResponse(*response.Plan) && response.Operation == nil && response.Permissions == nil
	case "apply", "status":
		return response.Operation != nil && validPermissionOperationResponse(*response.Operation, request) && response.Plan == nil && response.Permissions == nil
	}
	return false
}

func validPermissionPlanResponse(plan PermissionsPlan) bool {
	return permissionID.MatchString(plan.ID) && permissionID.MatchString(plan.BeforeHash) && permissionID.MatchString(plan.AfterHash) && plan.EnrollmentID != "" && plan.NoOp == (plan.BeforeHash == plan.AfterHash)
}

func validPermissionOperationResponse(op PermissionsOperation, request PermissionsRequest) bool {
	validState := op.State == "succeeded" || op.State == "intent" || op.State == "recovery_required"
	return validState && op.ID == request.IdempotencyKey && permissionID.MatchString(op.PlanID) && (request.Action != "apply" || op.PlanID == request.PlanID)
}
