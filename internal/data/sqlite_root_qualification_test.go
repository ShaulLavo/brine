package data

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func sqliteRootCodecFixture() SQLiteRootQualification {
	now := time.Now().UTC()
	root := RootEvidence{Root: "/srv/brine-data", Device: 7, Inode: 8, Filesystem: "xfs", POSIXLocks: true, DurableRename: true, FreeBytes: 100, FreeInodes: 10, ObservedAt: now}
	mapping := MappingEvidence{Runtime: RuntimeIdentity{UID: 10001, GID: 10001}, RunnerUID: 1000, RunnerGID: 1000, Root: root.Root, Device: 7, Image: MappingProbeImage, KeepID: true, PrivateModes: true, HostReadWrite: true, ContainerReadWrite: true, ObservedAt: now}
	rootLocation := SQLiteRootLocation{Device: 7, Inode: 8, MountID: 9, UID: 1000, GID: 1000, Mode: 0700}
	directory := rootLocation
	directory.Inode = 10
	rootKey := sqliteFileIdentityFixture()
	directoryKey := rootKey
	directoryKey.HandleHex = "110203040506070800000000"
	o := SQLiteRootObservation{BootID: "11111111-2222-3333-4444-555555555555", Root: root, Mapping: mapping, RootLocation: rootLocation, RootKey: rootKey, Directory: directory, DirectoryKey: directoryKey, CapturedAt: now}
	hash := strings.Repeat("a", 64)
	return SQLiteRootQualification{OperationID: "operation", ProbeIntentSequence: 3, ProbeIntentSHA256: hash, PlanID: "sha256:" + hash, Requester: "fixture", App: "example", TargetSHA256: hash, PolicyHash: "sha256:" + hash, DesiredHash: "sha256:" + hash, DatabaseID: DatabaseID(strings.Repeat("a", 32)), IncarnationID: AppIncarnationID(strings.Repeat("b", 32)), AllocationSHA256: hash, Origin: "allocation", Observation: o}
}
func TestSQLiteRootQualificationCanonicalBoundedCodec(t *testing.T) {
	q := sqliteRootCodecFixture()
	raw, err := q.CanonicalBytes()
	if err != nil || len(raw) > SQLiteRootQualificationLimit {
		t.Fatal(err)
	}
	got, err := DecodeSQLiteRootQualification(raw)
	if err != nil || got.Observation.RootKey != q.Observation.RootKey {
		t.Fatal(err)
	}
	canonical, err := got.CanonicalBytes()
	if err != nil || !bytes.Equal(raw, canonical) {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{append([]byte(" "), raw...), append(raw, []byte("\n")...), []byte(`{"unexpected":true}`), bytes.Repeat([]byte("x"), SQLiteRootQualificationLimit+1)} {
		if _, err = DecodeSQLiteRootQualification(bad); err == nil {
			t.Fatal("noncanonical or oversized accepted")
		}
	}
}
func TestSQLiteRootQualificationRequiredRolesAndExactBoot(t *testing.T) {
	for _, role := range []string{"root key", "directory key", "boot", "same filesystem", "root location", "owner", "mode", "btrfs", "time"} {
		t.Run(role, func(t *testing.T) { testSQLiteRootInvalidRole(t, role) })
	}
}
func testSQLiteRootInvalidRole(t *testing.T, role string) {
	q := sqliteRootCodecFixture()
	switch role {
	case "root key":
		q.Observation.RootKey = SQLiteFileIdentity{}
	case "directory key":
		q.Observation.DirectoryKey = SQLiteFileIdentity{}
	case "boot":
		q.Observation.BootID = "00000000-0000-0000-0000-000000000000"
	case "same filesystem":
		q.Observation.DirectoryKey.FilesystemUUID = strings.Repeat("f", 32)
	case "root location":
		q.Observation.RootLocation.Inode++
	case "owner":
		q.Observation.Directory.GID++
	case "mode":
		q.Observation.Directory.Mode = 0755
	case "btrfs":
		q.Observation.Root.Filesystem = "btrfs"
	case "time":
		q.Observation.CapturedAt = q.Observation.Root.ObservedAt.Add(-time.Second)
	}
	if _, err := q.CanonicalBytes(); err == nil {
		t.Fatal("missing or crossed role accepted")
	}
}
func TestSQLiteRootQualificationLongRootIsBoundedNotTruncated(t *testing.T) {
	q := sqliteRootCodecFixture()
	root := PersistentRoot("/" + strings.Repeat("a", 900))
	q.Observation.Root.Root = root
	q.Observation.Mapping.Root = root
	raw, err := q.CanonicalBytes()
	if err != nil {
		t.Fatal("root treated as a filename", err)
	}
	decoded, err := DecodeSQLiteRootQualification(raw)
	if err != nil || decoded.Observation.Root.Root != root {
		t.Fatal("root truncated", err)
	}
	root = PersistentRoot("/" + strings.Repeat("a", 8192))
	q.Observation.Root.Root = root
	q.Observation.Mapping.Root = root
	if _, err = q.CanonicalBytes(); err == nil {
		t.Fatal("oversized combined row accepted")
	}
}
