package cli

import (
	"path/filepath"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

func noopSessionClose() error { return nil }

// bindTransportSession constructs a per-invocation ControlMaster session after
// --config-dir resolves, keeping it behind Dependencies.OperationClient so
// multi-RPC commands and the TUI share one session across adapters. Single-RPC
// commands omit this call and stay on the stateless transport.Client.
func bindTransportSession(deps Dependencies, flags operationFlags) (func() error, Dependencies, error) {
	if deps.OperationClient != nil {
		return noopSessionClose, deps, nil
	}
	dir, err := flags.targetsDir()
	if err != nil {
		return noopSessionClose, deps, err
	}
	session := transport.NewSession(transport.SessionConfig{
		KnownHostsDir: filepath.Join(dir, "pins"),
		LookPath:      deps.TransportLookPath,
	})
	deps.OperationClient = checkHostSource(deps, flags.configDir, session)
	return closeOnHangup(session.Close), deps, nil
}

func bindMultiRPCSession(deps Dependencies, flags operationFlags, multiRPC bool) (func() error, Dependencies, error) {
	if !multiRPC {
		return noopSessionClose, deps, nil
	}
	return bindTransportSession(deps, flags)
}

func closeSessionInto(closeFn func() error, errp *error) {
	if closeErr := closeFn(); closeErr != nil && *errp == nil {
		*errp = result.New(result.InternalError, closeErr)
	}
}

// configDir is the operator's --config-dir flag; knownHostsDir is resolved.
func operationClientFor(deps Dependencies, configDir, knownHostsDir string) OperationClient {
	if deps.OperationClient != nil {
		return deps.OperationClient
	}
	return checkHostSource(deps, configDir, transport.Client{
		KnownHostsDir: knownHostsDir,
		LookPath:      deps.TransportLookPath,
	})
}

func logsClientFor(deps Dependencies, configDir, knownHostsDir string) LogsClient {
	if deps.LogsClient != nil {
		return deps.LogsClient
	}
	return operationClientFor(deps, configDir, knownHostsDir)
}
