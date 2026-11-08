package plan

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/target"
)

func persistentReady(t *testing.T) Input {
	t.Helper()
	in := fixture(t, "ready-arm64")
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	runtime := data.RuntimeIdentity{UID: 10001, GID: 10001}
	cadence := data.DefaultBackupCadence()
	declaration := data.SQLiteDatabase{Name: "main", PersistentRoot: "/srv/data", MountPath: "/data", Filename: "app.db", BackupDestination: "primary", SyncInterval: time.Minute}
	destination := data.Destination{Reference: "primary", Endpoint: "https://storage.example", Region: "region-1", Bucket: "backups", BasePrefix: "brine", CredentialRef: "primary"}
	in.Desired.Runtime = &runtime
	in.Desired.Backup = &cadence
	in.Desired.Databases = []data.SQLiteDatabase{declaration}
	in.Desired.PersistentRoots = []data.PersistentRoot{declaration.PersistentRoot}
	in.Desired.BackupDestinations = []data.Destination{destination}
	in.Desired.SchemaCompatibility = []data.SQLiteSchemaCompatibility{{Database: "main", Startup: "preserve", Accepts: []string{data.EmptyMarker}}}
	incarnation := data.AppIncarnationID("11111111111111111111111111111111")
	database := data.DatabaseID("22222222222222222222222222222222")
	relative, _ := data.RelativeDirectory(incarnation, database)
	binding := data.SQLiteDatabaseBinding{DatabaseID: database, IncarnationID: incarnation, Name: "main", Root: declaration.PersistentRoot, RelativeDirectory: relative, MountPath: declaration.MountPath, Filename: declaration.Filename, ReplicaBindingID: "33333333333333333333333333333333"}
	root := data.RootEvidence{Root: binding.Root, Device: 1, Inode: 2, Filesystem: "ext4", POSIXLocks: true, DurableRename: true, FreeBytes: in.Desired.MinimumFreeDiskBytes * 2, FreeInodes: 10, ObservedAt: now}
	retention := data.RetentionEvidence{Destination: "primary", Endpoint: destination.Endpoint, Bucket: destination.Bucket, BasePrefix: destination.BasePrefix, VerificationID: "44444444444444444444444444444444", VerifiedAt: now.Add(-time.Hour).Format(time.RFC3339), FreshnessSeconds: 24 * 60 * 60, NoObjectExpiration: true}
	in.Desired.BackupRetention = []data.RetentionEvidence{retention}
	mapping := data.MappingEvidence{Runtime: runtime, RunnerUID: 1000, RunnerGID: 1000, Root: root.Root, Device: root.Device, Image: string(in.Desired.Image), KeepID: true, PrivateModes: true, HostReadWrite: true, ContainerReadWrite: true, ObservedAt: now}
	facts := target.Known([]target.PersistentDatabase{{Credentials: target.Known(data.CredentialEvidence{BindingID: binding.ReplicaBindingID, EpochID: "55555555555555555555555555555555", Destination: "primary", Reference: "primary", Version: 1, PolicyHash: in.Desired.PolicyHash, ReceivedAt: now.Add(-time.Hour)}), Usage: target.Known(data.StorageUsage{}), Definitions: []data.SQLiteSchemaDefinition{{Database: "main", Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256}}, Database: binding, Root: root, Mapping: target.Known(mapping), Retention: target.Known(retention), Schema: data.SQLiteSchemaObservation{DatabaseID: database, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: now}}})
	in.Snapshot.PersistentData = &facts
	return in
}
func TestPersistentPlanRequiresCompleteMeasuredEvidence(t *testing.T) {
	in := persistentReady(t)
	p := build(t, in)
	if p.Kind != Create || len(p.DataMounts) != 1 {
		t.Fatalf("persistent fixture not plannable: %+v", p.Conflicts)
	}
	rendered := false
	for _, change := range p.Changes {
		if change.Quadlet != nil {
			rendered = len(change.Quadlet.DataMounts) == 1
		}
	}
	if !rendered {
		t.Fatal("persistent mounts omitted from render change")
	}
	for _, tc := range []struct {
		name   string
		change func(*target.PersistentDatabase)
		want   ConflictCode
	}{
		{"unknown schema", func(f *target.PersistentDatabase) {
			f.Schema.State = data.Unknown
			f.Schema.Marker = ""
			f.Schema.CatalogSHA256 = ""
			f.Schema.UnknownReason = "missing"
		}, SchemaStateUnknown},
		{"wrong schema", func(f *target.PersistentDatabase) { f.Schema.State = data.VerifiedSchema; f.Schema.Marker = "v2" }, SchemaIncompatible},
		{"held fence", func(f *target.PersistentDatabase) { f.Fenced = true }, DataFenced},
		{"missing mapping", func(f *target.PersistentDatabase) {
			f.Mapping = target.Observation[data.MappingEvidence]{Status: target.Unknown}
		}, DataMappingUnknown},
		{"expired retention", func(f *target.PersistentDatabase) {
			f.Retention.Value.VerifiedAt = f.Schema.ObservedAt.Add(-48 * time.Hour).Format(time.RFC3339)
		}, BackupRetentionUnknown},
		{"expiring objects", func(f *target.PersistentDatabase) { f.Retention.Value.NoObjectExpiration = false }, BackupRetentionUnknown},
		{"missing credentials", func(f *target.PersistentDatabase) {
			f.Credentials = target.Observation[data.CredentialEvidence]{Status: target.Unknown}
		}, BackupCredentialUnknown},
		{"expired credentials", func(f *target.PersistentDatabase) {
			expiry := f.Schema.ObservedAt
			f.Credentials.Value.ExpiresAt = &expiry
		}, BackupCredentialUnknown},
		{"foreign credential scope", func(f *target.PersistentDatabase) { f.Credentials.Value.Reference = "foreign" }, BackupCredentialUnknown},
		{"space exhausted", func(f *target.PersistentDatabase) { f.Root.FreeBytes = 0 }, InsufficientDisk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := persistentReady(t)
			tc.change(&(*in.Snapshot.PersistentData.Value)[0])
			p := build(t, in)
			found := false
			for _, d := range p.Conflicts {
				if d.Code == tc.want {
					found = true
				}
			}
			if !found || p.Kind != Conflict || len(p.Changes) != 0 {
				t.Fatalf("unsafe persistent plan %+v", p.Conflicts)
			}
		})
	}
}
func TestPersistentDecisionIgnoresHealthyClockAndCapacityMovement(t *testing.T) {
	in := persistentReady(t)
	original := build(t, in)
	fact := &(*in.Snapshot.PersistentData.Value)[0]
	fact.Schema.ObservedAt = fact.Schema.ObservedAt.Add(time.Minute)
	fact.Root.ObservedAt = fact.Root.ObservedAt.Add(time.Minute)
	fact.Mapping.Value.ObservedAt = fact.Mapping.Value.ObservedAt.Add(time.Minute)
	fact.Root.OperatorQuota = &data.QuotaObservation{LimitBytes: 4096, UsedBytes: 1024, EnforcedBy: "operator"}
	fact.Usage = target.Known(data.StorageUsage{Bytes: 1024, Files: 2})
	fact.Root.FreeBytes++
	fact.Root.FreeInodes++
	fresh := build(t, in)
	if fresh.Hash != original.Hash {
		t.Fatal("healthy observation/capacity movement invalidated plan")
	}
}

func TestPersistentPlanRejectsIncompleteCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Input)
	}{
		{"schema registry remap", func(in *Input) {
			in.Desired.SchemaDefinitions = []data.SQLiteSchemaDefinition{{Database: "main", Marker: data.EmptyMarker, CatalogSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
		}},
		{"unregistered marker", func(in *Input) {
			in.Desired.SchemaCompatibility[0].Accepts = append(in.Desired.SchemaCompatibility[0].Accepts, "v2")
		}},
		{"duplicate set", func(in *Input) {
			in.Desired.SchemaCompatibility = append(in.Desired.SchemaCompatibility, in.Desired.SchemaCompatibility[0])
		}},
		{"unmatched set", func(in *Input) {
			in.Desired.SchemaCompatibility = append(in.Desired.SchemaCompatibility, data.SQLiteSchemaCompatibility{Database: "other", Startup: "preserve", Accepts: []string{data.EmptyMarker}})
		}},
		{"wrong fingerprint", func(in *Input) {
			(*in.Snapshot.PersistentData.Value)[0].Schema.CatalogSHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := persistentReady(t)
			tc.change(&in)
			p := build(t, in)
			if p.Kind != Conflict {
				t.Fatal("incomplete D12 compatibility admitted")
			}
		})
	}
}

func TestPersistentCredentialVersionChangesApproval(t *testing.T) {
	in := persistentReady(t)
	original := build(t, in)
	if len(original.DataCredentials) != 1 || original.DataCredentials[0].Version != 1 {
		t.Fatal("credential version omitted from approval")
	}
	(*in.Snapshot.PersistentData.Value)[0].Credentials.Value.Version = 2
	changed := build(t, in)
	if changed.Kind != Create || changed.Hash == original.Hash {
		t.Fatal("changed credential version retained approval")
	}
}

func TestPersistentRetainedDefinitionsHaveCanonicalOrdering(t *testing.T) {
	in := persistentReady(t)
	fact := &(*in.Snapshot.PersistentData.Value)[0]
	fact.Definitions = append(fact.Definitions, data.SQLiteSchemaDefinition{Database: "main", Marker: "v1", CatalogSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	original := build(t, in)
	fact.Definitions[0], fact.Definitions[1] = fact.Definitions[1], fact.Definitions[0]
	reordered := build(t, in)
	if reordered.Hash != original.Hash {
		t.Fatal("registry ordering invalidated approval")
	}
}

// These literal UUID/handle keys test decision correspondence and JSON cloning,
// not container mapping or reboot acceptance.
func sqliteStorageReady(t *testing.T) Input {
	t.Helper()
	in := cadencePlanFixture(t)
	f := &(*in.Snapshot.PersistentData.Value)[0]
	f.Mapping.Value.Image = data.MappingProbeImage
	root, mapping := f.Root, *f.Mapping.Value
	allocation := data.AllocationReceipt{DatabaseID: f.Database.DatabaseID, IncarnationID: f.Database.IncarnationID, RootDevice: root.Device, RootInode: root.Inode, DirectoryDevice: root.Device, DirectoryInode: 3, AllocatedAt: root.ObservedAt, RootProof: &root, MappingProof: &mapping}
	raw, _ := json.Marshal(allocation)
	allocationHash := strings.TrimPrefix(hash(raw), "sha256:")
	location := data.SQLiteRootLocation{Device: root.Device, Inode: root.Inode, MountID: 10, UID: mapping.RunnerUID, GID: mapping.RunnerGID, Mode: 0700}
	directory := location
	directory.Inode = 3
	key := data.SQLiteFileIdentity{Profile: data.SQLiteFileIdentityExt4LE, FilesystemUUID: "00112233445566778899aabbccddeeff", HandleType: 1, HandleHex: "0102030405060708"}
	dirKey := key
	dirKey.HandleHex = "1102030405060708"
	boot := "11111111-2222-3333-4444-555555555555"
	observation := data.SQLiteRootObservation{BootID: boot, Root: root, Mapping: mapping, RootLocation: location, RootKey: key, Directory: directory, DirectoryKey: dirKey, CapturedAt: root.ObservedAt}
	q := data.SQLiteRootQualification{OperationID: "storage-source-release", ProbeIntentSequence: 1, ProbeIntentSHA256: strings.Repeat("a", 64), PlanID: "sha256:" + strings.Repeat("b", 64), Requester: "fixture", App: string(in.Desired.Name), TargetSHA256: strings.TrimPrefix(hashJSON(in.Snapshot.Identity), "sha256:"), PolicyHash: in.Desired.PolicyHash, DesiredHash: "sha256:" + strings.Repeat("c", 64), DatabaseID: f.Database.DatabaseID, IncarnationID: f.Database.IncarnationID, AllocationSHA256: allocationHash, Origin: "release_baseline", Observation: observation}
	desiredRaw, err := in.Desired.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	q.DesiredHash = hash(desiredRaw)
	h := data.SQLiteStorageHistory{Database: f.Database, OriginalAllocation: allocation, AllocationSHA256: allocationHash, RootQualification: q}
	h.Placement = data.SQLiteStoragePlacement{BindingID: f.Database.ReplicaBindingID, EpochID: f.Credentials.Value.EpochID, ReleaseID: q.OperationID, ReleaseSHA256: strings.Repeat("d", 64), Origin: data.SQLiteStorageReleaseBaseline, BasisSHA256: allocationHash, Directory: directory, Key: dirKey, BootID: boot}
	f.Root.POSIXLocks, f.Root.DurableRename = false, false
	current := data.SQLiteStorageObservation{BootID: boot, Root: f.Root, RootDirectory: location, RootKey: key, Directory: directory, DirectoryKey: dirKey}
	f.Storage = &data.SQLiteStorageView{History: h, Current: current}
	sqliteStorageDecisionReference(t, f.Storage)
	f.Schema.State = data.VerifiedEmpty
	in.State.Releases[0].ID = q.OperationID
	in.State.Releases[0].PlanID = q.PlanID

	return in
}

func sqliteStorageDecisionReference(t *testing.T, v *data.SQLiteStorageView) {
	t.Helper()
	raw, err := v.History.RootQualification.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	v.History.QualificationSHA256 = strings.TrimPrefix(hash(raw), "sha256:")
	v.History.Placement.OriginSHA256 = v.History.QualificationSHA256
}

func TestSQLiteStoragePlanCloneAndSeparateEvidence(t *testing.T) {
	in := sqliteStorageReady(t)
	before, _ := json.Marshal(in)
	p, err := Build(in)
	if err != nil || p.Kind == Conflict {
		t.Fatal("qualified planning", p.Conflicts, err)
	}
	after, _ := json.Marshal(in)
	if string(before) != string(after) {
		t.Fatal("planning mutated input/history")
	}
	raw, err := target.Encode(in.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	clone, err := target.Decode(raw)
	if err != nil {
		t.Fatal("real target codec erased/rejected storage DTO", err)
	}
	f := (*clone.PersistentData.Value)[0]
	if f.Storage == nil || !reflect.DeepEqual(f.Storage, (*in.Snapshot.PersistentData.Value)[0].Storage) {
		t.Fatal("clone lost storage history")
	}
	if f.Root.POSIXLocks || f.Root.DurableRename || f.Mapping.Value.Device != f.Storage.History.RootQualification.Observation.Mapping.Device {
		t.Fatal("fabricated fresh probe")
	}
}

func TestSQLiteStoragePlanCrossBootAndCapacityNormalization(t *testing.T) {
	in := sqliteStorageReady(t)
	f := &(*in.Snapshot.PersistentData.Value)[0]
	f.Storage.Current.BootID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	f.Storage.Current.RootDirectory.Device += 50
	f.Storage.Current.RootDirectory.MountID += 50
	f.Storage.Current.Directory.Device = f.Storage.Current.RootDirectory.Device
	f.Storage.Current.Directory.MountID = f.Storage.Current.RootDirectory.MountID
	f.Storage.Current.Root.Device = f.Storage.Current.RootDirectory.Device
	f.Root = f.Storage.Current.Root
	original := build(t, in)
	if original.Kind == Conflict {
		t.Fatal(original.Conflicts)
	}
	historical, _ := json.Marshal(f.Storage.History)
	f.Root.FreeBytes++
	f.Root.FreeInodes++
	f.Root.ObservedAt = f.Root.ObservedAt.Add(time.Minute)
	f.Root.OperatorQuota = &data.QuotaObservation{LimitBytes: 4096, UsedBytes: 100, EnforcedBy: "operator"}
	f.Storage.Current.Root = f.Root
	f.Schema.ObservedAt = f.Schema.ObservedAt.Add(time.Minute)
	input, _ := json.Marshal(in)
	fresh := build(t, in)
	if fresh.Hash != original.Hash {
		t.Fatal("duplicated current capacity/time drift changed decision")
	}
	after, _ := json.Marshal(in)
	historyAfter, _ := json.Marshal(f.Storage.History)
	if string(input) != string(after) || string(historical) != string(historyAfter) {
		t.Fatal("normalization changed input/history")
	}
}

func TestSQLiteStoragePlanStableKeysAndReferencesAreDecisions(t *testing.T) {
	for _, name := range []string{"root key", "directory key", "intent", "release hash", "epoch", "historical capacity", "historical time"} {
		t.Run(name, func(t *testing.T) { testSQLiteStorageDecisionChange(t, name) })
	}
}

func testSQLiteStorageDecisionChange(t *testing.T, name string) {
	in := sqliteStorageReady(t)
	original := build(t, in)
	f := &(*in.Snapshot.PersistentData.Value)[0]
	v := f.Storage
	switch name {
	case "root key":
		v.History.RootQualification.Observation.RootKey.HandleHex = "2102030405060708"
		v.Current.RootKey = v.History.RootQualification.Observation.RootKey
	case "directory key":
		v.History.RootQualification.Observation.DirectoryKey.HandleHex = "2102030405060708"
		v.History.Placement.Key = v.History.RootQualification.Observation.DirectoryKey
		v.Current.DirectoryKey = v.History.Placement.Key
	case "intent":
		v.History.RootQualification.ProbeIntentSHA256 = strings.Repeat("e", 64)
	case "release hash":
		v.History.Placement.ReleaseSHA256 = strings.Repeat("f", 64)
	case "historical capacity":
		v.History.RootQualification.Observation.Root.FreeBytes++
	case "historical time":
		v.History.RootQualification.Observation.Root.ObservedAt = v.History.RootQualification.Observation.Root.ObservedAt.Add(-time.Minute)
	case "epoch":
		v.History.Placement.EpochID = data.ReplicaEpochID(strings.Repeat("6", 32))
		f.Credentials.Value.EpochID = v.History.Placement.EpochID
	}
	sqliteStorageDecisionReference(t, v)
	changed := build(t, in)
	if changed.Kind == Conflict || changed.Hash == original.Hash {
		t.Fatal("stable evidence omitted from decision", changed.Conflicts)
	}
}

func TestSQLiteStoragePlanRejectsCrossedProtectedScope(t *testing.T) {
	for _, name := range []string{"database", "app", "target", "release", "same boot device", "mapping", "root duplicate", "malformed", "runtime"} {
		t.Run(name, func(t *testing.T) { testSQLiteStoragePlanRefusal(t, name) })
	}
}

func testSQLiteStoragePlanRefusal(t *testing.T, name string) {
	in := sqliteStorageReady(t)
	f := &(*in.Snapshot.PersistentData.Value)[0]
	switch name {
	case "database":
		f.Storage.History.Database.ReplicaBindingID = data.ReplicaBindingID(strings.Repeat("f", 32))
	case "app":
		f.Storage.History.RootQualification.App = "foreign"
		sqliteStorageDecisionReference(t, f.Storage)
	case "target":
		f.Storage.History.RootQualification.TargetSHA256 = strings.Repeat("e", 64)
		sqliteStorageDecisionReference(t, f.Storage)
	case "release":
		in.State.Releases[0].ID = "foreign"
	case "same boot device":
		f.Storage.Current.RootDirectory.Device++
		f.Storage.Current.Directory.Device++
		f.Storage.Current.Root.Device++
		f.Root = f.Storage.Current.Root
	case "mapping":
		f.Mapping.Value.KeepID = false
	case "root duplicate":
		f.Root.FreeBytes++
	case "malformed":
		f.Storage.History.QualificationSHA256 = "invalid"
	case "runtime":
		in.Desired.Runtime.UID++
	}
	p, err := Build(in)
	if err == nil && p.Kind != Conflict {
		t.Fatal("crossed storage admitted")
	}
}
