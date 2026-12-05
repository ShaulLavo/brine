package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/enroll"
	"github.com/ShaulLavo/brine/internal/transport"
)

const registryPassword = "ghp_fixtureRegistryToken0123456789" // #nosec G101 -- Fake token the tests check never appears in output.

type registryLoginCallFunc func(context.Context, transport.Target, string, string, enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error)

func (f registryLoginCallFunc) Call(ctx context.Context, t transport.Target, dir, admin string, r enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error) {
	return f(ctx, t, dir, admin, r)
}

func registryLoginDeps(t *testing.T, stdin string, out, stderr *bytes.Buffer, calls *int) Dependencies {
	deps := testDependencies(t, out, stderr)
	deps.Stdin = strings.NewReader(stdin)
	deps.LoadOperationTarget = func(string, string) (transport.Target, error) { return transport.Target{Name: "fixture"}, nil }
	deps.RegistryLoginClient = registryLoginCallFunc(func(_ context.Context, target transport.Target, _ string, admin string, r enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error) {
		*calls++
		if target.Name != "fixture" || admin != "operator@fixture" || r.Registry != "ghcr.io" || r.Username != "robot" || string(r.Password) != registryPassword {
			t.Fatalf("wrong registry login request: %s %s %s", admin, r.Registry, r.Username)
		}
		return enroll.RegistryLoginResponse{Registry: r.Registry, Username: r.Username, Changed: true}, nil
	})
	return deps
}

// The password arrives on stdin, one trailing newline is dropped, and no
// output mode ever prints it.
func TestRegistryLoginReadsStdinAndNeverPrintsThePassword(t *testing.T) {
	for _, machine := range []bool{false, true} {
		var out, stderr bytes.Buffer
		calls := 0
		deps := registryLoginDeps(t, registryPassword+"\n", &out, &stderr, &calls)
		args := []string{"registry-login", "ghcr.io", "--username", "robot", "--target", "fixture", "--admin", "operator@fixture"}
		if machine {
			args = append(args, "--json", "--no-input")
		}
		if err := Execute(deps, args); err != nil || calls != 1 {
			t.Fatal(err, calls, stderr.String())
		}
		if machine && (!json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"changed":true`)) {
			t.Fatalf("machine output %s", out.String())
		}
		if !machine && !strings.Contains(out.String(), "Registry login for ghcr.io as robot stored.") {
			t.Fatalf("human output %s", out.String())
		}
		requireNoPassword(t, out.String()+stderr.String())
	}
}

func TestRegistryLoginRefusesBadInputBeforeConnecting(t *testing.T) {
	cases := map[string]struct {
		stdin string
		args  []string
	}{
		"empty password":    {"\n", nil},
		"registry path":     {registryPassword, []string{"registry-login", "ghcr.io/team"}},
		"registry scheme":   {registryPassword, []string{"registry-login", "https://ghcr.io"}},
		"no username":       {registryPassword, []string{"registry-login", "ghcr.io", "--target", "fixture", "--admin", "operator@fixture"}},
		"colon username":    {registryPassword, []string{"registry-login", "ghcr.io", "--username", "a:b", "--target", "fixture", "--admin", "operator@fixture"}},
		"multiline secret":  {"one\ntwo\n", nil},
		"no admin":          {registryPassword, []string{"registry-login", "ghcr.io", "--username", "robot", "--target", "fixture"}},
		"password argument": {registryPassword, []string{"registry-login", "ghcr.io", registryPassword, "--username", "robot", "--target", "fixture", "--admin", "operator@fixture"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			args := tc.args
			if args == nil {
				args = []string{"registry-login", "ghcr.io", "--username", "robot", "--target", "fixture", "--admin", "operator@fixture"}
			}
			var out, stderr bytes.Buffer
			calls := 0
			deps := registryLoginDeps(t, tc.stdin, &out, &stderr, &calls)
			if err := Execute(deps, append(args, "--json", "--no-input")); err == nil || calls != 0 {
				t.Fatalf("accepted: calls=%d err=%v", calls, err)
			}
			requireNoPassword(t, out.String()+stderr.String())
		})
	}
}

func TestRegistryLoginRefusesTerminalStdin(t *testing.T) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0)
	if err != nil {
		t.Skip("no controlling terminal")
	}
	defer func() { _ = tty.Close() }()
	var out, stderr bytes.Buffer
	calls := 0
	deps := registryLoginDeps(t, "", &out, &stderr, &calls)
	deps.Stdin = tty
	if err := Execute(deps, []string{"registry-login", "ghcr.io", "--username", "robot", "--target", "fixture", "--admin", "operator@fixture", "--json"}); err == nil || calls != 0 {
		t.Fatal("terminal stdin accepted")
	}
}

func TestHostRegistryLoginDecodesOnlyTheExactRequest(t *testing.T) {
	password := base64.StdEncoding.EncodeToString([]byte(registryPassword))
	valid := `{"identity_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","host_key":"fixture-host","registry":"ghcr.io","username":"robot","password":"` + password + `"}`
	malformed := []string{
		valid + ` {}`,
		strings.Replace(valid, `"registry":"ghcr.io"`, `"registry":"ghcr.io","registry":"ghcr.io"`, 1),
		strings.Replace(valid, `"registry":"ghcr.io"`, `"registry":"ghcr.io/team"`, 1),
		strings.Replace(valid, `"username":"robot"`, `"username":""`, 1),
		strings.Replace(valid, `"password":"`+password+`"`, `"password":""`, 1),
		strings.Replace(valid, `"password":"`+password+`"`, `"password":null`, 1),
		strings.Replace(valid, `"host_key":"fixture-host"`, `"host_key":null`, 1),
		strings.TrimSuffix(valid, "}") + `,"action":"show"}`,
		`{"identity_key":"AAAA","host_key":"fixture-host","registry":"ghcr.io","username":"robot","password":"` + password + `"}`,
	}
	for i, raw := range malformed {
		calls := 0
		_, err := executeHostRegistryLogin(t.Context(), strings.NewReader(raw), func(context.Context, enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error) {
			calls++
			return enroll.RegistryLoginResponse{}, nil
		})
		if err == nil || calls != 0 {
			t.Fatalf("malformed case %d reached the root helper", i)
		}
		requireNoPassword(t, err.Error())
	}
	calls := 0
	_, err := executeHostRegistryLogin(t.Context(), strings.NewReader(valid), func(_ context.Context, r enroll.RegistryLoginRequest) (enroll.RegistryLoginResponse, error) {
		calls++
		if string(r.Password) != registryPassword || r.Registry != "ghcr.io" {
			t.Fatal("request not decoded")
		}
		return enroll.RegistryLoginResponse{}, nil
	})
	if err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

func requireNoPassword(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, registryPassword) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(registryPassword))) {
		t.Fatalf("output contains the registry password: %s", text)
	}
}
