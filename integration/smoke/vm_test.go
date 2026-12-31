//go:build linux && smoke

package smoke

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// vm is one disposable Debian guest. Only SSH is forwarded, to 127.0.0.1.
type vm struct {
	name    string
	dir     string
	sshPort int
	hostKey string
	// sshConfig is the harness's own admin route to the guest.
	sshConfig string
	cmd       *exec.Cmd
	// exited closes when QEMU exits; exitErr is its Wait result.
	exited  chan struct{}
	exitErr error
}

// newVM reserves the VM's forwarded port and host key before boot, so the
// shared SSH config and known_hosts can pin every guest up front.
func newVM(t *testing.T, root, name string) *vm {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keygen(t, filepath.Join(dir, "host"), "brine-smoke-"+name)
	// #nosec G304 -- Reads the host key this test just generated.
	public, err := os.ReadFile(filepath.Join(dir, "host.pub"))
	if err != nil {
		t.Fatal(err)
	}
	return &vm{name: name, dir: dir, sshPort: freePort(t), hostKey: strings.Join(strings.Fields(string(public))[:2], " ")}
}

type guestConfig struct {
	image, adminKey string
	trusted         []authority
	// archive is the snapshot.debian.org time the guest installs packages
	// from. Without it, the guest upgrades to today's Debian during boot.
	archive string
}

// boot starts QEMU on a copy-on-write overlay of the verified base image and
// serves its NoCloud seed over HTTP until cloud-init has finished. The guest
// lives until owner's cleanup.
func (v *vm) boot(t, owner *testing.T, g guestConfig) {
	t.Helper()
	disk := filepath.Join(v.dir, "disk.qcow2")
	run(t, time.Minute, "qemu-img", "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", g.image, disk, "20G")
	seed := v.serveSeed(t, g)
	log, err := os.Create(filepath.Join(v.dir, "qemu.log"))
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Starts QEMU with typed arguments built from harness-owned paths and ports.
	v.cmd = exec.Command("qemu-system-x86_64", "-name", "brine-smoke-"+v.name,
		"-machine", "q35,accel=kvm", "-cpu", "host", "-smp", "2", "-m", "2048",
		"-display", "none", "-serial", "file:"+filepath.Join(v.dir, "serial.log"),
		"-drive", "file="+disk+",if=virtio,format=qcow2",
		"-nic", "user,model=virtio-net-pci,hostfwd=tcp:127.0.0.1:"+strconv.Itoa(v.sshPort)+"-:22",
		"-smbios", "type=1,serial=ds=nocloud;s=http://10.0.2.2:"+strconv.Itoa(seed)+"/")
	v.cmd.Stdout, v.cmd.Stderr = log, log
	v.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err = v.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	v.exited = make(chan struct{})
	go func() {
		v.exitErr = v.cmd.Wait()
		close(v.exited)
	}()
	owner.Cleanup(func() {
		if owner.Failed() {
			v.saveEvidence(owner)
		}
		_ = v.cmd.Process.Kill()
		<-v.exited
		_ = log.Close()
		if owner.Failed() {
			owner.Logf("%s serial console tail:\n%s", v.name, tail(filepath.Join(v.dir, "serial.log"), 60))
		}
	})
	v.awaitSSH(t)
	if out, err := v.root(t, 5*time.Minute, "cloud-init status --wait --long"); err != nil {
		schema, _ := v.root(t, time.Minute, "cloud-init schema --system --annotate")
		t.Fatalf("%s: cloud-init: %v\n%s\n%s", v.name, err, out, schema)
	}
	if g.archive != "" {
		v.useArchive(t, g.archive)
	}
	// Like the production host, sshd offers password authentication too.
	if out, err := v.root(t, time.Minute, "sshd -T | grep -qx 'passwordauthentication yes'"); err != nil {
		t.Fatalf("%s: sshd does not offer password authentication: %v\n%s", v.name, err, out)
	}
}

// useArchive points apt at Debian as it was at the given time.
func (v *vm) useArchive(t *testing.T, archive string) {
	t.Helper()
	sources := fmt.Sprintf(`Types: deb
URIs: https://snapshot.debian.org/archive/debian/%[1]s
Suites: trixie trixie-updates
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
Check-Valid-Until: no

Types: deb
URIs: https://snapshot.debian.org/archive/debian-security/%[1]s
Suites: trixie-security
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
Check-Valid-Until: no
`, archive)
	install := "rm -f /etc/apt/sources.list /etc/apt/sources.list.d/* && cat > /etc/apt/sources.list.d/debian.sources && apt-get -q -o Acquire::Retries=3 update"
	if out, err := v.rootInput(5*time.Minute, install, []byte(sources)); err != nil {
		t.Fatalf("%s: use the Debian archive of %s: %v\n%s", v.name, archive, err, out)
	}
}

