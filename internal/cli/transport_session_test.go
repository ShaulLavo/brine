package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

func TestBindTransportSessionResolvesConfigDirAndSharesAcrossAdapters(t *testing.T) {
	customDir := targetConfig(t)
	wantPins := filepath.Join(customDir, "pins")

	sentinel := errors.New("lookpath-seam")
	deps := Dependencies{
		Context:           context.Background(),
		TransportLookPath: func(string) (string, error) { return "", sentinel },
	}
	flags := operationFlags{target: "fixture", configDir: customDir}

	closeSession, boundDeps, err := bindTransportSession(deps, flags)
	if err != nil {
		t.Fatalf("bindTransportSession failed: %v", err)
	}
	t.Cleanup(func() { _ = closeSession() })

	checked, ok := boundDeps.OperationClient.(sourceCheckedClient)
	if !ok {
		t.Fatalf("expected a source-checked session, got %T", boundDeps.OperationClient)
	}
	if !isSession(checked.inner) {
		t.Fatalf("expected *transport.Session, got %T", checked.inner)
	}
	if got := operationClientFor(boundDeps, "", wantPins); got != boundDeps.OperationClient {
		t.Fatalf("operationClientFor did not return bound session: %T", got)
	}
	if got := logsClientFor(boundDeps, "", wantPins); got != boundDeps.OperationClient {
		t.Fatalf("logsClientFor did not share bound session: %T", got)
	}
	if err := closeSession(); err != nil {
		t.Fatalf("closeSession failed: %v", err)
	}
	if err := closeSession(); err != nil {
		t.Fatalf("idempotent closeSession failed: %v", err)
	}

	// Single-RPC default (no bindTransportSession) returns stateless transport.Client.
	stateless := operationClientFor(deps, "", wantPins)
	checkedStateless, ok := stateless.(sourceCheckedClient)
	if !ok {
		t.Fatalf("expected a source-checked client, got %T", stateless)
	}
	client, ok := checkedStateless.inner.(transport.Client)
	if !ok {
		t.Fatalf("expected stateless transport.Client, got %T", checkedStateless.inner)
	}
	if client.KnownHostsDir != wantPins {
		t.Fatalf("stateless KnownHostsDir = %q, want %q", client.KnownHostsDir, wantPins)
	}
	if _, lookErr := client.LookPath("ssh"); !errors.Is(lookErr, sentinel) {
		t.Fatalf("stateless client did not inherit TransportLookPath: %v", lookErr)
	}

	// bindMultiRPCSession(multiRPC=false) keeps stateless default.
	noopClose, singleDeps, err := bindMultiRPCSession(deps, flags, false)
	if err != nil {
		t.Fatalf("bindMultiRPCSession(false) failed: %v", err)
	}
	if singleDeps.OperationClient != nil {
		t.Fatalf("expected nil OperationClient for single-RPC mode, got %T", singleDeps.OperationClient)
	}
	if err := noopClose(); err != nil {
		t.Fatalf("noopClose failed: %v", err)
	}
}

func TestTUIBindTransportSessionOwnsDefaultSession(t *testing.T) {
	customDir := targetConfig(t)

	var seenClient OperationClient
	var out, errout bytes.Buffer
	deps := Dependencies{
		Context: context.Background(),
		Stdin:   strings.NewReader(""),
		Stdout:  &out,
		Stderr:  &errout,
	}
	withTestTerminal(t, &deps)
	deps.RunTUI = func(_ context.Context, model tea.Model, _ io.Reader, _ io.Writer) (tea.Model, error) {
		m := model.(tuiModel)
		host, ok := m.host.(connectedHost)
		if !ok {
			t.Fatalf("expected connectedHost, got %T", m.host)
		}
		seenClient = host.deps.OperationClient
		return model, nil
	}

	if err := Execute(deps, []string{"tui", "--target", "fixture", "--config-dir", customDir}); err != nil {
		t.Fatalf("tui execution failed: %v", err)
	}
	if checked, ok := seenClient.(sourceCheckedClient); !ok || !isSession(checked.inner) {
		t.Fatalf("expected default TUI composition to bind *transport.Session, got %T", seenClient)
	}
}

func TestLocalCommandCreatesNoTransportSession(t *testing.T) {
	var out, errout bytes.Buffer
	deps := Dependencies{
		Context:           context.Background(),
		Stdin:             strings.NewReader(""),
		Stdout:            &out,
		Stderr:            &errout,
		Version:           "test-version",
		TransportLookPath: func(string) (string, error) { panic("local command resolved ssh") },
	}
	if err := Execute(deps, []string{"version", "--json"}); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	var env result.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || !env.OK {
		t.Fatalf("invalid version output: %s %v", out.String(), err)
	}
}

func isSession(client OperationClient) bool {
	_, ok := client.(*transport.Session)
	return ok
}
