//go:build linux && smoke

// Package smoke enrolls and deploys to disposable Debian 13 VMs with a real
// Brine binary. Run it through scripts/smoke-vm.sh, which checks /dev/kvm,
// fetches and verifies the pinned base image, and cleans up after a kill.
package smoke

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	domain      = "fixture.smoke.localhost"
	notesDomain = "notes.smoke.localhost"
	// dataRoot is the operator's persistent root for app databases.
	dataRoot = "/srv/brine-data"
	// notesWrites is how many rows the notes legs write and restore.
	notesWrites = 3
)

type leg struct {
	name string
	run  func(t *testing.T)
}

// runLegs runs dependent steps in order and stops at the first failure, so
// each leg reports its own duration.
func runLegs(t *testing.T, legs []leg) {
	for _, l := range legs {
		if !t.Run(l.name, l.run) {
			t.FailNow()
		}
	}
}

// chain runs dependent legs as one group. A failed group does not stop its
// independent siblings, so one run can report several separate failures.
func chain(t *testing.T, name string, legs []leg) bool {
	return t.Run(name, func(t *testing.T) { runLegs(t, legs) })
}

func TestSmoke(t *testing.T) {
	binary := requireEnv(t, "BRINE_SMOKE_BINARY")
	image := requireEnv(t, "BRINE_SMOKE_IMAGE")
	runID := os.Getenv("BRINE_SMOKE_RUN")
	if runID == "" {
		runID = randomHex(t, 4)
	}
	root := t.TempDir()
	adminKey := filepath.Join(root, "admin")
	keygen(t, adminKey, "brine-smoke-admin")
	keygen(t, filepath.Join(root, "deploy"), "brine-smoke-deploy")
	// #nosec G304 -- Reads the public key this test just generated.
	adminPublic, err := os.ReadFile(adminKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	registryCA := newAuthority(t, "brine smoke registry CA", registryName, 0)
	// Caddy signs its own intermediate under this root for the .localhost sites.
	caddyCA := newAuthority(t, "brine smoke Caddy local CA", "localhost", 1)
	storeCA := newAuthority(t, "brine smoke object store CA", objectStoreName, 0)
	reg := startRegistry(t, root, runID, registryCA)
	store := startObjectStore(t, root, runID, storeCA)
	v1 := reg.pushFixture(t, buildFixture(t, root, "v1"), "v1")
	v2 := reg.pushFixture(t, buildFixture(t, root, "v2"), "v2")

	deployVM, undoVM := newVM(t, root, "smoke-deploy"), newVM(t, root, "smoke-undo")
	e := env{
		binary:    binary,
		sshConfig: writeSSHConfig(t, root, adminKey, deployVM, undoVM),
		guest:     guestConfig{image: image, adminKey: strings.TrimSpace(string(adminPublic)), trusted: []authority{registryCA, caddyCA, storeCA}},
		deployKey: filepath.Join(root, "deploy.pub"),
		caddyCA:   caddyCA,
		registry:  reg,
		store:     store,
		v1:        v1,
		v2:        v2,
	}
	t.Run("vms", func(t *testing.T) {
		t.Run("deploy", func(t *testing.T) { deployLegs(t, e, deployVM) })
		t.Run("undo", func(t *testing.T) { undoLegs(t, e, undoVM) })
	})
}

// env is what every VM's legs share.
type env struct {
	binary, sshConfig, deployKey string
	guest                        guestConfig
	caddyCA                      authority
	registry                     registry
	store                        objectStore
	v1, v2                       string
}

// deployLegs enrolls one VM and gives it the operator's data policy. The
// persistent notes app then deploys, writes and passes a restore test, and
// keeps running while the stateless fixture deploys, changes and rolls back.
// Slice D enrolls with the release baseline here and adds the upgrade leg to
// the PR binary right after the first deploy.
func deployLegs(t *testing.T, e env, guest *vm) {
	t.Parallel()
	c := newClient(t, e.binary, e.sshConfig, guest)
	specs := filepath.Join(guest.dir, "specs")
	if err := os.MkdirAll(filepath.Join(specs, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	owner := t
	runLegs(t, []leg{
		{"boot", func(t *testing.T) { guest.boot(t, owner, e.guest) }},
		{"enroll", func(t *testing.T) { enroll(t, c, e.deployKey) }},
		{"trust-caddy-ca", func(t *testing.T) { seedCaddyCA(t, guest, e.caddyCA) }},
		{"permissions", func(t *testing.T) { allow(t, c, e.registry) }},
		{"data-policy", func(t *testing.T) { installDataPolicy(t, guest, e.store) }},
	})
	notes := chain(t, "notes", []leg{
		{"deploy", func(t *testing.T) { deployNotes(t, c, e, specs) }},
		{"write", func(t *testing.T) { writeNotes(t, guest) }},
		{"restore-test", func(t *testing.T) { restoreNotes(t, c) }},
	})
	chain(t, "fixture", []leg{
		deployLeg(c, specs, "deploy-v1", e.v1, fixtureReply{"v1", "first"}),
		deployLeg(c, specs, "deploy-v2-image", e.v2, fixtureReply{"v2", "first"}),
		deployLeg(c, specs, "deploy-v2-config", e.v2, fixtureReply{"v2", "second"}),
		{"rollback", func(t *testing.T) { rollback(t, c, fixtureReply{"v2", "first"}) }},
	})
	if !notes {
		return
	}
	var point string
	chain(t, "notes-after", []leg{
		{"survived", func(t *testing.T) { notesSurvived(t, guest) }},
		{"quiesce", func(t *testing.T) { point = quiesceNotes(t, c) }},
		{"restore-detects-lost-backup", func(t *testing.T) { restoreDetectsLoss(t, c, e.store, point) }},
	})
}

// undoLegs enrolls a VM no deploy has touched and undoes the enrollment.
func undoLegs(t *testing.T, e env, guest *vm) {
	t.Parallel()
	c := newClient(t, e.binary, e.sshConfig, guest)
	owner := t
	runLegs(t, []leg{
		{"boot", func(t *testing.T) { guest.boot(t, owner, e.guest) }},
		{"enroll", func(t *testing.T) { enroll(t, c, e.deployKey) }},
		{"undo", func(t *testing.T) { undo(t, c) }},
	})
}

func allow(t *testing.T, c client, reg registry) {
	plan := c.json(t, 5*time.Minute, "permissions", "plan", "--admin", c.admin, "--allow-domain", domain, "--allow-domain", notesDomain, "--allow-registry", reg.repository())
	applied := c.json(t, 5*time.Minute, "permissions", "apply", "--admin", c.admin, "--plan-id", field(t, plan, "plan", "id"), "--idempotency-key", idempotencyKey(t))
	if state := field(t, applied, "operation", "state"); state != "succeeded" {
		t.Fatalf("permissions operation %s", state)
	}
}

// deployLeg deploys the fixture with want.Message and checks what answers.
func deployLeg(c client, specs, name, image string, want fixtureReply) leg {
	return leg{name, func(t *testing.T) {
		path := filepath.Join(specs, name+".toml")
		writeFile(t, path, fixtureSpec(image, want.Message), 0o600)
		c.json(t, 10*time.Minute, "deploy", path, "--yes")
		probe(t, c.guest, want)
	}}
}

func rollback(t *testing.T, c client, want fixtureReply) {
	plan := c.json(t, 5*time.Minute, "rollback", "fixture")
	accepted := c.json(t, 5*time.Minute, "apply", field(t, plan, "plan_id"), "--idempotency-key", idempotencyKey(t))
	if state := c.await(t, field(t, accepted, "operation_id")); state != "succeeded" {
		t.Fatalf("rollback operation %s", state)
	}
	probe(t, c.guest, want)
}

func undo(t *testing.T, c client) {
	out := c.enroll(t, "--undo")
	if !strings.Contains(out, "Enrollment removed and runner absence verified.") {
		t.Fatalf("undo did not verify removal:\n%s", out)
	}
	if out, err := c.guest.root(t, time.Minute, "getent passwd brine"); err == nil {
		t.Fatalf("runner account still present: %s", out)
	}
	if _, err := os.Stat(filepath.Join(c.home, ".config", "brine", "targets", c.target+".json")); !os.IsNotExist(err) {
		t.Fatalf("target config still present: %v", err)
	}
}

func enroll(t *testing.T, c client, deployKey string) {
	out := c.enroll(t, "--deploy-key", deployKey, "--host-binary", c.binary)
	if !strings.Contains(out, "Enrolled and verified") {
		t.Fatalf("enrollment did not verify:\n%s", out)
	}
}

// seedCaddyCA gives Caddy a local CA the guest already trusts, before its first
// .localhost site, so routed health checks verify TLS normally. The key goes
// over stdin and never appears in a command line or a failure message.
func seedCaddyCA(t *testing.T, guest *vm, ca authority) {
	dir := "/var/lib/caddy/.local/share/caddy/pki/authorities/local"
	guest.mustRoot(t, fmt.Sprintf(`set -eu
d=%s
test ! -e "$d/root.crt" || { echo "Caddy already created its local CA" >&2; exit 1; }
install -d -m 0700 "$d"`, dir))
	guest.mustRootInput(t, "install the Caddy CA certificate", "umask 022 && cat > "+dir+"/root.crt", ca.certPEM)
	guest.mustRootInput(t, "install the Caddy CA key", "umask 077 && cat > "+dir+"/root.key", ca.keyPEM)
	guest.mustRoot(t, "chown -R caddy:caddy /var/lib/caddy/.local")
}

type fixtureReply struct {
	Version string `json:"version"`
	Message string `json:"message"`
}

// probe fetches the app through Caddy on the guest, verifying TLS against
// the guest's trust store, and checks which image and configuration answer.
func probe(t *testing.T, guest *vm, want fixtureReply) {
	t.Helper()
	out := guest.mustRoot(t, "curl -fsS --max-time 10 --resolve "+domain+":443:127.0.0.1 https://"+domain+"/")
	var got fixtureReply
	if err := json.Unmarshal([]byte(out), &got); err != nil || got != want {
		t.Fatalf("app answered %q, want %+v", out, want)
	}
}

func fixtureSpec(image, message string) []byte {
	return fmt.Appendf(nil, `schema_version = 1
name = "fixture"
image = %q
container_port = 8080
domains = [%q]

[health]
path = "/healthz"
expected_status = 200
startup_deadline_seconds = 120
timeout_seconds = 3

[resources]
memory_mb = 128
pids_limit = 64

[environment]
FIXTURE_MESSAGE = %q
`, image, domain, message)
}

func requireEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s is required; run scripts/smoke-vm.sh", name)
	}
	return value
}
