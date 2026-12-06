//go:build linux

package host

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/replicapermits"
	"github.com/ShaulLavo/brine/internal/replication"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/systemd"
	"github.com/ShaulLavo/brine/internal/target"
)

type preparedServices struct {
	starts, stops             int
	active, notReady          bool
	unknownStop, unknownStart bool
}

func (s *preparedServices) Start(_ context.Context, name string) error {
	if !strings.HasPrefix(name, "brine-litestream-") {
		return replication.ErrPermit
	}
	s.starts++
	if s.unknownStart {
		return replication.ErrRestartUnknown
	}
	s.active = true
	return nil
}
func (s *preparedServices) Stop(_ context.Context, name string) error {
	if !strings.HasPrefix(name, "brine-litestream-") {
		return replication.ErrPermit
	}
	s.stops++
	if s.unknownStop {
		return replication.ErrRestartUnknown
	}
	s.active = false
	return nil
}
func (s *preparedServices) ReplicaReady(context.Context, string) (bool, error) {
	if !s.active || s.notReady {
		return false, replication.ErrPermit
	}
	return true, nil
}
func (s *preparedServices) ReplicaStopped(context.Context, string) (bool, error) {
	return !s.active, nil
}

type preparationFixture struct {
	preparation DataPreparation
	planned     plan.Plan
	desired     policy.Desired
	facts       DataFacts
	fact        target.PersistentDatabase
	record      store.CredentialRecord
	services    *preparedServices
	manager     *systemd.Fake
}

func newPreparationFixture(t *testing.T) preparationFixture {
	return preparationFixtureWithExpiry(t, nil)
}

