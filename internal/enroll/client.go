package enroll

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/transport"
)

type Options struct {
	Destination, Name, DeployKeyPath, IdentityPath, HostBinary, ConfigDir string
	Undo, Finish, NoInput                                                 bool
}
type Client struct {
	Runner   localexec.InputRunner
	Input    io.Reader
	Output   io.Writer
	Terminal bool
}

var adminDestination = regexp.MustCompile(`^(?:[a-z_][a-z0-9_-]{0,31}@)?[A-Za-z0-9_][A-Za-z0-9_.-]{0,252}$`)
var targetName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var tempDirectory = regexp.MustCompile(`^/tmp/brine-enroll\.[A-Za-z0-9]{8}$`)

func (c Client) execRaw(ctx context.Context, path string, args []string, input []byte, timeout time.Duration) (localexec.Output, error) {
	runner := c.Runner
	if runner == nil {
		runner = localexec.ExecRunner{}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var env []string
	if agent := os.Getenv("SSH_AUTH_SOCK"); agent != "" {
		env = []string{"SSH_AUTH_SOCK=" + agent}
	}
	return runner.RunInput(ctx, localexec.Command{Path: path, Args: args, Stdin: input, Env: env, OutputLimit: dispatch.ResponseLimit})
}

func (c Client) failExec(stderr []byte) error {
	if c.Output != nil {
		_, _ = fmt.Fprint(c.Output, terminalSafe(stderr))
	}
	return errors.New("operator SSH command failed; inspect and reconcile the host before retrying")
}

// validPackageTransaction checks the host's apt preview against Debian package
// name and version grammar before any of it is shown or bound.
func validPackageTransaction(packages []Package) bool {
	for _, pkg := range packages {
		if !packageName.MatchString(pkg.Name) || !packageVersion.MatchString(pkg.Version) {
			return false
		}
	}
	return true
}

// terminalSafe keeps remote diagnostics readable while replacing control and
// formatting characters, such as terminal escape sequences, with spaces.
func terminalSafe(stderr []byte) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(string(stderr), "?"))
}

func (c Client) exec(ctx context.Context, path string, args []string, input []byte, timeout time.Duration) ([]byte, error) {
	out, err := c.execRaw(ctx, path, args, input, timeout)
	if err != nil {
		return nil, c.failExec(out.Stderr)
	}
	return out.Stdout, nil
}

func (c Client) execWithForkFallback(ctx context.Context, path string, buildArgs func(bool) []string, input []byte, timeout time.Duration, includeFork *bool) ([]byte, error) {
	out, err := c.runWithForkFallback(ctx, path, buildArgs, input, timeout, includeFork)
	if err != nil {
		return nil, c.failExec(out.Stderr)
	}
	return out.Stdout, nil
}

func (c Client) runWithForkFallback(ctx context.Context, path string, buildArgs func(bool) []string, input []byte, timeout time.Duration, includeFork *bool) (localexec.Output, error) {
	useFork := *includeFork
	out, err := c.execRaw(ctx, path, buildArgs(useFork), input, timeout)
	if err != nil && useFork && transport.ConfirmUnsupportedForkAfterAuth(ctx, c.Runner, "ssh", err, out.Stderr) {
		*includeFork = false
		out, err = c.execRaw(ctx, path, buildArgs(false), input, timeout)
	}
	return out, err
}

// callHostEnrollment runs the uploaded host enrollment command. A reply that
// exited with the policy status and carries a well-formed refusal envelope
// becomes the typed refusal; every other failure stays the generic SSH failure.
func (c Client) callHostEnrollment(ctx context.Context, dest, remoteCommand string, input []byte, includeFork *bool) ([]byte, error) {
	out, err := c.runWithForkFallback(ctx, "ssh", func(withFork bool) []string {
		return append(adminArgs(dest, withFork), remoteCommand)
	}, input, 10*time.Minute, includeFork)
	if err == nil {
		return out.Stdout, nil
	}
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() == int(result.Policy) {
		if refusal := decodeHostRefusal(out.Stdout); refusal != nil {
			return nil, refusal
		}
	}
	return nil, c.failExec(out.Stderr)
}

