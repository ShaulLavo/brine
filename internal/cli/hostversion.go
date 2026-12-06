package cli

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

// sourceCheckedClient refuses to send a request to a host that runs another
// build. The client and host match when their source identities are equal;
// a binary that claims no source never matches.
// A client bound to a multi-RPC session remembers matched targets, so a
// command pings each host once; the host still checks each request's source.
// configDir is the operator's --config-dir, repeated in the remedy command.
type sourceCheckedClient struct {
	inner     OperationClient
	source    *string
	configDir string
	matched   *sync.Map
}

func checkHostSource(deps Dependencies, configDir string, inner OperationClient) OperationClient {
	return sourceCheckedClient{inner: inner, source: buildsource.FromSettings(deps.Version, deps.BuildSettings).Source, configDir: configDir, matched: &sync.Map{}}
}

// Call pings once per target to refuse a host of another build before
// sending anything, then sends every request but ping with this client's
// source, so a host that changed build after the ping refuses it.
func (c sourceCheckedClient) Call(ctx context.Context, t transport.Target, request dispatch.Request) (result.Envelope, error) {
	if request.Op == "ping" {
		return c.inner.Call(ctx, t, request)
	}
	if err := c.check(ctx, t); err != nil {
		return result.Envelope{}, err
	}
	request.Source = *c.source
	envelope, err := c.inner.Call(ctx, t, request)
	code := mismatchRecheckCode(err)
	if code == "" {
		return envelope, err
	}
	return result.Envelope{}, c.recheckAfterRefusal(ctx, t, code, err)
}

func mismatchRecheckCode(err error) result.Code {
	var domain *result.Error
	if !errors.As(err, &domain) {
		return ""
	}
	if domain.Code() == result.HostVersionMismatch || domain.Code() == result.DispatchInvalidRequest {
		return domain.Code()
	}
	return ""
}

// recheckAfterRefusal runs a diagnostic ping without replaying the refused
// request. A host rolled back to a pre-binding build rejects the unknown
// source field with dispatch_invalid_request; the ping identifies that build
// so the caller still gets host_version_mismatch with the upgrade remedy.
func (c sourceCheckedClient) recheckAfterRefusal(ctx context.Context, t transport.Target, code result.Code, original error) error {
	c.matched.Delete(targetKey(t))
	recheck := c.check(ctx, t)
	if result.HasCode(recheck, result.HostVersionMismatch) {
		return recheck
	}
	if recheck != nil || code != result.HostVersionMismatch {
		return original
	}
	return c.mismatch(t, dispatch.PingData{Source: c.source})
}

func targetKey(t transport.Target) string {
	return t.Name + "\x00" + t.Destination + "\x00" + t.PinnedHostKey
}

func (c sourceCheckedClient) check(ctx context.Context, t transport.Target) error {
	key := targetKey(t)
	if _, ok := c.matched.Load(key); ok {
		return nil
	}
	envelope, err := c.inner.Call(ctx, t, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "ping", RequestID: "source-check", Args: json.RawMessage(`{}`)})
	if err != nil {
		return err
	}
	ping, ok := envelope.Data.(dispatch.PingData)
	if !ok {
		return result.New(result.TransportInvalidResponse, nil)
	}
	if c.source != nil && ping.Source != nil && *ping.Source == *c.source {
		c.matched.Store(key, struct{}{})
		return nil
	}
	return c.mismatch(t, ping)
}

func (c sourceCheckedClient) mismatch(t transport.Target, ping dispatch.PingData) error {
	return result.VersionMismatch(result.VersionDiagnostics{
		ClientSource: c.source,
		HostSource:   ping.Source,
		HostVersion:  ping.ServerVersion,
		Command:      operationFlags{target: t.Name, configDir: c.configDir}.command("upgrade", "--admin", "DEST", "--host-binary", "PATH"),
	})
}
