package cli

import (
	"context"
	"encoding/json"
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
// command pings each host once.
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

func (c sourceCheckedClient) Call(ctx context.Context, t transport.Target, request dispatch.Request) (result.Envelope, error) {
	if request.Op != "ping" {
		if err := c.check(ctx, t); err != nil {
			return result.Envelope{}, err
		}
	}
	return c.inner.Call(ctx, t, request)
}

func (c sourceCheckedClient) check(ctx context.Context, t transport.Target) error {
	key := t.Name + "\x00" + t.Destination + "\x00" + t.PinnedHostKey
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
	return result.VersionMismatch(result.VersionDiagnostics{
		ClientSource: c.source,
		HostSource:   ping.Source,
		HostVersion:  ping.ServerVersion,
		Command:      operationFlags{target: t.Name, configDir: c.configDir}.command("upgrade", "--admin", "DEST", "--host-binary", "PATH"),
	})
}