// hostFailure is the exact failure envelope `brine host enrollment --json`
// writes. Every field is required once, with no other field or trailing data.
type hostFailure struct {
	SchemaVersion int             `json:"schema_version"`
	Command       string          `json:"command"`
	OK            bool            `json:"ok"`
	Data          json.RawMessage `json:"data"`
	Error         *struct {
		Code      result.Code                   `json:"code"`
		Message   string                        `json:"message"`
		Retryable bool                          `json:"retryable"`
		Details   *result.EnrollmentDiagnostics `json:"details"`
	} `json:"error"`
}

var refusalMessage = result.Failure("", result.EnrollmentRefusal(nil, result.EnrollmentDiagnostics{})).Error.Message

func decodesExactly(data []byte, target any) bool {
	return strictjson.DecodeExact(data, target) == nil
}

// decodeHostRefusal accepts only a complete enrollment_refused envelope whose
// facts and reasons all belong to the planner's vocabulary.
func decodeHostRefusal(stdout []byte) *result.Error {
	var envelope hostFailure
	if !decodesExactly(stdout, &envelope) {
		return nil
	}
	e := envelope.Error
	if envelope.SchemaVersion != result.SchemaVersion || envelope.Command != "brine host enrollment" || envelope.OK || string(envelope.Data) != "null" || e == nil {
		return nil
	}
	if e.Code != result.EnrollmentRefused || e.Message != refusalMessage || e.Retryable || e.Details == nil || !knownRefusals(e.Details.Facts) {
		return nil
	}
	return result.EnrollmentRefusal(errors.New("host enrollment refused"), *e.Details)
}

func (c Client) execAdminSSH(ctx context.Context, dest, remoteCommand string, input []byte, timeout time.Duration, includeFork *bool) ([]byte, error) {
	return c.execWithForkFallback(ctx, "ssh", func(withFork bool) []string {
		return append(adminArgs(dest, withFork), remoteCommand)
	}, input, timeout, includeFork)
}

func (c Client) execAdminSCP(ctx context.Context, localBinary, dest, dir string, timeout time.Duration, includeFork *bool) ([]byte, error) {
	return c.execWithForkFallback(ctx, "scp", func(withFork bool) []string {
		return adminSCPArgs(localBinary, dest, dir, withFork)
	}, nil, timeout, includeFork)
}

