//go:build linux && smoke

// Package smoke enrolls and deploys to disposable Debian 13 VMs with a real
// Brine binary. Run it through scripts/smoke-vm.sh, which checks /dev/kvm,
// fetches and verifies the pinned base image, and cleans up after a kill.
package smoke

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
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
	image := requireEnv(t, "BRINE_SMOKE_IMAGE")
	runID := os.Getenv("BRINE_SMOKE_RUN")
	if runID == "" {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		runID = hex.EncodeToString(b)
	}
	root := t.TempDir()
	adminKey := filepath.Join(root, "admin")
	keygen(t, adminKey, "brine-smoke-admin")
	keygen(t, filepath.Join(root, "deploy"), "brine-smoke-deploy")
	adminPublic, err := os.ReadFile(adminKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	registryCA := newAuthority(t, "brine smoke registry CA", registryName, 0)
	// Caddy signs its own intermediate under this root for the .localhost sites.
	caddyCA := newAuthority(t, "brine smoke Caddy local CA", "localhost", 1)
	reg := startRegistry(t, root, runID, registryCA)
	v1 := reg.pushFixture(t, buildFixture(t, root, "v1"), "v1")
	v2 := reg.pushFixture(t, buildFixture(t, root, "v2"), "v2")

	deployVM, undoVM := newVM(t, root, "smoke-deploy"), newVM(t, root, "smoke-undo")
	sshConfig := writeSSHConfig(t, root, adminKey, deployVM, undoVM)
	guest := guestConfig{image: image, adminKey: strings.TrimSpace(string(adminPublic)), trusted: []authority{registryCA, caddyCA}}
	deployKey := filepath.Join(root, "deploy.pub")

	t.Run("vms", func(t *testing.T) {
		t.Run("deploy", func(t *testing.T) {
			t.Parallel()
			// Slice D enrolls with the release baseline here and adds the
			// upgrade leg to the PR binary right after the first deploy.
			c := newClient(t, binary, sshConfig, deployVM)
			specs := filepath.Join(deployVM.dir, "specs")
			if err := os.Mkdir(specs, 0o700); err != nil {
				t.Fatal(err)
			}
			deploy := func(name, image, message string, want fixtureReply) leg {
				return leg{name, func(t *testing.T) {
					path := filepath.Join(specs, name+".toml")
					writeFile(t, path, fixtureSpec(image, message), 0o600)
					c.json(t, 15*time.Minute, "deploy", path, "--yes")
					probe(t, deployVM, want)
				}}
			}
			runLegs(t, []leg{
				{"boot", func(leg *testing.T) { deployVM.boot(leg, t, guest) }},
				{"enroll", func(t *testing.T) { enroll(t, c, deployKey) }},
				{"trust-caddy-ca", func(t *testing.T) { seedCaddyCA(t, deployVM, caddyCA) }},
				{"permissions", func(t *testing.T) {
					plan := c.json(t, 5*time.Minute, "permissions", "plan", "--admin", c.admin, "--allow-domain", domain, "--allow-registry", reg.repository())
					applied := c.json(t, 5*time.Minute, "permissions", "apply", "--admin", c.admin, "--plan-id", field(t, plan, "plan", "id"), "--idempotency-key", idempotencyKey(t))
					if state := field(t, applied, "operation", "state"); state != "succeeded" {
						t.Fatalf("permissions operation %s", state)
					}
				}},
				deploy("deploy-v1", v1, "first", fixtureReply{"v1", "first"}),
				deploy("deploy-v2-image", v2, "first", fixtureReply{"v2", "first"}),
				deploy("deploy-v2-config", v2, "second", fixtureReply{"v2", "second"}),
				{"rollback", func(t *testing.T) {
					plan := c.json(t, 5*time.Minute, "rollback", "fixture")
					accepted := c.json(t, 5*time.Minute, "apply", field(t, plan, "plan_id"), "--idempotency-key", idempotencyKey(t))
					if state := c.await(t, field(t, accepted, "operation_id")); state != "succeeded" {
						t.Fatalf("rollback operation %s", state)
					}
					probe(t, deployVM, fixtureReply{"v2", "first"})
				}},
			})
		})
		// Undo needs a host no deploy has touched, so it gets its own VM.
		t.Run("undo", func(t *testing.T) {
			t.Parallel()
			c := newClient(t, binary, sshConfig, undoVM)
			runLegs(t, []leg{
				{"boot", func(leg *testing.T) { undoVM.boot(leg, t, guest) }},
				{"enroll", func(t *testing.T) { enroll(t, c, deployKey) }},
				{"undo", func(t *testing.T) {
					out := c.enroll(t, "--undo")
					if !strings.Contains(out, "Enrollment removed and runner absence verified.") {
						t.Fatalf("undo did not verify removal:\n%s", out)
					}
					if out, err := undoVM.root(t, time.Minute, "getent passwd brine"); err == nil {
						t.Fatalf("runner account still present: %s", out)
					}
					if _, err := os.Stat(filepath.Join(c.home, ".config", "brine", "targets", c.target+".json")); !os.IsNotExist(err) {
						t.Fatalf("target config still present: %v", err)
					}
				}},
			})
		})
	})
}

func enroll(t *testing.T, c client, deployKey string) {
	out := c.enroll(t, "--deploy-key", deployKey, "--host-binary", c.binary)
	if !strings.Contains(out, "Enrolled and verified") {
		t.Fatalf("enrollment did not verify:\n%s", out)
	}
}

// seedCaddyCA gives Caddy a local CA the guest already trusts, before its first
// .localhost site, so routed health checks verify TLS normally.
func seedCaddyCA(t *testing.T, guest *vm, ca authority) {
	dir := "/var/lib/caddy/.local/share/caddy/pki/authorities/local"
	guest.mustRoot(t, fmt.Sprintf(`set -eu
d=%s
test ! -e "$d/root.crt" || { echo "Caddy already created its local CA" >&2; exit 1; }
install -d -m 0700 "$d"
echo %s | base64 -d > "$d/root.crt"
echo %s | base64 -d > "$d/root.key"
chmod 0600 "$d/root.key"
chown -R caddy:caddy /var/lib/caddy/.local`, dir, base64.StdEncoding.EncodeToString(ca.certPEM), base64.StdEncoding.EncodeToString(ca.keyPEM)))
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
