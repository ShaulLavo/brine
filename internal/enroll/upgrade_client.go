package enroll

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"debug/elf"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/strictjson"
	"github.com/ShaulLavo/brine/internal/transport"
)

// UpgradeTimeout covers the upload, the admission drain and the store staging.
const UpgradeTimeout = 20 * time.Minute

const maxHostBinaryBytes = 256 << 20

var buildHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// upgradeScript runs as root. It stages stdin as the new binary in a fresh
// file of its own in a root-owned directory, checks it against the expected
// SHA-256 ($1, which the client validated as 64 hex digits) and runs it. A
// retry after a dropped connection never rewrites a running attempt's file;
// the trap removes this attempt's file if it fails before exec, and the
// updater removes it afterwards. It uses only the base system, so the
// installed Brine never needs to know how to upgrade.
const upgradeScript = `set -eu
umask 022
install -d -m 0755 -o root -g root /var/lib/brine /var/lib/brine/stage
f=$(mktemp /var/lib/brine/stage/brine.XXXXXXXXXX)
trap "rm -f -- \"\$f\"" EXIT
cat > "$f"
chmod 0755 "$f"
printf "%s  %s\n" "$1" "$f" | sha256sum -c --status
trap - EXIT
build=$1
shift
exec "$f" host upgrade --json --sha256 "$build" "$@"`

func upgradeRemoteCommand(build string, fromRelease bool) string {
	args := build
	if fromRelease {
		args += " --from-release"
	}
	run := "sh -c '" + upgradeScript + "' brine-upgrade " + args
	return `if [ "$(id -u)" -eq 0 ]; then exec ` + run + `; else exec sudo -n ` + run + `; fi`
}

// UpgradeClient uploads a host binary over the operator's admin SSH and runs
// its upgrade as root. Like permissions, it uses the target's pinned host key.
// Without a local host binary it downloads the release that matches Release,
// this client's own source.
type UpgradeClient struct {
	Runner        localexec.InputRunner
	Release       buildsource.Identity
	GH            string   // tests only; production finds gh at fixed system/user paths
	ghSearchPaths []string // tests only; overrides default system/user search paths
}

// HostBinary is a checked local host binary.
type HostBinary struct {
	Bytes  []byte
	Build  string
	Source string // revision only; the host binary reports its full source
}

// readHostBinary reads the binary enrollment installs. Tests replace it
// because test binaries carry no VCS stamp.
var readHostBinary = ReadHostBinary

// ReadHostBinary refuses binaries from a modified tree or without a VCS
// revision, since neither names a source a host can match.
func ReadHostBinary(path string) (HostBinary, error) {
	f, err := os.Open(path) // #nosec G304 -- Operator-selected host binary.
	if err != nil {
		return HostBinary{}, result.New(result.InvalidUsage, err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxHostBinaryBytes+1))
	if err != nil || len(raw) > maxHostBinaryBytes {
		return HostBinary{}, result.New(result.InvalidUsage, err)
	}
	info, err := buildinfo.Read(bytes.NewReader(raw))
	if err != nil {
		return HostBinary{}, result.New(result.InvalidUsage, errors.Join(errors.New("host binary has no Go build information"), err))
	}
	identity := buildsource.FromSettings("", info.Settings)
	if identity.Source == nil {
		return HostBinary{}, result.New(result.InvalidUsage, errors.New("host binary "+identity.Unclaimed()))
	}
	return HostBinary{Bytes: raw, Build: buildsource.BytesSHA256(raw), Source: *identity.Revision}, nil
}

func (b HostBinary) machine() (elf.Machine, error) {
	file, err := elf.NewFile(bytes.NewReader(b.Bytes))
	if err != nil {
		return 0, errors.New("a Linux ELF host binary is required")
	}
	defer func() { _ = file.Close() }()
	return file.Machine, nil
}

func (c UpgradeClient) runner() localexec.InputRunner {
	if c.Runner == nil {
		return localexec.ExecRunner{}
	}
	return c.Runner
}

// Upgrade runs the host upgrade and returns its outcome. An empty hostBinary
// selects this client's release. Every failure the host reports keeps its code
// and upgrade details.
func (c UpgradeClient) Upgrade(ctx context.Context, target transport.Target, configDir, admin, hostBinary string) (hostupgrade.Outcome, error) {
	if err := target.Validate(); err != nil {
		return hostupgrade.Outcome{}, err
	}
	var local *HostBinary
	if hostBinary != "" {
		binary, err := ReadHostBinary(hostBinary)
		if err != nil {
			return hostupgrade.Outcome{}, err
		}
		local = &binary
	}
	return c.upgrade(ctx, target, configDir, admin, local)
}

