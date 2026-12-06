//go:build linux && smoke

package smoke

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"golang.org/x/crypto/bcrypt"
)

// The CNCF distribution registry 3.1.3 on linux/amd64, pinned by digest.
const registryImage = "registry@sha256:29172d09b5bc18e830ee72cb587f969766f6305b479daacab52575e1bbc27469"

// registryName resolves to the runner's loopback inside each VM, where QEMU's
// user network maps 10.0.2.2 to the host.
const registryName = "smoke-registry.test"

const (
	registryReady = time.Minute
	// A hang cap, not a speed check: a loaded host can starve the registry.
	pushCap = 5 * time.Minute
)

type registry struct {
	// address is the published 127.0.0.1:port the guests reach as registryName.
	address   string
	port      string
	transport *http.Transport
	// The registry refuses anonymous reads; Brine pulls with this login.
	username, password string
}

func (r registry) host() string { return registryName + ":" + r.port }

func (r registry) repository() string {
	return r.host() + "/smoke"
}

// startRegistry runs a TLS registry on a Docker-chosen loopback port with a
// certificate from ca. When requireAuth is true it requires an htpasswd login
// for every read and write, so post-upgrade deploy legs prove Brine plans and
// pulls private images. When requireAuth is false it allows anonymous pulls
// for the baseline v0.1.77 deploy, which predates registry-login. The
// container carries the run label so scripts/smoke-vm.sh can remove it, and
// its volume, if this process is killed.
func startRegistry(t *testing.T, dir, run, label string, ca authority, requireAuth bool) registry {
	t.Helper()
	certs := filepath.Join(dir, "registry-certs-"+label)
	// #nosec G301 -- The registry container reads its bind-mounted certificates as another user.
	if err := os.Mkdir(certs, 0o755); err != nil {
		t.Fatal(err)
	}
	ca.issue(t, registryName).write(t, certs, "registry")
	container := "brine-smoke-registry-" + label + "-" + run
	args := []string{"run", "-d", "--name", container, "--label", "brine-smoke-run=" + run,
		"-p", "127.0.0.1::5000", "-v", certs + ":/certs:ro",
		"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt", "-e", "REGISTRY_HTTP_TLS_KEY=/certs/registry.key",
		"-e", "REGISTRY_HTTP_DEBUG_ADDR="}
	var username, password string
	if requireAuth {
		username, password = configureRegistryAuth(t, certs)
		args = append(args,
			"-e", "REGISTRY_AUTH=htpasswd", "-e", "REGISTRY_AUTH_HTPASSWD_REALM=brine-smoke", "-e", "REGISTRY_AUTH_HTPASSWD_PATH=/certs/htpasswd")
	}
	args = append(args, registryImage)
	docker(t, args...)
	t.Cleanup(func() { cleanupRegistryContainer(t, container, label) })
	address := strings.TrimSpace(docker(t, "port", container, "5000/tcp"))
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("registry port %q: %v", address, err)
	}
	transport := loopbackTransport(address, ca)
	r := registry{address: address, port: port, transport: transport, username: username, password: password}
	r.waitReady(t)
	if requireAuth {
		r.verifyAuthRequired(t)
	}
	return r
}

func configureRegistryAuth(t *testing.T, certs string) (string, string) {
	t.Helper()
	username, password := "smoke", randomSecret(t)
	// Brine stores registry credentials in Podman's auth.json as base64(user:pass).
	recordSecret(t, []byte(base64.StdEncoding.EncodeToString([]byte(username+":"+password))))
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G306 -- The registry container reads the bcrypt hash as another user; it is not the password.
	writeFile(t, filepath.Join(certs, "htpasswd"), fmt.Appendf(nil, "%s:%s\n", username, hash), 0o644)
	return username, password
}

func cleanupRegistryContainer(t *testing.T, container, label string) {
	if t.Failed() {
		saveArtifact(t, "registry-"+label+".log", containerLog(container))
	}
	// A hang cap, so a stuck Docker CLI cannot block the rest of teardown.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// #nosec G204 G702 -- Removes the container this test started, by its generated name.
	_ = exec.CommandContext(ctx, "docker", "rm", "-fv", container).Run()
}

