//go:build linux

package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/transport"
)

const (
	privateRootEnv = "BRINE_ENROLL_PRIVATE_ROOT"
	lockedPackages = "/var/lib/dpkg-locked"
	packageMarker  = "/var/lib/passt-installed"
	runnerAccount  = "/etc/runner-account"
	maskedCaddy    = "/etc/caddy-masked"
)

// privateRootScript builds a root directory holding only the fixture tools and
// enters it, so the fixed production paths are real and owned by this user.
const privateRootScript = `set -e
cd "$1"
mkdir -p usr/bin usr/lib usr/lib64 etc/ssh var/lib proc dev tmp
ln -s usr/bin bin; ln -s usr/bin sbin; ln -s bin usr/sbin; ln -s usr/lib lib; ln -s usr/lib64 lib64
mount --rbind /usr/lib usr/lib
[ ! -d /usr/lib64 ] || mount --rbind /usr/lib64 usr/lib64
mount --rbind /proc proc
: > dev/null
mount --bind /dev/null dev/null
cp -L /bin/sh /bin/cat /bin/rm usr/bin/
cp "$2" enroll.test
chmod 755 . usr usr/bin etc etc/ssh var var/lib
echo root:x:0:0::/:/bin/sh > etc/passwd
: > etc/subuid; : > etc/subgid
echo 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA' > etc/ssh/ssh_host_ed25519_key.pub
tool() { { echo '#!/bin/sh'; cat; } > "usr/bin/$1"; chmod 755 "usr/bin/$1"; }
tool getent <<'T'
[ "$1" = passwd ] && [ -e /etc/runner-account ] && exec cat /etc/runner-account
exit 2
T
tool userdel <<'T'
rm /etc/runner-account
T
tool pgrep <<'T'
exit 1
T
tool loginctl </dev/null
tool systemctl <<'T'
case "$*" in
  "mask caddy.service") : > /etc/caddy-masked;;
  "unmask caddy.service") rm /etc/caddy-masked;;
  "is-enabled caddy.service") [ -e /etc/caddy-masked ] && { echo masked; exit 1; }; echo enabled;;
esac
T
tool dpkg-query <<'T'
[ -e /var/lib/passt-installed ] || exit 1
printf 'installed\t0.1'
T
tool dpkg </dev/null
tool apt-get <<'T'
case "$*" in
  "--simulate remove passt") echo "Remv passt [0.1]"; exit;;
  --simulate*) echo "Inst passt (0.1 Debian:13/stable [amd64])"; exit;;
  *install*) : > /var/lib/passt-installed;;
esac
[ ! -e /var/lib/dpkg-locked ] || { echo "E: Could not get lock /var/lib/dpkg/lock-frontend" >&2; exit 100; }
case "$*" in *remove\ passt) rm /var/lib/passt-installed;; esac
T
exec env -i "$3=ready" PATH=/usr/bin:/bin:/usr/sbin:/sbin chroot . /enroll.test -test.run "^$4\$" -test.v
`

// inPrivateRoot reports whether this process already runs in the private root.
// Otherwise it reruns the calling test there.
func inPrivateRoot(t *testing.T) bool {
	t.Helper()
	if os.Getenv(privateRootEnv) == "ready" {
		return true
	}
	if raw, err := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil && strings.TrimSpace(string(raw)) == "1" {
		t.Skip("unprivileged user namespaces are restricted")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Fixed namespace launcher, script and this test binary.
	out, err := exec.CommandContext(t.Context(), "unshare", "--user", "--map-root-user", "--mount", "sh", "-c", privateRootScript, "sh", t.TempDir(), self, privateRootEnv, t.Name()).CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("private root: %v\n%s", err, out)
	}
	return false
}

// localHost sends the client's enrollment requests to the real host operation.
type localHost struct {
	*operatorFake
	t *testing.T
}

func (l localHost) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	output, err := l.operatorFake.RunInput(ctx, c)
	if err != nil || !strings.HasSuffix(c.Args[len(c.Args)-1], "/brine host enrollment --json") {
		return output, err
	}
	var request HostRequest
	if err := json.Unmarshal(c.Stdin, &request); err != nil {
		return localexec.Output{}, err
	}
	value, err := HostOperation(ctx, request)
	if err != nil {
		l.t.Logf("host %s: %v", request.Action, err)
		return localexec.Output{}, err
	}
	raw, err := json.Marshal(value)
	return localexec.Output{Stdout: raw}, err
}

