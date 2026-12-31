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

const domain = "fixture.smoke.localhost"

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

func TestSmoke(t *testing.T) {
	binary := requireEnv(t, "BRINE_SMOKE_BINARY")
	baseline := requireEnv(t, "BRINE_SMOKE_BASELINE")
	fault := requireEnv(t, "BRINE_SMOKE_FAULT_BINARY")
	archive := requireEnv(t, "BRINE_SMOKE_BASELINE_ARCHIVE")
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
	backupCA := newAuthority(t, "brine smoke backup CA", backupName, 0)
	// Caddy signs its own intermediate under this root for the .localhost sites.
	caddyCA := newAuthority(t, "brine smoke Caddy local CA", "localhost", 1)
	publicReg := startRegistry(t, root, runID, "public", registryCA, false)
	privateReg := startRegistry(t, root, runID, "private", registryCA, true)
	backups := startBackupStore(t, backupCA)
	v1 := publicReg.pushFixture(t, buildFixture(t, root, "v1"), "v1")
	v2 := privateReg.pushFixture(t, buildFixture(t, root, "v2"), "v2")

	deployVM, undoVM := newVM(t, root, "smoke-deploy"), newVM(t, root, "smoke-undo")
	e := env{
		binary:          binary,
		baseline:        baseline,
		baselineArchive: archive,
		fault:           fault,
		sshConfig:       writeSSHConfig(t, root, adminKey, deployVM, undoVM),
		guest:           guestConfig{image: image, adminKey: strings.TrimSpace(string(adminPublic)), trusted: []authority{registryCA, backupCA, caddyCA}},
		deployKey:       filepath.Join(root, "deploy.pub"),
		caddyCA:         caddyCA,
		publicRegistry:  publicReg,
		privateRegistry: privateReg,
		backups:         backups,
		v1:              v1,
		v2:              v2,
	}
	t.Run("vms", func(t *testing.T) {
		t.Run("deploy", func(t *testing.T) { deployLegs(t, e, deployVM) })
		t.Run("undo", func(t *testing.T) { undoLegs(t, e, undoVM) })
	})
}

// env is what every VM's legs share.
type env struct {
	binary, baseline, fault, sshConfig, deployKey string
	// baselineArchive is the Debian archive time the baseline can enroll with.
	baselineArchive string
	guest           guestConfig
	caddyCA         authority
	publicRegistry  registry
	privateRegistry registry
	backups         backupStore
	v1, v2          string
}

// deployLegs enrolls one VM with the release baseline and deploys the
// fixture anonymously, upgrades the host in place to the binary under test,
// verifies private registry login, deploys, changes and rolls back the
// stateless fixture, and then deploys a persistent SQLite app backed by
// Litestream and checks its upgrade fence, live replication, restore prepare,
// isolated restore test and lost-backup detection.
func deployLegs(t *testing.T, e env, guest *vm) {
	t.Parallel()
	source := buildSource(t, e.binary)
	baseline := newClient(t, e.baseline, e.sshConfig, guest)
	c := newClient(t, e.binary, e.sshConfig, guest)
	config := e.guest
	config.archive = e.baselineArchive
	specs := filepath.Join(guest.dir, "specs")
	if err := os.Mkdir(specs, 0o700); err != nil {
		t.Fatal(err)
	}
	owner := t
	persistentWant := fixtureReply{Version: "v2", Message: "persistent"}
	var restorePoint string
	runLegs(t, []leg{
		{"boot", func(t *testing.T) { guest.boot(t, owner, config) }},
		{"enroll-baseline", func(t *testing.T) { enroll(t, baseline, e.deployKey) }},
		{"trust-caddy-ca", func(t *testing.T) { seedCaddyCA(t, guest, e.caddyCA) }},
		{"permissions", func(t *testing.T) { allow(t, baseline, e.publicRegistry, domain) }},
		deployLeg(baseline, specs, "deploy-v1", e.v1, fixtureReply{"v1", "first"}),
		{"refuse-baseline-host", func(t *testing.T) { refuseOtherBuild(t, c) }},
		{"reconcile-installed", func(t *testing.T) { reconcileInstalled(t, c) }},
		{"rollback-to-baseline", func(t *testing.T) { rollBackToBaseline(t, c, e.fault, fixtureReply{"v1", "first"}) }},
		{"upgrade", func(t *testing.T) { upgradeWhileFenced(t, c, source, fixtureReply{"v1", "first"}) }},
		{"upgrade-again", func(t *testing.T) { upgradeAgain(t, c, source) }},
		{"permissions-private", func(t *testing.T) { allow(t, c, e.privateRegistry, persistentDomain) }},
		{"plan-without-login", func(t *testing.T) { planWithoutLogin(t, c, specs, e.v2) }},
		{"registry-login", func(t *testing.T) { registryLogin(t, c, e.privateRegistry) }},
		deployLeg(c, specs, "deploy-v2-image", e.v2, fixtureReply{"v2", "first"}),
		deployLeg(c, specs, "deploy-v2-config", e.v2, fixtureReply{"v2", "second"}),
		{"rollback", func(t *testing.T) { rollback(t, c, fixtureReply{"v2", "first"}) }},
		{"persistent-policy", func(t *testing.T) { configurePersistentHost(t, guest, e.backups) }},
		{"deploy-persistent", func(t *testing.T) { deployPersistent(t, c, specs, e.v2, e.backups, persistentWant) }},
		{"write-persistent", func(t *testing.T) { writePersistentNotes(t, guest, persistentWant) }},
		{"fence-persistent", func(t *testing.T) {
			fencePersistentDuringUpgrade(t, c, e.fault, fixtureReply{"v2", "first"}, persistentWant)
		}},
		{"persistent-survived", func(t *testing.T) { verifyPersistentSurvived(t, guest, persistentWant) }},
		{"restore-test", func(t *testing.T) { restoreTestPersistent(t, c) }},
		{"restore-prepare", func(t *testing.T) { restorePoint = quiescePersistent(t, c) }},
		{"restore-detects-lost-backup", func(t *testing.T) { restoreDetectsLostBackup(t, c, e.backups, restorePoint) }},
	})
}

