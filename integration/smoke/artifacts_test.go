//go:build linux && smoke

package smoke

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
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

// guestEvidence is what a failed run keeps from a guest before it is killed.
// None of it holds a credential value: Brine keeps those in runner-private
// files that are not listed here.
var guestEvidence = []struct{ name, command string }{
	{"journal.txt", "journalctl --no-pager -o short-iso -n 3000"},
	{"runner-journal.txt", "journalctl --no-pager -o short-iso -n 3000 _UID=$(id -u brine)"},
	{"operator-policy.toml", "cat /etc/ssh/brine/operator-policy.toml"},
	{"runner-units.txt", "systemctl --machine=brine@.host --user list-units --all --no-pager 'brine-*' '*.service'"},
	{"data-root.txt", "ls -laR " + dataRoot},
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

// within retries attempt every interval until it succeeds or the phase cap
// passes, and returns the last failure.
func within(cap, interval time.Duration, attempt func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), cap)
	defer cancel()
	for {
		err := attempt()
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