func clientUndo(t *testing.T) (*operatorFake, error) {
	t.Helper()
	o, f := fakeClientOptions(t)
	return f, runClientUndo(t, o, f, strings.NewReader("fixture\n"))
}

func runClientUndo(t *testing.T, o Options, f *operatorFake, input io.Reader) error {
	t.Helper()
	o.Undo = true
	return Client{Runner: localHost{f, t}, Input: input, Output: &bytes.Buffer{}, Terminal: true}.Run(t.Context(), o)
}

// beforeAnswer runs change while the confirmation prompt waits for its answer.
type beforeAnswer struct {
	change func()
	answer io.Reader
}

func (b *beforeAnswer) Read(p []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.answer.Read(p)
}

// enrollSteps runs the named production steps of a first enrollment.
func enrollSteps(t *testing.T, names ...string) (*host, error) {
	t.Helper()
	if err := os.Mkdir(recordDir, 0700); err != nil {
		t.Fatal(err)
	}
	h := &host{exec: localexec.ExecRunner{}, r: hostRecord{ID: "fixture", UID: 1234, Files: map[string]ownedFile{}, Dirs: map[string]ownedDir{}, Packages: []Package{{"passt", "0.1"}}}}
	steps := slices.DeleteFunc(h.steps(), func(s Step) bool { return !slices.Contains(names, s.Name) })
	return h, Apply(t.Context(), h, &h.r.Journal, steps)
}

// failPackageStep leaves the partial enrollment of a host whose package
// database was locked for a moment.
func failPackageStep(t *testing.T) *host {
	t.Helper()
	if err := os.WriteFile(lockedPackages, nil, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := enrollSteps(t, "ssh-layout", "mask", "packages")
	if err == nil || !strings.Contains(err.Error(), "packages") {
		t.Fatalf("enrollment did not fail in the package step: %v", err)
	}
	if err := os.Remove(lockedPackages); err != nil {
		t.Fatal(err)
	}
	return h
}

func requireAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s remains: %v", path, err)
		}
	}
}

func TestClientUndoRefusesUnenrolledHost(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	f, err := clientUndo(t)
	if err == nil || !strings.Contains(err.Error(), "undo needs the existing pinned target config") {
		t.Fatalf("undo of a host that was never enrolled: %v", err)
	}
	if hasEnrollmentAction(f, "undo") {
		t.Fatal("undo was sent to a host without an enrollment record")
	}
	requireAbsent(t, recordDir, sshDir, admissionDir)
}

func TestClientUndoAfterFailedPackageStep(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	failPackageStep(t)
	if _, err := clientUndo(t); err != nil {
		t.Fatalf("undo after a failed package step: %v", err)
	}
	requireAbsent(t, recordDir, sshDir, maskedCaddy, packageMarker)
}

func TestClientUndoKeepsUnreadableTarget(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	failPackageStep(t)
	o, f := fakeClientOptions(t)
	path := filepath.Join(o.ConfigDir, o.Name+".json")
	if err := errors.Join(os.Mkdir(o.ConfigDir, 0700), os.WriteFile(path, []byte(`{"name":"fixture"`), 0600)); err != nil {
		t.Fatal(err)
	}
	if err := runClientUndo(t, o, f, strings.NewReader("fixture\n")); err == nil || hasEnrollmentAction(f, "undo") {
		t.Fatalf("undo went past an unreadable target: %v", err)
	}
	for _, kept := range []string{path, recordDir, maskedCaddy} {
		if _, err := os.Lstat(kept); err != nil {
			t.Error(err)
		}
	}
}

