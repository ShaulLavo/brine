package cli

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

type closableOperationClient interface {
	OperationClient
	Close() error
}

// invocationSession lazily constructs per-invocation ControlMaster sessions
// after --config-dir resolves, keeping them behind Dependencies.OperationClient
// and closing every owned master at invocation end.
type invocationSession struct {
	open     func(knownHostsDir string) closableOperationClient
	mu       sync.Mutex
	closed   bool
	sessions map[string]closableOperationClient
}

func newInvocationSession(open func(string) closableOperationClient) *invocationSession {
	if open == nil {
		open = defaultTransportSession
	}
	return &invocationSession{
		open:     open,
		sessions: make(map[string]closableOperationClient),
	}
}

func defaultTransportSession(knownHostsDir string) closableOperationClient {
	return transport.NewSession(transport.SessionConfig{KnownHostsDir: knownHostsDir})
}

func (s *invocationSession) forKnownHostsDir(knownHostsDir string) OperationClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return closedOperationClient{}
	}
	client := s.sessions[knownHostsDir]
	if client == nil {
		client = s.open(knownHostsDir)
		s.sessions[knownHostsDir] = client
	}
	return client
}

func (s *invocationSession) Call(ctx context.Context, target transport.Target, request dispatch.Request) (result.Envelope, error) {
	dir, err := (operationFlags{}).targetsDir()
	if err != nil {
		return result.Envelope{}, result.New(result.TransportInvalidTarget, err)
	}
	return s.forKnownHostsDir(filepath.Join(dir, "pins")).Call(ctx, target, request)
}

func (s *invocationSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	sessions := make([]closableOperationClient, 0, len(s.sessions))
	for _, session := range s.sessions {
		sessions = append(sessions, session)
	}
	clear(s.sessions)
	s.mu.Unlock()

	var closeErrs []error
	for _, session := range sessions {
		closeErrs = append(closeErrs, session.Close())
	}
	return errors.Join(closeErrs...)
}

type closedOperationClient struct{}

func (closedOperationClient) Call(_ context.Context, _ transport.Target, _ dispatch.Request) (result.Envelope, error) {
	return result.Envelope{}, result.New(result.TransportFailure, errors.New("transport session closed"))
}

func operationClientFor(deps Dependencies, knownHostsDir string) OperationClient {
	if inv, ok := deps.OperationClient.(*invocationSession); ok {
		return inv.forKnownHostsDir(knownHostsDir)
	}
	if deps.OperationClient != nil {
		return deps.OperationClient
	}
	return transport.Client{KnownHostsDir: knownHostsDir}
}

func logsClientFor(deps Dependencies, knownHostsDir string) LogsClient {
	if deps.LogsClient != nil {
		return deps.LogsClient
	}
	return operationClientFor(deps, knownHostsDir)
}

func bindTUITransportSession(deps Dependencies, flags operationFlags) (func() error, Dependencies, error) {
	noop := func() error { return nil }
	if deps.OperationClient != nil {
		inv, ok := deps.OperationClient.(*invocationSession)
		if !ok {
			return noop, deps, nil
		}
		dir, err := flags.targetsDir()
		if err != nil {
			return noop, deps, err
		}
		deps.OperationClient = inv.forKnownHostsDir(filepath.Join(dir, "pins"))
		return inv.Close, deps, nil
	}
	dir, err := flags.targetsDir()
	if err != nil {
		return noop, deps, err
	}
	session := defaultTransportSession(filepath.Join(dir, "pins"))
	deps.OperationClient = session
	return session.Close, deps, nil
}
