package inventory

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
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

// sshKeyOnly is the effective `sshd -T` result of Brine's Match User brine
// block: public keys are the only way in.
var sshKeyOnly = []struct{ setting, value string }{
	{"authenticationmethods", "publickey"},
	{"passwordauthentication", "no"},
	{"kbdinteractiveauthentication", "no"},
}

// SSHKeyOnlyViolation returns the first key-only setting that the effective
// `sshd -T` output does not hold, with the value it holds instead ("unset"
// when absent). It returns an empty setting when the login is key-only.
func SSHKeyOnlyViolation(out string) (setting, value string) {
	effective := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		effective[strings.ToLower(fields[0])] = strings.Join(fields[1:], " ")
	}
	for _, want := range sshKeyOnly {
		got, ok := effective[want.setting]
		if !ok {
			return want.setting, "unset"
		}
		if got != want.value {
			return want.setting, got
		}
	}
	return "", ""
}

// sshKeyOnlyLogin evaluates the effective brine login settings as the runner.
// sshd -T refuses to run without a loadable host key and the real ones are
// root-only, so a throwaway key arrives on stdin; nothing is written to disk.
func (c Collector) sshKeyOnlyLogin(ctx context.Context) target.Observation[bool] {
	if c.SSH == nil {
		return unknown[bool]()
	}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return unknown[bool]()
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return unknown[bool]()
	}
	hostKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for _, connection := range SSHConnections {
		out, err := c.effectiveSSH(ctx, hostKey, connection)
		if err != nil {
			return unknown[bool]()
		}
		if setting, _ := SSHKeyOnlyViolation(out); setting != "" {
			return target.Known(false)
		}
	}
	return target.Known(true)
}

func (c Collector) effectiveSSH(ctx context.Context, hostKey []byte, connection string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := c.SSH.RunInput(ctx, localexec.Command{Path: "/usr/sbin/sshd", Args: []string{"-T", "-h", "/dev/stdin", "-C", connection}, Stdin: hostKey, OutputLimit: sshdOutputLimit})
	return string(out.Stdout), err
}
