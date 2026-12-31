package enroll

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
)

type Prober struct {
	FS     inventory.FileSystem
	Runner interface {
		localexec.StdoutRunner
		localexec.CaptureRunner
	}
	IdentityKey        []byte
	OwnedRunner        func(context.Context) (bool, error)
	CheckAuthorization func(context.Context) error
}

// probeTimeout bounds each enrollment probe command. Enrollment runs once,
// often right after package installation on a cold host, where a first
// podman or caddy start takes seconds.
const probeTimeout = 30 * time.Second

func (p Prober) Collect(ctx context.Context) (Facts, error) {
	s, err := (inventory.Collector{FS: p.FS, Runner: p.Runner, IdentityKey: p.IdentityKey, ProbeTimeout: probeTimeout}).Collect(ctx)
	if err != nil {
		return Facts{}, err
	}
	f := Facts{Snapshot: s, Packages: map[string]string{}, Litestream: (inventory.LitestreamCollector{Runner: p.Runner}).Collect(ctx)}
	key, err := p.FS.ReadFile(ctx, "/etc/ssh/ssh_host_ed25519_key.pub")
	if err != nil {
		return f, errors.New("cannot read host public key")
	}
	fields := strings.Fields(string(key))
	if len(fields) < 2 {
		return f, errors.New("invalid host public key")
	}
	f.HostKey = strings.Join(fields[:2], " ")
	for _, name := range requiredPackages {
		v, err := installed(ctx, p.Runner, name)
		if err != nil {
			return f, err
		}
		if v != "" {
			f.Packages[name] = v
		}
	}

	missing := []string{}
	for _, name := range requiredPackages {
		if f.Packages[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		f.PackageInstall, err = p.previewInstall(ctx, missing)
		if err != nil {
			return f, err
		}
	}
	if err := p.sshConfig(ctx, "/etc/ssh/sshd_config", nil, 0); err != nil {
		return f, err
	}
	for _, connection := range inventory.SSHConnections {
		out, err := p.Runner.RunStdout(ctx, "/usr/sbin/sshd", "-T", "-C", connection)
		if err != nil {
			return f, err
		}
		if err := checkProbedSSH(out); err != nil {
			return f, err
		}
	}
	f.PermitUserEnvironment = "no"
	if p.CheckAuthorization == nil {
		return f, errors.New("SSH protected parents unavailable")
	}
	if err := p.CheckAuthorization(ctx); err != nil {
		return f, err
	}
	f.SSHAuthorizationChecked = true
	f.PAMUserEnvironment, err = p.pamUserEnvironment(ctx)
	if err != nil {
		return f, err
	}
	f.PAMChecked = true
	if p.OwnedRunner != nil {
		f.OwnedRunner, err = p.OwnedRunner(ctx)
		if err != nil {
			return f, err
		}
	}
	return f, nil
}
func (p Prober) sshConfig(ctx context.Context, path string, _ map[string]bool, depth int) error {
	if path != "/etc/ssh/sshd_config" || depth != 0 {
		return errors.New("SSH first-include precondition unavailable")
	}
	data, err := p.FS.ReadFile(ctx, path)
	if err != nil {
		return err
	}
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.SplitN(line, "#", 2)[0])
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 || strings.ToLower(fields[0]) != "include" || fields[1] != "/etc/ssh/sshd_config.d/*.conf" {
			return errors.New("SSH main configuration must begin with the unconditional Debian include")
		}
		found = true
		break
	}
	if !found {
		return errors.New("SSH first include missing")
	}
	entries, err := p.FS.ReadDir(ctx, "/etc/ssh/sshd_config.d")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") && strings.HasSuffix(entry.Name(), ".conf") && entry.Name() < "00-brine-brine.conf" {
			return errors.New("SSH drop-in precedes the Brine authorization policy")
		}
	}
	return p.sshEnvironmentSources(ctx, path)
}

// previewInstall binds the exact apt transaction for the missing packages.
// When apt cannot preview it, each package's candidate is checked, so a
// package apt cannot install is reported as package_install.<name>.
func (p Prober) previewInstall(ctx context.Context, missing []string) ([]Package, error) {
	args := append([]string{"--simulate", "--no-remove", "--no-install-recommends", "install"}, missing...)
	out, err := p.Runner.RunStdout(ctx, "apt-get", args...)
	if err != nil {
		return nil, p.uninstallable(ctx, missing)
	}
	installs, err := aptInstalls(out)
	if err != nil {
		return nil, err
	}
	if len(installs) == 0 {
		return nil, errors.New("apt preview did not bind the missing packages")
	}
	return installs, nil
}

func (p Prober) uninstallable(ctx context.Context, missing []string) error {
	var r refusals
	for _, name := range missing {
		out, err := p.Runner.RunStdout(ctx, "apt-cache", "policy", name)
		switch {
		case err != nil:
			r.add("package_install."+name, refusedUnknown)
		case !aptCandidate(out):
			r.add("package_install."+name, refusedMissing)
		}
	}
	if err := r.err(); err != nil {
		return err
	}
	return errors.New("cannot preview apt transaction")
}

// aptCandidate reports whether apt-cache policy names an install candidate.
// An unknown package prints no policy, and an unavailable one "(none)".
func aptCandidate(policy string) bool {
	for _, line := range strings.Split(policy, "\n") {
		value, found := strings.CutPrefix(strings.TrimSpace(line), "Candidate:")
		if found {
			return strings.TrimSpace(value) != "(none)"
		}
	}
	return false
}

// checkProbedSSH refuses an effective PermitUserEnvironment other than no as a
// named fact. Unsafe AcceptEnv and SetEnv keep their specific errors.
func checkProbedSSH(out string) error {
	if checkSSHValues(out, map[string]string{"permituserenvironment": "no"}) != nil {
		var r refusals
		r.add("permit_user_environment", refusedUnsupported)
		return r.err()
	}
	return checkSSHEnvironment(out)
}

// pamUserEnvironment reports whether any PAM service reads per-user
// environment files. Unreadable PAM settings refuse as unknown, and PAM
// configuration directories as unsupported.
func (p Prober) pamUserEnvironment(ctx context.Context) (bool, error) {
	var r refusals
	entries, err := p.FS.ReadDir(ctx, "/etc/pam.d")
	if err != nil {
		r.add("pam_user_environment", refusedUnknown)
		return false, r.err()
	}
	userEnvironment := false
	for _, entry := range entries {
		if entry.IsDir() {
			r.add("pam_user_environment", refusedUnsupported)
			return false, r.err()
		}
		data, err := p.FS.ReadFile(ctx, "/etc/pam.d/"+entry.Name())
		if err != nil {
			r.add("pam_user_environment", refusedUnknown)
			return false, r.err()
		}
		userEnvironment = userEnvironment || readsUserEnvironment(string(data))
	}
	return userEnvironment, nil
}

var pamUserReadEnv = regexp.MustCompile(`\buser_readenv\s*=\s*1\b`)

func readsUserEnvironment(service string) bool {
	for _, line := range strings.Split(service, "\n") {
		line = strings.SplitN(line, "#", 2)[0]
		if strings.Contains(line, "pam_env.so") && pamUserReadEnv.MatchString(line) {
			return true
		}
	}
	return false
}
