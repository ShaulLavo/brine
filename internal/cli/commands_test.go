package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime/debug"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"
)

func testDependencies(t *testing.T, stdout, stderr io.Writer) Dependencies {
	t.Helper()
	return Dependencies{
		Context: context.Background(),
		Stdin:   strings.NewReader(""),
		Stdout:  stdout,
		Stderr:  stderr,
		Version: "0.1.0-dev",
		LookPath: func(name string) (string, error) {
			t.Fatalf("unexpected lookup for %q", name)
			return "", errors.New("unexpected lookup")
		},
		RunTUI: runTUIStub(func() error {
			t.Fatal("unexpected TUI invocation")
			return nil
		}),
	}
}

func assertStreams(t *testing.T, stdout, stderr *bytes.Buffer, want string) {
	t.Helper()
	if stdout.String() != want || stderr.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q; want stdout = %q and empty stderr", stdout.String(), stderr.String(), want)
	}
}

func TestVersionOutput(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"human", []string{"version"}, unstampedVersionHuman},
		{"json", []string{"version", "--json", "--no-input"}, unstampedVersionJSON},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(testDependencies(t, &stdout, &stderr))
			root.SetArgs(tt.args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			assertStreams(t, &stdout, &stderr, tt.want)
		})
	}
}

func TestVersionSource(t *testing.T) {
	var stdout, stderr bytes.Buffer
	deps := testDependencies(t, &stdout, &stderr)
	deps.Version = "test-version"
	root := NewRootCommand(deps)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	assertStreams(t, &stdout, &stderr, "brine test-version\nsource unknown (no VCS revision recorded)\n")
	const revision = "0123456789abcdef0123456789abcdef01234567"
	for _, tt := range []struct {
		name     string
		settings []debug.BuildSetting
		human    string
		json     string
	}{
		{"clean", []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "false"}}, "brine test-version\nsource test-version+" + revision + "\n", `{"version":"test-version","source":"test-version+` + revision + `","revision":"` + revision + `","modified":false}`},
		{"modified", []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "true"}}, "brine test-version\nsource unknown (built from a modified tree)\n", `{"version":"test-version","source":null,"revision":"` + revision + `","modified":true}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, args := range [][]string{{"version"}, {"version", "--json"}} {
				var stdout, stderr bytes.Buffer
				deps := testDependencies(t, &stdout, &stderr)
				deps.Version = "test-version"
				deps.BuildSettings = tt.settings
				root := NewRootCommand(deps)
				root.SetArgs(args)
				if err := root.Execute(); err != nil {
					t.Fatal(err)
				}
				want := tt.human
				if len(args) == 2 {
					want = `{"schema_version":1,"command":"brine version","ok":true,"data":` + tt.json + `,"error":null}` + "\n"
				}
				assertStreams(t, &stdout, &stderr, want)
			}
		})
	}
}

const unstampedVersionHuman = "brine 0.1.0-dev\nsource unknown (no VCS revision recorded)\n"

const unstampedVersionJSON = `{"schema_version":1,"command":"brine version","ok":true,"data":{"version":"0.1.0-dev","source":null,"revision":null,"modified":false},"error":null}` + "\n"

func TestTUIFlagRefusal(t *testing.T) {
	for _, args := range [][]string{
		{"tui", "--json"},
		{"--no-input", "tui"},
		{"tui", "--json", "--no-input"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(testDependencies(t, &stdout, &stderr))
			root.SetArgs(args)
			err := root.Execute()
			if err == nil || err.Error() != "tui is interactive; remove --json, --jsonl and --no-input" {
				t.Fatalf("error = %v", err)
			}
			assertStreams(t, &stdout, &stderr, "")
		})
	}
}

func TestTUIReceivesContextAndStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	deps := testDependencies(t, &stdout, &stderr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps.Context = ctx
	deps.Stdin = strings.NewReader("test input")
	withTestTerminal(t, &deps)
	wantErr := errors.New("runner failure")
	var session context.Context
	deps.RunTUI = func(gotCtx context.Context, model tea.Model, stdin io.Reader, output io.Writer) (tea.Model, error) {
		session = gotCtx
		if stdin != deps.Stdin || output != deps.Stdout {
			t.Fatal("runner did not receive injected streams")
		}
		if m, ok := model.(tuiModel); !ok || m.ctx != gotCtx || m.screen != screenTargets {
			t.Fatalf("runner received %T, not the session's target picker", model)
		}
		if gotCtx.Err() != nil {
			t.Fatal("session started canceled")
		}
		cancel()
		if !errors.Is(gotCtx.Err(), context.Canceled) {
			t.Fatal("runner context did not receive cancellation")
		}
		return model, wantErr
	}
	root := NewRootCommand(deps)
	root.SetArgs([]string{"tui"})
	if err := root.Execute(); err != wantErr {
		t.Fatalf("error = %v; want unchanged runner error", err)
	}
	if session == nil {
		t.Fatal("runner was not called")
	}
	assertStreams(t, &stdout, &stderr, "")
}

func TestTUISessionCanceledWhenRunnerReturns(t *testing.T) {
	var stdout, stderr bytes.Buffer
	deps := testDependencies(t, &stdout, &stderr)
	withTestTerminal(t, &deps)
	var session context.Context
	deps.RunTUI = func(ctx context.Context, model tea.Model, _ io.Reader, _ io.Writer) (tea.Model, error) {
		session = ctx
		return model, nil
	}
	if err := Execute(deps, []string{"tui", "--config-dir", t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if session == nil || !errors.Is(session.Err(), context.Canceled) {
		t.Fatal("session reads were not canceled after the runner returned")
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestJSONWriterError(t *testing.T) {
	for _, command := range []string{"version", "doctor"} {
		t.Run(command, func(t *testing.T) {
			var stderr bytes.Buffer
			wantErr := errors.New("write failure")
			deps := testDependencies(t, failingWriter{wantErr}, &stderr)
			configureDoctorFixture(t, &deps)
			root := NewRootCommand(deps)
			root.SetArgs([]string{command, "--json"})
			if err := root.Execute(); err != wantErr {
				t.Fatalf("error = %v; want unchanged write error", err)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q; want empty stderr", stderr.String())
			}
		})
	}
}

func TestCommandTreesAreIndependent(t *testing.T) {
	var firstOut, secondOut, stderr bytes.Buffer
	first := NewRootCommand(testDependencies(t, &firstOut, &stderr))
	second := NewRootCommand(testDependencies(t, &secondOut, &stderr))
	first.SetArgs([]string{"version", "--json"})
	second.SetArgs([]string{"version"})
	for _, root := range []*cobra.Command{first, second} {
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	assertStreams(t, &firstOut, &stderr, unstampedVersionJSON)
	assertStreams(t, &secondOut, &stderr, unstampedVersionHuman)
}

func TestParserErrorsLeaveStreamsEmpty(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown command", []string{"not-a-command"}, `unknown command "not-a-command" for "brine"`},
		{"unknown flag", []string{"version", "--not-a-flag"}, "Invalid command or arguments. Use --help for usage."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(testDependencies(t, &stdout, &stderr))
			root.SetArgs(tt.args)
			if err := root.Execute(); err == nil || err.Error() != tt.want {
				t.Fatalf("error = %v; want %q", err, tt.want)
			}
			assertStreams(t, &stdout, &stderr, "")
		})
	}
}

func TestHelpUsesCommandOutput(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"doctor", "--help"}, {"help", "tui"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(testDependencies(t, &stdout, &stderr))
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout.String(), "Usage:") || stderr.Len() != 0 {
				t.Fatalf("stdout = %q, stderr = %q; want help only on stdout", stdout.String(), stderr.String())
			}
		})
	}
}

func TestRootHelpDescribesShippedStatelessCapabilities(t *testing.T) {
	var out, stderr bytes.Buffer
	deps := testDependencies(t, &out, &stderr)
	if err := Execute(deps, []string{"--help"}); err != nil {
		t.Fatal(err)
	}
	help := out.String()
	if strings.Contains(help, "Deployment operations are not implemented yet") {
		t.Fatal("help still denies shipped deployment operations")
	}
	for _, text := range []string{"stateless and persistent apps", "enrolled Linux servers", "brine deploy brine.toml --target NAME --yes", "Acceptance is not completion", "idempotency key", "Persistent apps", "Restore tests", "without changing live data"} {
		if !strings.Contains(help, text) {
			t.Fatalf("help missing %q", text)
		}
	}
}
