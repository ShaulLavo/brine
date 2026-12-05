//go:build linux && smoke

package smoke

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The CNCF distribution registry, pinned by digest (registry:2 on linux/amd64).
const registryImage = "registry@sha256:29172d09b5bc18e830ee72cb587f969766f6305b479daacab52575e1bbc27469"

// registryName resolves to the runner's loopback inside each VM, where QEMU's
// user network maps 10.0.2.2 to the host.
const registryName = "smoke-registry.test"

type registry struct {
	port   int
	client *http.Client
}

func (r registry) repository() string {
	return registryName + ":" + strconv.Itoa(r.port) + "/smoke"
}

// startRegistry runs a TLS registry on 127.0.0.1 with a certificate from ca.
// The container carries the run label so scripts/smoke-vm.sh can remove it
// even if this process is killed.
func startRegistry(t *testing.T, dir, run string, ca authority) registry {
	t.Helper()
	certs := filepath.Join(dir, "registry-certs")
	if err := os.Mkdir(certs, 0o755); err != nil {
		t.Fatal(err)
	}
	ca.issue(t, registryName).write(t, certs, "registry")
	port := freePort(t)
	name := "brine-smoke-registry-" + run
	docker(t, "run", "-d", "--name", name, "--label", "brine-smoke-run="+run,
		"-p", "127.0.0.1:"+strconv.Itoa(port)+":5000", "-v", certs+":/certs:ro",
		"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt", "-e", "REGISTRY_HTTP_TLS_KEY=/certs/registry.key",
		"-e", "REGISTRY_HTTP_DEBUG_ADDR=", registryImage)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	// A hang cap, not a speed check: a loaded host can starve the registry.
	client := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: registryName},
	}}
	r := registry{port: port, client: client}
	deadline := time.Now().Add(time.Minute)
	for {
		response, err := client.Get(r.url("/v2/"))
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return r
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("registry did not answer: %v", err)
		}
		time.Sleep(time.Second)
	}
}

func (r registry) url(path string) string {
	return "https://127.0.0.1:" + strconv.Itoa(r.port) + path
}

// pushFixture assembles a single-layer image holding the fixture binary and
// pushes it under tag. It returns the image reference pinned by digest.
func (r registry) pushFixture(t *testing.T, binary, tag string) string {
	t.Helper()
	program, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	var layer bytes.Buffer
	archive := tar.NewWriter(&layer)
	header := &tar.Header{Name: "fixture", Mode: 0o755, Size: int64(len(program)), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg}
	if err = archive.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err = archive.Write(program); err != nil {
		t.Fatal(err)
	}
	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	zip := gzip.NewWriter(&compressed)
	if _, err = zip.Write(layer.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err = zip.Close(); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{
		"architecture": "amd64",
		"os":           "linux",
		"config":       map[string]any{"Entrypoint": []string{"/fixture"}, "User": "65532:65532", "ExposedPorts": map[string]any{"8080/tcp": map[string]any{}}},
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{digest(layer.Bytes())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.pushBlob(t, config)
	r.pushBlob(t, compressed.Bytes())
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.docker.distribution.manifest.v2+json",
		"config":        map[string]any{"mediaType": "application/vnd.docker.container.image.v1+json", "size": len(config), "digest": digest(config)},
		"layers":        []any{map[string]any{"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip", "size": compressed.Len(), "digest": digest(compressed.Bytes())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPut, r.url("/v2/smoke/fixture/manifests/"+tag), bytes.NewReader(manifest))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
	r.expect(t, request, http.StatusCreated)
	return r.repository() + "/fixture@" + digest(manifest)
}

func (r registry) pushBlob(t *testing.T, blob []byte) {
	t.Helper()
	start, err := http.NewRequest(http.MethodPost, r.url("/v2/smoke/fixture/blobs/uploads/"), nil)
	if err != nil {
		t.Fatal(err)
	}
	location := r.expect(t, start, http.StatusAccepted).Get("Location")
	upload, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	query := upload.Query()
	query.Set("digest", digest(blob))
	upload.RawQuery = query.Encode()
	upload.Scheme, upload.Host = "https", "127.0.0.1:"+strconv.Itoa(r.port)
	put, err := http.NewRequest(http.MethodPut, upload.String(), bytes.NewReader(blob))
	if err != nil {
		t.Fatal(err)
	}
	put.Header.Set("Content-Type", "application/octet-stream")
	r.expect(t, put, http.StatusCreated)
}

func (r registry) expect(t *testing.T, request *http.Request, status int) http.Header {
	t.Helper()
	response, err := r.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode != status {
		t.Fatalf("%s %s: %s %s", request.Method, request.URL.Path, response.Status, body)
	}
	return response.Header
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func docker(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func buildFixture(t *testing.T, dir, version string) string {
	t.Helper()
	out := filepath.Join(dir, "fixture-"+version)
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", fmt.Sprintf("-s -w -X main.version=%s", version), "-o", out, "./testdata/fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	return out
}