func TestClientUndoKeepsDanglingTargetLink(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	failPackageStep(t)
	o, f := fakeClientOptions(t)
	path := filepath.Join(o.ConfigDir, o.Name+".json")
	if err := errors.Join(os.Mkdir(o.ConfigDir, 0700), os.Symlink("missing", path)); err != nil {
		t.Fatal(err)
	}
	if err := runClientUndo(t, o, f, strings.NewReader("fixture\n")); err == nil || hasEnrollmentAction(f, "undo") {
		t.Fatalf("undo went past a dangling target link: %v", err)
	}
	for _, kept := range []string{path, recordDir, maskedCaddy} {
		if _, err := os.Lstat(kept); err != nil {
			t.Error(err)
		}
	}
}

// A target is still saved, for example because the answer of a finished undo
// was lost. An enrollment then fails on the host while the prompt waits.
func TestClientUndoRefusesEnrollmentCreatedDuringPrompt(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	o, f := fakeClientOptions(t)
	hostKey, err := os.ReadFile("/etc/ssh/ssh_host_ed25519_key.pub")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(transport.Target{Name: o.Name, Destination: "brine@fixture", IdentityPath: strings.TrimSuffix(o.DeployKeyPath, ".pub"), PinnedHostKey: strings.TrimSpace(string(hostKey))})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(o.ConfigDir, o.Name+".json")
	if err := errors.Join(os.Mkdir(o.ConfigDir, 0700), os.WriteFile(path, saved, 0600)); err != nil {
		t.Fatal(err)
	}
	input := &beforeAnswer{answer: strings.NewReader("fixture\n"), change: func() { failPackageStep(t) }}
	if err := runClientUndo(t, o, f, input); err == nil || !hasEnrollmentAction(f, "undo") {
		t.Fatalf("undo removed an enrollment that the probe never found: %v", err)
	}
	for _, kept := range []string{path, recordDir + "/record.json", maskedCaddy} {
		if _, err := os.Lstat(kept); err != nil {
			t.Error(err)
		}
	}
}

// The confirmed enrollment is undone and another one fails on the same host
// while the prompt waits.
func TestClientUndoRefusesReplacedEnrollment(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	failPackageStep(t)
	o, f := fakeClientOptions(t)
	input := &beforeAnswer{answer: strings.NewReader("fixture\n"), change: func() {
		if _, err := HostOperation(t.Context(), HostRequest{Action: "undo", IdentityKey: make([]byte, 32)}); err != nil {
			t.Fatal(err)
		}
		h := failPackageStep(t)
		h.r.ID = "other"
		if err := h.Save(h.r.Journal); err != nil {
			t.Fatal(err)
		}
	}}
	if err := runClientUndo(t, o, f, input); err == nil {
		t.Fatal("undo removed an enrollment that was never confirmed")
	}
	if record, err := readRecord(); err != nil || record.ID != "other" || record.Journal.Phase != Applying {
		t.Fatalf("replaced enrollment changed: %+v %v", record.Journal, err)
	}
}

// The first undo removes the runner and then finds the package database locked.
func TestClientUndoRunsAgainAfterPackageLock(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	h, err := enrollSteps(t, "ssh-layout", "mask", "packages")
	if err != nil {
		t.Fatal(err)
	}
	h.r.Journal.Phase = Applying
	h.r.Journal.Intents["user"] = true
	if err := errors.Join(h.Save(h.r.Journal),
		os.WriteFile(runnerAccount, []byte("brine:x:1234:1234:brine-enrollment-fixture:"+home+":/bin/sh\n"), 0600),
		os.WriteFile(lockedPackages, nil, 0600)); err != nil {
		t.Fatal(err)
	}
	if _, err := clientUndo(t); err == nil {
		t.Fatal("undo ignored the package lock")
	}
	requireAbsent(t, runnerAccount)
	if err := os.Remove(lockedPackages); err != nil {
		t.Fatal(err)
	}
	if _, err := clientUndo(t); err != nil {
		t.Fatalf("undo after the lock was released: %v", err)
	}
	requireAbsent(t, recordDir, sshDir, maskedCaddy, packageMarker)
}

