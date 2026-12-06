//go:build linux && smoke

package smoke

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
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
	backupName            = "smoke-backups.test"
	backupBucket          = "smoke-backups"
	backupPrefix          = "brine"
	persistentApp         = "persistent"
	persistentDomain      = "persistent.smoke.localhost"
	persistentRoot        = "/srv/brine-data"
	persistentMarker      = "smoke-v1"
	persistentNotesWrites = 3
)

type backupStore struct {
	port      string
	accessKey string
	secretKey string
	bucket    string
	store     *memoryS3
}

func (b backupStore) endpoint() string {
	return "https://" + backupName + ":" + b.port
}

// backups lists the replicated objects under the destination's base prefix.
func (b backupStore) backups() []string {
	prefix := backupPrefix + "/"
	b.store.mu.Lock()
	defer b.store.mu.Unlock()
	keys := make([]string, 0, len(b.store.objects))
	for key := range b.store.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// destroyBackups deletes every replicated object, as a lost bucket would.
func (b backupStore) destroyBackups() int {
	prefix := backupPrefix + "/"
	b.store.mu.Lock()
	defer b.store.mu.Unlock()
	removed := 0
	for key := range b.store.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		delete(b.store.objects, key)
		removed++
	}
	return removed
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
// loopback for persistent SQLite initialization, Litestream replication and
// restore verification.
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
	accessKey := "smokeaccess" + randomSecret(t)[:12]
	recordSecret(t, []byte(accessKey))
	return backupStore{
		port:      port,
		accessKey: accessKey,
		secretKey: randomSecret(t),
		bucket:    backupBucket,
		store:     store,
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

func parseMaxKeys(raw string) int {
	if raw == "" {
		return 1000
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 0 {
		return 1000
	}
	return parsed
}

func (s *memoryS3) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	maxKeys := parseMaxKeys(r.URL.Query().Get("max-keys"))
	entries := s.listEntries(prefix, maxKeys)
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

func (s *memoryS3) listEntries(prefix string, maxKeys int) []listBucketEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	return entries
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
	kept, replacedRoot := replacePersistentRoot(current)
	if !replacedRoot {
		t.Fatalf("operator policy did not contain persistent_roots = []:\n%s", current)
	}
	// The guest clock may trail the runner's, so evidence is dated a minute back.
	verifiedAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	updated := strings.Join(kept, "\n") + fmt.Sprintf(`
[data_initialization]
max_backup_age_seconds = 300
max_restore_test_age_seconds = 300
recovery_window_seconds = 86400

[[backup_destinations]]
reference = "primary"
endpoint = %q
region = "auto"
bucket = %q
base_prefix = %q
path_style = true
credential_ref = "primary"

[[backup_retention]]
destination = "primary"
endpoint = %q
bucket = %q
base_prefix = %q
verification_id = "11111111111111111111111111111111"
verified_at = %q
freshness_seconds = 86400
no_object_expiration = true
`, b.endpoint(), b.bucket, backupPrefix, b.endpoint(), b.bucket, backupPrefix, verifiedAt)
	guest.mustRootSecret(t, "update operator policy for persistent app",
		"umask 022 && cat > /etc/ssh/brine/operator-policy.toml.next && chown root:root /etc/ssh/brine/operator-policy.toml.next && chmod 0644 /etc/ssh/brine/operator-policy.toml.next && mv /etc/ssh/brine/operator-policy.toml.next /etc/ssh/brine/operator-policy.toml",
		[]byte(updated))
}

func replacePersistentRoot(policy string) ([]string, bool) {
	var kept []string
	replacedRoot := false
	for _, line := range strings.Split(policy, "\n") {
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
	return kept, replacedRoot
}

// deployPersistent deploys a real SQLite-backed app whose Quadlet unit carries
// ExecStartPre writer-permit and writer-attempt gates and replicates through
// Litestream to the in-process S3 backup store.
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
	probePersistent(t, c.guest, want, 0)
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
sync_interval = "10s"
schema = "db/main.sql"
marker = %q

[[restore_invariants]]
kind = "row_count"
database = "main"
table = "notes"
count = %d
`, persistentApp, image, persistentDomain, message, persistentRoot, persistentMarker, persistentNotesWrites)
}

type persistentReply struct {
	Version string `json:"version"`
	Message string `json:"message"`
	Notes   *int64 `json:"notes"`
}

func probePersistent(t *testing.T, guest *vm, want fixtureReply, wantNotes int64) {
	t.Helper()
	out := guest.mustRoot(t, "curl -fsS --max-time 10 --resolve "+persistentDomain+":443:127.0.0.1 https://"+persistentDomain+"/")
	var got persistentReply
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Version != want.Version || got.Message != want.Message || got.Notes == nil || *got.Notes != wantNotes {
		t.Fatalf("persistent app at %s answered %q, want %+v with %d notes", persistentDomain, out, want, wantNotes)
	}
}

// writePersistentNotes writes rows to the persistent SQLite app over HTTPS so
// Litestream replicates real data to the backup store.
func writePersistentNotes(t *testing.T, guest *vm, want fixtureReply) {
	t.Helper()
	for range persistentNotesWrites {
		guest.mustRoot(t, "curl -fsS --max-time 10 -X POST --resolve "+persistentDomain+":443:127.0.0.1 https://"+persistentDomain+"/")
	}
	probePersistent(t, guest, want, persistentNotesWrites)
}

// verifyPersistentSurvived checks that the persistent app, its SQLite rows and
// its Litestream replica survived the upgrade fence and restart.
func verifyPersistentSurvived(t *testing.T, guest *vm, want fixtureReply) {
	t.Helper()
	probePersistent(t, guest, want, persistentNotesWrites)
	units := activeReplicas(t, guest)
	if len(units) != 1 || !strings.HasPrefix(units[0], "brine-litestream-") {
		t.Fatalf("want one active replica unit, got %q", units)
	}
}

// restoreTestPersistent runs Brine's isolated restore test until Litestream
// has uploaded every written row. The declared row_count invariant fails until
// then. Every attempt shares the phase's budget.
func restoreTestPersistent(t *testing.T, c client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	var receipt map[string]any
	attempts := 0
	err := within(ctx, 10*time.Second, func(ctx context.Context) error {
		attempts++
		data, failure := c.try(ctx, "restore", "test", persistentApp, "--database", "main")
		if failure != nil {
			return errors.New(failure.report)
		}
		receipt = data
		return nil
	})
	if err != nil {
		t.Fatalf("restore test never passed:\n%v\n%s", err, c.diagnose(t, err.Error()))
	}
	t.Logf("restore test passed on attempt %d: %v", attempts, receipt)
	checkRestoreReceipt(t, receipt)
}

func checkRestoreReceipt(t *testing.T, receipt map[string]any) {
	t.Helper()
	expected := map[string]string{
		"integrity_check": "passed",
		"invariant_check": "passed",
		"schema.marker":   persistentMarker,
	}
	for path, want := range expected {
		if got := field(t, receipt, strings.Split(path, ".")...); got != want {
			t.Errorf("restore receipt %s = %q, want %q", path, got, want)
		}
	}
}

// quiescePersistent stops the running persistent Podman app and its Litestream
// replica through `brine restore prepare`, returning the prepared restore point
// so no replica upload or app write can race the lost-backup check that follows.
func quiescePersistent(t *testing.T, c client) string {
	t.Helper()
	receipt := c.json(t, 10*time.Minute, "restore", "prepare", persistentApp, "--database", "main")
	if units := activeReplicas(t, c.guest); len(units) != 0 {
		t.Fatalf("replica units still active after preparation: %q", units)
	}
	assertPersistentWriterStopped(t, c.guest)
	return field(t, receipt, "preparation_id")
}

func assertPersistentWriterStopped(t *testing.T, g *vm) {
	t.Helper()
	out, err := runnerSystemctl(t, g, "show", "-p", "ActiveState,SubState,MainPID", persistentApp+".service")
	if err != nil {
		t.Fatalf("inspect %s.service after restore prepare: %v\n%s", persistentApp, err, out)
	}
	props := parseSystemdKeyValues(string(out))
	if props["ActiveState"] == "active" || props["ActiveState"] == "activating" || props["MainPID"] != "0" {
		t.Fatalf("persistent writer unit still running after restore prepare: %v\n%s", props, out)
	}
	cmd := fmt.Sprintf(`cd /home/brine && uid=$(id -u brine) && runuser -u brine -- env XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" podman ps --filter name=systemd-%s --format '{{.ID}}'`, persistentApp)
	running := strings.TrimSpace(g.mustRoot(t, cmd))
	if running != "" {
		t.Fatalf("persistent writer container still running after restore prepare: %q", running)
	}
}

func parseSystemdKeyValues(raw string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			props[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return props
}

// restoreDetectsLostBackup is the restore test's positive control. The restore
// test of the prepared point passes, then every backup object is deleted from
// the in-process S3 store, and the same test must fail closed with
// restore_test_failed and a structured restore_point diagnostic cause.
func restoreDetectsLostBackup(t *testing.T, c client, b backupStore, point string) {
	t.Helper()
	cmd := []string{"restore", "test", persistentApp, "--database", "main", "--point", point}
	checkRestoreReceipt(t, c.json(t, 3*time.Minute, cmd...))
	removed := b.destroyBackups()
	if removed == 0 {
		t.Fatal("the backup store held no backup objects to remove")
	}
	if left := b.backups(); len(left) != 0 {
		t.Fatalf("%d backup objects remain after deletion: %q", len(left), left)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	_, failure := c.try(ctx, cmd...)
	if failure == nil {
		t.Fatal("restore test passed with every backup object deleted")
	}
	reason, _ := failure.details["reason"].(string)
	if failure.code != "restore_test_failed" || failure.details["check"] != "restore_point" || reason == "" {
		t.Fatalf("want restore_test_failed with check=restore_point and non-empty reason, got %q %v:\n%s\n%s",
			failure.code, failure.details, failure.report, c.operationReport(failure.report))
	}
	t.Logf("with %d backup objects deleted, the restore test reported %v", removed, failure.details)
}

func activeReplicas(t *testing.T, g *vm) []string {
	t.Helper()
	out, err := runnerSystemctl(t, g, "list-units", "--state=active", "--no-legend", "--plain", "'brine-litestream-*'")
	if err != nil {
		t.Fatalf("list active replica units: %v\n%s", err, out)
	}
	var units []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		units = append(units, fields[0])
	}
	return units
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
