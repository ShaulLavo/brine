package enroll

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/target"
)

// coldPodmanHost answers every probe at once except podman's version, which
// takes 25 s as a first start does right after package installation.
type coldPodmanHost map[string]string

func (h coldPodmanHost) RunStdout(ctx context.Context, p string, args ...string) (string, error) {
	out, err := h.CaptureStdout(ctx, 1<<20, p, args...)
	return out.Stdout, err
}

func (h coldPodmanHost) CaptureStdout(ctx context.Context, _ int, p string, args ...string) (localexec.Capture, error) {
	command := strings.Join(append([]string{p}, args...), " ")
	if command == "podman version --format json" {
		select {
		case <-time.After(25 * time.Second):
		case <-ctx.Done():
			return localexec.Capture{}, ctx.Err()
		}
	}
	out, ok := h[command]
	if !ok {
		return localexec.Capture{}, fs.ErrNotExist
	}
	return localexec.Capture{Stdout: out}, nil
}

func TestEnrollmentVersionProbesKeepTheirBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := coldPodmanHost{"uname -m": "aarch64\n", "podman version --format json": `{"Client":{"Version":"5.4.2"}}`}
		hostFS := mapFS{fstest.MapFS{
			"etc/os-release":                   {Data: []byte("ID=debian\nVERSION_ID=\"13\"\n")},
			"etc/machine-id":                   {Data: []byte(strings.Repeat("1", 32))},
			"etc/ssh/ssh_host_ed25519_key.pub": {Data: []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture")},
		}}
		facts, _ := Prober{FS: hostFS, Runner: host, IdentityKey: []byte("fixture-only-key")}.Collect(t.Context())
		if podman := facts.Snapshot.Versions.Podman; podman.Status != target.KnownStatus {
			t.Fatalf("podman version = %+v after a 25s start, want known within enrollment's probe budget", podman)
		}
	})
}
