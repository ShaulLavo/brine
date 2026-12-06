// Package inventory collects read-only host facts in the target snapshot contract.
package inventory

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	fileLimit            = 1 << 20
	versionOutputLimit   = 4 << 10
	scalarOutputLimit    = 4 << 10
	secretOutputLimit    = 256 << 10
	listenerOutputLimit  = 256 << 10
	containerOutputLimit = 256 << 10
	caddyOutputLimit     = 256 << 10
	runtimeOutputLimit   = 16 << 10
)

// FileSystem implementations must honor the collection context. HostFS also
// limits each operation to three seconds and caps outstanding kernel calls.
type FileSystem interface {
	ReadFile(context.Context, string) ([]byte, error)
	ReadDir(context.Context, string) ([]fs.DirEntry, error)
	Readlink(context.Context, string) (string, error)
}

type HostFS struct{}

// IdentityKey is operator-provided, stable across collections, and never emitted.
// Changing it changes the target ID. No fallback to the raw machine ID exists.
// StateGeneration connects the future control database without assuming its schema.
// A present state directory without a state reader produces unknown, not zero.
type Collector struct {
	hostOnly                 bool
	FS                       FileSystem
	Runner                   localexec.CaptureRunner
	IdentityKey              []byte
	RunnerUser               string
	StateGeneration          func(context.Context) (uint64, error)
	StateInventory           func(context.Context) (target.ControlInventory, error)
	LitestreamHashExecutable func(context.Context, string) (string, error) // nil uses the protected host reader.
	// OperationState reads StateInventory as one accepted operation and plan see it.
	OperationState func(context.Context, string, string) (target.ControlInventory, error)
	// RegistryAuth names Podman's --authfile for registry reads; nil uses the
	// runner's registry auth file, the one apply pulls with.
	RegistryAuth func(context.Context, string) (string, error)
	// ProbeTimeout bounds each probe command. Zero keeps defaultProbeTimeout,
	// which fits collections answering a bounded SSH request. Runtime version
	// probes may extend up to versionProbeTimeout when the caller's deadline
	// leaves headroom for a passt fallback and cleanup.
	ProbeTimeout time.Duration
}

const defaultProbeTimeout = 3 * time.Second

