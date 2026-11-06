package caddy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// This opt-in test runs only adapt/validate, never a Caddy server. Bubblewrap
// isolates network, files, environment and writable state on every invocation.
type gatewaySandboxValidator struct {
	t            *testing.T
	binary, root string
	validations  int
}

func (v *gatewaySandboxValidator) Adapt(ctx context.Context, path string) ([]byte, error) {
	return v.run(ctx, path, "adapt", nil)
}
func (v *gatewaySandboxValidator) Validate(ctx context.Context, path string) error {
	v.validations++
	_, err := v.run(ctx, path, "validate", nil)
	return err
}
func (v *gatewaySandboxValidator) ValidateGateway(ctx context.Context, request GatewayValidation) error {
	v.validations++
	_, err := v.run(ctx, request.Candidate(), "validate", request.Environment())
	return err
}
func (v *gatewaySandboxValidator) run(ctx context.Context, path, verb string, environment []string) ([]byte, error) {
	state := v.t.TempDir()
	args := []string{"--unshare-all", "--die-with-parent", "--new-session", "--clearenv", "--ro-bind", v.binary, "/caddy", "--ro-bind", v.root, v.root, "--bind", state, "/state", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--setenv", "HOME", "/state", "--setenv", "XDG_CONFIG_HOME", "/state/config", "--setenv", "XDG_DATA_HOME", "/state/data", "--setenv", "LC_ALL", "C"}
	for _, entry := range environment {
		key, value, _ := strings.Cut(entry, "=")
		args = append(args, "--setenv", key, value)
	}
	args = append(args, "--", "/caddy", verb)
	if verb == "list-modules" {
		args = append(args, "--versions")
	}
	if path != "" {
		args = append(args, "--adapter", "caddyfile", "--config", path)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// #nosec G204 G702 -- Secret-free opt-in test, fixed sandbox and verb, read-only candidates and pinned binary.
	command := exec.CommandContext(ctx, "/usr/bin/bwrap", args...)
	command.Env = []string{}
	command.WaitDelay = 100 * time.Millisecond
	stdout, stderr := &gatewayProbeOutput{}, &gatewayProbeOutput{}
	command.Stdout, command.Stderr = stdout, stderr
	err := command.Run()
	if stdout.overflow || stderr.overflow {
		return nil, errors.New("sandbox output limit")
	}
	entries, readErr := os.ReadDir(state)
	if readErr != nil || len(entries) != 0 {
		v.t.Fatal("validation wrote certificate or account state", readErr)
	}
	if err != nil {
		v.t.Logf("isolated %s exit: %v; %s", verb, err, stderr.data)
	}
	return stdout.data, err
}

type gatewayProbeOutput struct {
	data     []byte
	overflow bool
}

func (b *gatewayProbeOutput) Write(raw []byte) (int, error) {
	size := len(raw)
	if len(raw) > maxSetBytes-len(b.data) {
		raw = raw[:maxSetBytes-len(b.data)]
		b.overflow = true
	}
	b.data = append(b.data, raw...)
	return size, nil
}

var _ io.Writer = (*gatewayProbeOutput)(nil)

func TestGatewayPinnedSandboxValidation(t *testing.T) {
	binary := os.Getenv("BRINE_TEST_GATEWAY_CADDY")
	if binary == "" {
		t.Skip("explicit pinned Caddy plus Cloudflare verifier not provided")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("gateway verifier requires absolute path")
	}
	root := t.TempDir()
	v := &gatewaySandboxValidator{t: t, binary: binary, root: root}
	version, err := v.run(t.Context(), "", "version", nil)
	if err != nil || !bytes.HasPrefix(version, []byte("v2.11.9 ")) {
		t.Fatal("wrong Caddy pin", err, string(version))
	}
	modules, err := v.run(t.Context(), "", "list-modules", nil)
	// The binary's build metadata is checked by the invoking pinned build recipe.
	if err != nil || !bytes.Contains(modules, []byte("dns.providers.cloudflare v0.2.4")) {
		t.Fatal("Cloudflare module missing", err)
	}
	if err := os.Mkdir(filepath.Join(root, "generation"), 0700); err != nil {
		t.Fatal(err)
	}
	site := gatewayFixture(t)
	rendered, err := Render(site)
	if err != nil {
		t.Fatal(err)
	}
	writeGatewayProbe(t, filepath.Join(root, "generation", GatewayFile), rendered)
	main := filepath.Join(root, "Caddyfile")
	mainBytes := []byte("www.example.com {\n respond \"operator fixture\"\n}\nimport " + root + "/generation/*.caddy\n")
	writeGatewayProbe(t, main, mainBytes)
	sites := map[string]Site{GatewayFile: site}
	m := &Manager{validator: v}
	if err := m.validateCandidate(t.Context(), main, sites, nil, commandTimeout, nil); err != nil {
		t.Fatal("real first validation failed", err)
	}
	missingErr := v.Validate(t.Context(), main)
	_, invalidErr := v.run(t.Context(), main, "validate", []string{"BRINE_ACME_DNS_TOKEN=invalid-nonsecret"})
	if missingErr == nil || invalidErr == nil {
		t.Fatal("missing or malformed token passed real provision")
	}
	raw, err := v.Adapt(t.Context(), main)
	if err != nil {
		t.Fatal(err)
	}
	withDummy, err := v.run(t.Context(), main, "adapt", GatewayValidation{}.Environment())
	if err != nil || !bytes.Equal(raw, withDummy) {
		t.Fatal("dummy changed adapted bytes", err)
	}
	ordinary := gatewayOrdinary(t)
	ordinaryBytes, err := Render(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	writeGatewayProbe(t, filepath.Join(root, "generation", "ordinary.caddy"), ordinaryBytes)
	sites["ordinary.caddy"] = ordinary
	if err := m.validateCandidate(t.Context(), main, sites, nil, commandTimeout, nil); err != nil {
		t.Fatal("real later app validation failed", err)
	}

	controls := []string{
		`leak.example.org {
 respond "{env.BRINE_ACME_DNS_TOKEN}"
}`,
		`x.drops.example.net {
 respond "overlap"
}`,
		`http://X.DROPS.EXAMPLE.NET. {
 respond "alias"
}`,
		`http://*.drops.example.net {
 respond "wildcard"
}`,
		`:443 {
 respond "catchall"
}`,
		`:443 {
 @neg not host elsewhere.example.org
 respond @neg 404
}`,
		`:443 {
 @anything expression true
 respond @anything 404
}`,
		`:443 {
 handle {
  handle {
   respond "nested"
  }
 }
}`,
		`:443 {
 handle_errors {
  respond 500
 }
}`,
	}
	for _, control := range controls {
		gatewayPinnedRefusal(t, m, v, main, mainBytes, sites, control)
	}
	// Access logging remains enabled for the unrelated operator host only.
	writeGatewayProbe(t, main, []byte("www.example.com {\n log\n respond \"operator fixture\"\n}\nimport "+root+"/generation/*.caddy\n"))
	if err := m.validateCandidate(t.Context(), main, sites, nil, commandTimeout, nil); err != nil {
		t.Fatal("unrelated operator access log was not preserved", err)
	}

	actual := readGatewayFile(t, filepath.Join(root, "generation", GatewayFile))
	if !reflect.DeepEqual(actual, rendered) {
		t.Fatal("gateway candidate bytes changed")
	}
	t.Log("real pinned first/later candidates passed; missing/malformed provision failed; foreign placeholder refused before dummy; candidate bytes unchanged")
}
func writeGatewayProbe(t testing.TB, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
}

func gatewayPinnedRefusal(t *testing.T, m *Manager, v *gatewaySandboxValidator, main string, mainBytes []byte, sites map[string]Site, control string) {
	t.Helper()
	validations := v.validations
	writeGatewayProbe(t, main, append(slices.Clone(mainBytes), []byte("\n"+control+"\n")...))
	if _, err := v.Adapt(t.Context(), main); err != nil {
		t.Fatal("malformed control cannot exercise whole-candidate semantic refusal", control, err)
	}
	if err := m.validateCandidate(t.Context(), main, sites, nil, commandTimeout, nil); err == nil || validations != v.validations {
		t.Fatal("unsafe real candidate reached provision", control, err)
	}
}

func TestGatewayPinnedAutomationAndScope(t *testing.T) {
	binary := os.Getenv("BRINE_TEST_GATEWAY_CADDY")
	if binary == "" {
		t.Skip("explicit pinned Caddy plus Cloudflare verifier not provided")
	}
	cases := []struct {
		name, prefix string
		allow        bool
	}{
		{"automatic HTTPS off", "{\n auto_https off\n}\n", false},
		{"certificates off", "{\n auto_https disable_certs\n}\n", false},
		{"redirects only", "{\n auto_https disable_redirects\n}\n", true},
		{"disjoint nested negation", "unrelated.example.org {\n route {\n  @other not host brine.drops.example.net\n  respond @other 404\n }\n}\n", true},
	}
	for _, test := range cases {
		gatewayPinnedAutomationControl(t, binary, test.name, test.prefix, test.allow)
	}
}

func gatewayPinnedAutomationControl(t *testing.T, binary, name, prefix string, allow bool) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "generation"), 0700); err != nil {
		t.Fatal(err)
	}
	rendered, err := Render(gatewayFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	writeGatewayProbe(t, filepath.Join(root, "generation", GatewayFile), rendered)
	path := filepath.Join(root, "Caddyfile")
	writeGatewayProbe(t, path, []byte(prefix+"import "+root+"/generation/*.caddy\n"))
	v := &gatewaySandboxValidator{t: t, binary: binary, root: root}
	if _, err := v.Adapt(t.Context(), path); err != nil {
		t.Fatal("invalid adapter control", name, err)
	}
	m := &Manager{validator: v}
	err = m.validateCandidate(t.Context(), path, map[string]Site{GatewayFile: gatewayFixture(t)}, nil, commandTimeout, nil)
	if (err == nil) != allow || !allow && v.validations != 0 {
		t.Errorf("%s allowed=%v, validations=%d, error=%v", name, allow, v.validations, err)
	}
}
