//go:build linux

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

// The ordinary fixture uses literal keys with real protected Store joins and
// held current metadata. Only the tagged variant requires actual UUID/handles.
func sqliteStorageHostFixture(t *testing.T, actual bool) (*sqlitePrepRig, policy.Desired, DataFacts, data.SQLiteStorageObservation) {
	t.Helper()
	r := newSQLitePrepRig(t, []string{"v1"}, "v1")
	release, err := r.state.CurrentRelease(t.Context(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	p, d, err := r.state.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	operation := sqliteRootHostTask(t, r.state, p, "fixture")
	preparation := DataPreparation{Runner: &sqliteRootMappingRunner{}}
	probe, err := preparation.newSQLiteRootProbe(t.Context(), r.database.Root, *d.Runtime, actual)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := probe.held.Close(); err != nil {
			t.Error(err)
		}
	}()
	if !actual && probe.root.Filesystem != "ext4" && probe.root.Filesystem != "xfs" {
		t.Skip("connected synthetic-key fixture requires a supported ext4 or XFS root; ordinary legacy behavior is tested separately")
	}
	directory, err := probe.held.RetainDirectory(r.database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
	}()
	if !actual {
		probe.boot, err = sqliteRootBootID()
		if err != nil {
			t.Fatal(err)
		}
		probe.key = data.SQLiteFileIdentity{Profile: data.SQLiteFileIdentityXFSLE, FilesystemUUID: "00112233445566778899aabbccddeeff", HandleType: 1, HandleHex: "0102030405060708"}
		if probe.root.Filesystem == "ext4" {
			probe.key.Profile = data.SQLiteFileIdentityExt4LE
		}
	}
	observed := data.SQLiteRootObservation{BootID: probe.boot, Root: probe.root, Mapping: probe.mapping, RootLocation: probe.held.Location(), RootKey: probe.key, Directory: directory.Location(), DirectoryKey: probe.key, CapturedAt: time.Now().UTC()}
	observed.DirectoryKey.HandleHex = "1102030405060708"
	if actual {
		if probe.key.Validate() != nil {
			t.Fatal("required actual root identity unavailable")
		}
		observed.DirectoryKey, err = sqliteChangeCaptureFileIdentity(directory.File())
		if err != nil {
			t.Fatal("required actual directory identity unavailable", err)
		}
	}
	if _, err = r.state.RecordSQLiteDeploymentQualification(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, r.database.DatabaseID, observed); err != nil {
		t.Fatal(err)
	}
	release.ID = operation
	if err = r.state.CommitRelease(t.Context(), p.App, release); err != nil {
		t.Fatal(err)
	}
	if err = r.state.RecordWriterAttempt(t.Context(), r.database.IncarnationID, operation); err != nil {
		t.Fatal(err)
	}
	root, err := probe.held.Evidence(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	current := data.SQLiteStorageObservation{BootID: observed.BootID, Root: root, RootDirectory: observed.RootLocation, RootKey: observed.RootKey, Directory: observed.Directory, DirectoryKey: observed.DirectoryKey}
	facts := DataFacts{Store: r.state, StateRoot: r.root, InspectSQLiteStorage: func(context.Context, data.SQLiteDatabaseBinding) (data.SQLiteStorageObservation, error) {
		return current, nil
	}}
	return r, d, facts, current
}

func TestSQLiteStorageFactsSeparateHistoryCurrentAndPlan(t *testing.T) {
	r, d, f, current := sqliteStorageHostFixture(t, false)
	h, err := r.state.ReadSQLiteStorageHistory(t.Context(), r.database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(h)
	// Simulate another boot's local device/mount assignment. The protected keys
	// and metadata stay exact; this is not a real reboot qualification.
	current.BootID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	current.Root.Device++
	current.RootDirectory.Device = current.Root.Device
	current.RootDirectory.MountID++
	current.Directory.Device = current.Root.Device
	current.Directory.MountID = current.RootDirectory.MountID
	f.InspectSQLiteStorage = func(context.Context, data.SQLiteDatabaseBinding) (data.SQLiteStorageObservation, error) {
		return current, nil
	}
	facts, err := f.Collect(t.Context(), d)
	if err != nil || facts.Status != target.KnownStatus {
		t.Fatal(facts.Status, err)
	}
	fact := (*facts.Value)[0]
	if fact.Storage == nil || !reflect.DeepEqual(fact.Storage.History, h) || fact.Root.POSIXLocks || fact.Root.DurableRename || fact.Root.Device == fact.Mapping.Value.Device || fact.Schema.State != data.VerifiedSchema {
		t.Fatal("fabricated current probe or lost schema")
	}
	after, _ := json.Marshal(fact.Storage.History)
	if string(before) != string(after) {
		t.Fatal("facts reissued history")
	}
	raw, err := os.ReadFile("../target/testdata/ready-arm64.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := target.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.PersistentData = &facts
	state, err := r.state.LoadBrineState(t.Context(), snapshot.Identity, *snapshot.Generation.Value)
	if err != nil {
		t.Fatal(err)
	}
	sqliteStorageReleasedSnapshot(&snapshot, state.Releases[0], d)
	p, err := plan.Build(plan.Input{Desired: d, Snapshot: snapshot, Image: state.Releases[0].Image, State: state})
	if err != nil || p.Kind == plan.Conflict {
		t.Fatal("facts did not reach planner", p.Conflicts, err)
	}
	encoded, err := target.Encode(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	cloned, err := target.Decode(encoded)
	if err != nil || (*cloned.PersistentData.Value)[0].Storage == nil {
		t.Fatal("target codec erased storage", err)
	}
}

func TestSQLiteStorageFactsFailedQualifiedInspectionCannotDowngrade(t *testing.T) {
	_, d, f, current := sqliteStorageHostFixture(t, false)
	for _, name := range []string{"failed inspection", "same boot mismatch", "wrong handle"} {
		t.Run(name, func(t *testing.T) { testSQLiteStorageFactRefusal(t, d, f, current, name) })
	}
}

func testSQLiteStorageFactRefusal(t *testing.T, d policy.Desired, f DataFacts, current data.SQLiteStorageObservation, name string) {
	t.Helper()
	f.InspectSQLiteStorage = func(context.Context, data.SQLiteDatabaseBinding) (data.SQLiteStorageObservation, error) {
		switch name {
		case "failed inspection":
			return data.SQLiteStorageObservation{}, errors.New("metadata unavailable")
		case "same boot mismatch":
			current.RootDirectory.MountID++
			current.Directory.MountID++
		case "wrong handle":
			current.DirectoryKey.HandleHex = "2102030405060708"
		}
		return current, nil
	}
	facts, err := f.Collect(t.Context(), d)
	if err != nil || facts.Status != target.Unknown || facts.Value != nil {
		t.Fatal("qualified failure fell back to ordinary mapping", facts.Status, err)
	}
}

func TestSQLiteStorageFactsLegacyRemainsSeparate(t *testing.T) {
	_, d, f := persistentHostFixture(t)
	fact := collectPersistent(t, f, d)
	if fact.Storage != nil || !fact.Root.Admits(fact.Database.Root, 0) {
		t.Fatal("legacy evidence invented qualification")
	}
}

func TestSQLiteStorageReadOnlyInspectorRefusals(t *testing.T) {
	_, d, f := persistentHostFixture(t)
	b := collectPersistent(t, f, d).Database
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := inspectSQLiteStorage(ctx, b); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	path := filepath.Join(string(b.Root), b.RelativeDirectory)
	if err := os.Rename(path, path+"-owned"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+"-owned", path); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectSQLiteStorage(t.Context(), b); err == nil {
		t.Fatal("symlinked namespace admitted")
	}
	// t.TempDir owns both the renamed directory and symlink.
}

func sqliteStorageReleasedSnapshot(snapshot *target.Snapshot, release plan.CurrentRelease, d policy.Desired) {
	snapshot.Apps = target.Known([]target.App{{Name: release.App, Image: target.Known(target.Image{Digest: release.Image.Digest, Platform: release.Image.Platform}), AllocatedHostPort: target.Known(release.HostPort), QuadletUnits: target.Known(release.Units), Secrets: target.Known([]target.Secret{}), UDPPublication: target.Observation[target.UDPPublication]{Status: target.Absent}}})
	snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: release.CaddyGeneration, Files: []target.CaddyFile{release.CaddyFile}})
	domains := make([]string, 0, len(d.Domains))
	for _, domain := range d.Domains {
		domains = append(domains, string(domain))
	}
	snapshot.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{{Name: release.CaddyFile.Name, App: release.App, Domains: target.Known(domains)}})
	snapshot.UsedPorts = target.Known([]target.Port{release.HostPort})
	snapshot.PortOwners = target.Known([]target.PortOwner{{Port: release.HostPort, App: release.App, Process: "fixture", Unit: release.App + ".service"}})
}
