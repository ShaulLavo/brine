package enroll

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
	"github.com/ShaulLavo/brine/internal/transport"
)

type operatorFake struct {
	derivedPublic     string
	facts             Facts
	commands          []localexec.Command
	refuseProbe       bool
	failAction        string
	failed            bool
	restrictions      int
	retainedPolicy    bool
	cleanupError      error
	cleanupCount      int
	cleanupRemote     string
	cleanupDeadline   time.Time
	cleanupContextErr error
	cancelPrimary     context.CancelFunc
	tempDirectory     string
	tempReply         []byte
	failUpload        bool
	refuseAction      string
	refusalStdout     []byte
	refusalStatus     int
	refusalStderr     string
	failBootstrap     bool
	beforeUpload      func()
	onSCP             func(localPath string)
}

func (f *operatorFake) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	f.commands = append(f.commands, c)
	var data []byte
	var err error
	if c.Path == "ssh-keygen" {
		if f.derivedPublic != "" {
			return localexec.Output{Stdout: []byte(f.derivedPublic)}, nil
		}
		public, err := os.ReadFile(c.Args[len(c.Args)-1] + ".pub")
		return localexec.Output{Stdout: public}, err
	}
	if c.Path == "scp" {
		if f.onSCP != nil && len(c.Args) >= 2 {
			f.onSCP(c.Args[len(c.Args)-2])
		}
		if f.failUpload {
			return localexec.Output{}, errors.New("injected upload failure")
		}
		return localexec.Output{}, nil
	}
	remote := c.Args[len(c.Args)-1]
	switch {
	case remote == "uname -m; id -u" && f.failBootstrap:
		return localexec.Output{Stdout: f.refusalStdout, Stderr: []byte(f.refusalStderr)}, exitStatus(f.refusalStatus)
	case remote == "uname -m; id -u":
		arch := "x86_64"
		if runtime.GOARCH == "arm64" {
			arch = "aarch64"
		}
		data = []byte(arch + "\n0\n")
	case remote == "mktemp -d /tmp/brine-enroll.XXXXXXXX":
		if f.beforeUpload != nil {
			f.beforeUpload()
			f.beforeUpload = nil
		}
		if f.cancelPrimary != nil {
			f.cancelPrimary()
			f.cancelPrimary = nil
		}
		if f.tempReply != nil {
			return localexec.Output{Stdout: f.tempReply}, nil
		}
		directory := f.tempDirectory
		if directory == "" {
			directory = "/tmp/brine-enroll.ABCDEFGH"
		}
		data = []byte(directory + "\n")
	case strings.HasPrefix(remote, "rm -- /tmp/brine-enroll."):
		f.cleanupCount++
		f.cleanupRemote = remote
		f.cleanupDeadline, _ = ctx.Deadline()
		f.cleanupContextErr = ctx.Err()
		if f.cleanupError != nil {
			return localexec.Output{}, f.cleanupError
		}
		return localexec.Output{}, nil
	case strings.HasSuffix(remote, "/brine host enrollment --json"):
		var request HostRequest
		if err = json.Unmarshal(c.Stdin, &request); err != nil {
			return localexec.Output{}, err
		}
		if request.Action == "probe" && f.refuseProbe {
			return localexec.Output{}, errors.New("unsafe SSH environment")
		}
		if request.Action == f.refuseAction {
			return localexec.Output{Stdout: f.refusalStdout, Stderr: []byte(f.refusalStderr)}, exitStatus(f.refusalStatus)
		}
		if request.Action == "apply" {
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(c.Stdin, &raw)
			var binding string
			_ = json.Unmarshal(raw["confirmed"], &binding)
			if binding == "" {
				return localexec.Output{}, errors.New("apply missing confirmed transaction binding")
			}

			f.facts.OwnedRunner = true
			f.facts.Snapshot.Runner.User = target.Known("brine")
			f.facts.Snapshot.Runner.Linger = target.Known(true)
		}
		if request.Action == f.failAction && !f.failed {
			f.failed = true
			return localexec.Output{}, errors.New("injected unknown outcome")
		}
		if request.Action == "undo" {
			f.facts.OwnedRunner = false
			f.facts.Snapshot.Runner.User = target.Observation[string]{Status: target.Absent}
		}
		if request.Action == "undo" {
			data, err = json.Marshal(UndoResult{Removed: true, RetainedPolicy: f.retainedPolicy})
		} else {
			data, err = json.Marshal(f.facts)
		}
	case remote == "brine host serve" || remote == "printf brine-unrestricted-key":
		if remote == "printf brine-unrestricted-key" {
			f.restrictions++
		}
		var request dispatch.Request
		_ = json.Unmarshal(c.Stdin, &request)
		if request.Op == "inventory" && request.Source != enrolledSource {
			return localexec.Output{}, errors.New("inventory request not bound to the enrolled build")
		}
		if request.Op == "inventory" {
			fixture, e := os.ReadFile("../target/testdata/ready-arm64.json")
			if e != nil {
				return localexec.Output{}, e
			}
			snapshot, e := target.Decode(fixture)
			if e != nil {
				return localexec.Output{}, e
			}
			data, err = json.Marshal(result.Success("brine host inventory", snapshot))
		} else {
			source := enrolledSource
			data, err = json.Marshal(result.Success("brine host ping", dispatch.PingData{ServerVersion: "fixture", ProtocolVersions: []int{1}, Source: &source}))
		}
	default:
		return localexec.Output{}, errors.New("unexpected fake command")
	}
	return localexec.Output{Stdout: data}, err
}

