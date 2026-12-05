package enroll

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/inventory"
)

const defaultOperatorPolicy = `schema_version = 1
version = "enrollment-1"
caddy_port = 443
allowed_registries = []
allowed_domains = []
persistent_roots = []
minimum_free_disk_bytes = 1073741824
[app_ports]
min = 20000
max = 20999
[resources]
memory_mb = 512
pids_limit = 128
[allowed_secrets]
`

const sshPolicyPath = "/etc/ssh/sshd_config.d/00-brine-brine.conf"

const sshPolicy = `Match User brine
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    ForceCommand /usr/bin/env BRINE_AUTHENTICATED=deploy /usr/local/bin/brine host serve
    AuthorizedKeysFile /etc/ssh/brine/authorized_keys/%u
    AuthorizedKeysCommand none
    AuthorizedPrincipalsFile none
    AllowTcpForwarding no
    AllowAgentForwarding no
    X11Forwarding no
    PermitTTY no
    PermitTunnel no
    GatewayPorts no
    AllowStreamLocalForwarding no
Match all
`

func checkSSHValues(out string, want map[string]string) error {
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		f[0] = strings.ToLower(f[0])
		if v, ok := want[f[0]]; ok {
			if len(f) < 2 || strings.Join(f[1:], " ") != v || seen[f[0]] {
				return errors.New("SSH safe setting overridden")
			}
			seen[f[0]] = true
		}
	}
	if len(seen) != len(want) {
		for k := range want {
			if !seen[k] {
				return fmt.Errorf("SSH safe setting unavailable: %s", k)
			}
		}
		return errors.New("SSH safe settings incomplete")
	}
	return nil
}
func checkGlobalSSH(out string) error {
	if err := checkSSHValues(out, map[string]string{"permituserenvironment": "no"}); err != nil {
		return err
	}
	return checkSSHEnvironment(out)
}
func checkForcedSSH(out string) error {
	if err := checkGlobalSSH(out); err != nil {
		return err
	}
	if err := checkSSHValues(out, map[string]string{"forcecommand": "/usr/bin/env BRINE_AUTHENTICATED=deploy /usr/local/bin/brine host serve", "authorizedkeysfile": "/etc/ssh/brine/authorized_keys/%u", "authorizedkeyscommand": "none", "authorizedprincipalsfile": "none", "allowtcpforwarding": "no", "allowagentforwarding": "no", "x11forwarding": "no", "permittty": "no", "permittunnel": "no", "gatewayports": "no", "allowstreamlocalforwarding": "no"}); err != nil {
		return err
	}
	return checkKeyOnlySSH(out)
}

// sshPolicyLogin is the authentication part of Brine's Match User brine
// block. Enrollment requires every value it writes, not only key-only.
var sshPolicyLogin = slices.Concat(inventory.SSHKeyOnly, []inventory.SSHSetting{{Name: "passwordauthentication", Value: "no"}, {Name: "kbdinteractiveauthentication", Value: "no"}})

// checkKeyOnlySSH refuses a brine login whose effective authentication differs
// from Brine's policy, naming the setting another sshd source made win.
func checkKeyOnlySSH(out string) error {
	setting, value := inventory.SSHViolation(out, sshPolicyLogin)
	if setting == "" {
		return nil
	}
	if len(value) > 64 {
		value = value[:64]
	}
	return fmt.Errorf("SSH login for the brine user does not match Brine's key-only policy: effective %s is %q; an sshd setting that matches before Match User brine in %s wins. Fix that setting and retry", setting, value, sshPolicyPath)
}

// Client environment permits locale patterns and exact display-only names.
// Server SetEnv assignments remain limited to concrete locale variables.
// A subset (including an empty AcceptEnv list) is safe; additive extras are not.
func checkSSHEnvironment(out string) error {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		keyword := strings.ToLower(f[0])
		if keyword == "acceptenv" {
			for _, pattern := range f[1:] {
				if pattern != "LANG" && pattern != "LC_*" && pattern != "COLORTERM" && pattern != "NO_COLOR" {
					return errors.New("SSH AcceptEnv must allow only LANG, LC_*, COLORTERM and NO_COLOR; unsafe client environment refused")
				}
			}
		}
		if keyword == "setenv" {
			if len(f) == 2 && f[1] == "none" {
				continue
			}
			for _, assignment := range f[1:] {
				name, _, ok := strings.Cut(assignment, "=")
				if !ok || !safeLocaleVariable(name) {
					return errors.New("SSH SetEnv must set only locale variables; loader and shell environment refused")
				}
			}
		}
	}
	return nil
}
func safeLocaleVariable(name string) bool {
	if name == "LANG" {
		return true
	}
	if !strings.HasPrefix(name, "LC_") || len(name) == 3 {
		return false
	}
	for _, c := range name[3:] {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

var errStaleSSHPolicy = errors.New("the enrolled Brine SSH policy in " + sshPolicyPath + " predates this release and does not make the brine login key-only. Enrollment never rewrites it in place. Leave it and the control store untouched; add the operator drop-in " + keyOnlyDropIn + " from docs/troubleshooting.md (ssh_password_login), validate with sshd -t and sshd -T -C, reload ssh.service and check a fresh deploy-key login")

// keyOnlyDropIn is the operator-owned file that makes an earlier enrollment's
// brine login key-only. It sorts after Brine's policy, which leaves these unset.
const keyOnlyDropIn = "/etc/ssh/sshd_config.d/10-brine-key-only.conf"

// checkSSHPolicyIntent refuses an enrollment record whose Brine SSH policy is
// not the one this release writes, instead of reporting it as file drift.
func checkSSHPolicyIntent(recordedHash, currentHash string) error {
	if recordedHash != currentHash {
		return errStaleSSHPolicy
	}
	return nil
}
