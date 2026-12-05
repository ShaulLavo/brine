package inventory

import (
	"context"
	"strings"

	"github.com/ShaulLavo/brine/internal/target"
)

const sshdOutputLimit = 64 << 10

// SSHConnections are the brine logins whose effective sshd settings Brine
// evaluates: loopback and remote, IPv4 and IPv6, default and custom ports.
var SSHConnections = []string{
	"user=brine,host=localhost,addr=127.0.0.1,laddr=127.0.0.1,lport=22",
	"user=brine,host=localhost,addr=::1,laddr=::1,lport=22",
	"user=brine,host=remote.example,addr=192.0.2.1,laddr=198.51.100.1,lport=22",
	"user=brine,host=remote.example,addr=2001:db8::1,laddr=2001:db8::2,lport=2222",
}

// SSHSetting is one lowercase `sshd -T` keyword and its exact effective value.
type SSHSetting struct{ Name, Value string }

// SSHKeyOnly is what makes a login key-only: public keys are the sole
// authentication method and are enabled. PasswordAuthentication and
// KbdInteractiveAuthentication cannot widen AuthenticationMethods publickey.
var SSHKeyOnly = []SSHSetting{{"authenticationmethods", "publickey"}, {"pubkeyauthentication", "yes"}}

// SSHKeyOnlyViolation returns the first SSHKeyOnly setting that the effective
// `sshd -T` output does not hold, with the value it holds instead.
func SSHKeyOnlyViolation(out string) (setting, value string) {
	return SSHViolation(out, SSHKeyOnly)
}

// SSHViolation returns the first wanted setting that the effective `sshd -T`
// output does not hold, with the value it holds instead ("unset" when
// absent). It returns an empty setting when every wanted value holds.
func SSHViolation(out string, want []SSHSetting) (setting, value string) {
	effective := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		effective[strings.ToLower(fields[0])] = strings.Join(fields[1:], " ")
	}
	for _, w := range want {
		got, ok := effective[w.Name]
		if !ok {
			return w.Name, "unset"
		}
		if got != w.Value {
			return w.Name, got
		}
	}
	return "", ""
}

// sshKeyOnlyLogin samples the runner-visible sshd configuration for the brine
// login. -G makes -T evaluate Match without loading the root-only host keys.
// It does not observe the running listener, which may predate the files, and
// sshd may skip an include the runner cannot read.
func (c Collector) sshKeyOnlyLogin(ctx context.Context) target.Observation[bool] {
	for _, connection := range SSHConnections {
		out, err := c.probe(ctx, sshdOutputLimit, "/usr/sbin/sshd", "-G", "-T", "-C", connection)
		if err != nil {
			return unknown[bool]()
		}
		if setting, _ := SSHKeyOnlyViolation(out); setting != "" {
			return target.Known(false)
		}
	}
	return target.Known(true)
}