// Undo was stopped after each deletion, before the record could say so.
func TestUndoResumesInterruptedAdmissionRemoval(t *testing.T) {
	if !inPrivateRoot(t) {
		return
	}
	undo := HostRequest{Action: "undo", IdentityKey: make([]byte, 32)}
	for _, removed := range []string{"state.json", "lock", ""} {
		h, err := enrollSteps(t, "admission")
		if err != nil {
			t.Fatal(err)
		}
		h.r.Journal.Phase = Undoing
		h.r.Journal.Intents["user"] = true
		if err := errors.Join(h.Save(h.r.Journal), os.Remove(admissionDir+"/state.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := HostOperation(t.Context(), undo); err == nil {
			t.Fatal("undo accepted missing admission while the runner is still recorded")
		}
		delete(h.r.Journal.Intents, "user")
		if err := h.Save(h.r.Journal); err != nil {
			t.Fatal(err)
		}
		if removed != "state.json" {
			if err := os.RemoveAll(filepath.Join(admissionDir, removed)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := HostOperation(t.Context(), undo); err != nil {
			t.Fatalf("undo after removing %q: %v", removed, err)
		}
		requireAbsent(t, recordDir, admissionDir)
	}
}

func TestUndoKeepsReplacedAdmissionLock(t *testing.T) {
	// #nosec G306 -- Admission requires this public-readable mode; the test root is private.
	undoKeepsReplacement(t, admissionDir+"/lock", func(path string) error { return os.WriteFile(path, nil, 0644) })
}

func TestUndoKeepsReplacedAdmissionDirectory(t *testing.T) {
	// #nosec G301 -- Admission requires this public-readable mode; the test root is private.
	undoKeepsReplacement(t, admissionDir, func(path string) error { return os.Mkdir(path, 0755) })
}

// undoKeepsReplacement interrupts undo after the admission state file is gone
// and puts someone else's object where the recorded one was.
func undoKeepsReplacement(t *testing.T, path string, create func(string) error) {
	t.Helper()
	if !inPrivateRoot(t) {
		return
	}
	h, err := enrollSteps(t, "admission")
	if err != nil {
		t.Fatal(err)
	}
	h.r.Journal.Phase = Undoing
	if err := errors.Join(h.Save(h.r.Journal), os.Remove(admissionDir+"/state.json"), os.Rename(path, "/var/lib/moved"), create(path)); err != nil {
		t.Fatal(err)
	}
	if _, err := HostOperation(t.Context(), HostRequest{Action: "undo", IdentityKey: make([]byte, 32)}); err == nil {
		t.Errorf("undo accepted a replaced %s", path)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("replacement removed: %v", err)
	}
}

func TestUndoResumesOnlyAfterCompleteControlStoreRemoval(t *testing.T) {
	advance := func(ctx context.Context, dir string) error {
		opened, err := store.OpenReadWrite(ctx, dir)
		if err != nil {
			return err
		}
		_, _, err = opened.CreateOperation(ctx, ops.Intent{Kind: ops.SecretSet, App: "hello", SecretRef: "token"}, "fixture", "advance")
		return errors.Join(err, opened.Close())
	}
	for name, tt := range map[string]struct {
		change  func(ctx context.Context, dir string) error
		phase   Phase
		resumes bool
	}{
		"removed by this undo": {change: removeStoreFiles("control.db", "mutation.lock", "launch.lock"), phase: Undoing, resumes: true},
		"missing before undo":  {change: removeStoreFiles("control.db", "mutation.lock", "launch.lock"), phase: Enrolled},
		"half removed":         {change: removeStoreFiles("control.db"), phase: Undoing},
		"changed":              {change: advance, phase: Undoing},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, homeDir, stateDir := newControlStoreTestHost(t)
			h.save = func(Journal) error { return nil }
			if err := Apply(t.Context(), h, &h.r.Journal, controlStoreStep(h)); err != nil {
				t.Fatal(err)
			}
			if err := tt.change(t.Context(), stateDir); err != nil {
				t.Fatal(err)
			}
			h.r.Journal.Phase = tt.phase
			err := h.checkUndoHomeDir(t.Context(), homeDir)
			if !tt.resumes {
				if err == nil || h.r.ControlStore == nil {
					t.Fatalf("undo accepted the store: %v", err)
				}
				return
			}
			if err := errors.Join(err, Undo(t.Context(), h, &h.r.Journal, controlStoreStep(h))); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func removeStoreFiles(names ...string) func(context.Context, string) error {
	return func(_ context.Context, dir string) error {
		for _, name := range names {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
		return nil
	}
}