// uploadHostBinary writes the already-validated binary bytes into a private
// temporary directory before invoking scp, so a concurrent rebuild or
// replacement of --host-binary cannot upload different bytes.
func (c Client) uploadHostBinary(ctx context.Context, raw []byte, dest, remoteDir string, includeFork *bool) error {
	snapshotDir, err := os.MkdirTemp("", "brine-enroll-upload-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(snapshotDir) }()
	snapshot := filepath.Join(snapshotDir, "brine")
	// #nosec G302 G304 -- Owner-only executable snapshot in a private 0700 temp dir so scp keeps +x on the remote upload.
	f, err := os.OpenFile(snapshot, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	if err := writeSync(f, raw); err != nil {
		return err
	}
	_, err = c.execAdminSCP(ctx, snapshot, dest, remoteDir, time.Minute, includeFork)
	return err
}

func adminArgs(dest string, includeForkAfterAuth bool) []string {
	args := []string{
		"-T",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ForwardAgent=no",
		"-o", "ClearAllForwardings=yes",
	}
	if includeForkAfterAuth {
		args = append(args, "-o", transport.ForkAfterAuthOption)
	}
	return append(args,
		"-o", "PermitLocalCommand=no",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ControlPersist=no",
		"--", dest,
	)
}

func adminSCPArgs(localBinary, dest, dir string, includeForkAfterAuth bool) []string {
	args := []string{
		"-q",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ForwardAgent=no",
		"-o", "ClearAllForwardings=yes",
	}
	if includeForkAfterAuth {
		args = append(args, "-o", transport.ForkAfterAuthOption)
	}
	return append(args,
		"-o", "PermitLocalCommand=no",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ControlPersist=no",
		"--", localBinary, dest+":"+dir+"/brine",
	)
}
func DefaultTargetName(destination string) string {
	parts := strings.Split(destination, "@")
	name := strings.ToLower(parts[len(parts)-1])
	name = strings.NewReplacer(".", "-", "_", "-").Replace(name)
	if len(name) == 0 || name[0] < 'a' || name[0] > 'z' {
		name = "host-" + name
	}
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.TrimRight(name, "-")
}

func (c Client) Run(ctx context.Context, o Options) (err error) {
	if o.Undo && o.Finish {
		return errors.New("--finish and --undo cannot be combined")
	}
	if !adminDestination.MatchString(o.Destination) || !targetName.MatchString(o.Name) || !filepath.IsAbs(o.ConfigDir) {
		return errors.New("invalid enrollment destination, target name or config directory")
	}
	if c.Output == nil || c.Input == nil {
		return errors.New("enrollment needs operator input and output")
	}
	if !c.Terminal || o.NoInput {
		return errors.New("enrollment requires terminal stdin; --yes cannot authorize it")
	}
	if err := privateDir(o.ConfigDir); err != nil {
		return err
	}
	keyPath := filepath.Join(o.ConfigDir, o.Name+".identity-key")
	identityKey, err := clientKey(keyPath, !o.Finish)
	if err != nil {
		return err
	}
	localBinary := o.HostBinary
	if localBinary == "" {
		localBinary, err = os.Executable()
		if err != nil {
			return err
		}
	}
	// Every request but ping is bound to the installed build's source, so a
	// binary from a modified tree or without a VCS revision could never be
	// verified. Refuse it before the host changes.
	checked, err := readHostBinary(localBinary)
	if err != nil {
		return err
	}
	includeFork := transport.SupportsForkAfterAuth(c.Runner, "ssh")
	bootstrap, err := c.execAdminSSH(ctx, o.Destination, "uname -m; id -u", nil, 30*time.Second, &includeFork)
	if err != nil {
		return err
	}
	facts := strings.Fields(string(bootstrap))
	if len(facts) != 2 {
		return errors.New("invalid architecture probe")
	}
	arch, err := lookupHostArchitecture(facts[0])
	if err != nil {
		return err
	}
	if err := matchArchitecture(arch.machine, checked); err != nil {
		return err
	}
	temp, err := c.execAdminSSH(ctx, o.Destination, "mktemp -d /tmp/brine-enroll.XXXXXXXX", nil, 30*time.Second, &includeFork)
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(string(temp))
	if !tempDirectory.MatchString(dir) {
		return errors.New("invalid private remote temp directory")
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, cleanupErr := c.execAdminSSH(cleanCtx, o.Destination, "rm -- "+dir+"/brine; rmdir -- "+dir, nil, 30*time.Second, &includeFork)
		if cleanupErr == nil {
			return
		}
		err = errors.Join(err, fmt.Errorf("enrollment temporary upload cleanup failed for %s; enrollment state may be complete: %w", dir, cleanupErr))
	}()
	if err = c.uploadHostBinary(ctx, checked.Bytes, o.Destination, dir, &includeFork); err != nil {
		return err
	}
	prefix := "sudo -n "
	if facts[1] == "0" {
		prefix = ""
	}
	remoteCmd := prefix + dir + "/brine host enrollment --json"
	confirmed := ""
	var enrollmentID *string
	call := func(action, key string, verifyOnly bool) ([]byte, error) {
		data, err := json.Marshal(HostRequest{Action: action, IdentityKey: identityKey, DeployKey: key, Confirmed: confirmed, VerifyOnly: verifyOnly, EnrollmentID: enrollmentID})
		if err != nil {
			return nil, err
		}
		return c.callHostEnrollment(ctx, o.Destination, remoteCmd, data, &includeFork)
	}
	probeAction := "probe"
	if o.Undo {
		probeAction = "undo-probe"
	}
	data, err := call(probeAction, "", false)
	if err != nil {
		return err
	}
	var f Facts
	if err = json.Unmarshal(data, &f); err != nil || !validPackageTransaction(f.PackageInstall) {
		return errors.New("invalid remote enrollment inventory")
	}
	var deployKey string
	configPath := filepath.Join(o.ConfigDir, o.Name+".json")
	if o.Undo {
		existing, err := transport.LoadTarget(configPath)
		_, statErr := os.Lstat(configPath) // A dangling link is not a missing target.
		if err != nil && !f.OwnedRunner && (f.EnrollmentID == "" || !errors.Is(statErr, os.ErrNotExist)) {
			return errors.New("undo needs the existing pinned target config or an operator-authenticated partial enrollment")
		}
		if err == nil && existing.PinnedHostKey != f.HostKey {
			return errors.New("undo refused: host key changed")
		}
		enrollmentID = &f.EnrollmentID
		fmt.Fprintln(c.Output, "Undo removes only recorded enrollment files, the verified Brine-created runner home/account and linger. Existing packages and services keep their original state. Drift aborts cleanup.")
	} else {
		plan, err := MakePlan(f)
		if err != nil {
			return err
		}
		confirmed, err = confirmationBinding(f)
		if err != nil {
			return err
		}
		if o.Finish {
			if err := missingPackagesRefusal(plan.MissingPackages); err != nil {
				return err
			}
		}
		if o.Finish {
			plan.Changes = []string{"Verify the original enrollment, installed assets and restricted deploy connection.", "Remove only journaled verification fixtures and record the verified empty runtime metadata.", "Write the private client target config after all checks pass."}
		}
		for i, change := range plan.Changes {
			fmt.Fprintf(c.Output, "%d. %s\n", i+1, change)
		}
		for _, pkg := range f.PackageInstall {
			_, _ = fmt.Fprintf(c.Output, "Package transaction: install %s=%s\n", terminalSafe([]byte(pkg.Name)), terminalSafe([]byte(pkg.Version)))
		}
		public, err := os.ReadFile(o.DeployKeyPath)
		if err != nil || len(public) > 16<<10 {
			return errors.New("--deploy-key must name a public key file")
		}
		deployKey, err = PublicKey(strings.TrimSpace(string(public)))
		if err != nil {
			return err
		}
		if o.IdentityPath == "" {
			o.IdentityPath = strings.TrimSuffix(o.DeployKeyPath, ".pub")
		}
		o.IdentityPath, err = filepath.Abs(o.IdentityPath)
		if err != nil {
			return err
		}
		info, statErr := os.Lstat(o.IdentityPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("deploy private key must exist as a private regular file")
		}
		if o.IdentityPath == o.DeployKeyPath {
			return errors.New("public key path needs a .pub suffix or an explicit --identity")
		}
		target := transport.Target{Name: o.Name, Destination: "brine@" + strings.Split(o.Destination, "@")[len(strings.Split(o.Destination, "@"))-1], IdentityPath: o.IdentityPath, PinnedHostKey: f.HostKey}
		if err = target.Validate(); err != nil {
			return err
		}
		if old, err := transport.LoadTarget(configPath); err == nil && old != target {
			return errors.New("target config would overwrite an existing target")
		}
	}
	fmt.Fprintf(c.Output, "Type target name %q to confirm: ", o.Name)
	if err = Confirm(c.Input, c.Terminal, o.NoInput, o.Name); err != nil {
		return err
	}
	if o.Undo {
		raw, undoErr := call("undo", "", false)
		if undoErr != nil {
			return undoErr
		}
		var undone UndoResult
		if err := json.Unmarshal(raw, &undone); err != nil || !undone.Removed {
			return errors.New("invalid enrollment undo result")
		}
		if undone.RetainedPolicy {
			fmt.Fprintln(c.Output, "Operator-edited policy retained at /etc/ssh/brine/operator-policy.toml.")
		}
		if err = os.Remove(configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = os.Remove(keyPath); err != nil {
			return err
		}
		pin := filepath.Join(o.ConfigDir, "pins", o.Name+".known_hosts")
		if err = os.Remove(pin); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Fprintln(c.Output, "Enrollment removed and runner absence verified.")
		return nil
	}
	if o.Finish {
		derived, err := c.exec(ctx, "ssh-keygen", []string{"-y", "-P", "", "-f", o.IdentityPath}, nil, 30*time.Second)
		if err != nil {
			return err
		}
		privatePublic, err := PublicKey(strings.TrimSpace(string(derived)))
		if err != nil || privatePublic != deployKey {
			return errors.New("deploy private key does not match the supplied public key")
		}
		if _, err = call("verify", deployKey, true); err != nil {
			return err
		}
	} else if _, err = call("apply", deployKey, false); err != nil {
		return err
	}
	target := transport.Target{Name: o.Name, Destination: "brine@" + strings.Split(o.Destination, "@")[len(strings.Split(o.Destination, "@"))-1], IdentityPath: o.IdentityPath, PinnedHostKey: f.HostKey}
	tc := transport.Client{Runner: c.Runner, KnownHostsDir: filepath.Join(o.ConfigDir, "pins")}
	request := dispatch.Request{SchemaVersion: 1, Op: "ping", RequestID: "enrollment-verification", Args: json.RawMessage(`{}`)}
	pinged, err := tc.Call(ctx, target, request)
	if err != nil {
		return err
	}
	if _, err = tc.VerifyRestriction(ctx, target, request); err != nil {
		return err
	}
	// The inventory read is bound to the build that just answered ping: the
	// binary this enrollment installed.
	ping, ok := pinged.Data.(dispatch.PingData)
	if !ok || ping.Source == nil {
		return result.New(result.HostVersionMismatch, errors.New("the installed host binary claims no source"))
	}
	request.Op, request.Source = "inventory", *ping.Source
	if _, err = tc.Call(ctx, target, request); err != nil {
		return err
	}
	data, err = call("verify", deployKey, false)
	if err != nil {
		return err
	}
	var verified Facts
	if err = json.Unmarshal(data, &verified); err != nil {
		return err
	}
	plan, err := MakePlan(verified)
	if err != nil {
		return err
	}
	if err = missingPackagesRefusal(plan.MissingPackages); err != nil {
		return err
	}
	if !verified.OwnedRunner || verified.Snapshot.Runner.Linger.Value == nil || !*verified.Snapshot.Runner.Linger.Value {
		return errors.New("post-enrollment inventory did not verify the runner")
	}
	config, err := json.MarshalIndent(target, "", "  ")
	if err != nil {
		return err
	}
	if err = clientFile(configPath, append(config, '\n')); err != nil {
		return err
	}
	fmt.Fprintf(c.Output, "Enrolled and verified. Target config: %s\n", configPath)
	return nil
}
func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	s, err := os.Lstat(path)
	if err != nil || !s.IsDir() || s.Mode().Perm() != 0700 {
		return errors.New("client config directory must be a private directory, not a symlink")
	}
	return nil
}
func clientFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		s, err := os.Lstat(path)
		if err != nil || !s.Mode().IsRegular() || s.Mode().Perm() != 0600 {
			return errors.New("client target file is not private")
		}
		old, err := os.ReadFile(path)
		if err != nil || string(old) != string(data) {
			return errors.New("existing client target differs; refusing overwrite")
		}
		return nil
	}
	if err != nil {
		return err
	}
	return writeSync(f, data)
}
func clientKey(path string, create bool) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		s, err := os.Lstat(path)
		if err != nil || !s.Mode().IsRegular() || s.Mode().Perm() != 0600 || len(data) != 32 {
			return nil, errors.New("invalid private client identity key")
		}
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !create {
		return nil, err
	}
	data = make([]byte, 32)
	if _, err = rand.Read(data); err != nil {
		return nil, err
	}
	return data, clientFile(path, data)
}

type HostRequest struct {
	VerifyOnly  bool   `json:"verify_only,omitempty"`
	HostKey     string `json:"host_key,omitempty"`
	Confirmed   string `json:"confirmed,omitempty"`
	Action      string `json:"action"`
	IdentityKey []byte `json:"identity_key"`
	DeployKey   string `json:"deploy_key"`
	// EnrollmentID binds an undo to the enrollment the operator confirmed. It is
	// empty when the probe found none and absent from older clients.
	EnrollmentID *string `json:"enrollment_id,omitempty"`
}

func PublicKey(input string) (string, error) {
	fields := strings.Fields(input)
	if len(fields) < 2 || len(fields) > 3 || strings.ContainsAny(input, "\r\n") {
		return "", errors.New("deploy key must be one plain Ed25519 public key")
	}
	key := strings.Join(fields[:2], " ")
	// Target validation shares the canonical Ed25519 wire-format guard.
	if err := (transport.Target{Name: "fixture", Destination: "brine@fixture", IdentityPath: "/fixture/key", PinnedHostKey: key}).Validate(); err != nil {
		return "", errors.New("invalid deploy public key")
	}
	return key, nil
}
func writeSync(f *os.File, data []byte) error {
	_, err := f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}
