package inventory

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/localexec"
)

type sshdFake struct {
	out   map[string]string
	fail  bool
	calls []localexec.Command
}

func (f *sshdFake) RunInput(_ context.Context, c localexec.Command) (localexec.Output, error) {
	f.calls = append(f.calls, c)
	if f.fail {
		return localexec.Output{}, errors.New("sshd failed")
	}
	return localexec.Output{Stdout: []byte(f.out[c.Args[len(c.Args)-1]])}, nil
}

const keyOnlyEffective = "pubkeyauthentication yes\nauthenticationmethods publickey\npasswordauthentication no\nkbdinteractiveauthentication no\n"

func TestReadinessReportsPasswordCapableBrineLogin(t *testing.T) {
	keyOnly := map[string]string{}
	for _, connection := range SSHConnections {
		keyOnly[connection] = keyOnlyEffective
	}
	fake := &sshdFake{out: keyOnly}
	r, err := (Collector{Runner: fakeRunner{}, SSH: fake}).Readiness(t.Context())
	if err != nil || r.SSHKeyOnly.Value == nil || !*r.SSHKeyOnly.Value {
		t.Fatalf("key-only login not observed: %+v %v", r.SSHKeyOnly, err)
	}
	if len(fake.calls) != len(SSHConnections) {
		t.Fatalf("connections probed: %d", len(fake.calls))
	}
	for _, call := range fake.calls {
		if call.Path != "/usr/sbin/sshd" || strings.Join(call.Args[:4], " ") != "-T -h /dev/stdin -C" || !strings.HasPrefix(string(call.Stdin), "-----BEGIN PRIVATE KEY-----") {
			t.Fatalf("unexpected sshd probe: %s %v", call.Path, call.Args)
		}
	}
	// One remote connection that another sshd source opens to passwords is enough.
	open := map[string]string{}
	for k, v := range keyOnly {
		open[k] = v
	}
	open[SSHConnections[2]] = "authenticationmethods any\npasswordauthentication yes\nkbdinteractiveauthentication no\n"
	r, err = (Collector{Runner: fakeRunner{}, SSH: &sshdFake{out: open}}).Readiness(t.Context())
	if err != nil || r.SSHKeyOnly.Value == nil || *r.SSHKeyOnly.Value {
		t.Fatalf("password-capable login not reported: %+v %v", r.SSHKeyOnly, err)
	}
	for _, c := range []Collector{{Runner: fakeRunner{}, SSH: &sshdFake{fail: true}}, {Runner: fakeRunner{}}} {
		r, err = c.Readiness(t.Context())
		if err != nil || r.SSHKeyOnly.Value != nil {
			t.Fatalf("failed probe became a fact: %+v %v", r.SSHKeyOnly, err)
		}
	}
}

func TestSSHKeyOnlyViolationNamesTheWinningValue(t *testing.T) {
	for _, test := range []struct{ out, setting, value string }{
		{keyOnlyEffective, "", ""},
		{"AuthenticationMethods publickey,password\npasswordauthentication no\nkbdinteractiveauthentication no\n", "authenticationmethods", "publickey,password"},
		{"authenticationmethods publickey\npasswordauthentication yes\nkbdinteractiveauthentication no\n", "passwordauthentication", "yes"},
		{"authenticationmethods publickey\npasswordauthentication no\n", "kbdinteractiveauthentication", "unset"},
	} {
		setting, value := SSHKeyOnlyViolation(test.out)
		if setting != test.setting || value != test.value {
			t.Fatalf("%q: got %s=%s", test.out, setting, value)
		}
	}
}

// The runner cannot read the real host keys, so the probe hands sshd a
// throwaway key on stdin. Prove a real OpenSSH accepts it unprivileged.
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
		{"Match User brine\n    AuthenticationMethods publickey\n    PasswordAuthentication no\n    KbdInteractiveAuthentication no\nMatch all\n", true},
	} {
		config := filepath.Join(d, "sshd_config")
		if err := os.WriteFile(config, []byte("HostKey "+filepath.Join(d, "unreadable")+"\n"+test.config), 0600); err != nil {
			t.Fatal(err)
		}
		c := Collector{SSH: configuredSSHD{config}}
		got := c.sshKeyOnlyLogin(t.Context())
		if got.Value == nil || *got.Value != test.want {
			t.Fatalf("%q: %+v", test.config, got)
		}
	}
}

type configuredSSHD struct{ config string }

func (s configuredSSHD) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	c.Args = append([]string{"-f", s.config}, c.Args...)
	return localexec.ExecRunner{}.RunInput(ctx, c)
}
