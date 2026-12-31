package enroll

import (
	"context"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
)

// scriptedRunner answers each command line from a table; a missing line fails.
type scriptedRunner map[string]string

func (r scriptedRunner) RunStdout(_ context.Context, path string, args ...string) (string, error) {
	out, ok := r[strings.Join(append([]string{path}, args...), " ")]
	if !ok {
		return "", errors.New("command failed")
	}
	return out, nil
}

func (r scriptedRunner) CaptureStdout(ctx context.Context, _ int, path string, args ...string) (localexec.Capture, error) {
	out, err := r.RunStdout(ctx, path, args...)
	return localexec.Capture{Stdout: out}, err
}

const uidmapPolicy = "uidmap:\n  Installed: (none)\n  Candidate: 1:4.17.4-2\n"

func TestAptPreviewDistinguishesRejectionFromEmptyOutput(t *testing.T) {
	for _, tt := range []struct{ listing, want string }{
		{"Inst libdbus-1-3 [1.16.2-2] (1.16.6-0+deb13u1 Debian:13/stable [amd64])\n", "apt transaction upgrades an existing package or cannot be parsed"},
		{"0 upgraded, 0 newly installed.\n", "apt preview did not bind the missing packages"},
	} {
		runner := scriptedRunner{"apt-get --simulate --no-remove --no-install-recommends install dbus-user-session": tt.listing}
		_, err := Prober{Runner: runner}.previewInstall(t.Context(), []string{"dbus-user-session"})
		if err == nil || err.Error() != tt.want {
			t.Errorf("preview of %q: got %v, want %q", tt.listing, err, tt.want)
		}
	}
}

func TestFailedAptPreviewNamesUninstallablePackages(t *testing.T) {
	for _, tt := range []aptCase{
		{"unknown package", scriptedRunner{"apt-cache policy uidmap": uidmapPolicy, "apt-cache policy polkitd": ""}, refused("package_install.polkitd", "missing")},
		{"no candidate", scriptedRunner{"apt-cache policy uidmap": uidmapPolicy, "apt-cache policy polkitd": "polkitd:\n  Installed: (none)\n  Candidate: (none)\n"}, refused("package_install.polkitd", "missing")},
		{"policy unreadable", scriptedRunner{"apt-cache policy uidmap": uidmapPolicy}, refused("package_install.polkitd", "unknown")},
	} {
		t.Run(tt.name, tt.run)
	}
}

type aptCase struct {
	name   string
	runner scriptedRunner
	want   []result.RefusedFact
}

func (tt aptCase) run(t *testing.T) {
	_, err := Prober{Runner: tt.runner}.previewInstall(context.Background(), []string{"uidmap", "polkitd"})
	if got := refusedFactsOf(t, err); !reflect.DeepEqual(got, tt.want) {
		t.Fatalf("refused facts = %v, want %v", got, tt.want)
	}
}

func TestFailedAptPreviewWithEveryCandidateStaysGeneric(t *testing.T) {
	runner := scriptedRunner{"apt-cache policy uidmap": uidmapPolicy}
	_, err := Prober{Runner: runner}.previewInstall(context.Background(), []string{"uidmap"})
	if err == nil || err.Error() != "cannot preview apt transaction" {
		t.Fatalf("error = %v", err)
	}
}

func TestUnsafePermitUserEnvironmentIsANamedFact(t *testing.T) {
	got := refusedFactsOf(t, checkProbedSSH("permituserenvironment yes\nacceptenv LANG\n"))
	if want := refused("permit_user_environment", "unsupported"); !reflect.DeepEqual(got, want) {
		t.Fatalf("refused facts = %v, want %v", got, want)
	}
	if err := checkProbedSSH("permituserenvironment no\nacceptenv LANG\n"); err != nil {
		t.Fatal(err)
	}
}

func TestPAMEnvironmentFacts(t *testing.T) {
	for _, tt := range []pamCase{
		{name: "safe", fs: fstest.MapFS{"etc/pam.d/sshd": {Data: []byte("session required pam_env.so\n")}}},
		{name: "user environment", fs: fstest.MapFS{"etc/pam.d/sshd": {Data: []byte("session required pam_env.so user_readenv=1\n")}}, user: true},
		{name: "unreadable", fs: fstest.MapFS{}, want: refused("pam_user_environment", "unknown")},
		{name: "directory", fs: fstest.MapFS{"etc/pam.d/nested/x": {}}, want: refused("pam_user_environment", "unsupported")},
	} {
		t.Run(tt.name, tt.run)
	}
}

type pamCase struct {
	name string
	fs   fstest.MapFS
	user bool
	want []result.RefusedFact
}

func (tt pamCase) run(t *testing.T) {
	user, err := Prober{FS: mapFS{tt.fs}}.pamUserEnvironment(context.Background())
	if tt.want == nil {
		if err != nil || user != tt.user {
			t.Fatalf("user environment = %v, %v; want %v", user, err, tt.user)
		}
		return
	}
	if got := refusedFactsOf(t, err); !reflect.DeepEqual(got, tt.want) {
		t.Fatalf("refused facts = %v, want %v", got, tt.want)
	}
}

// mapFS serves an fstest.MapFS through the inventory file system interface.
type mapFS struct{ fs fstest.MapFS }

func (m mapFS) ReadFile(_ context.Context, p string) ([]byte, error) {
	return m.fs.ReadFile(strings.TrimPrefix(p, "/"))
}
func (m mapFS) ReadDir(_ context.Context, p string) ([]fs.DirEntry, error) {
	return m.fs.ReadDir(strings.TrimPrefix(p, "/"))
}
func (m mapFS) Readlink(context.Context, string) (string, error) { return "", fs.ErrNotExist }