// upgrade uploads local, or this client's release when local is nil.
func (c UpgradeClient) upgrade(ctx context.Context, target transport.Target, configDir, admin string, local *HostBinary) (hostupgrade.Outcome, error) {
	if !adminDestination.MatchString(admin) {
		return hostupgrade.Outcome{}, result.New(result.InvalidUsage, nil)
	}
	pin, err := (transport.Client{KnownHostsDir: filepath.Join(configDir, "pins")}).PinnedHostFile(target)
	if err != nil {
		return hostupgrade.Outcome{}, err
	}
	includeFork := transport.SupportsForkAfterAuth(c.Runner, "ssh")
	out, err := c.admin(ctx, admin, pin, "uname -m", nil, time.Minute, &includeFork)
	if err != nil {
		return hostupgrade.Outcome{}, result.New(result.TransportFailure, err)
	}
	arch, err := lookupHostArchitecture(strings.TrimSpace(string(out.Stdout)))
	if err != nil {
		return hostupgrade.Outcome{}, result.New(result.InvalidUsage, err)
	}
	binary, err := c.hostBinary(ctx, local, arch.release)
	if err != nil {
		return hostupgrade.Outcome{}, err
	}
	if err := matchArchitecture(arch.machine, binary); err != nil || !buildHash.MatchString(binary.Build) {
		return hostupgrade.Outcome{}, result.New(result.InvalidUsage, err)
	}
	out, runErr := c.admin(ctx, admin, pin, upgradeRemoteCommand(binary.Build, local == nil), binary.Bytes, UpgradeTimeout, &includeFork)
	// The host exits nonzero with its failure envelope, so an envelope that
	// decodes is the outcome whatever the exit status says.
	outcome, hostErr, decodeErr := decodeUpgradeResponse(out.Stdout)
	if decodeErr == nil {
		return outcome, hostErr
	}
	if runErr != nil {
		return hostupgrade.Outcome{}, result.New(result.TransportFailure, errors.Join(errors.New("upgrade outcome unknown; run brine upgrade again to finish or roll back"), runErr))
	}
	return hostupgrade.Outcome{}, decodeErr
}

// hostBinary returns local, or this client's release for arch. A release
// failure names the release step, so the caller can offer --host-binary.
func (c UpgradeClient) hostBinary(ctx context.Context, local *HostBinary, arch string) (HostBinary, error) {
	if local != nil {
		return *local, nil
	}
	binary, err := c.releaseBinary(ctx, arch)
	if err != nil {
		return HostBinary{}, result.UpgradeError(result.Classify(err).Code(), err, result.UpgradeDiagnostics{Step: hostupgrade.StepRelease})
	}
	return binary, nil
}

func (c UpgradeClient) admin(ctx context.Context, admin, pin, command string, stdin []byte, timeout time.Duration, includeFork *bool) (localexec.Output, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var environment []string
	if agent := os.Getenv("SSH_AUTH_SOCK"); agent != "" {
		environment = []string{"SSH_AUTH_SOCK=" + agent}
	}
	cmd := localexec.Command{Path: "ssh", Args: pinnedAdminArgs(admin, pin, command, *includeFork), Stdin: stdin, Env: environment, OutputLimit: dispatch.ResponseLimit}
	out, err := c.runner().RunInput(ctx, cmd)
	if err != nil && *includeFork && transport.ConfirmUnsupportedForkAfterAuth(ctx, c.Runner, "ssh", err, out.Stderr) {
		*includeFork = false
		cmd.Args = pinnedAdminArgs(admin, pin, command, false)
		out, err = c.runner().RunInput(ctx, cmd)
	}
	return out, err
}

func pinnedAdminArgs(admin, pin, command string, includeForkAfterAuth bool) []string {
	args := adminArgs(admin, includeForkAfterAuth)
	args = args[:len(args)-2]
	return append(args, "-o", "BatchMode=yes", "-o", "UserKnownHostsFile="+pin, "-o", "GlobalKnownHostsFile=none", "-o", "HostKeyAlias=brine-pin", "-o", "HostKeyAlgorithms=ssh-ed25519", "-o", "VerifyHostKeyDNS=no", "-o", "UpdateHostKeys=no", "-o", "CheckHostIP=no", "--", admin, command)
}

type hostArchitecture struct {
	release string
	machine elf.Machine
}

// hostArchitectures maps the host's uname -m to its release asset suffix and
// expected Linux ELF machine type.
var hostArchitectures = map[string]hostArchitecture{
	"x86_64":  {release: "amd64", machine: elf.EM_X86_64},
	"aarch64": {release: "arm64", machine: elf.EM_AARCH64},
}

