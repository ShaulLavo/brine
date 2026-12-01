package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/target"
)

type fixtureFS struct {
	files    map[string]string
	dirs     map[string][]fs.DirEntry
	links    map[string]string
	failures map[string]error
}

func (f fixtureFS) ReadFile(_ context.Context, p string) ([]byte, error) {
	if e := f.failures[p]; e != nil {
		return nil, e
	}
	s, ok := f.files[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(s), nil
}
func (f fixtureFS) ReadDir(_ context.Context, p string) ([]fs.DirEntry, error) {
	if e := f.failures[p]; e != nil {
		return nil, e
	}
	v, ok := f.dirs[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return v, nil
}
func (f fixtureFS) Readlink(_ context.Context, p string) (string, error) {
	v, ok := f.links[p]
	if !ok {
		return "", fs.ErrNotExist
	}
	return v, nil
}

type fakeRunner map[string]string

func (r fakeRunner) Run(_ context.Context, p string, args ...string) (string, error) {
	s, ok := r[strings.Join(append([]string{p}, args...), " ")]
	if !ok {
		return "", fs.ErrNotExist
	}
	return s, nil
}
func baseFixture() fixtureFS {
	return fixtureFS{files: map[string]string{"/etc/os-release": "ID=debian\nVERSION_ID=\"13\"\n", "/etc/machine-id": strings.Repeat("1", 32), "/etc/ssh/ssh_host_ed25519_key.pub": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture", "/etc/passwd": "root:x:0:0::/root:/bin/sh\n", "/sys/fs/cgroup/cgroup.controllers": "cpu memory"}, dirs: map[string][]fs.DirEntry{"/home": {}, "/": {}}, links: map[string]string{}, failures: map[string]error{}}
}
func TestFreshHost(t *testing.T) {
	f := baseFixture()
	r := fakeRunner{"uname -m": "aarch64\n", "ss -H -ltnpe": "", "ss -H -lunpe": "", "df -B1 --output=avail /home": "Avail\n42\n"}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture-only-key")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Validate(); e != nil {
		t.Fatal(e)
	}
	if s.Arch != "arm64" || s.Generation.Value == nil || *s.Generation.Value != 0 || s.Versions.Podman.Status != target.Absent || s.Runner.User.Status != target.Absent {
		t.Fatalf("unexpected observations %#v", s)
	}
	if s.FreeDiskBytes.Value == nil || *s.FreeDiskBytes.Value != 42 {
		t.Fatal("disk not measured")
	}
	if strings.Contains(s.Identity.ID, strings.Repeat("1", 32)) {
		t.Fatal("machine id leaked")
	}
	encoded, e := target.Encode(s)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = target.Decode(encoded); e != nil {
		t.Fatal(e)
	}
}
func TestRequiredFactsFailClosed(t *testing.T) {
	for _, p := range []string{"/etc/machine-id", "/etc/os-release", "/etc/ssh/ssh_host_ed25519_key.pub"} {
		t.Run(p, func(t *testing.T) {
			f := baseFixture()
			delete(f.files, p)
			_, e := (Collector{FS: f, Runner: fakeRunner{"uname -m": "aarch64"}, IdentityKey: []byte("key")}).Collect(context.Background())
			if e == nil {
				t.Fatal("missing required fact accepted")
			}
		})
	}
}
func TestUnknownNotZero(t *testing.T) {
	f := baseFixture()
	f.failures["/etc/passwd"] = fs.ErrPermission
	f.failures["/sys/fs/cgroup/cgroup.controllers"] = fs.ErrPermission
	s, e := (Collector{FS: f, Runner: fakeRunner{"uname -m": "x86_64"}, IdentityKey: []byte("key")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.Runner.User.Status != target.Unknown || s.CgroupV2.Status != target.Unknown || s.UsedPorts.Status != target.Unknown || s.FreeDiskBytes.Status != target.Unknown {
		t.Fatal("failed probe fabricated facts")
	}
}
func TestUnsupportedOSPreserved(t *testing.T) {
	f := baseFixture()
	f.files["/etc/os-release"] = "ID=arch\nVERSION_ID=rolling\n"
	s, e := (Collector{FS: f, Runner: fakeRunner{"uname -m": "x86_64"}, IdentityKey: []byte("key")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	var u *target.UnsupportedError
	if !errors.As(s.Validate(), &u) {
		t.Fatal("unsupported OS accepted")
	}
}
func TestPiFixtures(t *testing.T) {
	data, e := os.ReadFile("testdata/pi-probes.json")
	if e != nil {
		t.Fatal(e)
	}
	var r fakeRunner
	if e = json.Unmarshal(data, &r); e != nil {
		t.Fatal(e)
	}
	f := baseFixture()
	for path, fixture := range map[string]string{"/proc/1142/cgroup": "testdata/pi-ssh-cgroup", "/etc/os-release": "testdata/pi-os-release"} {
		data, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		f.files[path] = string(data)
	}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Validate(); e != nil {
		t.Fatal(e)
	}
	if s.PortOwners.Value == nil || len(*s.PortOwners.Value) == 0 {
		t.Fatal("port owners missing")
	}
	found := false
	for _, o := range *s.PortOwners.Value {
		if o.Port == 22 && o.Unit == "ssh.service" {
			found = true
		}
	}
	if !found {
		t.Fatal("PID cgroup unit missing")
	}
}

type fixtureEntry string

func (e fixtureEntry) Name() string               { return string(e) }
func (e fixtureEntry) IsDir() bool                { return false }
func (e fixtureEntry) Type() fs.FileMode          { return 0 }
func (e fixtureEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func TestRoutingAndPortsWithOwners(t *testing.T) {
	f := baseFixture()
	f.links["/etc/caddy/brine/current"] = "gen-7"
	f.dirs["/etc/caddy/brine/current"] = []fs.DirEntry{fixtureEntry("api.caddy"), fixtureEntry("extra.caddy")}
	f.files["/etc/caddy/brine/current/api.caddy"] = "api.example.test { respond ok }\n"
	f.files["/etc/caddy/brine/current/extra.caddy"] = "extra.example.test { respond ok }\n"
	f.files["/proc/99/cgroup"] = "0::/system.slice/unrelated.service\n"
	f.files["/etc/caddy/Caddyfile"] = "api.example.test { respond ok }\n"
	jsonConfig := `{"apps":{"http":{"servers":{"srv0":{"routes":[{"match":[{"host":["API.EXAMPLE.TEST","*.example.test"]}],"handle":[{"handler":"static_response","body":"ok"}]}]}}}}}`
	r := fakeRunner{"uname -m": "aarch64", "ss -H -ltnpe": `LISTEN 0 4096 [::]:20001 [::]:* users:(("unrelated",pid=99,fd=3))`, "ss -H -lunpe": "UNCONN 0 0 *:20002 *:*", "caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile": jsonConfig, "curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/": jsonConfig}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.CaddyConfig.Value == nil || s.CaddyConfig.Value.Generation != 7 || len(s.CaddyConfig.Value.Files) != 2 {
		t.Fatal("generation hashes missing")
	}
	if s.CaddyConfig.Value.Files[0].Hash != digest([]byte(f.files["/etc/caddy/brine/current/api.caddy"])) {
		t.Fatal("hash differs from exact bytes")
	}
	if s.LiveCaddyFiles.Value == nil || len(*s.LiveCaddyFiles.Value) != 1 {
		t.Fatal("served domains missing")
	}
	if d := (*s.LiveCaddyFiles.Value)[0].Domains; d.Value == nil || strings.Join(*d.Value, ",") != "*.example.test,api.example.test" {
		t.Fatalf("unexpected domains %#v", d)
	}
	if p := s.PortOwners.Value; p == nil || len(*p) != 1 || (*p)[0].Unit != "unrelated.service" || (*p)[0].App != "" {
		t.Fatal("invented app ownership")
	}
	if len(*s.UsedPorts.Value) != 2 {
		t.Fatal("UDP reservation missing")
	}
}

func TestOwnedQuadletsAndSecretNames(t *testing.T) {
	f := baseFixture()
	f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
	f.files["/proc/self/status"] = "Uid:\t1001\t1001\t1001\t1001\n"
	f.files["/var/lib/systemd/linger/brine"] = ""
	dir := "/home/brine/.config/containers/systemd"
	f.dirs[dir] = []fs.DirEntry{fixtureEntry("brine-api.container"), fixtureEntry("brine-api.volume"), fixtureEntry("other.container")}
	f.files[dir+"/brine-api.container"] = "[Container]\nImage=example.test/api:latest\nSecret=brine.api.db.v1\n"
	f.files[dir+"/brine-api.volume"] = "[Volume]\n"
	f.files[dir+"/other.container"] = "[Container]\nImage=example.test/other:latest\n"
	r := fakeRunner{"uname -m": "x86_64", "podman --remote=false secret ls --format {{.ID}} {{.Name}}": "fixture-id brine.api.db.v1\nunrelated-id unrelated\n"}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if !*s.Runner.Linger.Value {
		t.Fatal("linger not measured")
	}
	if s.Apps.Value == nil || len(*s.Apps.Value) != 1 {
		t.Fatal("incorrect owned app set")
	}
	a := (*s.Apps.Value)[0]
	if len(*a.QuadletUnits.Value) != 2 || a.Image.Status != target.Unknown || a.AllocatedHostPort.Status != target.Unknown {
		t.Fatal("unmeasured app values guessed")
	}
	if a.Secrets.Value == nil || len(*a.Secrets.Value) != 1 || (*a.Secrets.Value)[0].Name != "brine.api.db.v1" {
		t.Fatal("secret names missing")
	}
}

func TestPresentStateRequiresReader(t *testing.T) {
	f := baseFixture()
	f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
	f.dirs["/home/brine/.local/state/brine"] = []fs.DirEntry{}
	c := Collector{FS: f, Runner: fakeRunner{"uname -m": "aarch64"}, IdentityKey: []byte("fixture")}
	s, e := c.Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.Generation.Status != target.Unknown {
		t.Fatal("present state treated as generation zero")
	}
	c.StateGeneration = func(context.Context) (uint64, error) { return 19, nil }
	s, e = c.Collect(context.Background())
	if e != nil || s.Generation.Value == nil || *s.Generation.Value != 19 {
		t.Fatal("state reader ignored")
	}
}

func TestProbeFailures(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		err          error
		want         target.Status
	}{{"absent", "", fs.ErrNotExist, target.Absent}, {"path absent", "", exec.ErrNotFound, target.Absent}, {"permission", "", fs.ErrPermission, target.Unknown}, {"timeout", "", context.DeadlineExceeded, target.Unknown}, {"truncated", strings.Repeat("1", 4096), nil, target.Unknown}, {"malformed", "not a version", nil, target.Unknown}, {"present", "2.6.2", nil, target.KnownStatus}} {
		t.Run(tc.name, func(t *testing.T) {
			c := Collector{Runner: probeRunner{tc.output, tc.err}}
			if o := c.version(context.Background(), "caddy", []string{"version"}); o.Status != tc.want {
				t.Fatalf("got %s want %s", o.Status, tc.want)
			}
		})
	}
}

type probeRunner struct {
	out string
	err error
}

func (r probeRunner) Run(ctx context.Context, _ string, _ ...string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		panic("probe missing deadline")
	}
	return r.out, r.err
}

func TestCaddyUnknownAndCatchAll(t *testing.T) {
	for _, tc := range []struct {
		data    string
		ok      bool
		domains string
	}{{`{"apps":{"http":{"servers":{"a":{"routes":[{"handle":[{"handler":"file_server"}]}]}}}}}`, true, "*"}, {`{"apps":{"http":{"servers":{"a":{"routes":[{"match":[{"path":["/health"]}]}]}}}}}`, true, "*"}, {`{"apps":{"http":{"servers":{"a":{"routes":[{"match":[{"host":["user:secret@example.test"]}]}]}}}}}`, false, ""}, {`truncated`, false, ""}} {
		d, ok := caddyDomains([]byte(tc.data))
		if ok != tc.ok || strings.Join(d, ",") != tc.domains {
			t.Fatalf("got %#v %v", d, ok)
		}
	}
}

func TestIdentityStableAndKeyed(t *testing.T) {
	c := Collector{FS: baseFixture(), Runner: fakeRunner{"uname -m": "aarch64"}, IdentityKey: []byte("first")}
	a, e := c.Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	b, e := c.Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if a.Identity != b.Identity {
		t.Fatal("identity unstable")
	}
	c.IdentityKey = []byte("second")
	b, e = c.Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if a.Identity.ID == b.Identity.ID {
		t.Fatal("identity not keyed")
	}
}

func TestCapturedSnapshotStrictlyDecodes(t *testing.T) {
	data, e := os.ReadFile("testdata/pi-snapshot.json")
	if e != nil {
		t.Fatal(e)
	}
	s, e := target.Decode(data)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Validate(); e != nil {
		t.Fatal(e)
	}
	if s.OS.ID != "debian" || s.OS.Version != "13" || s.Arch != "arm64" {
		t.Fatal("wrong target evidence")
	}
	if s.Runner.User.Status != target.Absent || s.LiveCaddyFiles.Status != target.Unknown {
		t.Fatal("inactive runtime fabricated")
	}
}
func TestCaddyImportSourcesAndResidualRoot(t *testing.T) {
	f := baseFixture()
	f.files["/etc/caddy/Caddyfile"] = "import /etc/caddy/brine/current/*.caddy\n"
	f.files["/etc/caddy/brine/current/api.caddy"] = "api.example.test { respond ok }\n"
	f.dirs["/etc/caddy/brine/current"] = []fs.DirEntry{fixtureEntry("api.caddy")}
	cfg := `{"apps":{"http":{"servers":{"srv":{"routes":[{"match":[{"host":["api.example.test"]}]}]}}}}}`
	r := fakeRunner{"uname -m": "aarch64", "caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile": cfg, "caddy adapt --config /etc/caddy/brine/current/api.caddy --adapter caddyfile": cfg, "curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/": cfg}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.LiveCaddyFiles.Value == nil || len(*s.LiveCaddyFiles.Value) != 2 {
		t.Fatal("import source omitted")
	}
	known, unknown := 0, 0
	for _, file := range *s.LiveCaddyFiles.Value {
		switch file.Domains.Status {
		case target.KnownStatus:
			known++
		case target.Unknown:
			unknown++
		}
	}
	if known != 2 || unknown != 0 {
		t.Fatal("source routes not reconciled")
	}
	f.files["/etc/caddy/Caddyfile"] = "import dynamic-snippet\n"
	s, e = (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.LiveCaddyFiles.Status != target.Unknown {
		t.Fatal("unsupported import treated as complete")
	}
}
func TestCaddyRuntimeMismatch(t *testing.T) {
	f := baseFixture()
	f.files["/etc/caddy/Caddyfile"] = "api.example.test { respond ok }"
	r := fakeRunner{"uname -m": "aarch64", "caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile": `{"apps":{"http":{"servers":{"srv":{"routes":[{"match":[{"host":["api.example.test"]}]}]}}}}}`, "curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/": `{"apps":{"http":{"servers":{"srv":{"routes":[{"match":[{"host":["old.example.test"]}]}]}}}}}`}
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.LiveCaddyFiles.Status != target.Unknown {
		t.Fatal("disk mistaken for live config")
	}
}

func TestOffLoopbackAdminRefused(t *testing.T) {
	r := fakeRunner{"uname -m": "aarch64", "caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile": `{"admin":{"listen":"0.0.0.0:2019"}}`}
	_, e := (Collector{FS: baseFixture(), Runner: r, IdentityKey: []byte("fixture")}).Collect(context.Background())
	var conflict *ConflictError
	if !errors.As(e, &conflict) {
		t.Fatal("off-loopback admin accepted")
	}
}

func TestSecretRecordsNeverReadValues(t *testing.T) {
	for _, tc := range []struct {
		out   string
		ok    bool
		count int
	}{{"", true, 0}, {"fixture-id brine.api.db.v1\n", true, 1}, {"fixture-id brine.api.db.v1 secret-value", false, 0}, {"id name\nid other", false, 0}} {
		indexed, ok := indexSecrets(tc.out)
		total := 0
		for _, list := range indexed {
			total += len(list)
		}
		if ok != tc.ok || total != tc.count {
			t.Fatalf("unexpected secret records %#v %v", indexed, ok)
		}
	}
}

func TestRuntimeRequiresFullConfigMatch(t *testing.T) {
	if sameJSON([]byte(`{"apps":{},"admin":{}}`), []byte(`{ "admin": {}, "apps": {} }`)) != true {
		t.Fatal("JSON formatting mistaken for drift")
	}
	if sameJSON([]byte(`{"apps":{},"admin":{"disabled":false}}`), []byte(`{"apps":{},"admin":{"disabled":true}}`)) {
		t.Fatal("matching host claims hide runtime drift")
	}
}

func TestMalformedRunnerRecordIsUnknown(t *testing.T) {
	f := baseFixture()
	f.files["/etc/passwd"] = "brine:x:1001:1001:bad\n"
	s, e := (Collector{FS: f, Runner: fakeRunner{"uname -m": "aarch64"}, IdentityKey: []byte("fixture")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	if s.Runner.User.Status != target.Unknown || s.Generation.Status != target.Unknown || s.Apps.Status != target.Unknown {
		t.Fatal("malformed runner treated as absent")
	}
}

func (r fakeRunner) RunStdout(ctx context.Context, p string, args ...string) (string, error) {
	return r.Run(ctx, p, args...)
}
func (r probeRunner) RunStdout(ctx context.Context, p string, args ...string) (string, error) {
	return r.Run(ctx, p, args...)
}

func TestRealRunnerMissingToolIsAbsent(t *testing.T) {
	c := Collector{Runner: localexec.ExecRunner{}}
	got := c.version(context.Background(), "brine-fixture-nonexistent-executable-8da960f7", nil)
	if got.Status != target.Absent {
		t.Fatalf("missing tool status = %s", got.Status)
	}
}

func TestRealRunnerPermissionAndRuntimeFailuresStayUnknown(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		mode          fs.FileMode
	}{
		{"permission", "#!/bin/sh\nexit 0\n", 0600},
		{"runtime", "#!/bin/sh\nexit 7\n", 0700},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tool")
			if err := os.WriteFile(path, []byte(tt.content), tt.mode); err != nil {
				t.Fatal(err)
			}
			c := Collector{Runner: localexec.ExecRunner{}}
			got := c.version(context.Background(), path, nil)
			if got.Status != target.Unknown {
				t.Fatalf("failed tool status = %s", got.Status)
			}
		})
	}
}

func TestAppUnitActiveObservation(t *testing.T) {
	for _, state := range []string{"active", "inactive", "failed", "", "unexpected"} {
		t.Run(state, func(t *testing.T) {
			f := baseFixture()
			f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
			f.files["/proc/self/status"] = "Uid:\t1001\t1001\t1001\t1001\n"
			dir := "/home/brine/.config/containers/systemd"
			f.dirs[dir] = []fs.DirEntry{fixtureEntry("brine-api.container")}
			f.files[dir+"/brine-api.container"] = "[Container]\nImage=example.test/api:latest\n"
			runner := fakeRunner{"uname -m": "aarch64", "podman --remote=false secret ls --format {{.ID}} {{.Name}}": "", "systemctl --user show --property=Id,ActiveState -- brine-api.service": "Id=brine-api.service\nActiveState=" + state + "\n"}
			s, e := (Collector{FS: f, Runner: runner, IdentityKey: []byte("fixture")}).Collect(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			active := (*s.Apps.Value)[0].UnitActive
			if active == nil {
				t.Fatal("missing measurement")
			}
			if state == "active" || state == "inactive" || state == "failed" {
				if active.Value == nil || *active.Value != (state == "active") {
					t.Fatal(active)
				}
			} else if active.Status != target.Unknown || active.Value != nil {
				t.Fatal(active)
			}
			encoded, e := target.Encode(s)
			if e != nil {
				t.Fatal(e)
			}
			decoded, e := target.Decode(encoded)
			if e != nil || (*decoded.Apps.Value)[0].UnitActive.Status != active.Status {
				t.Fatal(decoded, e)
			}
		})
	}
}

func fixtureCapture(out string, limit int) localexec.Capture {
	capture := localexec.Capture{Stdout: out, Overflow: len(out) > limit}
	if capture.Overflow {
		capture.Stdout = out[:limit]
	}
	return capture
}

func (r fakeRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	out, err := r.RunStdout(ctx, p, args...)
	return fixtureCapture(out, limit), err
}
func (r probeRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	out, err := r.RunStdout(ctx, p, args...)
	return fixtureCapture(out, limit), err
}

func TestIdentityNeedsNoRunnerOrControl(t *testing.T) {
	collector := Collector{FS: baseFixture(), IdentityKey: []byte("fixture-only-key")}
	identity, err := collector.Identity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	collector.Runner = fakeRunner{"uname -m": "aarch64\n", "ss -H -ltnpe": "", "ss -H -lunpe": "", "df -B1 --output=avail /home": "Avail\n42\n"}
	snapshot, err := collector.Collect(t.Context())
	if err != nil || snapshot.Identity != identity {
		t.Fatal("identity extraction changed bytes", err)
	}
	collector.Runner = nil
	collector.StateInventory = func(context.Context) (target.ControlInventory, error) {
		t.Fatal("identity read control state")
		return target.ControlInventory{}, nil
	}
	if got, err := collector.Identity(t.Context()); err != nil || got != identity {
		t.Fatal("identity observed unrelated state", got, err)
	}
}

type batchFakeRunner struct {
	mu             sync.Mutex
	base           fakeRunner
	unitStates     map[string]string
	inspectRecords map[string]string
	execResults    map[string]string
	commands       []string
	systemdCalls   [][]string
	inspectCalls   [][]string
	imageCalls     []string
	blockedUnits   map[string]bool
	blockedNames   map[string]bool
	blockedInvoked int
	onSystemd      func(ctx context.Context, units []string) (string, error, bool)
	onInspect      func(ctx context.Context, names []string) (string, error, bool)
}

func (r *batchFakeRunner) record(cmd string) {
	r.mu.Lock()
	r.commands = append(r.commands, cmd)
	r.mu.Unlock()
}

func (r *batchFakeRunner) countPrefix(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, cmd := range r.commands {
		if strings.HasPrefix(cmd, prefix) {
			n++
		}
	}
	return n
}

func (r *batchFakeRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	full := strings.Join(append([]string{p}, args...), " ")
	r.record(full)
	if p == "systemctl" && len(args) >= 4 && args[0] == "--user" && args[1] == "show" && args[2] == "--property=Id,ActiveState" && args[3] == "--" {
		units := slices.Clone(args[4:])
		r.mu.Lock()
		r.systemdCalls = append(r.systemdCalls, units)
		r.mu.Unlock()
		for _, u := range units {
			if r.blockedUnits[u] {
				r.mu.Lock()
				r.blockedInvoked++
				r.mu.Unlock()
				<-ctx.Done()
				return localexec.Capture{}, ctx.Err()
			}
		}
		if r.onSystemd != nil {
			if out, err, handled := r.onSystemd(ctx, units); handled {
				return fixtureCapture(out, limit), err
			}
		}
		var blocks []string
		for _, u := range units {
			state, ok := r.unitStates[u]
			if !ok {
				state = "inactive"
			}
			blocks = append(blocks, "Id="+u+"\nActiveState="+state)
		}
		return fixtureCapture(strings.Join(blocks, "\n\n")+"\n", limit), nil
	}
	if p == "podman" && len(args) >= 6 && args[0] == "--remote=false" && args[1] == "inspect" && args[2] == "--type" && args[3] == "container" && args[4] == "--format" {
		names := slices.Clone(args[6:])
		r.mu.Lock()
		r.inspectCalls = append(r.inspectCalls, names)
		r.mu.Unlock()
		for _, n := range names {
			if r.blockedNames[n] {
				r.mu.Lock()
				r.blockedInvoked++
				r.mu.Unlock()
				<-ctx.Done()
				return localexec.Capture{}, ctx.Err()
			}
		}
		if r.onInspect != nil {
			if out, err, handled := r.onInspect(ctx, names); handled {
				return fixtureCapture(out, limit), err
			}
		}
		var lines []string
		for _, n := range names {
			rec, ok := r.inspectRecords[n]
			if !ok {
				return fixtureCapture(strings.Join(lines, "\n"), limit), errors.New("no such object: " + n)
			}
			lines = append(lines, rec)
		}
		return fixtureCapture(strings.Join(lines, "\n")+"\n", limit), nil
	}
	out, ok := r.base[full]
	if !ok {
		return localexec.Capture{}, fs.ErrNotExist
	}
	return fixtureCapture(out, limit), nil
}

func (r *batchFakeRunner) Execute(ctx context.Context, cmd localexec.Command) (localexec.Result, error) {
	key := strings.Join(cmd.Args, " ")
	r.record(cmd.Path + " " + key)
	if len(cmd.Args) >= 3 && cmd.Args[0] == "container" {
		r.mu.Lock()
		r.imageCalls = append(r.imageCalls, cmd.Args[2])
		r.mu.Unlock()
		if r.blockedNames[cmd.Args[2]] {
			r.mu.Lock()
			r.blockedInvoked++
			r.mu.Unlock()
			<-ctx.Done()
			return localexec.Result{}, ctx.Err()
		}
	}
	out, ok := r.execResults[key]
	if !ok {
		return localexec.Result{}, &localexec.Error{Kind: localexec.Failed, ExitCode: 1}
	}
	return localexec.Result{Stdout: out}, nil
}

func manyAppFixture(t *testing.T, count int) (fixtureFS, *batchFakeRunner, target.ControlInventory) {
	t.Helper()
	f := baseFixture()
	f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
	f.files["/proc/self/status"] = "Uid:\t1001\t1001\t1001\t1001\n"
	f.files["/var/lib/systemd/linger/brine"] = ""
	dir := "/home/brine/.config/containers/systemd"
	f.dirs[dir] = []fs.DirEntry{}
	planHash := "sha256:" + strings.Repeat("a", 64)
	r := &batchFakeRunner{
		base: fakeRunner{
			"uname -m":                    "aarch64",
			"ss -H -ltnpe":                "",
			"ss -H -lunpe":                "",
			"ip -j addr show":             `[{"addr_info":[{"local":"192.0.2.10"}]}]`,
			"df -B1 --output=avail /home": "Avail\n4294967296\n",
		},
		unitStates:     map[string]string{},
		inspectRecords: map[string]string{},
		execResults:    map[string]string{},
	}
	var secretLines []string
	var psLines []string
	control := target.ControlInventory{Generation: 1}
	for i := range count {
		name := fmt.Sprintf("app-%02d", i)
		port := 20100 + i
		unitFile := name + ".container"
		f.dirs[dir] = append(f.dirs[dir], fixtureEntry(unitFile))
		f.files[dir+"/"+unitFile] = fmt.Sprintf("# Brine-owned plan=%s\n[Container]\nPublishPort=127.0.0.1:%d:8080\n", planHash, port)
		if i%5 == 0 {
			// Inactive app with no container (absent from podman ps --all).
			r.unitStates[name+".service"] = "inactive"
		} else {
			r.unitStates[name+".service"] = "active"
			psLines = append(psLines, fmt.Sprintf(`{"name":"systemd-%s","unit":"%s.service"}`, name, name))
			r.inspectRecords["systemd-"+name] = fmt.Sprintf(`{"name":"systemd-%s","running":true,"unit":"%s.service","network":"pasta","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}`, name, name, port)
		}
		if i < 4 {
			secretLines = append(secretLines,
				fmt.Sprintf("sec-%02d-v1 brine.%s.token.v1", i, name),
				fmt.Sprintf("sec-%02d-v2 brine.%s.token.v2", i, name),
			)
		}
		control.Apps = append(control.Apps, target.ControlApp{Name: name, Status: target.KnownStatus})
	}
	// Add a retired app with no units, no secrets, and independent absence proof.
	control.Apps = append(control.Apps, target.ControlApp{Name: "retired-app", Status: target.Absent, NeverReleased: true})
	r.base["podman --remote=false secret ls --format {{.ID}} {{.Name}}"] = strings.Join(secretLines, "\n") + "\n"
	r.base["podman --remote=false ps --all --format "+containerInventoryFormat] = strings.Join(psLines, "\n") + "\n"
	return f, r, control
}

func TestManyAppBatchingAndSingleMetadataListing(t *testing.T) {
	f, r, control := manyAppFixture(t, 40)
	c := Collector{
		FS:             f,
		Runner:         r,
		IdentityKey:    []byte("fixture"),
		StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
	}
	snap, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r.countPrefix("podman --remote=false secret ls") != 1 {
		t.Fatalf("expected 1 secret listing, got %d", r.countPrefix("podman --remote=false secret ls"))
	}
	if r.countPrefix("podman --remote=false secret inspect") != 0 {
		t.Fatalf("unexpected secret value access: %d calls", r.countPrefix("podman --remote=false secret inspect"))
	}
	if r.countPrefix("podman --remote=false ps --all") != 1 {
		t.Fatalf("expected 1 ps --all listing (reused for runtime and absence), got %d", r.countPrefix("podman --remote=false ps --all"))
	}
	if r.countPrefix("ss -H -ltnpe") != 1 || r.countPrefix("ss -H -lunpe") != 1 {
		t.Fatalf("expected 1 ss call per protocol, got tcp=%d udp=%d", r.countPrefix("ss -H -ltnpe"), r.countPrefix("ss -H -lunpe"))
	}
	// 40 apps -> 2 systemd batches (32 + 8), never 40 per-app calls.
	if len(r.systemdCalls) != 2 || len(r.systemdCalls[0]) != maxBatchCount || len(r.systemdCalls[1]) != 8 {
		t.Fatalf("unexpected systemd batching: %d batches (%v)", len(r.systemdCalls), r.systemdCalls)
	}
	// 32 active apps (8 inactive missing containers skipped!) -> 2 inspect batches of 16 (256 KiB / 16 KiB).
	maxInspectChunk := maxBatchForOutput(maxBatchCount, runtimeOutputLimit, containerOutputLimit)
	if len(r.inspectCalls) != 2 || len(r.inspectCalls[0]) != maxInspectChunk || len(r.inspectCalls[1]) != maxInspectChunk {
		t.Fatalf("unexpected inspect batching: %d batches (lens=%d,%d)", len(r.inspectCalls), len(r.inspectCalls[0]), len(r.inspectCalls[1]))
	}
	appsByName := map[string]target.App{}
	for _, a := range *snap.Apps.Value {
		appsByName[a.Name] = a
	}
	// Check active app facts + dotted secret versions.
	app01 := appsByName["app-01"]
	if app01.UnitActive == nil || !*app01.UnitActive.Value || app01.AllocatedHostPort.Value == nil || *app01.AllocatedHostPort.Value != 20101 {
		t.Fatalf("app-01 facts wrong: %+v", app01)
	}
	if app01.Secrets.Value == nil || len(*app01.Secrets.Value) != 2 || (*app01.Secrets.Value)[0].Name != "brine.app-01.token.v1" || (*app01.Secrets.Value)[1].Name != "brine.app-01.token.v2" {
		t.Fatalf("app-01 secrets wrong: %+v", app01.Secrets)
	}
	// Check inactive app with missing container entered stopped absence join without inspect.
	app00 := appsByName["app-00"]
	if app00.UnitActive == nil || *app00.UnitActive.Value || app00.UDPPublication.Status != target.Absent {
		t.Fatalf("app-00 inactive stopped state wrong: %+v", app00)
	}
	// Check retired app got known-empty secrets and independent absence proof.
	retired := appsByName["retired-app"]
	if retired.Secrets.Status != target.KnownStatus || len(*retired.Secrets.Value) != 0 || retired.Image.Status != target.Absent || retired.AllocatedHostPort.Status != target.Absent {
		t.Fatalf("retired-app absence wrong: %+v", retired)
	}
	// Named plan isolates critical app in its own dedicated chunk.
	r.systemdCalls, r.inspectCalls = nil, nil
	if _, err := c.CollectPlan(t.Context(), "app-01"); err != nil {
		t.Fatal(err)
	}
	if len(r.systemdCalls) < 2 || !slices.Equal(r.systemdCalls[0], []string{"app-01.service"}) {
		t.Fatalf("critical app not isolated in systemd chunk: %v", r.systemdCalls)
	}
	if len(r.inspectCalls) < 2 || !slices.Equal(r.inspectCalls[0], []string{"systemd-app-01"}) {
		t.Fatalf("critical app not isolated in inspect chunk: %v", r.inspectCalls)
	}
}

func TestNamedStatusNeverInvokesBlockedUnrelatedDetailProbe(t *testing.T) {
	f, r, control := manyAppFixture(t, 6)
	r.blockedUnits = map[string]bool{"app-02.service": true, "app-03.service": true}
	r.blockedNames = map[string]bool{"systemd-app-02": true, "systemd-app-03": true}
	c := Collector{
		FS:             f,
		Runner:         r,
		IdentityKey:    []byte("fixture"),
		StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snap, err := c.CollectStatus(ctx, "app-01")
	if err != nil {
		t.Fatal(err)
	}
	if r.blockedInvoked != 0 {
		t.Fatalf("unrelated blocked detail probe invoked %d times", r.blockedInvoked)
	}
	if len(r.systemdCalls) != 1 || !slices.Equal(r.systemdCalls[0], []string{"app-01.service"}) {
		t.Fatalf("expected only app-01 systemd call, got %v", r.systemdCalls)
	}
	if len(r.inspectCalls) != 1 || !slices.Equal(r.inspectCalls[0], []string{"systemd-app-01"}) {
		t.Fatalf("expected only app-01 inspect call, got %v", r.inspectCalls)
	}
	inspectIdx, ssIdx := -1, -1
	for i, cmd := range r.commands {
		if strings.HasPrefix(cmd, "podman --remote=false inspect ") {
			inspectIdx = i
		}
		if ssIdx == -1 && strings.HasPrefix(cmd, "ss -H ") {
			ssIdx = i
		}
	}
	if inspectIdx < 0 || ssIdx < 0 || ssIdx < inspectIdx {
		t.Fatalf("named status should capture ss after selected app direct reads: inspect=%d ss=%d", inspectIdx, ssIdx)
	}
	for _, a := range *snap.Apps.Value {
		if a.Name == "app-01" {
			if a.AllocatedHostPort.Value == nil || *a.AllocatedHostPort.Value != 20101 || a.UnitActive == nil || !*a.UnitActive.Value {
				t.Fatalf("selected app-01 missing facts: %+v", a)
			}
			continue
		}
		if a.AllocatedHostPort.Status != target.Unknown || a.Image.Status != target.Unknown || a.UnitActive != nil {
			t.Fatalf("unrelated app %s fabricated unmeasured facts: %+v", a.Name, a)
		}
	}
	// Whole-host Caddy off-loopback conflict is still refused in CollectStatus.
	r.base["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = `{"admin":{"listen":"0.0.0.0:2019"}}`
	var conflict *ConflictError
	if _, err := c.CollectStatus(ctx, "app-01"); !errors.As(err, &conflict) {
		t.Fatalf("CollectStatus missed off-loopback Caddy conflict: %v", err)
	}
}

func TestBatchRuntimeEdgeCases(t *testing.T) {
	t.Run("reordered_records", func(t *testing.T) {
		f, r, control := manyAppFixture(t, 3)
		r.onSystemd = func(_ context.Context, units []string) (string, error, bool) {
			rev := slices.Clone(units)
			slices.Reverse(rev)
			var blocks []string
			for _, u := range rev {
				blocks = append(blocks, "Id="+u+"\nActiveState="+r.unitStates[u])
			}
			return strings.Join(blocks, "\n\n") + "\n", nil, true
		}
		r.onInspect = func(_ context.Context, names []string) (string, error, bool) {
			rev := slices.Clone(names)
			slices.Reverse(rev)
			var lines []string
			for _, n := range rev {
				lines = append(lines, r.inspectRecords[n])
			}
			return strings.Join(lines, "\n") + "\n", nil, true
		}
		snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range *snap.Apps.Value {
			if a.Name == "app-01" && (a.AllocatedHostPort.Value == nil || *a.AllocatedHostPort.Value != 20101) {
				t.Fatalf("reordered app-01 failed: %+v", a)
			}
			if a.Name == "app-02" && (a.AllocatedHostPort.Value == nil || *a.AllocatedHostPort.Value != 20102) {
				t.Fatalf("reordered app-02 failed: %+v", a)
			}
		}
	})

	t.Run("missing_extra_duplicate_alias_mismatched_label", func(t *testing.T) {
		cases := []struct {
			name      string
			onSystemd func(context.Context, []string) (string, error, bool)
			onInspect func(context.Context, []string) (string, error, bool)
		}{
			{
				name: "missing_systemd_record",
				onSystemd: func(_ context.Context, _ []string) (string, error, bool) {
					return "Id=app-01.service\nActiveState=active\n", nil, true
				},
			},
			{
				name: "extra_unsolicited_systemd_unit",
				onSystemd: func(_ context.Context, _ []string) (string, error, bool) {
					return "Id=app-01.service\nActiveState=active\n\nId=rogue.service\nActiveState=active\n", nil, true
				},
			},
			{
				name: "duplicate_systemd_unit",
				onSystemd: func(_ context.Context, _ []string) (string, error, bool) {
					return "Id=app-01.service\nActiveState=active\n\nId=app-01.service\nActiveState=inactive\n", nil, true
				},
			},
			{
				name: "systemd_unit_alias",
				onSystemd: func(_ context.Context, _ []string) (string, error, bool) {
					return "Id=real-alias-target.service\nActiveState=active\n\nId=app-02.service\nActiveState=active\n", nil, true
				},
			},
			{
				name: "extra_unsolicited_inspect_container",
				onInspect: func(_ context.Context, _ []string) (string, error, bool) {
					return `{"name":"systemd-app-01","running":true,"unit":"app-01.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20101"}]}}` + "\n" +
						`{"name":"systemd-rogue","running":true,"unit":"rogue.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20199"}]}}`, nil, true
				},
			},
			{
				name: "duplicate_inspect_container",
				onInspect: func(_ context.Context, _ []string) (string, error, bool) {
					rec := `{"name":"systemd-app-01","running":true,"unit":"app-01.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20101"}]}}`
					return rec + "\n" + rec, nil, true
				},
			},
			{
				name: "mismatched_unit_label",
				onInspect: func(_ context.Context, _ []string) (string, error, bool) {
					return `{"name":"systemd-app-01","running":true,"unit":"app-01.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20101"}]}}` + "\n" +
						`{"name":"systemd-app-02","running":true,"unit":"wrong.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20102"}]}}`, nil, true
				},
			},
			{
				name: "malformed_inspect_stream",
				onInspect: func(_ context.Context, _ []string) (string, error, bool) {
					return `{"name":"systemd-app-01","running":true,"unit":"app-01.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20101"}]}}` + "\n{truncated", nil, true
				},
			},
			{
				name: "overflowing_inspect_stream",
				onInspect: func(_ context.Context, _ []string) (string, error, bool) {
					return strings.Repeat("x", containerOutputLimit+1), nil, true
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f, r, control := manyAppFixture(t, 3)
				r.onSystemd = tc.onSystemd
				r.onInspect = tc.onInspect
				snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				var app02 target.App
				for _, a := range *snap.Apps.Value {
					if a.Name == "app-02" {
						app02 = a
					}
				}
				if tc.onSystemd != nil && (app02.UnitActive == nil || app02.UnitActive.Status != target.Unknown) {
					if tc.name != "systemd_unit_alias" || app02.UnitActive.Status != target.Unknown {
						t.Fatalf("%s: expected app-02 UnitActive unknown, got %+v", tc.name, app02.UnitActive)
					}
				}
				if tc.onInspect != nil && (app02.AllocatedHostPort.Status != target.Unknown || app02.UDPPublication.Status != target.Unknown) {
					t.Fatalf("%s: expected app-02 publication unknown, got %+v", tc.name, app02)
				}
			})
		}
	})

	t.Run("transition_and_failed_units", func(t *testing.T) {
		f, r, control := manyAppFixture(t, 6)
		r.unitStates["app-00.service"] = "activating"
		r.unitStates["app-01.service"] = "deactivating"
		r.unitStates["app-02.service"] = "failed"
		r.unitStates["app-03.service"] = "maintenance"
		r.unitStates["app-04.service"] = "bogus"
		r.unitStates["app-05.service"] = "inactive"
		r.base["podman --remote=false ps --all --format "+containerInventoryFormat] = ""
		snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range *snap.Apps.Value {
			switch a.Name {
			case "app-00", "app-01", "app-02", "app-03":
				if a.UnitActive == nil || a.UnitActive.Value == nil || *a.UnitActive.Value || a.UDPPublication.Status != target.Unknown {
					t.Fatalf("%s transition/failed state wrong: %+v", a.Name, a)
				}
			case "app-04":
				if a.UnitActive == nil || a.UnitActive.Status != target.Unknown || a.UDPPublication.Status != target.Unknown {
					t.Fatalf("app-04 bogus state wrong: %+v", a)
				}
			case "app-05":
				if a.UnitActive == nil || a.UnitActive.Value == nil || *a.UnitActive.Value || a.UDPPublication.Status != target.Absent {
					t.Fatalf("app-05 inactive absent state wrong: %+v", a)
				}
			}
		}
	})

	t.Run("disappeared_container_partial_stdout_discards_only_failed_chunk", func(t *testing.T) {
		// 45 active apps -> 3 inspect chunks (16 + 16 + 13): chunks 0 and 1 succeed, chunk 2 (13 containers)
		// returns partial stdout + error because app-40 disappeared between ps --all and inspect.
		f, r, control := manyAppFixture(t, 45)
		for i := range 45 {
			name := fmt.Sprintf("app-%02d", i)
			r.unitStates[name+".service"] = "active"
			r.inspectRecords["systemd-"+name] = fmt.Sprintf(`{"name":"systemd-%s","running":true,"unit":"%s.service","network":"pasta","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}`, name, name, 20100+i)
		}
		var ps []string
		for i := range 45 {
			ps = append(ps, fmt.Sprintf(`{"name":"systemd-app-%02d","unit":"app-%02d.service"}`, i, i))
		}
		r.base["podman --remote=false ps --all --format "+containerInventoryFormat] = strings.Join(ps, "\n") + "\n"
		delete(r.inspectRecords, "systemd-app-40") // disappeared between listing and inspect!
		snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Exactly 3 bounded inspect chunks (no per-app retry storm!).
		if len(r.inspectCalls) != 3 {
			t.Fatalf("expected 3 bounded inspect chunks without per-app retries, got %d", len(r.inspectCalls))
		}
		for _, a := range *snap.Apps.Value {
			if !strings.HasPrefix(a.Name, "app-") {
				continue
			}
			if a.Name < "app-32" {
				if a.AllocatedHostPort.Status != target.KnownStatus {
					t.Fatalf("healthy chunk app %s poisoned: %+v", a.Name, a)
				}
			} else if a.AllocatedHostPort.Status != target.Unknown {
				t.Fatalf("failed chunk 2 app %s trusted partial stdout: %+v", a.Name, a)
			}
		}
	})

	t.Run("large_valid_inspect_records_respect_output_budget_without_overflow", func(t *testing.T) {
		// 32 valid active containers each carrying ~10 KiB of unbound image EXPOSE entries
		// (each < 16 KiB runtimeOutputLimit, combined ~320 KiB > 256 KiB containerOutputLimit).
		// Budget-derived chunking must preserve every valid allocation without chunk overflow.
		f, r, control := manyAppFixture(t, 32)
		var exposed strings.Builder
		for port := 10000; port < 10650; port++ {
			fmt.Fprintf(&exposed, `,"%d/tcp":null`, port)
		}
		extra := exposed.String()
		var ps []string
		totalBytes := 0
		for i := range 32 {
			name := fmt.Sprintf("app-%02d", i)
			r.unitStates[name+".service"] = "active"
			ps = append(ps, fmt.Sprintf(`{"name":"systemd-%s","unit":"%s.service"}`, name, name))
			rec := fmt.Sprintf(`{"name":"systemd-%s","running":true,"unit":"%s.service","network":"pasta","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]%s}}`, name, name, 20100+i, extra)
			if len(rec) >= runtimeOutputLimit {
				t.Fatalf("single fixture record %d exceeds per-record cap %d", len(rec), runtimeOutputLimit)
			}
			totalBytes += len(rec) + 1
			r.inspectRecords["systemd-"+name] = rec
		}
		if totalBytes <= containerOutputLimit {
			t.Fatalf("combined fixture size %d did not exceed aggregate cap %d", totalBytes, containerOutputLimit)
		}
		r.base["podman --remote=false ps --all --format "+containerInventoryFormat] = strings.Join(ps, "\n") + "\n"
		snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(r.inspectCalls) != 2 || len(r.inspectCalls[0]) != 16 || len(r.inspectCalls[1]) != 16 {
			t.Fatalf("expected 2 chunks of 16, got %d chunks: %v", len(r.inspectCalls), r.inspectCalls)
		}
		seen := 0
		for _, a := range *snap.Apps.Value {
			if !strings.HasPrefix(a.Name, "app-") {
				continue
			}
			if a.AllocatedHostPort.Status != target.KnownStatus || a.AllocatedHostPort.Value == nil {
				t.Fatalf("valid allocation dropped for %s: %+v", a.Name, a)
			}
			seen++
		}
		if seen != 32 {
			t.Fatalf("verified %d apps, want 32", seen)
		}
	})

	t.Run("canceled_probe_and_malformed_secret_metadata", func(t *testing.T) {
		for _, badSecrets := range []string{
			"sec-1 brine.bad_format\n",
			"sec-1 brine.app-01.token.v01\n",
			"sec-dup brine.app-01.token.v1\nsec-dup brine.app-01.token.v2\n",
			"sec-1 brine.app-01.token.v1\nsec-2 brine.app-01.token.v1\n",
		} {
			f, r, control := manyAppFixture(t, 4)
			r.base["podman --remote=false secret ls --format {{.ID}} {{.Name}}"] = badSecrets
			snap, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}).Collect(t.Context())
			if err != nil || snap.Apps.Status != target.Unknown {
				t.Fatalf("malformed brine secret %q not rejected globally: status=%s err=%v", badSecrets, snap.Apps.Status, err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f, r, _ := manyAppFixture(t, 2)
		if _, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture")}).Collect(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled collection did not return canceled error: %v", err)
		}
	})
}