func (v *vm) serveSeed(t *testing.T, g guestConfig) int {
	t.Helper()
	private, err := os.ReadFile(filepath.Join(v.dir, "host"))
	if err != nil {
		t.Fatal(err)
	}
	var user bytes.Buffer
	fmt.Fprintf(&user, "#cloud-config\nhostname: %s\nmanage_etc_hosts: false\nssh_pwauth: true\ndisable_root: false\npackage_update: %[2]t\npackage_upgrade: %[2]t\n", v.name, g.archive == "")
	fmt.Fprintf(&user, "ssh_authorized_keys:\n  - %s\n", g.adminKey)
	fmt.Fprintf(&user, "ssh_deletekeys: true\nssh_genkeytypes: [ed25519]\nssh_keys:\n  ed25519_private: |\n%s  ed25519_public: %s\n", indent(string(private), 4), v.hostKey)
	user.WriteString("ca_certs:\n  trusted:\n")
	for _, ca := range g.trusted {
		fmt.Fprintf(&user, "    - |\n%s", indent(string(ca.certPEM), 6))
	}
	user.WriteString("bootcmd:\n")
	for _, name := range []string{registryName, backupName} {
		fmt.Fprintf(&user, "  - [sh, -c, 'grep -q %[1]s /etc/hosts || echo \"10.0.2.2 %[1]s\" >> /etc/hosts']\n", name)
	}
	files := map[string]string{
		"/user-data":   user.String(),
		"/meta-data":   fmt.Sprintf("instance-id: brine-smoke-%s\nlocal-hostname: %s\n", v.name, v.name),
		"/vendor-data": "",
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().(*net.TCPAddr).Port
}

// awaitSSH polls SSH until the guest answers, failing at once with QEMU's
// own log if the VM exits instead of booting.
func (v *vm) awaitSSH(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		out, err := v.root(t, 20*time.Second, "true")
		if err == nil {
			return
		}
		select {
		case <-v.exited:
			t.Fatalf("%s: QEMU exited during boot: %v\nqemu.log:\n%s\nlast SSH attempt: %v\n%s", v.name, v.exitErr, tail(filepath.Join(v.dir, "qemu.log"), 40), err, out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: SSH did not come up: %v\n%s", v.name, err, out)
		}
		time.Sleep(3 * time.Second)
	}
}

// root runs a command on the guest as root over the admin key.
func (v *vm) root(t *testing.T, timeout time.Duration, command string) ([]byte, error) {
	t.Helper()
	return v.rootInput(timeout, command, nil)
}

func (v *vm) rootInput(timeout time.Duration, command string, stdin []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// #nosec G204 -- Runs the harness-written command on its own disposable guest; the guest shell is the intended interpreter.
	cmd := exec.CommandContext(ctx, "ssh", "-F", v.sshConfig, "-o", "ConnectTimeout=10", "-o", "BatchMode=yes", "root@"+v.name, command)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}

func (v *vm) mustRoot(t *testing.T, command string) string {
	t.Helper()
	out, err := v.root(t, 2*time.Minute, command)
	if err != nil {
		t.Fatalf("%s: %s: %v\n%s", v.name, command, err, out)
	}
	return string(out)
}

// mustRootSecret feeds input on stdin and reports failures by label, so a
// secret or whole file never reaches the command line or the test log.
func (v *vm) mustRootSecret(t *testing.T, label, command string, secret []byte) {
	t.Helper()
	if out, err := v.rootInput(2*time.Minute, command, secret); err != nil {
		t.Fatalf("%s: %s: %v\n%s", v.name, label, err, out)
	}
}

// writeSSHConfig pins every guest under its own alias with absolute paths,
// so the same file serves the harness (ssh -F) and each client's private home.
func writeSSHConfig(t *testing.T, dir, adminKey string, vms ...*vm) string {
	t.Helper()
	var config, known strings.Builder
	knownHosts := filepath.Join(dir, "known_hosts")
	for _, v := range vms {
		fmt.Fprintf(&config, "Host %s\n  HostName 127.0.0.1\n  Port %d\n  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n  HostKeyAlgorithms ssh-ed25519\n  IdentitiesOnly yes\n", v.name, v.sshPort, knownHosts)
		fmt.Fprintf(&known, "[127.0.0.1]:%d %s\n", v.sshPort, v.hostKey)
	}
	fmt.Fprintf(&config, "Match user root\n  IdentityFile %s\n", adminKey)
	path := filepath.Join(dir, "ssh_config")
	writeFile(t, path, []byte(config.String()), 0o600)
	writeFile(t, knownHosts, []byte(known.String()), 0o600)
	routes := make([]string, 0, len(vms))
	for _, v := range vms {
		v.sshConfig = path
		routes = append(routes, path+" "+v.name)
	}
	// If the test hangs, the wrapper reads the same evidence over the same route.
	appendState(t, "guests", routes)
	commands := make([]string, 0, len(guestEvidence))
	for _, e := range guestEvidence {
		commands = append(commands, e.name+"\t"+e.command)
	}
	appendState(t, "evidence", commands)
	return path
}

func keygen(t *testing.T, path, comment string) {
	t.Helper()
	run(t, time.Minute, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", path)
	// #nosec G304 -- Reads the private key this test just generated.
	private, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSecret(t, private)
}

func run(t *testing.T, timeout time.Duration, name string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// #nosec G204 -- Runs fixed tools (qemu-img, ssh-keygen) with typed arguments.
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

func indent(text string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.SplitAfter(strings.TrimRight(text, "\n")+"\n", "\n")
	return pad + strings.Join(lines[:len(lines)-1], pad)
}

func tail(path string, lines int) string {
	// #nosec G304 -- Reads a log this harness writes in its work directory.
	data, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	all := strings.Split(string(data), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}