func unknown[T any]() target.Observation[T] { return target.Observation[T]{Status: target.Unknown} }
func absent[T any]() target.Observation[T]  { return target.Observation[T]{Status: target.Absent} }
func digest(b []byte) string                { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

// versionProbeTimeout bounds each runtime version probe. Deploy planning
// refuses an unknown runtime version, and a first podman start with a cold page
// cache took 2.6 s on an idle arm64 host.
const versionProbeTimeout = 10 * time.Second

func (c Collector) probeTimeout() time.Duration {
	if c.ProbeTimeout > 0 {
		return c.ProbeTimeout
	}
	return defaultProbeTimeout
}

// versionProbeHeadroom reserves time for subprocess cancellation/reap,
// snapshot encoding and the response before granting version probes more
// than the collector's normal per-probe timeout.
const versionProbeHeadroom = 2 * time.Second

// versionProbeBudget bounds each runtime version probe, which runs alongside
// the serial probes. It grants up to versionProbeTimeout only when the
// caller's deadline leaves enough room for a passt package fallback plus
// cleanup and response headroom; otherwise it keeps the normal per-probe
// timeout. The caller's deadline still bounds every probe.
func (c Collector) versionProbeBudget(ctx context.Context) time.Duration {
	base := c.probeTimeout()
	budget := versionProbeTimeout
	if deadline, ok := ctx.Deadline(); ok {
		reserve := base + versionProbeHeadroom
		budget = min(budget, time.Until(deadline)-reserve)
	}
	return max(budget, base)
}

func (c Collector) probe(ctx context.Context, limit int, p string, args ...string) (string, error) {
	return c.probeWithin(ctx, c.probeTimeout(), limit, p, args...)
}

func (c Collector) probeWithin(ctx context.Context, timeout time.Duration, limit int, p string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, e := c.Runner.CaptureStdout(ctx, limit, p, args...)
	if out.Overflow {
		return "", localexec.ErrOutputLimit
	}
	return strings.TrimSpace(out.Stdout), e
}

type collectionMode uint8

const (
	collectFull collectionMode = iota
	collectPlan
	collectStatus
)

type collectionRequest struct {
	mode    collectionMode
	app     string
	opID    string
	planID  string
	rebuild func(target.ControlInventory) (target.ControlInventory, error)
}

// CollectFor measures exactly as Collect does, while durable control is read as
// accepted operation id running planID. Its own unfinished journal rows then do
// not hide the committed head it was planned against.
func (c Collector) CollectFor(ctx context.Context, id, planID string) (target.Snapshot, error) {
	return c.collectAs(ctx, collectionRequest{mode: collectFull, opID: id, planID: planID})
}

// CollectPlan collects host facts scoped to planning the named app while keeping
// global port, route, and inactive retained-port admission evidence intact.
func (c Collector) CollectPlan(ctx context.Context, app string) (target.Snapshot, error) {
	if !appName.MatchString(app) {
		return c.Collect(ctx)
	}
	return c.collect(ctx, collectionRequest{mode: collectPlan, app: app})
}

// CollectPlanFor collects planning-scoped host facts bound to accepted operation
// id running planID.
func (c Collector) CollectPlanFor(ctx context.Context, id, planID, app string) (target.Snapshot, error) {
	mode := collectPlan
	if !appName.MatchString(app) {
		mode, app = collectFull, ""
	}
	return c.collectAs(ctx, collectionRequest{mode: mode, opID: id, planID: planID, app: app})
}

// CollectStatus collects an internal status view scoped to one named app while
// preserving global Caddy conflict checks and overlapping socket/absence joins.
func (c Collector) CollectStatus(ctx context.Context, app string) (target.Snapshot, error) {
	if !appName.MatchString(app) {
		return c.Collect(ctx)
	}
	return c.collect(ctx, collectionRequest{mode: collectStatus, app: app})
}

func (c Collector) collectAs(ctx context.Context, req collectionRequest) (target.Snapshot, error) {
	read := c.OperationState
	if read == nil {
		return target.Snapshot{}, errors.New("operation-bound control unavailable")
	}
	var stateErr error
	c.StateInventory = func(ctx context.Context) (target.ControlInventory, error) {
		state, err := read(ctx, req.opID, req.planID)
		if err == nil && req.rebuild != nil {
			state, err = req.rebuild(state)
		}
		stateErr = err
		return state, err
	}
	s, err := c.collect(ctx, req)
	return s, errors.Join(err, stateErr)
}

func (c Collector) Collect(ctx context.Context) (target.Snapshot, error) {
	return c.collect(ctx, collectionRequest{mode: collectFull})
}

func (c Collector) collect(ctx context.Context, req collectionRequest) (target.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if c.FS == nil || c.Runner == nil || len(c.IdentityKey) == 0 {
		return target.Snapshot{}, fmt.Errorf("inventory requires filesystem, runner and identity key")
	}
	if c.RunnerUser == "" {
		c.RunnerUser = "brine"
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(c.RunnerUser) {
		return target.Snapshot{}, fmt.Errorf("invalid inventory runner user")
	}
	s := target.Snapshot{UDPSockets: unknown[[]target.UDPSocket](), LocalAddresses: unknown[[]string](), SchemaVersion: target.SchemaVersion, CgroupV2: unknown[bool](), Runner: target.Runner{User: unknown[string](), Linger: unknown[bool]()}, Generation: unknown[uint64](), CaddyConfig: unknown[target.CaddyConfigSet](), Apps: unknown[[]target.App](), UsedPorts: unknown[[]target.Port](), PortOwners: unknown[[]target.PortOwner](), LiveCaddyFiles: unknown[[]target.LiveCaddyFile](), FreeDiskBytes: unknown[uint64]()}
	data, e := c.FS.ReadFile(ctx, "/etc/os-release")
	if e != nil {
		return s, fmt.Errorf("cannot read target OS")
	}
	values, e := osRelease(string(data))
	if e != nil {
		return s, e
	}
	s.OS = target.OS{ID: values["ID"], Version: values["VERSION_ID"]}
	arch, e := c.probe(ctx, scalarOutputLimit, "uname", "-m")
	if e != nil {
		return s, fmt.Errorf("cannot read target architecture")
	}
	switch arch {
	case "aarch64":
		arch = "arm64"
	case "x86_64":
		arch = "amd64"
	}
	s.Arch = arch
	s.Identity, e = c.Identity(ctx)
	if e != nil {
		return s, e
	}
	versions := c.startRuntimeVersions(ctx)
	defer versions.stop()
	litestream := c.litestreamVersion(ctx)
	if _, e = c.FS.ReadFile(ctx, "/sys/fs/cgroup/cgroup.controllers"); e == nil {
		s.CgroupV2 = target.Known(true)
	} else if errors.Is(e, fs.ErrNotExist) {
		if _, e = c.FS.ReadDir(ctx, "/sys/fs/cgroup"); e == nil {
			s.CgroupV2 = target.Known(false)
		}
	}
	home, exists := c.runner(ctx, &s)
	var control *target.ControlInventory
	if c.StateInventory != nil {
		state, err := c.StateInventory(ctx)
		if result.HasCode(err, result.HostVersionMismatch) {
			return target.Snapshot{}, err
		}
		if err == nil && (state.Target == nil || *state.Target == s.Identity) {
			control = &state
			s.Generation = target.Known(state.Generation)
		}
	} else {
		c.generation(ctx, &s, home, exists)
	}
	s.LocalAddresses = c.localAddresses(ctx)
	c.disk(ctx, &s, home)
	artifacts := appArtifacts{}
	if !c.hostOnly {
		artifacts = c.discoverApps(ctx, &s, home, exists, control)
	}
	var raw rawListeners
	if !c.hostOnly && artifacts.ready {
		raw = c.enrichRuntime(ctx, &s, home, req, &artifacts, control)
	} else {
		raw = c.readRawListeners(ctx)
	}
	udpPorts := c.resolveListeners(ctx, &s, home, req, artifacts, control, raw, !c.hostOnly)
	if !c.hostOnly {
		c.absence(ctx, &s, req, &artifacts, control, udpPorts)
		attachCommittedPorts(&s, control)
	}
	if e = c.caddy(ctx, &s); e != nil {
		s.Versions = versions.stop()
		s.Versions.Litestream = litestream
		return s, e
	}
	if !c.hostOnly {
		c.images(ctx, &s, home, req, artifacts)
	}
	s.Versions = versions.wait()
	s.Versions.Litestream = litestream
	if err := ctx.Err(); err != nil {
		return s, err
	}
	// Encode validates shape while retaining unsupported operating systems.
	if _, e = target.Encode(s); e != nil {
		return s, fmt.Errorf("invalid collected snapshot: %w", e)
	}
	return s, nil
}

func osRelease(data string) (map[string]string, error) {
	m := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		v, e := releaseValue(v)
		if e != nil {
			return nil, e
		}
		m[k] = v
	}
	if m["ID"] == "" || m["VERSION_ID"] == "" {
		return nil, fmt.Errorf("incomplete OS metadata")
	}
	return m, nil
}

var versionToken = regexp.MustCompile(`^[!-~]{1,128}$`)

// startRuntimeVersions starts the systemd, podman, caddy and passt version
// probes alongside the rest of collection, so a slow or hung one costs only
// the time by which it outlasts the serial probes. passt's package fallback
// runs inside the passt worker so unrelated slow probes cannot defer it.
func (c Collector) startRuntimeVersions(ctx context.Context) *pendingVersions {
	budget := c.versionProbeBudget(ctx)
	ctx, cancel := context.WithCancel(ctx)
	p := &pendingVersions{cancel: cancel}
	for _, probe := range []struct {
		observation *target.Observation[string]
		path        string
		args        []string
	}{
		{&p.versions.Systemd, "systemctl", []string{"--version"}},
		{&p.versions.Podman, "podman", []string{"version", "--format", "json"}},
		{&p.versions.Caddy, "caddy", []string{"version"}},
	} {
		p.probes.Go(func() { *probe.observation = c.version(ctx, budget, probe.path, probe.args) })
	}
	p.probes.Go(func() {
		v := c.version(ctx, budget, "passt", []string{"--version"})
		if v.Status == target.Unknown && ctx.Err() == nil {
			v = c.passtPackageVersion(ctx)
		}
		p.versions.Passt = v
	})
	return p
}

// pendingVersions holds version probes still running alongside collection.
type pendingVersions struct {
	versions target.Versions
	probes   sync.WaitGroup
	cancel   context.CancelFunc
}

// wait returns the versions once every probe has answered or hit its budget.
func (p *pendingVersions) wait() target.Versions {
	p.probes.Wait()
	p.cancel()
	return p.versions
}

// stop ends the probes still running, leaving their versions unknown.
func (p *pendingVersions) stop() target.Versions {
	p.cancel()
	return p.wait()
}

func (c Collector) passtPackageVersion(ctx context.Context) target.Observation[string] {
	out, err := c.probe(ctx, versionOutputLimit, "dpkg-query", "-W", "-f=${Version}", "passt")
	if err != nil || !versionToken.MatchString(out) || !regexp.MustCompile(`^[0-9]`).MatchString(out) {
		return unknown[string]()
	}
	return target.Known(out)
}

func (c Collector) version(ctx context.Context, timeout time.Duration, p string, args []string) target.Observation[string] {
	s, e := c.probeWithin(ctx, timeout, versionOutputLimit, p, args...)
	if e != nil {
		if errors.Is(e, fs.ErrNotExist) || errors.Is(e, exec.ErrNotFound) {
			return absent[string]()
		}
		return unknown[string]()
	}
	var v string
	fields := strings.Fields(s)
	switch p {
	case "podman":
		var data struct{ Client struct{ Version string } }
		if json.Unmarshal([]byte(s), &data) == nil {
			v = data.Client.Version
		}
	case "systemctl":
		if len(fields) > 1 && fields[0] == "systemd" {
			v = fields[1]
		}
	case "passt":
		if len(fields) > 1 && strings.TrimSuffix(fields[0], ":") == "passt" {
			v = fields[1]
		}
	case "caddy", "litestream":
		if len(fields) > 0 {
			v = fields[0]
			if v == p && len(fields) > 1 {
				v = fields[1]
			}
		}
	}
	if !versionToken.MatchString(v) || !regexp.MustCompile(`^v?[0-9]`).MatchString(v) {
		return unknown[string]()
	}
	return target.Known(v)
}

func (c Collector) runner(ctx context.Context, s *target.Snapshot) (string, bool) {
	home := "/home"
	data, e := c.FS.ReadFile(ctx, "/etc/passwd")
	if e != nil {
		return home, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")

		if f[0] == c.RunnerUser && (len(f) != 7 || !filepath.IsAbs(f[5])) {
			return home, false
		}
		if len(f) == 7 && f[0] == c.RunnerUser && filepath.IsAbs(f[5]) {
			home = f[5]
			s.Runner.User = target.Known(c.RunnerUser)
			if _, e = c.FS.ReadFile(ctx, "/var/lib/systemd/linger/"+c.RunnerUser); e == nil {
				s.Runner.Linger = target.Known(true)
			} else if errors.Is(e, fs.ErrNotExist) {
				s.Runner.Linger = target.Known(false)
			}
			return home, true
		}
	}
	s.Runner.User = absent[string]()
	return home, false
}
func (c Collector) generation(ctx context.Context, s *target.Snapshot, home string, exists bool) {
	if c.StateGeneration != nil {
		v, e := c.StateGeneration(ctx)
		if e == nil {
			s.Generation = target.Known(v)
		}
		return
	}
	if s.Runner.User.Status == target.Unknown {
		return
	}
	if !exists {
		s.Generation = target.Known(uint64(0))
		return
	}
	_, e := c.FS.ReadDir(ctx, filepath.Join(home, ".local/state/brine"))
	if errors.Is(e, fs.ErrNotExist) {
		s.Generation = target.Known(uint64(0))
	}
}
func (c Collector) disk(ctx context.Context, s *target.Snapshot, home string) {
	if s.Runner.User.Status == target.Unknown {
		return
	}
	p := filepath.Join(home, ".local/state/brine")
	if home == "/home" {
		p = home
	}
	for {
		_, e := c.FS.ReadDir(ctx, p)
		if e == nil || !errors.Is(e, fs.ErrNotExist) || p == "/" {
			break
		}
		p = filepath.Dir(p)
	}
	out, e := c.probe(ctx, scalarOutputLimit, "df", "-B1", "--output=avail", p)
	if e != nil {
		return
	}
	f := strings.Fields(out)
	if len(f) != 2 || f[0] != "Avail" {
		return
	}
	v, e := strconv.ParseUint(f[1], 10, 64)
	if e == nil {
		s.FreeDiskBytes = target.Known(v)
	}
}

func releaseValue(value string) (string, error) {
	quote := byte(0)
	if len(value) > 0 && (value[0] == '\'' || value[0] == '"') {
		quote = value[0]
		if len(value) < 2 || value[len(value)-1] != quote {
			return "", fmt.Errorf("invalid OS metadata")
		}
		value = value[1 : len(value)-1]
	}
	if quote == '\'' {
		if strings.ContainsRune(value, '\'') {
			return "", fmt.Errorf("invalid OS metadata")
		}
		return value, nil
	}
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if ch == '\\' {
			if i+1 == len(value) {
				return "", fmt.Errorf("invalid OS metadata")
			}
			next := value[i+1]
			if quote == 0 || next == '"' || next == '\\' || next == '$' || next == '`' {
				out.WriteByte(next)
				i++
				continue
			}
			out.WriteByte(ch)
			continue
		}
		if ch == '"' || (quote == 0 && (ch == '\'' || ch == ' ' || ch == '\t')) {
			return "", fmt.Errorf("invalid OS metadata")
		}
		out.WriteByte(ch)
	}
	return out.String(), nil
}

