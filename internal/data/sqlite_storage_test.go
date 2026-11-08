package data

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Literal keys are correspondence controls, not physical metadata qualification.
func sqliteStorageFixture(t *testing.T) (SQLiteStorageHistory, SQLiteStorageObservation) {
	t.Helper()
	q := sqliteRootCodecFixture()
	q.Origin = "release_baseline"
	o := q.Observation
	a := AllocationReceipt{DatabaseID: q.DatabaseID, IncarnationID: q.IncarnationID, RootDevice: o.Root.Device, RootInode: o.Root.Inode, DirectoryDevice: o.Directory.Device, DirectoryInode: o.Directory.Inode, AllocatedAt: o.CapturedAt, RootProof: &o.Root, MappingProof: &o.Mapping}
	raw, _ := json.Marshal(a)
	q.AllocationSHA256 = sqliteStorageHash(raw)
	raw, err := q.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	relative, _ := RelativeDirectory(q.IncarnationID, q.DatabaseID)
	b := SQLiteDatabaseBinding{DatabaseID: q.DatabaseID, IncarnationID: q.IncarnationID, ReplicaBindingID: ReplicaBindingID(strings.Repeat("c", 32)), Root: o.Root.Root, RelativeDirectory: relative, Name: "main", MountPath: "/data", Filename: "app.db"}
	h := SQLiteStorageHistory{Database: b, OriginalAllocation: a, AllocationSHA256: q.AllocationSHA256, RootQualification: q, QualificationSHA256: sqliteStorageHash(raw)}
	h.Placement = SQLiteStoragePlacement{BindingID: b.ReplicaBindingID, EpochID: ReplicaEpochID(strings.Repeat("d", 32)), ReleaseID: q.OperationID, ReleaseSHA256: strings.Repeat("e", 64), Origin: SQLiteStorageReleaseBaseline, OriginSHA256: h.QualificationSHA256, BasisSHA256: h.AllocationSHA256, Directory: o.Directory, Key: o.DirectoryKey, BootID: o.BootID}
	current := SQLiteStorageObservation{BootID: o.BootID, Root: o.Root, RootDirectory: o.RootLocation, RootKey: o.RootKey, Directory: o.Directory, DirectoryKey: o.DirectoryKey}
	current.Root.POSIXLocks, current.Root.DurableRename = false, false
	return h, current
}

func TestSQLiteStorageSeparateHistoryAndCurrent(t *testing.T) {
	h, current := sqliteStorageFixture(t)
	before, _ := json.Marshal(h)
	currentBefore := current
	current.Root.FreeBytes++
	v, err := QualifySQLiteStorage(h, current)
	if err != nil || v.AdmitRoot(h.Database.Root, 1) != nil || v.AdmitMapping(h.RootQualification.Observation.Mapping.Runtime) != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(h)
	if string(before) != string(after) || current.Root.POSIXLocks || current.Root.DurableRename || currentBefore.Root.FreeBytes+1 != current.Root.FreeBytes {
		t.Fatal("history or current rewritten")
	}
	raw, err := json.Marshal(v)
	var clone SQLiteStorageView
	if err != nil || json.Unmarshal(raw, &clone) != nil || !reflect.DeepEqual(v, clone) {
		t.Fatal("DTO clone lost evidence", err)
	}
	if !h.OriginalAllocation.Valid() || v.Current.Root.Admits(h.Database.Root, 0) {
		t.Fatal("fresh sample invented capability")
	}
}

func TestSQLiteStorageCrossBootActualLocalIDs(t *testing.T) {
	h, current := sqliteStorageFixture(t)
	current.BootID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	current.RootDirectory.Device += 100
	current.RootDirectory.MountID += 100
	current.Directory.Device = current.RootDirectory.Device
	current.Directory.MountID = current.RootDirectory.MountID
	current.Root.Device = current.RootDirectory.Device
	before, _ := json.Marshal(h)
	v, err := QualifySQLiteStorage(h, current)
	if err != nil || v.AdmitRoot(h.Database.Root, 1) != nil || v.AdmitMapping(h.RootQualification.Observation.Mapping.Runtime) != nil {
		t.Fatal(err)
	}
	if v.Current.Root.Device == h.RootQualification.Observation.Mapping.Device {
		t.Fatal("substituted historical device")
	}
	after, _ := json.Marshal(h)
	if string(before) != string(after) || v.Current != current {
		t.Fatal("correspondence rewrote evidence")
	}
}

func TestSQLiteStorageRefusesMismatch(t *testing.T) {
	for _, name := range []string{"same boot device", "same boot mount", "root handle", "directory handle", "root uuid", "directory uuid", "profile", "inode", "owner", "group", "mode", "mixed device", "mixed mount", "capability", "boot", "path", "allocation", "qualification", "placement", "release", "basis", "binding", "epoch", "capacity", "mapping runtime"} {
		t.Run(name, func(t *testing.T) { testSQLiteStorageMismatch(t, name) })
	}
}

func testSQLiteStorageMismatch(t *testing.T, name string) {
	h, c := sqliteStorageFixture(t)
	if name != "same boot device" && name != "same boot mount" {
		c.BootID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	}
	switch name {
	case "same boot device":
		c.RootDirectory.Device++
		c.Directory.Device++
		c.Root.Device++
	case "same boot mount":
		c.RootDirectory.MountID++
		c.Directory.MountID++
	case "root handle":
		c.RootKey.HandleHex = "210203040506070800000000"
	case "directory handle":
		c.DirectoryKey.HandleHex = "210203040506070800000000"
	case "root uuid":
		c.RootKey.FilesystemUUID = strings.Repeat("a", 32)
	case "directory uuid":
		c.DirectoryKey.FilesystemUUID = strings.Repeat("a", 32)
	case "profile":
		c.RootKey.Profile = SQLiteFileIdentityExt4LE
		c.RootKey.HandleType = 1
		c.RootKey.HandleHex = "0102030405060708"
	case "inode":
		c.Directory.Inode++
	case "owner":
		c.RootDirectory.UID++
		c.Directory.UID++
	case "group":
		c.RootDirectory.GID++
		c.Directory.GID++
	case "mode":
		c.Directory.Mode = 0755
	case "mixed device":
		c.Directory.Device++
	case "mixed mount":
		c.Directory.MountID++
	case "capability":
		c.Root.POSIXLocks = true
	case "boot":
		c.BootID = ""
	case "path":
		c.Root.Root = "/srv/other"
	case "allocation":
		h.OriginalAllocation.DirectoryInode++
	case "qualification":
		h.RootQualification.ProbeIntentSequence++
	case "placement":
		h.Placement.Directory.Inode++
	case "release":
		h.Placement.ReleaseID += "other"
	case "basis":
		h.Placement.BasisSHA256 = strings.Repeat("f", 64)
	case "binding":
		h.Placement.BindingID = ReplicaBindingID(strings.Repeat("f", 32))
	case "epoch":
		h.Placement.EpochID = ""
	case "capacity":
		c.Root.FreeInodes = 0
	case "mapping runtime":
		v, err := QualifySQLiteStorage(h, c)
		runtime := h.RootQualification.Observation.Mapping.Runtime
		runtime.UID++
		if err != nil || v.AdmitMapping(runtime) == nil {
			t.Fatal("foreign runtime accepted", err)
		}
		return
	}
	v, err := QualifySQLiteStorage(h, c)
	if err == nil && v.AdmitRoot(h.Database.Root, 1) == nil {
		t.Fatal("mismatched storage admitted")
	}
}
