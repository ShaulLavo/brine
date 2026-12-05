package inventory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/localexec"
)

const keyOnlyEffective = "pubkeyauthentication yes\nauthenticationmethods publickey\npasswordauthentication no\nkbdinteractiveauthentication no\n"

func sshdProbe(connection string) string { return "/usr/sbin/sshd -G -T -C " + connection }

func TestReadinessReportsPasswordCapableBrineLogin(t *testing.T) {
	runner := fakeRunner{}
	for _, connection := range SSHConnections {
		runner[sshdProbe(connection)] = keyOnlyEffective
	}
	r, err := (Collector{Runner: runner}).Readiness(t.Context())
	if err != nil || r.SSHKeyOnly.Value == nil || !*r.SSHKeyOnly.Value {
		t.Fatalf("key-only login not observed: %+v %v", r.SSHKeyOnly, err)
	}
	// One remote connection that another sshd source opens to passwords is enough.
	runner[sshdProbe(SSHConnections[2])] = "pubkeyauthentication yes\nauthenticationmethods any\npasswordauthentication yes\n"
	r, err = (Collector{Runner: runner}).Readiness(t.Context())
	if err != nil || r.SSHKeyOnly.Value == nil || *r.SSHKeyOnly.Value {
		t.Fatalf("password-capable login not reported: %+v %v", r.SSHKeyOnly, err)
	}
	delete(runner, sshdProbe(SSHConnections[2]))
	r, err = (Collector{Runner: runner}).Readiness(t.Context())
	if err != nil || r.SSHKeyOnly.Value != nil {
		t.Fatalf("failed probe became a fact: %+v %v", r.SSHKeyOnly, err)
	}
}

func TestSSHKeyOnlyViolationReadsEffectiveAuthenticationMethods(t *testing.T) {
	for _, test := range []struct{ out, setting, value string }{
		{keyOnlyEffective, "", ""},
		// AuthenticationMethods publickey alone refuses passwords whatever PasswordAuthentication says.
		{"authenticationmethods publickey\npubkeyauthentication yes\npasswordauthentication yes\nkbdinteractiveauthentication yes\n", "", ""},
		{"AuthenticationMethods publickey,password\npubkeyauthentication yes\n", "authenticationmethods", "publickey,password"},
		{"authenticationmethods any\npubkeyauthentication yes\npasswordauthentication no\n", "authenticationmethods", "any"},
		{"authenticationmethods publickey\npubkeyauthentication no\n", "pubkeyauthentication", "no"},
		{"pubkeyauthentication yes\n", "authenticationmethods", "unset"},
	} {
		setting, value := SSHKeyOnlyViolation(test.out)
		if setting != test.setting || value != test.value {
			t.Fatalf("%q: got %s=%s", test.out, setting, value)
		}
	}
}

// The runner cannot read the real host keys; -G lets sshd -T evaluate Match
// without loading any. Prove a real OpenSSH does that unprivileged.
func TestSSHKeyOnlyProbeAgainstRealOpenSSH(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/sshd"); err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	if _, err := exec.LookPath("sshd"); err != nil {
		t.Skip("OpenSSH server unavailable")
	}
	d := t.TempDir()
	for _, test := range []struct {
		config string
		want   bool
	}{
		{"PasswordAuthentication yes\n", false},
		{"PasswordAuthentication yes\nMatch User brine\n    AuthenticationMethods publickey\nMatch all\n", true},
		{"Match User brine\n    AuthenticationMethods publickey\n    PubkeyAuthentication no\nMatch all\n", false},
	} {
		config := filepath.Join(d, "sshd_config")
		if err := os.WriteFile(config, []byte("HostKey "+filepath.Join(d, "unreadable")+"\n"+test.config), 0600); err != nil {
			t.Fatal(err)
		}
		got := (Collector{Runner: configuredSSHD{config}}).sshKeyOnlyLogin(t.Context())
		if got.Value == nil || *got.Value != test.want {
			t.Fatalf("%q: %+v", test.config, got)
		}
	}
}

type configuredSSHD struct{ config string }

func (s configuredSSHD) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	return localexec.ExecRunner{}.CaptureStdout(ctx, limit, p, append([]string{"-f", s.config}, args...)...)
}
