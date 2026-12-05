package enroll

import (
	operatorpolicy "github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"os"
	"strings"
	"testing"
)

func TestForcedSSHRefusesEnvironmentPatternsAndOverrides(t *testing.T) {
	for _, v := range []string{"yes", "LANG*", "no LANG"} {
		if checkGlobalSSH("permituserenvironment "+v+"\n") == nil {
			t.Fatalf("accepted %q", v)
		}
	}
	if checkGlobalSSH("permituserenvironment no\n") != nil {
		t.Fatal("safe global refused")
	}
	for _, v := range []string{".ssh/authorized_keys", "none"} {
		if checkForcedSSH("authorizedkeysfile "+v+"\n") == nil {
			t.Fatal("alternate source accepted")
		}
	}
	if strings.Contains(sshPolicy, "PermitUserEnvironment") {
		t.Fatal("global-only directive in Match")
	}
}

func TestSSHEnvironmentRefusesLoaderAndShellInputs(t *testing.T) {
	for _, suffix := range []string{"acceptenv *\n", "acceptenv LD_*\n", "acceptenv LANG LC_* LD_PRELOAD\n", "acceptenv LC_?\n", "setenv LD_PRELOAD=/fixture\n", "setenv BASH_ENV=/fixture\n", "setenv ENV=/fixture\n", "setenv PATH=/fixture\n", "setenv GCONV_PATH=/fixture\n", "setenv PYTHONPATH=/fixture\n"} {
		if err := checkGlobalSSH("permituserenvironment no\n" + suffix); err == nil {
			t.Fatalf("unsafe SSH environment accepted: %q", suffix)
		}
	}
}

func TestAcceptEnvAllowsOnlyExactDisplayNames(t *testing.T) {
	for _, name := range []string{"COLORTERM", "NO_COLOR"} {
		if err := checkGlobalSSH("permituserenvironment no\nacceptenv LANG LC_* " + name + "\n"); err != nil {
			t.Fatalf("exact display variable refused: %s: %v", name, err)
		}
	}
	for _, name := range []string{"COLORTERM*", "NO_COLOR*", "COLOR*", "NO_*", "COLORTERM_EXTRA", "NO_COLOR_EXTRA", "*", "LD_*", "LD_PRELOAD"} {
		if err := checkGlobalSSH("permituserenvironment no\nacceptenv " + name + "\n"); err == nil {
			t.Fatalf("unsafe extension accepted: %s", name)
		}
	}
}

func TestDefaultOperatorPolicyRefusesDeployment(t *testing.T) {
	pol, err := operatorpolicy.Parse([]byte(defaultOperatorPolicy))
	if err != nil || pol.CaddyPort() != 443 {
		t.Fatalf("default policy %v", err)
	}
	raw, err := os.ReadFile("../spec/testdata/valid-minimal.toml")
	if err != nil {
		t.Fatal(err)
	}
	app, err := spec.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operatorpolicy.Normalize(app, pol); err == nil {
		t.Fatal("enrollment policy authorized a deployment")
	}
}

const forcedEffective = "permituserenvironment no\nforcecommand /usr/bin/env BRINE_AUTHENTICATED=deploy /usr/local/bin/brine host serve\nauthorizedkeysfile /etc/ssh/brine/authorized_keys/%u\nauthorizedkeyscommand none\nauthorizedprincipalsfile none\nallowtcpforwarding no\nallowagentforwarding no\nx11forwarding no\npermittty no\npermittunnel no\ngatewayports no\nallowstreamlocalforwarding no\n"

func TestForcedSSHRequiresKeyOnlyLogin(t *testing.T) {
	keyOnly := "authenticationmethods publickey\npubkeyauthentication yes\npasswordauthentication no\nkbdinteractiveauthentication no\n"
	if err := checkForcedSSH(forcedEffective + keyOnly); err != nil {
		t.Fatalf("key-only effective settings refused: %v", err)
	}
	for _, effective := range []string{
		"authenticationmethods any\npubkeyauthentication yes\npasswordauthentication yes\nkbdinteractiveauthentication yes\n",
		"authenticationmethods publickey,password\npubkeyauthentication yes\npasswordauthentication no\nkbdinteractiveauthentication no\n",
		"authenticationmethods publickey\npubkeyauthentication no\npasswordauthentication no\nkbdinteractiveauthentication no\n",
		"authenticationmethods publickey\npubkeyauthentication yes\npasswordauthentication yes\nkbdinteractiveauthentication no\n",
		"authenticationmethods publickey\npubkeyauthentication yes\npasswordauthentication no\nkbdinteractiveauthentication yes\n",
		"pubkeyauthentication yes\npasswordauthentication no\nkbdinteractiveauthentication no\n",
	} {
		err := checkForcedSSH(forcedEffective + effective)
		if err == nil || !strings.Contains(err.Error(), "Brine's key-only policy") {
			t.Fatalf("brine login outside the key-only policy accepted: %q: %v", effective, err)
		}
	}
	for _, line := range []string{"AuthenticationMethods publickey", "PubkeyAuthentication yes", "PasswordAuthentication no", "KbdInteractiveAuthentication no"} {
		if !strings.Contains(sshPolicy, "\n    "+line+"\n") {
			t.Fatalf("Brine SSH policy lacks %q", line)
		}
	}
}