func preparationFixtureWithExpiry(t *testing.T, expiry *time.Time) preparationFixture {
	t.Helper()
	ctx := context.Background()
	_, desired, facts := persistentHostFixture(t)
	// Socket paths include immutable binding IDs. Keep this small state fixture
	// independent of TMPDIR so long worktree paths cannot cross the Unix limit.
	// Use /var/tmp because /tmp may be tmpfs, which private data roots reject.
	stateRoot, err := os.MkdirTemp("/var/tmp", "brine-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(stateRoot); err != nil {
			t.Error(err)
		}
	})
	state, err := openInitializedStore(t, stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := state.Close(); err != nil {
			t.Error(err)
		}
	})
	facts.Store = state
	fact := collectPersistent(t, facts, desired)
	home := t.TempDir()
	if err = os.Chmod(home, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	if err = ensurePrivateChild(stateRoot, "credentials/s3/primary"); err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(stateRoot, "credentials/s3/primary/v1.env")
	if err = os.WriteFile(credentialPath, []byte("AWS_ACCESS_KEY_ID=fixture-access\nAWS_SECRET_ACCESS_KEY=fixture-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	permit, err := state.ReadReplicaPermit(ctx, fact.Database.DatabaseID)
	if err != nil {
		t.Fatal(err)
	}
	record := store.CredentialRecord{ID: strings.Repeat("e", 32), Kind: "receipt", App: "hello", CredentialRef: "primary", Requester: "fixture", PlanID: "sha256:" + strings.Repeat("f", 64), PlanHash: "sha256:" + strings.Repeat("f", 64), TargetHash: "sha256:" + strings.Repeat("b", 64), PolicyHash: desired.PolicyHash, BindingID: permit.Replica.BindingID, Destination: permit.Replica.Destination.Reference, EpochID: permit.Replica.EpochID, Version: 1, ReceivedAt: time.Now().UTC(), ExpiresAt: expiry}
	if err = state.SaveCredentialRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	services := &preparedServices{}
	manager := &systemd.Fake{JobPendingFunc: func(context.Context, systemd.Unit) (bool, error) { return false, nil }, DaemonReloadFunc: func(context.Context) error { return nil }, ShowFunc: func(context.Context, systemd.Unit) (systemd.Properties, error) {
		if services.active {
			return systemd.Properties{ActiveState: "active", SubState: "running"}, nil
		}
		return systemd.Properties{ActiveState: "inactive", SubState: "dead"}, nil
	}}
	preparation := DataPreparation{RegistryAuth: fixtureRegistryAuth, Runner: &preparationPullRunner{}, ProbeRoot: facts.ProbeRoot, ProbeMapping: facts.ProbeMapping, State: state, StateRoot: stateRoot, Home: home, Permits: replicapermits.StorePermits{State: state, Configs: replication.DiskConfigs{}}, Publisher: replication.ArtifactPublisher{StateRoot: stateRoot, UnitRoot: filepath.Join(home, ".config/systemd/user")}, Services: services, Units: manager}
	planned := plan.Plan{DataCredentials: []data.CredentialEvidence{{BindingID: record.BindingID, EpochID: record.EpochID, Destination: record.Destination, Reference: record.CredentialRef, Version: record.Version, PolicyHash: record.PolicyHash, ReceivedAt: record.ReceivedAt, ExpiresAt: record.ExpiresAt}}, DataMounts: []data.Mount{{Database: fact.Database, HostPath: filepath.Join(string(fact.Database.Root), fact.Database.RelativeDirectory), ContainerPath: fact.Database.MountPath, BindingID: fact.Database.ReplicaBindingID}}}
	return preparationFixture{preparation, planned, desired, facts, fact, record, services, manager}
}

func TestDataPreparationPublishesCommitsActivatesAndProvesExactArtifacts(t *testing.T) {
	ctx := context.Background()
	fixture := newPreparationFixture(t)
	preparation, planned, desired := fixture.preparation, fixture.planned, fixture.desired
	facts, fact, record := fixture.facts, fixture.fact, fixture.record
	services, manager := fixture.services, fixture.manager
	state, stateRoot, home := preparation.State, preparation.StateRoot, preparation.Home
	var err error
	if ready, _ := preparation.PersistentPrepared(ctx, "fixture", planned, desired); ready {
		t.Fatal("unpublished artifacts claimed prepared")
	}
	for _, change := range []struct {
		name   string
		mutate func(*plan.Plan)
	}{
		{"missing", func(p *plan.Plan) { p.DataCredentials = nil }},
		{"duplicate", func(p *plan.Plan) { p.DataCredentials = append(p.DataCredentials, p.DataCredentials[0]) }},
		{"unapproved version", func(p *plan.Plan) { p.DataCredentials[0].Version = 2 }},
		{"scope drift", func(p *plan.Plan) { p.DataCredentials[0].Reference = "foreign" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			candidate := planned
			candidate.DataCredentials = append([]data.CredentialEvidence(nil), planned.DataCredentials...)
			change.mutate(&candidate)
			if err := preparation.PreparePersistent(ctx, "fixture", candidate, desired); err == nil {
				t.Fatal("unapproved credential accepted")
			}
			if services.starts != 0 {
				t.Fatal("refused credential started replica")
			}
		})
	}
	newer := record
	newer.ID = strings.Repeat("d", 32)
	newer.Version = 2
	if err = state.SaveCredentialRecord(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(stateRoot, "credentials/s3/primary/v2.env"), []byte("AWS_ACCESS_KEY_ID=new-access\nAWS_SECRET_ACCESS_KEY=new-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = preparation.PreparePersistent(ctx, "fixture", planned, desired); err != nil {
		t.Fatal(err)
	}
	if services.starts != 1 {
		t.Fatal("replica not activated")
	}
	if ready, err := preparation.PersistentPrepared(ctx, "fixture", planned, desired); err != nil || !ready {
		t.Fatal("complete artifacts not proven", err)
	}
	committed, err := state.ReadReplicaPermit(ctx, fact.Database.DatabaseID)
	if err != nil || committed.Replica.CredentialVersion != 1 {
		t.Fatal("new delivery substituted after approval", err)
	}
	manager.JobPendingFunc = func(context.Context, systemd.Unit) (bool, error) { return false, nil }
	planned.Lifecycle = plan.ReviseReplica
	before := committed.Replica
	desired.Databases[0].SyncInterval = 2 * time.Minute
	if err = preparation.PreparePersistent(ctx, "cadence-change", planned, desired); err != nil {
		t.Fatal("admitted 1m -> 2m cadence must activate a new config revision", err)
	}
	changed, err := state.ReadReplicaPermit(ctx, fact.Database.DatabaseID)
	if err != nil || changed.Replica.ConfigFile == before.ConfigFile || changed.Replica.ConfigSHA256 == before.ConfigSHA256 || changed.Replica.EpochID != before.EpochID || services.starts != 2 {
		t.Fatal("cadence did not revise only its replica", changed.Replica, err)
	}
	if raw, err := os.ReadFile(before.ConfigFile); err != nil || string(raw) != before.ConfigContent {
		t.Fatal("accepted config revision was overwritten", err)
	}
	starts := services.starts
	facts.StateRoot = stateRoot
	refreshed := collectPersistent(t, facts, desired)
	if refreshed.Credentials.Value == nil || refreshed.Credentials.Value.Version != 1 {
		t.Fatal("facts selected newest rather than committed version")
	}
	dbPath := filepath.Join(planned.DataMounts[0].HostPath, "app.db")
	if _, err = os.Lstat(dbPath); !os.IsNotExist(err) {
		t.Fatal("preparation initialized app schema", err)
	}
	name, err := replication.ServiceName(string(fact.Database.ReplicaBindingID))
	if err != nil {
		t.Fatal(err)
	}
	servicePath := filepath.Join(home, ".config/systemd/user", name)
	if err = os.WriteFile(servicePath, []byte("foreign-unit"), 0600); err != nil {
		t.Fatal(err)
	}
	if ready, _ := preparation.PersistentPrepared(ctx, "fixture", planned, desired); ready {
		t.Fatal("wrong installed replica unit accepted")
	}
	if err = preparation.PreparePersistent(ctx, "fixture", planned, desired); err == nil {
		t.Fatal("foreign artifact silently replaced")
	}
	if services.starts != starts {
		t.Fatal("uncertain preparation restarted replica")
	}
}

func TestPrivateChildRefusesSymlinkAndNeverRepairsModes(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	foreign := t.TempDir()
	if err := os.Symlink(foreign, filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateChild(home, ".config/systemd/user"); err == nil {
		t.Fatal("symlink ancestry accepted")
	}
	if _, err := os.Lstat(filepath.Join(foreign, "systemd")); !os.IsNotExist(err) {
		t.Fatal("foreign descendants created", err)
	}
	if err := os.Remove(filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".config"), 0755); err != nil { //nolint:gosec // Intentional unsafe-permission fixture proves fail-closed refusal.
		t.Fatal(err)
	}
	if err := ensurePrivateChild(home, ".config/systemd/user"); err == nil {
		t.Fatal("foreign modes repaired")
	}
	info, err := os.Stat(filepath.Join(home, ".config"))
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("mode changed", err)
	}
}

type enrolledHomeInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i enrolledHomeInfo) Sys() any { return &i.stat }

func TestPrivateChildrenAnchorBelowEnrolledHome(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0755); err != nil { //nolint:gosec // Enrollment-defined ancestor fixture.
		t.Fatal(err)
	} //nolint:gosec // Enrollment-defined ancestor fixture.
	info, err := os.Lstat(directory)
	if err != nil {
		t.Fatal(err)
	}
	enrolled := enrolledHomeInfo{FileInfo: info, stat: syscall.Stat_t{Uid: 0, Gid: 1234}}
	base, relative, err := privateChildBase("/home/brine", ".config/systemd/user", enrolled, 1234)
	if err != nil || base != "/home/brine/.config" || relative != "systemd/user" {
		t.Fatal("enrolled home refused", base, relative, err)
	}
	for _, tc := range []struct {
		relative string
		gid      uint32
		uid      uint32
	}{
		{".config/systemd/user", 9999, 0}, {".config/systemd/user", 1234, 1234}, {"new-private-child", 1234, 0}, {".ssh/child", 1234, 0},
	} {
		enrolled.stat.Uid = tc.uid
		if _, _, err := privateChildBase("/home/brine", tc.relative, enrolled, tc.gid); err == nil {
			t.Fatal("foreign or non-enrolled ancestry accepted", tc)
		}
	}
}

