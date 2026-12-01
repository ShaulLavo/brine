package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/ShaulLavo/brine/internal/cli"
	"github.com/ShaulLavo/brine/internal/result"
)

func TestRunExitCodes(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		err  error
		exit int
	}{
		{"success", []string{"version", "--json"}, nil, 0},
		{"operational", []string{"tui"}, result.New(result.InternalError, nil), 1},
		{"usage", []string{"unknown", "--json"}, nil, 2},
		{"dependency", []string{"tui"}, result.New(result.DependencyMissing, nil), 3},
		{"policy", []string{"tui"}, result.New(result.PolicyRefused, nil), 4},
		{"conflict", []string{"tui"}, result.New(result.Conflict, nil), 5},
		{"recovery", []string{"tui"}, result.New(result.RecoveryRequired, nil), 6},
		{"interruption", []string{"tui"}, context.Canceled, 130},
		{"unclassified", []string{"tui"}, errors.New("unsafe output"), 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			runTUI := func(_ context.Context, model tea.Model, _ io.Reader, _ io.Writer) (tea.Model, error) {
				return model, tt.err
			}
			deps := cli.Dependencies{Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &out, Stderr: &diagnostics, Version: "fixture", RunTUI: runTUI}
			if tt.args[0] == "tui" {
				terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
				if err != nil {
					t.Skip("PTY unavailable", err)
				}
				t.Cleanup(func() { terminal.Close() })
				deps.Stdin = terminal
				deps.Stdout = terminal
			}
			if got := run(deps, tt.args); got != tt.exit {
				t.Fatalf("exit = %d; want %d", got, tt.exit)
			}
			if strings.Contains(diagnostics.String(), "unsafe output") {
				t.Fatal("unsafe diagnostic")
			}
		})
	}
}

func TestHostEnvironmentCapturedBeforeClear(t *testing.T) {
	for _, args := range [][]string{{"host", "serve"}, {"--json", "host", "serve"}, {"host", "run-op", "op1"}, {"version"}} {
		cleared, reads := false, 0
		marker, length := captureHostEnvironment(args, func(key string) string {
			if cleared {
				t.Fatal("read trusted host context after clearing it")
			}
			reads++
			if key == "BRINE_AUTHENTICATED" {
				return "deploy"
			}
			if key == "SSH_ORIGINAL_COMMAND" {
				return "untrusted command"
			}
			t.Fatal("captured unexpected environment")
			return ""
		}, func() { cleared = true })
		if cli.HostServeRequested(args) {
			if marker != "deploy" || length != len("untrusted command") || reads != 2 || !cleared {
				t.Fatal("lost captured host context")
			}
		} else if marker != "" || length != 0 || reads != 0 || cleared {
			t.Fatal("run-op or ordinary CLI inherited deploy identity")
		}
	}
}

func TestArchiveRuntimeUsesEnrolledRequesterWithoutAnOperatorRole(t *testing.T) {
	for _, test := range []struct {
		args    []string
		channel string
	}{
		{[]string{"host", "archive-status", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "deploy"},
		{[]string{"host", "archive-prepare", "hello", "--plan"}, ""},
		{[]string{"host", "reconcile"}, ""},
		{[]string{"version"}, ""},
	} {
		if got := runtimeRequesterChannel(context.Background(), test.args, ""); got != test.channel {
			t.Fatal("wrong requester channel", got, test.channel)
		}
	}
}
