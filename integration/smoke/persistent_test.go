//go:build linux && smoke

package smoke

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	backupName       = "smoke-backups.test"
	backupBucket     = "smoke-backups"
	persistentApp    = "persistent"
	persistentDomain = "persistent.smoke.localhost"
	persistentRoot   = "/srv/brine-data"
)

type backupStore struct {
	port      string
	accessKey string
	secretKey string
	bucket    string
}

func (b backupStore) endpoint() string {
	return "https://" + backupName + ":" + b.port
}

type s3Object struct {
	data    []byte
	etag    string
	modTime time.Time
}

type memoryS3 struct {
	bucket  string
	mu      sync.Mutex
	objects map[string]s3Object
}

// startBackupStore runs an in-process HTTPS S3-compatible object store on
// loopback for persistent SQLite initialization and Litestream replication.
func startBackupStore(t *testing.T, ca authority) backupStore {
	t.Helper()
	leaf := ca.issue(t, backupName)
	cert, err := tls.X509KeyPair(leaf.certPEM, leaf.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryS3{bucket: backupBucket, objects: map[string]s3Object{}}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler:           store,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return backupStore{
		port:      port,
		accessKey: "smokeaccess" + randomSecret(t)[:12],
		secretKey: randomSecret(t),
		bucket:    backupBucket,
	}
}

func (s *memoryS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != s.bucket {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" && r.Method == http.MethodGet {
		s.handleList(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.handlePut(w, r, key)
	case http.MethodGet, http.MethodHead:
		s.handleGet(w, r, key)
	case http.MethodDelete:
		s.handleDelete(w, key)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type listBucketResult struct {
	XMLName     xml.Name          `xml:"ListBucketResult"`
	Xmlns       string            `xml:"xmlns,attr"`
	Name        string            `xml:"Name"`
	Prefix      string            `xml:"Prefix"`
	KeyCount    int               `xml:"KeyCount"`
	MaxKeys     int               `xml:"MaxKeys"`
	IsTruncated bool              `xml:"IsTruncated"`
	Contents    []listBucketEntry `xml:"Contents"`
}

type listBucketEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int    `xml:"Size"`
}

func (s *memoryS3) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	maxKeys := 1000
	if raw := r.URL.Query().Get("max-keys"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			maxKeys = parsed
		}
	}
	s.mu.Lock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if len(keys) > maxKeys {
		keys = keys[:maxKeys]
	}
	entries := make([]listBucketEntry, 0, len(keys))
	for _, k := range keys {
		obj := s.objects[k]
		entries = append(entries, listBucketEntry{
			Key:          k,
			LastModified: obj.modTime.UTC().Format("2006-01-02T15:04:05.000Z"),
			ETag:         obj.etag,
			Size:         len(obj.data),
		})
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	result := listBucketResult{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:     s.bucket,
		Prefix:   prefix,
		KeyCount: len(entries),
		MaxKeys:  maxKeys,
		Contents: entries,
	}
	_ = xml.NewEncoder(w).Encode(result)
}

func (s *memoryS3) handlePut(w http.ResponseWriter, r *http.Request, key string) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(data)
	obj := s3Object{
		data:    data,
		etag:    fmt.Sprintf(`"%x"`, sum[:16]),
		modTime: time.Now().UTC(),
	}
	s.mu.Lock()
	_, exists := s.objects[key]
	if r.Header.Get("If-None-Match") == "*" && exists {
		s.mu.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	s.objects[key] = obj
	s.mu.Unlock()
	w.Header().Set("ETag", obj.etag)
	w.WriteHeader(http.StatusOK)
}

func (s *memoryS3) handleGet(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	obj, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("ETag", obj.etag)
	http.ServeContent(w, r, "", obj.modTime, bytes.NewReader(obj.data))
}

func (s *memoryS3) handleDelete(w http.ResponseWriter, key string) {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func writeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

// configurePersistentHost creates the runner-owned persistent data root and
// adds the smoke backup destination and initialization bounds to the host's
// operator policy.
func configurePersistentHost(t *testing.T, guest *vm, b backupStore) {
	t.Helper()
	guest.mustRoot(t, fmt.Sprintf("install -d -m 0700 -o brine -g brine %s", persistentRoot))
	current := guest.mustRoot(t, "cat /etc/ssh/brine/operator-policy.toml")
	var kept []string
	replacedRoot := false
	for _, line := range strings.Split(current, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "backup_destinations = []" || trimmed == "backup_retention = []" {
			continue
		}
		if trimmed == "persistent_roots = []" {
			kept = append(kept, fmt.Sprintf("persistent_roots = [%q]", persistentRoot))
			replacedRoot = true
			continue
		}
		kept = append(kept, line)
	}
	if !replacedRoot {
		t.Fatalf("operator policy did not contain persistent_roots = []:\n%s", current)
	}
	updated := strings.Join(kept, "\n") + fmt.Sprintf(`
[data_initialization]
max_backup_age_seconds = 300
max_restore_test_age_seconds = 300
recovery_window_seconds = 3600

[[backup_destinations]]
reference = "primary"
endpoint = %q
region = "auto"
bucket = %q
base_prefix = "brine"
path_style = true
credential_ref = "primary"

[[backup_retention]]
destination = "primary"
endpoint = %q
bucket = %q
base_prefix = "brine"
verification_id = "11111111111111111111111111111111"
verified_at = %q
freshness_seconds = 3600
no_object_expiration = true
`, b.endpoint(), b.bucket, b.endpoint(), b.bucket, time.Now().UTC().Format(time.RFC3339))
	guest.mustRootSecret(t, "update operator policy for persistent app",
		"umask 022 && cat > /etc/ssh/brine/operator-policy.toml.next && chown root:root /etc/ssh/brine/operator-policy.toml.next && chmod 0644 /etc/ssh/brine/operator-policy.toml.next && mv /etc/ssh/brine/operator-policy.toml.next /etc/ssh/brine/operator-policy.toml",
		[]byte(updated))
}

// deployPersistent deploys a real SQLite-backed app whose Quadlet unit carries
// ExecStartPre writer-permit and writer-attempt gates.
func deployPersistent(t *testing.T, c client, specs, image string, b backupStore, want fixtureReply) {
	t.Helper()
	appDir := filepath.Join(specs, persistentApp)
	if err := os.MkdirAll(filepath.Join(appDir, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(appDir, "db", "main.sql"), []byte("CREATE TABLE notes (\n\tid INTEGER PRIMARY KEY,\n\tbody TEXT NOT NULL\n);\n"), 0o600)
	specPath := filepath.Join(appDir, "brine.toml")
	writeFile(t, specPath, persistentFixtureSpec(image, want.Message), 0o600)
	credsPath := filepath.Join(specs, "persistent-backup-credentials.json")
	creds := fmt.Sprintf(`{"access_key_id":%q,"secret_access_key":%q}`, b.accessKey, b.secretKey)
	writeFile(t, credsPath, []byte(creds), 0o600)
	c.json(t, 10*time.Minute, "deploy", specPath, "--backup-credentials", credsPath, "--yes")
	probeDomain(t, c.guest, persistentDomain, want)
}

func persistentFixtureSpec(image, message string) []byte {
	return fmt.Appendf(nil, `schema_version = 1
name = %q
image = %q
container_port = 8080
domains = [%q]

[runtime]
uid = 65532
gid = 65532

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

[[databases]]
name = "main"
persistent_root = %q
mount_path = "/data"
filename = "app.db"
backup_destination = "primary"
schema = "db/main.sql"
marker = "smoke-v1"
`, persistentApp, image, persistentDomain, message, persistentRoot)
}

// runnerSystemctl runs systemctl --user for the enrolled brine runner on guest.
func runnerSystemctl(t *testing.T, g *vm, args ...string) ([]byte, error) {
	t.Helper()
	cmd := `uid=$(id -u brine) && runuser -u brine -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" systemctl --user ` + strings.Join(args, " ")
	return g.root(t, 2*time.Minute, cmd)
}

// startPersistent clears the failed/start-limit state left by the fenced
// restart attempt, then starts the persistent app explicitly through Brine
// after the upgrade fence reopens and verifies it answers healthy over HTTPS.
func startPersistent(t *testing.T, c client, want fixtureReply) {
	t.Helper()
	if out, err := runnerSystemctl(t, c.guest, "reset-failed", persistentApp+".service"); err != nil {
		t.Fatalf("reset-failed %s.service: %v\n%s", persistentApp, err, out)
	}
	plan := c.json(t, 5*time.Minute, "start", persistentApp)
	accepted := c.json(t, 5*time.Minute, "apply", field(t, plan, "plan_id"), "--idempotency-key", idempotencyKey(t))
	opID := field(t, accepted, "operation_id")
	if state := c.await(t, opID); state != "succeeded" {
		status, _ := c.guest.root(t, time.Minute, "journalctl --no-pager -n 80 -o short-iso")
		unit, _ := runnerSystemctl(t, c.guest, "status", "--no-pager", persistentApp+".service")
		_, opOut, _, _ := c.run(time.Minute, nil, "status", "--operation", opID)
		t.Fatalf("start persistent operation %s\noperation:\n%s\nunit:\n%s\njournal:\n%s", state, opOut, unit, status)
	}
	probeDomain(t, c.guest, persistentDomain, want)
}