// PersistentPrepared must not mark an active/running replica ready after a
// Start timeout until the control socket completes /list and local /sync.
func TestPersistentPreparedRefusesActiveReplicaUntilControlSyncReady(t *testing.T) {
	ctx := t.Context()
	fixture := newPreparationFixture(t)
	if err := fixture.preparation.PreparePersistent(ctx, "initial", fixture.planned, fixture.desired); err != nil {
		t.Fatal(err)
	}
	fixture.services.notReady = true
	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); ready || !errors.Is(err, replication.ErrPermit) {
		t.Fatalf("active unready fake: ready=%v err=%v, want false ErrPermit", ready, err)
	}

	sockRoot, err := os.MkdirTemp("/tmp", "brine-prep-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockRoot) })
	sockDir := filepath.Join(sockRoot, "replication", string(fixture.fact.Database.ReplicaBindingID))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	session, err := localexec.NewSession(localexec.ExecRunner{}, 1000, sockRoot, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	fixture.preparation.Services = replication.NewServices(session).WithStateRoot(sockRoot)
	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); ready || !errors.Is(err, replication.ErrPermit) {
		t.Fatalf("missing control socket: ready=%v err=%v, want false ErrPermit", ready, err)
	}

	var synced atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"databases":[{"path":"/srv/data/app.db","status":"replicating"}]}`))
	})
	mux.HandleFunc("/sync", func(w http.ResponseWriter, _ *http.Request) {
		if !synced.Load() {
			_, _ = w.Write([]byte(`{"txid":0}`))
			return
		}
		_, _ = w.Write([]byte(`{"txid":1}`))
	})
	ln, err := net.Listen("unix", filepath.Join(sockDir, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })

	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); ready || !errors.Is(err, replication.ErrPermit) {
		t.Fatalf("control socket txid=0: ready=%v err=%v, want false ErrPermit", ready, err)
	}
	synced.Store(true)
	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); !ready || err != nil {
		t.Fatalf("control socket txid=1: ready=%v err=%v, want true nil", ready, err)
	}
}

// Dry-run preview runs without the host mutation lock, so composePreviewRuntime
// must wire previewReplicaServices and never send POST /sync to Litestream when
// preview recovery calls PersistentPrepared.
func TestPreviewReconcileDoesNotSendLitestreamSyncPost(t *testing.T) {
	ctx := t.Context()
	gateDirectory(t)
	fixture := newPreparationFixture(t)
	if err := fixture.preparation.PreparePersistent(ctx, "initial", fixture.planned, fixture.desired); err != nil {
		t.Fatal(err)
	}
	shortRoot, err := os.MkdirTemp("/tmp", "brine-prev-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortRoot) })
	if err := store.Initialize(ctx, shortRoot); err != nil {
		t.Fatal(err)
	}
	sockDir := filepath.Join(shortRoot, "replication", string(fixture.fact.Database.ReplicaBindingID))
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var syncPosts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"databases":[{"path":"/srv/data/app.db","status":"replicating"}]}`))
	})
	mux.HandleFunc("/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			syncPosts.Add(1)
		}
		_, _ = w.Write([]byte(`{"txid":1}`))
	})
	ln, err := net.Listen("unix", filepath.Join(sockDir, "control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })

	// Positive control: the mutating replica services wired with shortRoot
	// reach /list and send POST /sync through PersistentPrepared itself.
	session, err := localexec.NewSession(localexec.ExecRunner{}, 1000, shortRoot, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	fixture.preparation.Services = replication.NewServices(session).WithStateRoot(shortRoot)
	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); !ready || err != nil || syncPosts.Load() != 1 {
		t.Fatalf("mutating PersistentPrepared control: ready=%v err=%v syncPosts=%d, want true nil 1", ready, err, syncPosts.Load())
	}
	syncPosts.Store(0)

	rt, err := composePreviewRuntime(ctx, previewDeps{
		runner:        enrolledRunner{uid: 1000, home: fixture.preparation.Home, stateDir: shortRoot},
		authenticated: "deploy",
		loader:        &fakePolicy{},
		loadKey:       func(context.Context) ([]byte, error) { return make([]byte, 32), nil },
		loadRequester: func(context.Context, string) (string, error) { return "deploy", nil },
		execRunner:    localexec.ExecRunner{},
		systemd:       fixture.manager,
		inventory:     func(context.Context, *store.Store) (dispatch.Inventory, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("composePreviewRuntime failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	rec, ok := rt.Reconciler.(readOnlyReconciler).inner.(reconcile.Reconciler)
	if !ok {
		t.Fatalf("unexpected reconciler type %T", rt.Reconciler)
	}
	exec, err := rec.ExecutorFor(ctx, ops.Operation{ID: "initial"}, fixture.planned, fixture.desired)
	if err != nil {
		t.Fatal(err)
	}
	previewPrep, ok := exec.PersistentData.(DataPreparation)
	if !ok {
		t.Fatalf("unexpected PersistentData type %T", exec.PersistentData)
	}
	if _, ok := previewPrep.Services.(previewReplicaServices); !ok {
		t.Fatalf("preview runtime wired %T, want previewReplicaServices", previewPrep.Services)
	}
	fixture.preparation.Services = previewPrep.Services
	if ready, err := fixture.preparation.PersistentPrepared(ctx, "initial", fixture.planned, fixture.desired); ready || !errors.Is(err, replication.ErrPermit) {
		t.Fatalf("preview PersistentPrepared: ready=%v err=%v, want false ErrPermit", ready, err)
	}
	if syncPosts.Load() != 0 {
		t.Fatalf("preview sent %d POST /sync requests, want 0", syncPosts.Load())
	}
}