// undoLegs enrolls a fully updated VM no deploy has touched and undoes the
// enrollment.
func undoLegs(t *testing.T, e env, guest *vm) {
	t.Parallel()
	c := newClient(t, e.binary, e.sshConfig, guest)
	owner := t
	runLegs(t, []leg{
		{"boot", func(t *testing.T) { guest.boot(t, owner, e.guest) }},
		{"enroll", func(t *testing.T) { enroll(t, c, e.deployKey) }},
		// Undo must also remove a stored login, which lives in /etc/brine.
		{"registry-login", func(t *testing.T) { registryLogin(t, c, e.privateRegistry) }},
		{"undo", func(t *testing.T) { undo(t, c) }},
	})
}

func allow(t *testing.T, c client, reg registry, domains ...string) {
	args := []string{"permissions", "plan", "--admin", c.admin, "--allow-registry", reg.repository()}
	for _, d := range domains {
		args = append(args, "--allow-domain", d)
	}
	plan := c.json(t, 5*time.Minute, args...)
	applied := c.json(t, 5*time.Minute, "permissions", "apply", "--admin", c.admin, "--plan-id", field(t, plan, "plan", "id"), "--idempotency-key", idempotencyKey(t))
	if state := field(t, applied, "operation", "state"); state != "succeeded" {
		t.Fatalf("permissions operation %s", state)
	}
}

// planWithoutLogin proves the registry refuses anonymous reads through Brine
// itself: planning a private image with no stored login names the remedy.
func planWithoutLogin(t *testing.T, c client, specs, image string) {
	path := filepath.Join(specs, "no-login.toml")
	writeFile(t, path, fixtureSpec(image, "first"), 0o600)
	if code := c.refusal(t, 5*time.Minute, "plan", path); code != "registry_credentials_required" {
		t.Fatalf("plan without a registry login failed with %q, want registry_credentials_required", code)
	}
}

// registryLogin stores the smoke registry's login on the guest. The password
// goes on stdin and must not come back in any output.
func registryLogin(t *testing.T, c client, reg registry) {
	data := c.jsonInput(t, 5*time.Minute, []byte(reg.password+"\n"), "registry-login", reg.host(), "--username", reg.username, "--admin", c.admin)
	if field(t, data, "registry") != reg.host() || data["changed"] != true {
		t.Fatalf("registry login result %v", data)
	}
	stored := c.guest.mustRoot(t, "stat -c '%U:%G %a %h' /etc/brine/registry-auth.json")
	if strings.TrimSpace(stored) != "root:brine 640 1" {
		t.Fatalf("registry auth file is %q, want root:brine 640 1", stored)
	}
	if out, err := c.guest.root(t, time.Minute, "runuser -u brine -- cat /etc/brine/registry-auth.json > /dev/null"); err != nil {
		t.Fatalf("runner cannot read the registry auth file: %v\n%s", err, out)
	}
	if out, err := c.guest.root(t, time.Minute, "runuser -u brine -- sh -c ': >> /etc/brine/registry-auth.json'"); err == nil {
		t.Fatalf("runner can write the registry auth file\n%s", out)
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
	if out, err := c.guest.root(t, time.Minute, "test ! -e /etc/brine"); err != nil {
		t.Fatalf("undo left /etc/brine behind: %v\n%s", err, out)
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
	guest.mustRootSecret(t, "install the Caddy CA certificate", "umask 022 && cat > "+dir+"/root.crt", ca.certPEM)
	guest.mustRootSecret(t, "install the Caddy CA key", "umask 077 && cat > "+dir+"/root.key", ca.keyPEM)
	guest.mustRoot(t, "chown -R caddy:caddy /var/lib/caddy/.local")
}

type fixtureReply struct {
	Version string `json:"version"`
	Message string `json:"message"`
}

// probe fetches the stateless fixture app through Caddy on the guest,
// verifying TLS against the guest's trust store, and checks which image and
// configuration answer.
func probe(t *testing.T, guest *vm, want fixtureReply) {
	t.Helper()
	probeDomain(t, guest, domain, want)
}

func probeDomain(t *testing.T, guest *vm, host string, want fixtureReply) {
	t.Helper()
	out := guest.mustRoot(t, "curl -fsS --max-time 10 --resolve "+host+":443:127.0.0.1 https://"+host+"/")
	var got fixtureReply
	if err := json.Unmarshal([]byte(out), &got); err != nil || got != want {
		t.Fatalf("app at %s answered %q, want %+v", host, out, want)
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
