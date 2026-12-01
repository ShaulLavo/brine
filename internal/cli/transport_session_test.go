package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/logs"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

type spyClosableClient struct {
	mu       sync.Mutex
	pinsDir  string
	ops      []string
	closed   int
	closeErr error
}

func (s *spyClosableClient) Call(_ context.Context, _ transport.Target, req dispatch.Request) (result.Envelope, error) {
	s.mu.Lock()
	s.ops = append(s.ops, req.Op)
	s.mu.Unlock()
	switch req.Op {
	case "status":
		return result.Success("brine host status", apps.Report{Apps: []apps.Status{}}), nil
	case "logs":
		return result.Success("brine host logs", []logs.Line{{Timestamp: "2026-12-01T00:00:00Z", Priority: 6, Message: "ok"}}), nil
	default:
		return result.Success("brine host "+req.Op, dispatch.PingData{ServerVersion: "spy", ProtocolVersions: []int{1}}), nil
	}
}

func (s *spyClosableClient) Close() error {
	s.mu.Lock()
	s.closed++
	s.mu.Unlock()
	return s.closeErr
}

func TestInvocationSessionResolvesConfigDirBeforeCreationAndSharesAcrossAdapters(t *testing.T) {
	customDir := targetConfig(t)
	wantPins := filepath.Join(customDir, "pins")

	var mu sync.Mutex
	var created []*spyClosableClient
	inv := newInvocationSession(func(pinsDir string) closableOperationClient {
		spy := &spyClosableClient{pinsDir: pinsDir}
		mu.Lock()
		created = append(created, spy)
		mu.Unlock()
		return spy
	})

	var out, errout bytes.Buffer
	deps := Dependencies{
		Context:         context.Background(),
		Stdin:           strings.NewReader(""),
		Stdout:          &out,
		Stderr:          &errout,
		OperationClient: inv,
	}

	// 1. Call status via operationFlags with --config-dir.
	flags := operationFlags{target: "fixture", configDir: customDir}
	if _, err := readAppReport(context.Background(), deps, flags, ""); err != nil {
		t.Fatalf("status call failed: %v", err)
	}
	// 2. Call logs command using the same Dependencies (LogsClient is nil -> shares OperationClient session).
	if err := Execute(deps, []string{"logs", "api", "--target", "fixture", "--config-dir", customDir, "--json"}); err != nil {
		t.Fatalf("logs call failed: %v", err)
	}
	// 3. Call TUI logs adapter using the same Dependencies.
	if _, err := readLogLines(context.Background(), deps, flags, logs.Request{App: "api", Tail: 10}); err != nil {
		t.Fatalf("tui logs adapter failed: %v", err)
	}

	mu.Lock()
	if len(created) != 1 {
		t.Fatalf("expected 1 shared session, got %d", len(created))
	}
	spy := created[0]
	mu.Unlock()

	if spy.pinsDir != wantPins {
		t.Fatalf("session KnownHostsDir = %q, want %q", spy.pinsDir, wantPins)
	}
	spy.mu.Lock()
	gotOps := append([]string(nil), spy.ops...)
	spy.mu.Unlock()
	if strings.Join(gotOps, ",") != "status,logs,logs" {
		t.Fatalf("ops = %v, want [status logs logs]", gotOps)
	}

	if err := inv.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := inv.Close(); err != nil {
		t.Fatalf("idempotent Close failed: %v", err)
	}
	spy.mu.Lock()
	closedCount := spy.closed
	spy.mu.Unlock()
	if closedCount != 1 {
		t.Fatalf("Close called %d times, want 1", closedCount)
	}
}

func TestTUIBindTransportSessionResolvesConfigDirAndCloses(t *testing.T) {
	customDir := targetConfig(t)
	wantPins := filepath.Join(customDir, "pins")

	var openedPins string
	var spy *spyClosableClient
	inv := newInvocationSession(func(pinsDir string) closableOperationClient {
		openedPins = pinsDir
		spy = &spyClosableClient{pinsDir: pinsDir}
		return spy
	})

	var out, errout bytes.Buffer
	deps := Dependencies{
		Context:         context.Background(),
		Stdin:           strings.NewReader(""),
		Stdout:          &out,
		Stderr:          &errout,
		OperationClient: inv,
	}
	withTestTerminal(t, &deps)
	deps.RunTUI = func(ctx context.Context, model tea.Model, _ io.Reader, _ io.Writer) (tea.Model, error) {
		m := model.(tuiModel)
		if _, err := m.host.Apps(ctx); err != nil {
			return model, err
		}
		if _, err := m.host.Logs(ctx, "api"); err != nil {
			return model, err
		}
		return model, nil
	}

	if err := Execute(deps, []string{"tui", "--target", "fixture", "--config-dir", customDir}); err != nil {
		t.Fatalf("tui execution failed: %v", err)
	}
	if openedPins != wantPins {
		t.Fatalf("TUI resolved pins dir = %q, want %q", openedPins, wantPins)
	}
	if spy == nil {
		t.Fatal("expected TUI to open transport session")
	}
	spy.mu.Lock()
	opsCopy := append([]string(nil), spy.ops...)
	closed := spy.closed
	spy.mu.Unlock()
	if strings.Join(opsCopy, ",") != "status,logs" {
		t.Fatalf("TUI ops = %v, want [status logs]", opsCopy)
	}
	if closed != 1 {
		t.Fatalf("TUI did not close transport session cleanly: closed=%d", closed)
	}
}

func TestLocalCommandCreatesNoTransportSession(t *testing.T) {
	var out, errout bytes.Buffer
	deps := Dependencies{
		Context: context.Background(),
		Stdin:   strings.NewReader(""),
		Stdout:  &out,
		Stderr:  &errout,
		Version: "test-version",
	}
	if err := Execute(deps, []string{"version", "--json"}); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	var env result.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || !env.OK {
		t.Fatalf("invalid version output: %s %v", out.String(), err)
	}
}
