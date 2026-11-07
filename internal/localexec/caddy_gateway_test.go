package localexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/caddy"
)

type gatewayCapabilityCapture struct{ request caddy.GatewayValidation }

func (*gatewayCapabilityCapture) Validate(context.Context, string) error {
	return errors.New("unexpected general validator")
}
func (*gatewayCapabilityCapture) Adapt(context.Context, string) ([]byte, error) {
	return os.ReadFile("../caddy/testdata/gateway-first.json")
}
func (v *gatewayCapabilityCapture) ValidateGateway(_ context.Context, request caddy.GatewayValidation) error {
	v.request = request
	return errors.New("captured before any reload")
}
func (*gatewayCapabilityCapture) Reload(context.Context) error {
	return errors.New("unexpected reload")
}

func gatewayCapability(t *testing.T) caddy.GatewayValidation {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "gen-0"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen-0", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	capture := &gatewayCapabilityCapture{}
	manager, err := caddy.NewManager(root, capture, capture)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	before, err := manager.Observe()
	if err != nil {
		t.Fatal(err)
	}
	site, err := caddy.CommittedGatewaySite(caddy.GatewayHead{Zone: "drops.example.net", ManagePort: 21990, ViewPort: 21991, TLS: caddy.DNS01Cloudflare})
	if err != nil {
		t.Fatal(err)
	}
	main := []byte("www.example.com {\n respond \"operator fixture\"\n}\nimport " + root + "/current/*.caddy\n")
	if _, err = manager.Apply(t.Context(), main, before, caddy.Put(site)); err == nil || capture.request.Candidate() == "" {
		t.Fatal("no semantic validation capability", err)
	}
	return capture.request
}

