//go:build linux && smoke

package smoke

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// saveArtifact keeps failure evidence under BRINE_SMOKE_ARTIFACTS, which CI
// uploads when the job fails. Without the variable it does nothing.
func saveArtifact(t *testing.T, name string, data []byte) {
	root := os.Getenv("BRINE_SMOKE_ARTIFACTS")
	if root == "" {
		return
	}
	dir := filepath.Join(root, strings.ReplaceAll(t.Name(), "/", "_"))
	// #nosec G703 -- The directory is the operator's artifact root plus this test's name.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Logf("artifact %s: %v", name, err)
		return
	}
	// #nosec G703 -- Harness-chosen artifact names under the artifact root.
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Logf("artifact %s: %v", name, err)
	}
}

// stateLock serializes appends to the wrapper's state files and the in-process
// redaction list from parallel legs.
var (
	stateLock       sync.Mutex
	recordedSecrets []string
)

// appendState adds lines to a file in the wrapper's BRINE_SMOKE_STATE.
// Without the variable it does nothing.
func appendState(t *testing.T, name string, lines []string) {
	t.Helper()
	root := os.Getenv("BRINE_SMOKE_STATE")
	if root == "" || len(lines) == 0 {
		return
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	// #nosec G304 G703 -- A fixed file name under the wrapper's private state directory.
	file, err := os.OpenFile(filepath.Join(root, name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
}

// recordSecret lists a secret for both the wrapper's evidence scan and
// in-process log redaction. A PEM or OpenSSH key is listed line by line, so a
// fragment of it is found too.
func recordSecret(t *testing.T, secret []byte) {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(string(secret), "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= 16 && !strings.HasPrefix(line, "-----") {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return
	}
	stateLock.Lock()
	recordedSecrets = append(recordedSecrets, lines...)
	stateLock.Unlock()
	appendState(t, "secrets", lines)
}

// redactSecrets scrubs any secret recorded during this test run before
// diagnostic output reaches CI logs.
func redactSecrets(text string) string {
	stateLock.Lock()
	secrets := append([]string(nil), recordedSecrets...)
	stateLock.Unlock()
	for _, secret := range secrets {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text
}

// guestEvidence is what a failed run keeps from a guest before it is killed.
// None of it holds a credential value: Brine keeps those in runner-private
// files that are not listed here.
var guestEvidence = []struct{ name, command string }{
	{"journal.txt", "journalctl --no-pager -o short-iso -n 3000"},
	{"runner-journal.txt", "journalctl --no-pager -o short-iso -n 3000 _UID=$(id -u brine)"},
	{"operator-policy.toml", "cat /etc/ssh/brine/operator-policy.toml"},
	{"runner-units.txt", `uid=$(id -u brine) && runuser -u brine -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user list-units --all --no-pager 'brine-*' '*.service'`},
	{"data-root.txt", "ls -laR " + persistentRoot},
}

func (v *vm) saveEvidence(t *testing.T) {
	for _, e := range guestEvidence {
		out, err := v.rootInput(30*time.Second, e.command, nil)
		if err != nil {
			out = append(out, []byte("\n"+err.Error()+"\n")...)
		}
		saveArtifact(t, v.name+"-"+e.name, out)
	}
}

func randomHex(t *testing.T, bytes int) string {
	t.Helper()
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// within retries attempt every interval until it succeeds or ctx ends, and
// returns the last failure. Each attempt runs within ctx, so no attempt
// outlives the phase.
func within(ctx context.Context, interval time.Duration, attempt func(context.Context) error) error {
	for {
		err := attempt(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(interval):
		}
	}
}
