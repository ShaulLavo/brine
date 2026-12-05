//go:build linux && smoke

package smoke

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/pelletier/go-toml/v2"
)

// Versity's S3 gateway v1.11.0 on linux/amd64, pinned by digest. It honors
// If-None-Match on PUT, which Brine's create-only restore points require.
const objectStoreImage = "versity/versitygw@sha256:8319a530d08d537426e2f855bae5280709795dc73a3f0c347973ef915d6343c5"

// objectStoreName resolves to the runner's loopback inside each VM.
const objectStoreName = "smoke-s3.test"

const (
	backupBucket = "brine-smoke"
	backupRegion = "us-east-1"
	backupPrefix = "smoke"
)

// objectStore is the backup destination. Its keys are per-run throwaway
// values handed to Brine as an externally issued credentials packet.
type objectStore struct {
	port           string
	access, secret string
	client         *minio.Client
}

func (s objectStore) endpoint() string {
	return "https://" + objectStoreName + ":" + s.port
}

// startObjectStore runs the gateway with TLS from ca and creates the bucket.
// The keys reach the container through a private env file, never a command
// line that a failure message could print.
func startObjectStore(t *testing.T, dir, run string, ca authority) objectStore {
	t.Helper()
	certs := filepath.Join(dir, "s3-certs")
	// #nosec G301 -- The gateway container reads its bind-mounted certificates as another user.
	if err := os.Mkdir(certs, 0o755); err != nil {
		t.Fatal(err)
	}
	ca.issue(t, objectStoreName).write(t, certs, "s3")
	s := objectStore{access: "smoke" + randomHex(t, 8), secret: randomHex(t, 20)}
	recordSecret(t, []byte(s.access))
	recordSecret(t, []byte(s.secret))
	env := filepath.Join(dir, "s3.env")
	writeFile(t, env, []byte("ROOT_ACCESS_KEY="+s.access+"\nROOT_SECRET_KEY="+s.secret+"\n"), 0o600)
	address := runContainer(t, run, "s3", "7070", "--env-file", env, "-v", certs+":/certs:ro",
		objectStoreImage, "--cert", "/certs/s3.crt", "--key", "/certs/s3.key", "posix", "/tmp")
	_, s.port, _ = net.SplitHostPort(address)
	client, err := minio.New(objectStoreName+":"+s.port, &minio.Options{
		Creds:        credentials.NewStaticV4(s.access, s.secret, ""),
		Secure:       true,
		Region:       backupRegion,
		BucketLookup: minio.BucketLookupPath,
		Transport:    loopbackTransport(address, ca),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.client = client
	s.createBucket(t)
	return s
}

// createBucket retries within one phase deadline while the gateway starts.
func (s objectStore) createBucket(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var err error
	for ctx.Err() == nil {
		if err = s.client.MakeBucket(ctx, backupBucket, minio.MakeBucketOptions{Region: backupRegion}); err == nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	t.Fatalf("object store at %s not ready within a minute: %v", s.endpoint(), err)
}

// credentialsPacket is the JSON `brine deploy --backup-credentials` reads.
func (s objectStore) credentialsPacket(t *testing.T) []byte {
	t.Helper()
	packet, err := json.Marshal(map[string]string{"access_key_id": s.access, "secret_access_key": s.secret})
	if err != nil {
		t.Fatal(err)
	}
	return packet
}

// backups lists the replicated objects under the destination's base prefix.
func (s objectStore) backups(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var keys []string
	for object := range s.client.ListObjects(ctx, backupBucket, minio.ListObjectsOptions{Prefix: backupPrefix + "/", Recursive: true}) {
		if object.Err != nil {
			t.Fatalf("list backups: %v", object.Err)
		}
		keys = append(keys, object.Key)
	}
	return keys
}

// destroyBackups deletes every replicated object, as a lost bucket would.
func (s objectStore) destroyBackups(t *testing.T) int {
	t.Helper()
	keys := s.backups(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, key := range keys {
		if err := s.client.RemoveObject(ctx, backupBucket, key, minio.RemoveObjectOptions{}); err != nil {
			t.Fatalf("remove %s: %v", key, err)
		}
	}
	return len(keys)
}

// dataPolicy is the operator's part of a persistent deploy: the data root,
// the destination and its retention evidence, and initialization bounds. It
// edits the parsed policy, since Brine rewrites the file in its own layout.
func (s objectStore) dataPolicy(t *testing.T, current string) []byte {
	t.Helper()
	var policy map[string]any
	if err := toml.Unmarshal([]byte(current), &policy); err != nil {
		t.Fatalf("operator policy: %v\n%s", err, current)
	}
	// The guest clock may trail the runner's, so evidence is dated a minute back.
	verified := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	policy["persistent_roots"] = []string{dataRoot}
	policy["backup_destinations"] = []map[string]any{{
		"reference": "primary", "endpoint": s.endpoint(), "region": backupRegion, "bucket": backupBucket,
		"base_prefix": backupPrefix, "path_style": true, "credential_ref": "smoke-s3",
	}}
	policy["backup_retention"] = []map[string]any{{
		"destination": "primary", "endpoint": s.endpoint(), "bucket": backupBucket, "base_prefix": backupPrefix,
		"verification_id": randomHex(t, 16), "verified_at": verified, "freshness_seconds": 86400, "no_object_expiration": true,
	}}
	policy["data_initialization"] = map[string]any{
		"max_backup_age_seconds": 300, "max_restore_test_age_seconds": 300, "recovery_window_seconds": 86400,
	}
	out, err := toml.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