func TestGatewayValidationFixedEnvironmentAndCommand(t *testing.T) {
	request := gatewayCapability(t)
	t.Setenv("BRINE_ACME_DNS_TOKEN", "ambient-service-secret")
	t.Setenv("HTTP_PROXY", "ambient-proxy-secret")
	process, err := gatewayValidationCommand(t.Context(), request, "/usr/bin/caddy", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(process.command.Args, []string{"/usr/bin/caddy", "validate", "--adapter", "caddyfile", "--config", request.Candidate()}) {
		t.Fatal("not fixed validation argv", process.command.Args)
	}
	if !slices.Contains(process.command.Env, request.Environment()[0]) {
		t.Fatal("fixed validation value missing")
	}
	for _, entry := range process.command.Env {
		if strings.Contains(entry, "ambient-") || strings.HasPrefix(entry, "HTTP_PROXY=") {
			t.Fatal("ambient environment inherited")
		}
	}
	_, _, err = commandEnvironment(request.Environment(), false)
	if err == nil {
		t.Fatal("generic environment allowlist widened")
	}
	process.command.Path = os.Args[0]
	process.command.Args = []string{os.Args[0], "-test.run=^TestGatewayValidationHelper$", "--", "environment"}
	if err = process.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(process.stdout.snapshot().Stdout, request.Environment()[0]) {
		t.Fatal("real child did not receive fixed value")
	}
}

func TestGatewayValidationHelper(t *testing.T) {
	if !slices.Contains(os.Args, "--") {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "environment":
		fmt.Print("BRINE_ACME_DNS_TOKEN=" + os.Getenv("BRINE_ACME_DNS_TOKEN"))
	case "failure":
		fmt.Fprint(os.Stderr, "validation-private-diagnostic")
		os.Exit(7)
	case "overflow":
		fmt.Print(strings.Repeat("x", CommandOutputLimit+1))
	case "timeout":
		<-time.After(30 * time.Second)
	}
	os.Exit(0)
}

func TestGatewayValidationFailuresAreBoundedAndSanitized(t *testing.T) {
	request := gatewayCapability(t)
	for _, mode := range []string{"failure", "overflow", "timeout"} {
		t.Run(mode, func(t *testing.T) { testGatewayValidationFailure(t, request, mode) })
	}
	if err := (ExecRunner{}).validateCaddyGateway(t.Context(), caddy.GatewayValidation{}, t.TempDir(), time.Second); err == nil {
		t.Fatal("zero capability accepted")
	}
	if err := (Session{}).ValidateGateway(t.Context(), request); err == nil {
		t.Fatal("uninitialized session accepted")
	}
}

func testGatewayValidationFailure(t *testing.T, request caddy.GatewayValidation, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	process, err := gatewayValidationCommand(ctx, request, os.Args[0], t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	process.command.Args = []string{os.Args[0], "-test.run=^TestGatewayValidationHelper$", "--", mode}
	err = process.run(ctx)
	var runtimeError *Error
	if !errors.As(err, &runtimeError) || strings.Contains(err.Error(), "private") {
		t.Fatal("unbounded or exposed diagnostic", err)
	}
	want := Failed
	if mode == "timeout" {
		want = Timeout
	}
	if runtimeError.Kind != want {
		t.Fatal("wrong failure classification", runtimeError.Kind)
	}
}

func TestGatewayValidationPinnedSandbox(t *testing.T) {
	binary := os.Getenv("BRINE_TEST_GATEWAY_CADDY")
	if binary == "" {
		t.Skip("explicit pinned Caddy plus Cloudflare verifier not provided")
	}
	requireGatewayPinnedBinary(t, binary)
	request := gatewayCapability(t)
	root := filepath.Dir(request.Candidate())
	state := t.TempDir()
	before, err := os.ReadFile(request.Candidate())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	process, err := gatewayValidationCommand(ctx, request, binary, state)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"/usr/bin/bwrap", "--unshare-all", "--die-with-parent", "--new-session", "--clearenv", "--ro-bind", binary, "/caddy", "--ro-bind", root, root, "--bind", state, "/state", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--setenv", "HOME", "/state", "--setenv", "XDG_CONFIG_HOME", "/state/config", "--setenv", "XDG_DATA_HOME", "/state/data", "--setenv", "LC_ALL", "C"}
	for _, entry := range process.command.Env {
		key, value, _ := strings.Cut(entry, "=")
		if key == "BRINE_ACME_DNS_TOKEN" {
			args = append(args, "--setenv", key, value)
		}
	}
	args = append(args, "--", "/caddy")
	args = append(args, process.command.Args[1:]...)
	process.command.Path = "/usr/bin/bwrap"
	process.command.Args = args
	if err = process.run(ctx); err != nil {
		t.Fatal("isolated fixed-dummy validation", err, process.stderr.snapshot().Stdout)
	}
	after, err := os.ReadFile(request.Candidate())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("candidate bytes changed", err)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatal("validation wrote account or certificate state", err)
	}
}

func requireGatewayPinnedBinary(t *testing.T, path string) {
	t.Helper()
	if !filepath.IsAbs(path) {
		t.Fatal("absolute pinned binary required")
	}
	// #nosec G304 G703 -- Opt-in verifier path is opened read-only and checked against the exact pinned digest.
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != "3157cf6a4d50721b110254b0de567b5bf24592ecc976021ed6b12e58e9cff6e3" {
		t.Fatal("not the pinned Caddy v2.11.9 plus Cloudflare v0.2.4 build")
	}
}

type gatewaySessionRecorder struct {
	commands []Command
	request  caddy.GatewayValidation
	dir      string
	timeout  time.Duration
}

func (r *gatewaySessionRecorder) Execute(_ context.Context, command Command) (Result, error) {
	r.commands = append(r.commands, command)
	return Result{}, nil
}
func (r *gatewaySessionRecorder) validateCaddyGateway(_ context.Context, request caddy.GatewayValidation, dir string, timeout time.Duration) error {
	r.request, r.dir, r.timeout = request, dir, timeout
	return &Error{Kind: Failed}
}
func TestGatewayValidationSessionDoesNotLeakIntoOtherCommands(t *testing.T) {
	request := gatewayCapability(t)
	recorder := &gatewaySessionRecorder{}
	dir := t.TempDir()
	session, err := NewSession(recorder, 1234, dir, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	err = session.ValidateGateway(t.Context(), request)
	var refused *Error
	if !errors.As(err, &refused) || refused.Kind != Failed || recorder.request.Candidate() != request.Candidate() || recorder.dir != dir || recorder.timeout != 3*time.Second {
		t.Fatal("narrow session forwarding changed", err)
	}
	if len(recorder.commands) != 0 {
		t.Fatal("validation used generic executor")
	}
	for _, command := range []struct {
		path string
		args []string
	}{
		{"caddy", []string{"adapt", "--adapter", "caddyfile", "--config", request.Candidate()}},
		{"caddy", []string{"validate", "--adapter", "caddyfile", "--config", request.Candidate()}},
		{"/usr/bin/systemctl", []string{"reload", "caddy.service"}},
	} {
		if _, err = session.Execute(t.Context(), command.path, command.args, nil, command.path == "/usr/bin/systemctl"); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range recorder.commands {
		requireNoGatewayEnvironment(t, command.Env)
	}
}
func requireNoGatewayEnvironment(t *testing.T, environment []string) {
	t.Helper()
	for _, entry := range environment {
		if strings.HasPrefix(entry, "BRINE_ACME_DNS_TOKEN=") {
			t.Fatal("validation value leaked to generic command")
		}
	}
}