// enrolledSource is the source the fake installed binary reports in ping.
const enrolledSource = "fixture+1111111111111111111111111111111111111111"

func fakeClientOptions(t *testing.T) (Options, *operatorFake) {
	t.Helper()
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skip("supported Linux binary architecture required")
	}
	dir := t.TempDir()
	public := filepath.Join(dir, "deploy.pub")
	private := filepath.Join(dir, "deploy")
	blob := append([]byte{0, 0, 0, 11}, []byte("ssh-ed25519")...)
	blob = append(blob, 0, 0, 0, 32)
	blob = append(blob, make([]byte, 32)...)
	key := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob)
	if err := os.WriteFile(public, []byte(key+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(private, []byte("synthetic private fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stampTestBinary(t)
	f := &operatorFake{facts: supported()}
	f.facts.HostKey = key
	return Options{Destination: "operator@fixture", Name: "fixture", DeployKeyPath: public, HostBinary: binary, ConfigDir: filepath.Join(dir, "targets")}, f
}

// stampTestBinary accepts this unstamped test executable as a host binary
// built at enrolledSource's revision.
func stampTestBinary(t *testing.T) {
	t.Helper()
	original := readHostBinary
	readHostBinary = func(path string) (HostBinary, error) {
		raw, err := os.ReadFile(path) // #nosec G304 -- This test's own executable.
		if err != nil {
			return HostBinary{}, err
		}
		return HostBinary{Bytes: raw, Build: buildsource.BytesSHA256(raw), Source: strings.TrimPrefix(enrolledSource, "fixture+")}, nil
	}
	t.Cleanup(func() { readHostBinary = original })
}

// A binary from a modified tree or without a VCS revision is refused before
// any SSH command runs, so the host never gets a build it cannot verify.
func TestEnrollmentRefusesAnUnstampedHostBinaryBeforeTheHostChanges(t *testing.T) {
	o, f := fakeClientOptions(t)
	readHostBinary = ReadHostBinary
	client := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &bytes.Buffer{}, Terminal: true}
	var domain *result.Error
	if err := client.Run(context.Background(), o); !errors.As(err, &domain) || domain.Code() != result.InvalidUsage {
		t.Fatal("unstamped host binary accepted", err)
	}
	if len(f.commands) != 0 {
		t.Fatal("commands ran before the binary check", f.commands)
	}
}

// Rebuilding or replacing --host-binary between validation and scp must not
// change what enrollment uploads.
func TestEnrollmentUploadsValidatedBinarySnapshot(t *testing.T) {
	o, f := fakeClientOptions(t)
	validatedBytes, err := os.ReadFile(o.HostBinary)
	if err != nil {
		t.Fatal(err)
	}
	hostBinary := filepath.Join(t.TempDir(), "brine-host")
	// #nosec G306 G703 -- Test host binary copy inside t.TempDir.
	if err := os.WriteFile(hostBinary, validatedBytes, 0755); err != nil {
		t.Fatal(err)
	}
	o.HostBinary = hostBinary
	f.beforeUpload = func() {
		// #nosec G306 G703 -- Overwrites test host binary inside t.TempDir to simulate concurrent rebuild.
		if err := os.WriteFile(hostBinary, []byte("concurrently-replaced-unstamped-binary"), 0755); err != nil {
			t.Errorf("overwrite host binary: %v", err)
		}
	}
	var uploadedPath string
	var uploadedBytes []byte
	f.onSCP = func(localPath string) {
		uploadedPath = localPath
		assertPrivateUploadSnapshot(t, localPath, hostBinary)
		raw, err := os.ReadFile(localPath) // #nosec G304 -- Reads private upload snapshot created by Client.
		if err != nil {
			t.Errorf("read upload snapshot: %v", err)
			return
		}
		uploadedBytes = raw
	}
	client := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &bytes.Buffer{}, Terminal: true}
	if err := client.Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(uploadedBytes, validatedBytes) {
		t.Fatalf("scp uploaded %d bytes differing from validated snapshot (%d bytes)", len(uploadedBytes), len(validatedBytes))
	}
	if _, err := os.Stat(uploadedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upload snapshot left behind at %s: %v", uploadedPath, err)
	}
	if _, err := os.Stat(filepath.Dir(uploadedPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upload snapshot dir left behind at %s: %v", filepath.Dir(uploadedPath), err)
	}
}

func assertPrivateUploadSnapshot(t *testing.T, snapshot, original string) {
	t.Helper()
	if snapshot == original {
		t.Fatalf("scp uploaded original host binary path %s directly instead of a private snapshot", original)
	}
	dirInfo, err := os.Lstat(filepath.Dir(snapshot))
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("upload snapshot directory must be private 0700, got info=%v err=%v", dirInfo, err)
	}
	fileInfo, err := os.Lstat(snapshot)
	if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm()&0077 != 0 || fileInfo.Mode().Perm()&0100 == 0 {
		t.Fatalf("upload snapshot file must be private owner-executable, got info=%v err=%v", fileInfo, err)
	}
}

func TestClientEnrollmentAndUndoWithOperatorSSH(t *testing.T) {
	o, f := fakeClientOptions(t)
	var output bytes.Buffer
	client := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &output, Terminal: true}
	if err := client.Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(o.ConfigDir, "fixture.json")
	pin, err := transport.LoadTarget(config)
	if err != nil || pin.Destination != "brine@fixture" {
		t.Fatal("target not pinned", err)
	}
	if f.restrictions != 1 {
		t.Fatal("restriction was not checked")
	}
	for _, cmd := range f.commands {
		if len(cmd.Args) == 0 {
			t.Fatal("untyped subprocess")
		}
		if cmd.Path == "ssh" || cmd.Path == "scp" || filepath.Base(cmd.Path) == "ssh" {
			joined := strings.Join(cmd.Args, " ")
			if !strings.Contains(joined, "ControlMaster=no") || !strings.Contains(joined, "ControlPath=none") || !strings.Contains(joined, transport.ForkAfterAuthOption) {
				t.Fatalf("enrollment command %s missing independent/foreground overrides: %q", cmd.Path, cmd.Args)
			}
		}
		if cmd.Path == "ssh" && cmd.Args[len(cmd.Args)-1] != "brine host serve" && cmd.Args[len(cmd.Args)-1] != "printf brine-unrestricted-key" {
			if !strings.Contains(strings.Join(cmd.Args, " "), "operator@fixture") {
				t.Fatal("admin access used deploy account")
			}
		}
	}
	f.refuseProbe = true
	f.retainedPolicy = true
	o.Undo = true
	client.Input = strings.NewReader("fixture\n")
	if err = client.Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Operator-edited policy retained at /etc/ssh/brine/operator-policy.toml.") {
		t.Fatal("missing retained-policy report")
	}
	if _, err = os.Stat(config); !errors.Is(err, os.ErrNotExist) || f.facts.OwnedRunner {
		t.Fatal("undo leaked target")
	}
}
func TestClientFailureAfterApplyReconcilesOnRerun(t *testing.T) {
	for _, action := range []string{"apply", "verify"} {
		o, f := fakeClientOptions(t)
		f.failAction = action
		var output bytes.Buffer
		c := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &output, Terminal: true}
		if c.Run(context.Background(), o) == nil {
			t.Fatal("injected failure missing")
		}
		if _, err := os.Stat(filepath.Join(o.ConfigDir, "fixture.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("success target written before verification")
		}
		c.Input = strings.NewReader("fixture\n")
		if err := c.Run(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}
func TestNonterminalClientNeverReachesSSH(t *testing.T) {
	o, f := fakeClientOptions(t)
	c := Client{Runner: f, Input: strings.NewReader("fixture\n"), Output: &bytes.Buffer{}}
	if c.Run(context.Background(), o) == nil || len(f.commands) != 0 {
		t.Fatal("agent input reached admin SSH")
	}
}

func TestEnrollmentSCPChildRespectsForegroundAndIgnoreUnknownWithRealOpenSSH(t *testing.T) {
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("system OpenSSH ssh unavailable")
	}
	scpBin, err := exec.LookPath("scp")
	if err != nil {
		t.Skip("system OpenSSH scp unavailable")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	cfgBody := `IgnoreUnknown BrineCustomUnknownOpt
BrineCustomUnknownOpt yes

Host fixture_alias
 HostName fixture.invalid
 User operator
 ForkAfterAuthentication yes
 ControlMaster auto
 ControlPath /tmp/hostile-scp-%r@%h:%p
 ControlPersist 10m
`
	if err := os.WriteFile(cfg, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "brine")
	if err := os.WriteFile(src, []byte("fixture-binary"), 0600); err != nil {
		t.Fatal(err)
	}
	capturedPath := filepath.Join(dir, "scp-child-args.txt")
	captureWrapper := filepath.Join(dir, "capture-ssh.sh")
	wrapperBody := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + capturedPath + "\nexit 1\n"
	// #nosec G306 -- Private executable capture script inside t.TempDir.
	if err := os.WriteFile(captureWrapper, []byte(wrapperBody), 0700); err != nil {
		t.Fatal(err)
	}

	scpArgs := append([]string{"-S", captureWrapper}, adminSCPArgs(src, "fixture_alias", "/tmp/brine-enroll.ABCDEFGH", true)...)
	// #nosec G204 -- Test executes system scp with typed capture wrapper args.
	_ = exec.Command(scpBin, scpArgs...).Run()
	// #nosec G304 -- Read captured arguments written inside t.TempDir.
	raw, err := os.ReadFile(capturedPath)
	if err != nil {
		t.Fatalf("scp did not invoke ssh child wrapper: %v", err)
	}
	childArgs := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	sshGArgs := append([]string{"-G", "-F", cfg}, childArgs...)
	// #nosec G204 -- Test executes system ssh -G with captured child args.
	out, err := exec.Command(sshBin, sshGArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G on scp child args failed: %v\nargs=%q\nout=%s", err, childArgs, out)
	}
	got := string(out)
	for _, want := range []string{"forkafterauthentication no\n", "ignoreunknown BrineCustomUnknownOpt\n", "controlmaster false\n", "controlpersist no\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("scp child ssh -G missing %q:\n%s", want, got)
		}
	}
}

type enrollExitErr int

func (e enrollExitErr) Error() string { return "exit status" }
func (e enrollExitErr) ExitCode() int { return int(e) }

type openSSH84Runner struct {
	base           *operatorFake
	rejectFork     bool
	probeAccept    bool
	probeCalls     int
	rejectedForks  int
	scpWithoutFork int
	sshWithoutFork int
}

func (r *openSSH84Runner) RunInput(ctx context.Context, c localexec.Command) (localexec.Output, error) {
	if slices.Contains(c.Args, "-G") {
		r.probeCalls++
		if r.probeAccept {
			return localexec.Output{Stdout: []byte("forkafterauthentication no\n")}, nil
		}
		return localexec.Output{Stderr: []byte("command-line: line 0: Bad configuration option: forkafterauthentication\n")}, enrollExitErr(255)
	}
	if r.rejectFork && slices.Contains(c.Args, transport.ForkAfterAuthOption) {
		r.rejectedForks++
		return localexec.Output{Stderr: []byte("command-line: line 0: Bad configuration option: forkafterauthentication\n")}, enrollExitErr(255)
	}
	if c.Path == "scp" {
		r.scpWithoutFork++
	}
	if c.Path == "ssh" || filepath.Base(c.Path) == "ssh" {
		r.sshWithoutFork++
	}
	return r.base.RunInput(ctx, c)
}

func TestEnrollmentFallbackOnOpenSSH84(t *testing.T) {
	o, base := fakeClientOptions(t)
	runner := &openSSH84Runner{base: base, rejectFork: true}
	var output bytes.Buffer
	client := Client{Runner: runner, Input: strings.NewReader("fixture\n"), Output: &output, Terminal: true}
	if err := client.Run(context.Background(), o); err != nil {
		t.Fatalf("enrollment failed on OpenSSH 8.4 runner: %v", err)
	}
	if runner.rejectedForks == 0 || runner.probeCalls == 0 || runner.scpWithoutFork != 1 || runner.sshWithoutFork == 0 {
		t.Fatalf("unexpected fallback counts: rejected=%d probes=%d scp=%d ssh=%d", runner.rejectedForks, runner.probeCalls, runner.scpWithoutFork, runner.sshWithoutFork)
	}
}
