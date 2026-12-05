//go:build linux && smoke

package smoke

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// runContainer starts a labelled runner-side container that the guests reach
// through QEMU's 10.0.2.2 host alias. On failure its log is kept as an
// artifact; the container and its anonymous volumes always go with the test.
// It returns the Docker-chosen 127.0.0.1 address for the container's port.
func runContainer(t *testing.T, run, role, port string, args ...string) string {
	t.Helper()
	container := "brine-smoke-" + role + "-" + run
	docker(t, append([]string{"run", "-d", "--name", container, "--label", "brine-smoke-run=" + run, "-p", "127.0.0.1::" + port}, args...)...)
	t.Cleanup(func() {
		if t.Failed() {
			saveArtifact(t, role+".log", containerLog(container))
		}
		// Removal has its own cap, so a slow log read cannot leave the container.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// #nosec G204 G702 -- Removes the container this test started, by its generated name.
		_ = exec.CommandContext(ctx, "docker", "rm", "-fv", container).Run()
	})
	address := strings.TrimSpace(docker(t, "port", container, port+"/tcp"))
	if _, _, err := net.SplitHostPort(address); err != nil {
		t.Fatalf("%s port %q: %v", role, address, err)
	}
	return address
}

// containerLog reads the tail of a container's log under its own cap.
func containerLog(container string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// #nosec G204 G702 -- Reads the log of a container this test started.
	out, _ := exec.CommandContext(ctx, "docker", "logs", "--tail", "500", container).CombinedOutput()
	return out
}

// loopbackTransport names a service as the guests do, verifies it against ca
// and dials its published loopback address.
func loopbackTransport(address string, ca authority) *http.Transport {
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
	}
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
