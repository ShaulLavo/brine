package enroll

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

// reconcileInstalledCommand runs the installed binary's own host reconcile
// as the runner, the command the boot reconcile unit runs. Every enrolled
// build accepts it, so it settles operations on a host whose build differs
// from this client's.
const reconcileInstalledCommand = "/usr/sbin/runuser -u brine -- /usr/local/bin/brine host reconcile --json"

func reconcileRemoteCommand() string {
	return `if [ "$(id -u)" -eq 0 ]; then exec ` + reconcileInstalledCommand + `; else exec sudo -n ` + reconcileInstalledCommand + `; fi`
}

// ReconcileInstalled runs the installed host build's own reconcile over the
// operator's admin SSH and returns its report. Only the envelope is read, so
// a report from any build passes through.
func (c UpgradeClient) ReconcileInstalled(ctx context.Context, target transport.Target, configDir, admin string) (json.RawMessage, error) {
	if err := target.Validate(); err != nil {
		return nil, err
	}
	if !adminDestination.MatchString(admin) {
		return nil, result.New(result.InvalidUsage, nil)
	}
	pin, err := (transport.Client{KnownHostsDir: filepath.Join(configDir, "pins")}).PinnedHostFile(target)
	if err != nil {
		return nil, err
	}
	includeFork := transport.SupportsForkAfterAuth(c.Runner, "ssh")
	out, runErr := c.admin(ctx, admin, pin, reconcileRemoteCommand(), nil, UpgradeTimeout, &includeFork)
	report, hostErr, decodeErr := decodeReconcileResponse(out.Stdout)
	if decodeErr == nil {
		return report, hostErr
	}
	if runErr != nil {
		return nil, result.New(result.TransportFailure, runErr)
	}
	return nil, decodeErr
}

func decodeReconcileResponse(raw []byte) (json.RawMessage, error, error) {
	invalid := result.New(result.TransportInvalidResponse, nil)
	if len(raw) > dispatch.ResponseLimit {
		return nil, nil, invalid
	}
	var envelope struct {
		Command string          `json:"command"`
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   *struct {
			Code result.Code `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Command != "brine host reconcile" {
		return nil, nil, invalid
	}
	if envelope.OK {
		if !json.Valid(envelope.Data) || len(envelope.Data) == 0 {
			return nil, nil, invalid
		}
		return envelope.Data, nil, nil
	}
	if envelope.Error == nil || !result.KnownCode(envelope.Error.Code) {
		return nil, nil, invalid
	}
	return nil, result.New(envelope.Error.Code, errors.New("the installed build's reconcile failed")), nil
}
