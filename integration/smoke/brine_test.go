//go:build linux && smoke

package smoke

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// client runs one Brine binary against one guest. Brine runs /usr/bin/ssh
// with the home directory from the passwd database, so each command runs in
// a user and mount namespace whose home is a private directory holding the
// smoke SSH config. The operator's own ~/.ssh is never read or written.
type client struct {
	binary          string
	home            string
	systemSSHConfig string
	target          string
	admin           string
	guest           *vm
}

func newClient(t *testing.T, binary, sshConfig string, guest *vm) client {
	t.Helper()
	home := filepath.Join(guest.dir, "home")
	if me, err := user.Current(); err != nil || strings.HasPrefix(home, me.HomeDir+"/") {
		t.Fatalf("the smoke work directory %s must be outside the home directory (%v)", home, err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Copies the harness-written SSH config from its own work directory.
	config, err := os.ReadFile(sshConfig)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".ssh", "config"), config, 0o600)
	system := filepath.Join(guest.dir, "ssh_system_config")
	writeFile(t, system, nil, 0o644)
	return client{binary: binary, home: home, systemSSHConfig: system, target: guest.name, admin: "root@" + guest.name, guest: guest}
}

// command maps root to bind the private home over the real one, then maps
// back to the caller's own IDs before running Brine.
func (c client) command(ctx context.Context, args ...string) *exec.Cmd {
	me, err := user.Current()
	if err != nil {
		panic(err)
	}
	// Root-owned system SSH files show as nobody inside the namespace and ssh
	// refuses them, so an empty system config also keeps the client hermetic.
	script := `mount --bind "$1" "$2" && { [ ! -e /etc/ssh/ssh_config ] || mount --bind "$3" /etc/ssh/ssh_config; } && uid=$4 gid=$5 && shift 5 && exec unshare --user --map-user="$uid" --map-group="$gid" -- "$@"`
	argv := append([]string{"--user", "--map-root-user", "--mount", "--", "/bin/sh", "-c", script, "sh", c.home, me.HomeDir, c.systemSSHConfig, me.Uid, me.Gid, c.binary}, args...)
	// #nosec G204 -- Runs the Brine binary under test with typed arguments; no shell parses them.
	cmd := exec.CommandContext(ctx, "unshare", argv...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + me.HomeDir, "TERM=dumb"}
	return cmd
}

// envelope is Brine's machine response.
type envelope struct {
	OK    bool           `json:"ok"`
	Data  map[string]any `json:"data"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// run runs a machine-mode command against the target with stdin, if any.
func (c client) run(timeout time.Duration, stdin []byte, args ...string) (envelope, []byte, []byte, error) {
	args = append(args, "--target", c.target, "--json", "--no-input")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := c.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err := cmd.Run()
	var result envelope
	if decodeErr := json.Unmarshal(stdout.Bytes(), &result); err == nil {
		err = decodeErr
	}
	return result, stdout.Bytes(), stderr.Bytes(), err
}

// json runs a machine-mode command against the target and returns its data.
func (c client) json(t *testing.T, timeout time.Duration, args ...string) map[string]any {
	t.Helper()
	return c.jsonInput(t, timeout, nil, args...)
}

// jsonInput is json with stdin. Callers that send a secret check the output
// for it before logging anything.
func (c client) jsonInput(t *testing.T, timeout time.Duration, stdin []byte, args ...string) map[string]any {
	t.Helper()
	result, stdout, stderr, err := c.run(timeout, stdin, args...)
	if err != nil || !result.OK {
		t.Fatalf("brine %s: %v\nstdout: %s\nstderr: %s\n%s", strings.Join(args, " "), err, redact(stdout, stdin), redact(stderr, stdin), c.diagnose(t, string(stderr)))
	}
	return result.Data
}

// redact hides a secret sent on stdin, should Brine ever echo it.
func redact(out, secret []byte) []byte {
	if len(secret) == 0 {
		return out
	}
	return bytes.ReplaceAll(out, bytes.TrimSpace(secret), []byte("[redacted]"))
}

// refusal runs a command that must fail and returns its error code.
func (c client) refusal(t *testing.T, timeout time.Duration, args ...string) string {
	t.Helper()
	result, stdout, stderr, err := c.run(timeout, nil, args...)
	if err == nil || result.OK || result.Error == nil {
		t.Fatalf("brine %s did not fail with an error envelope: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, stdout, stderr)
	}
	return result.Error.Code
}

var unfinished = regexp.MustCompile(`--operation ([0-9a-f]+)`)

// diagnose gathers what a failed command points at: the unfinished
// operation's events and the guest's recent journal.
func (c client) diagnose(t *testing.T, stderr string) string {
	t.Helper()
	var report strings.Builder
	if match := unfinished.FindStringSubmatch(stderr); match != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		out, _ := c.command(ctx, "status", "--operation", match[1], "--target", c.target, "--json", "--no-input").CombinedOutput()
		fmt.Fprintf(&report, "operation %s:\n%s\n", match[1], out)
	}
	journal, _ := c.guest.root(t, time.Minute, "journalctl --no-pager -n 150 -o short-iso")
	fmt.Fprintf(&report, "%s journal:\n%s", c.guest.name, journal)
	return report.String()
}

// enroll drives `brine enroll` through a terminal, the only way it accepts a
// confirmation, and types the target name when asked.
func (c client) enroll(t *testing.T, extra ...string) string {
	t.Helper()
	master, slave := openPTY(t)
	defer func() { _ = master.Close() }()
	args := append([]string{"enroll", c.admin, "--target-name", c.target}, extra...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := c.command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = slave.Close()
	// The reader goroutine owns the transcript until done closes.
	var transcript bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 4096)
		confirmed := false
		for {
			n, err := master.Read(buffer)
			transcript.Write(buffer[:n])
			if !confirmed && strings.Contains(transcript.String(), "to confirm: ") {
				confirmed = true
				_, _ = io.WriteString(master, c.target+"\n")
			}
			if err != nil {
				return
			}
		}
	}()
	err := cmd.Wait()
	<-done
	out := transcript.String()
	if err != nil {
		t.Fatalf("brine %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func openPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "pty-master")
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 50, Col: 200}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

// await polls an accepted operation until it settles and returns its state.
func (c client) await(t *testing.T, operation string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		data := c.json(t, time.Minute, "status", "--operation", operation)
		state := field(t, data, "operation", "state")
		switch state {
		case "succeeded", "failed", "rolled_back", "recovery_required":
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s still %s", operation, state)
		}
		time.Sleep(3 * time.Second)
	}
}

// field walks nested JSON objects and returns the string at the path.
func field(t *testing.T, data map[string]any, path ...string) string {
	t.Helper()
	var value any = data
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("no %s in %v", strings.Join(path, "."), data)
		}
		value = object[key]
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("%s is %v, not a string", strings.Join(path, "."), value)
	}
	return text
}

func idempotencyKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