// Identity reads only the existing machine identity and SSH public key.
func (c Collector) Identity(ctx context.Context) (target.Identity, error) {
	if c.FS == nil || len(c.IdentityKey) == 0 {
		return target.Identity{}, fmt.Errorf("inventory identity requires filesystem and key")
	}
	var identity target.Identity
	machine, e := c.FS.ReadFile(ctx, "/etc/machine-id")
	if e != nil {
		return target.Identity{}, fmt.Errorf("cannot read target identity")
	}
	id := strings.TrimSpace(string(machine))
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) || id == strings.Repeat("0", 32) {
		return target.Identity{}, fmt.Errorf("invalid target identity")
	}
	h := hmac.New(sha256.New, c.IdentityKey)
	h.Write([]byte("brine-target-v1\x00" + id))
	identity.ID = "host-" + hex.EncodeToString(h.Sum(nil))
	key, e := c.FS.ReadFile(ctx, "/etc/ssh/ssh_host_ed25519_key.pub")
	if e != nil {
		return target.Identity{}, fmt.Errorf("cannot read SSH host public key")
	}
	fields := strings.Fields(string(key))
	if len(fields) < 2 || fields[0] != "ssh-ed25519" {
		return target.Identity{}, fmt.Errorf("invalid SSH host public key")
	}
	blob, e := base64.StdEncoding.DecodeString(fields[1])
	if e != nil || len(blob) != 51 || string(blob[4:15]) != "ssh-ed25519" || blob[0] != 0 || blob[1] != 0 || blob[2] != 0 || blob[3] != 11 || blob[15] != 0 || blob[16] != 0 || blob[17] != 0 || blob[18] != 32 {
		return target.Identity{}, fmt.Errorf("invalid SSH host public key")
	}
	hash := sha256.Sum256(blob)
	identity.HostKeyFingerprint = "SHA256:" + base64.RawStdEncoding.EncodeToString(hash[:])
	return identity, nil
}