func lookupHostArchitecture(uname string) (hostArchitecture, error) {
	arch, ok := hostArchitectures[uname]
	if !ok {
		return hostArchitecture{}, errors.New("unsupported host architecture")
	}
	return arch, nil
}

func matchArchitecture(want elf.Machine, binary HostBinary) error {
	machine, err := binary.machine()
	if err != nil {
		return err
	}
	if machine != want {
		return errors.New("host binary architecture does not match the host")
	}
	return nil
}

// decodeUpgradeResponse returns the host's outcome or its reported failure,
// and a separate error when raw is not a valid upgrade response.
func decodeUpgradeResponse(raw []byte) (hostupgrade.Outcome, error, error) {
	invalid := func() (hostupgrade.Outcome, error, error) {
		return hostupgrade.Outcome{}, nil, result.New(result.TransportInvalidResponse, nil)
	}
	if len(raw) > dispatch.ResponseLimit {
		return invalid()
	}
	fields, err := strictjson.Object(raw, "schema_version", "command", "ok", "data", "error")
	if err != nil {
		return invalid()
	}
	version, err := strictjson.Value[int](fields["schema_version"])
	command, commandErr := strictjson.Value[string](fields["command"])
	ok, okErr := strictjson.Value[bool](fields["ok"])
	if errors.Join(err, commandErr, okErr) != nil || version != result.SchemaVersion || command != "brine host upgrade" {
		return invalid()
	}
	if !ok {
		failure, err := decodeUpgradeFailure(fields["error"])
		if err != nil {
			return invalid()
		}
		return hostupgrade.Outcome{}, failure, nil
	}
	outcome, err := decodeOutcome(fields["data"])
	if err != nil {
		return invalid()
	}
	return outcome, nil, nil
}

func decodeOutcome(raw []byte) (hostupgrade.Outcome, error) {
	fields, err := strictjson.Object(raw, "source", "build", "changed")
	if err != nil {
		return hostupgrade.Outcome{}, err
	}
	var outcome hostupgrade.Outcome
	var sourceErr, buildErr, changedErr error
	outcome.Source, sourceErr = strictjson.Value[string](fields["source"])
	outcome.Build, buildErr = strictjson.Value[string](fields["build"])
	outcome.Changed, changedErr = strictjson.Value[bool](fields["changed"])
	if err := errors.Join(sourceErr, buildErr, changedErr); err != nil {
		return hostupgrade.Outcome{}, err
	}
	if outcome.Source == "" || !buildHash.MatchString(outcome.Build) {
		return hostupgrade.Outcome{}, errors.New("invalid upgrade outcome")
	}
	return outcome, nil
}

var upgradeSteps = map[string]bool{
	hostupgrade.StepFence: true, hostupgrade.StepStage: true, hostupgrade.StepBackup: true, hostupgrade.StepPublish: true, hostupgrade.StepVerify: true,
	hostupgrade.StepRollback: true, hostupgrade.StepReopen: true, hostupgrade.StepFollowUp: true, hostupgrade.StepInterrupted: true,
}

var upgradeReasons = map[string]bool{
	"":                          true,
	hostupgrade.ReasonDowngrade: true,
	hostupgrade.ReasonInstalledVersionUnknown:   true,
	hostupgrade.ReasonSameVersionSourceMismatch: true,
}

// decodeUpgradeFailure keeps the host's code and fixed step. Messages are
// fixed per code, so they are checked, never shown from the wire. The second
// error reports an invalid failure.
func decodeUpgradeFailure(raw []byte) (error, error) {
	invalid := errors.New("invalid upgrade failure")
	var failure struct {
		Code      result.Code                `json:"code"`
		Message   string                     `json:"message"`
		Retryable bool                       `json:"retryable"`
		Details   *result.UpgradeDiagnostics `json:"details"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&failure) != nil || !result.KnownCode(failure.Code) {
		return nil, invalid
	}
	expected := result.Failure("brine host upgrade", result.New(failure.Code, nil)).Error
	if failure.Message != expected.Message || failure.Retryable != expected.Retryable {
		return nil, invalid
	}
	if failure.Details == nil {
		return result.New(failure.Code, nil), nil
	}
	details := *failure.Details
	if !validUpgradeDetails(details) {
		return nil, invalid
	}
	return result.UpgradeError(failure.Code, nil, details), nil
}

func validUpgradeDetails(details result.UpgradeDiagnostics) bool {
	if !upgradeSteps[details.Step] || !upgradeReasons[details.Reason] || len(details.Commands) != 0 || len(details.Operations) > 33 {
		return false
	}
	for _, id := range details.Operations {
		if !operationID.MatchString(id) {
			return false
		}
	}
	return true
}

var operationID = regexp.MustCompile(`^[0-9a-z]{1,64}$`)