func containerLog(container string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// #nosec G204 G702 -- Reads the log of a container this test started.
	out, _ := exec.CommandContext(ctx, "docker", "logs", "--tail", "500", container).CombinedOutput()
	return out
}

func loopbackTransport(address string, ca authority) *http.Transport {
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	// Requests name the service as the guests do and dial the published port.
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
	}
}

func (r registry) verifyAuthRequired(t *testing.T) {
	t.Helper()
	status, err := r.ping(context.Background(), &http.Client{Transport: r.transport}, false)
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("registry answered an anonymous read with %d (%v), want 401", status, err)
	}
}

// waitReady polls /v2/ within one phase deadline and reports the last answer.
func (r registry) waitReady(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), registryReady)
	defer cancel()
	client := &http.Client{Transport: r.transport}
	last := "no answer"
	for ctx.Err() == nil {
		status, err := r.ping(ctx, client, r.username != "")
		if status == http.StatusOK {
			return
		}
		last = fmt.Sprintf("status %d", status)
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	t.Fatalf("registry at %s not ready within %s: %s", r.address, registryReady, last)
}

func (r registry) ping(ctx context.Context, client *http.Client, login bool) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+r.host()+"/v2/", nil)
	if err != nil {
		return 0, err
	}
	if login {
		request.SetBasicAuth(r.username, r.password)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return response.StatusCode, nil
}

// pushFixture pushes a single-layer image holding the fixture binary under
// tag and returns its reference pinned by digest.
func (r registry) pushFixture(t *testing.T, binary, tag string) string {
	t.Helper()
	image, err := fixtureImage(binary)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewTag(r.repository() + "/fixture:" + tag)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushCap)
	defer cancel()
	options := []remote.Option{remote.WithContext(ctx), remote.WithTransport(r.transport)}
	if r.username != "" {
		options = append(options, remote.WithAuth(&authn.Basic{Username: r.username, Password: r.password}))
	}
	if err = remote.Write(ref, image, options...); err != nil {
		t.Fatalf("push %s: %v", ref, err)
	}
	digest, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return ref.Context().Digest(digest.String()).String()
}

// randomSecret returns a fresh secret for one run and registers it for the
// evidence leak scan.
func randomSecret(t *testing.T) string {
	t.Helper()
	secret := randomHex(t, 24)
	recordSecret(t, []byte(secret))
	return secret
}

func fixtureImage(binary string) (v1.Image, error) {
	// #nosec G304 -- Reads the fixture binary this test just built.
	program, err := os.ReadFile(binary)
	if err != nil {
		return nil, err
	}
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	// The layer holds one executable; library helpers write mode 0.
	if err = w.WriteHeader(&tar.Header{Name: "fixture", Mode: 0o755, Size: int64(len(program)), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err = w.Write(program); err != nil {
		return nil, err
	}
	if err = w.Close(); err != nil {
		return nil, err
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	})
	if err != nil {
		return nil, err
	}
	image, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		return nil, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, err
	}
	config = config.DeepCopy()
	config.Architecture, config.OS = "amd64", "linux"
	config.Config = v1.Config{Entrypoint: []string{"/fixture"}, User: "65532:65532", ExposedPorts: map[string]struct{}{"8080/tcp": {}}}
	return mutate.ConfigFile(image, config)
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	// #nosec G204 G702 -- Runs the docker CLI with typed arguments from this harness.
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker %s: %v\n%s%s", strings.Join(args, " "), err, stdout.Bytes(), stderr.Bytes())
	}
	return stdout.String()
}

func buildFixture(t *testing.T, dir, version string) string {
	t.Helper()
	out := filepath.Join(dir, "fixture-"+version)
	// #nosec G204 -- Builds the in-tree fixture with typed arguments.
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", fmt.Sprintf("-s -w -X main.version=%s", version), "-o", out, "./fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	return out
}
