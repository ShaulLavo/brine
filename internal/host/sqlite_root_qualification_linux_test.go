//go:build linux

package host

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/store"
)

// This runner simulates only the container side. Root file/lock/rename/fsync,
// descriptor identity and Store transactions are real owned temporary effects.
// A passing result is not a real Podman keep-id qualification.
type sqliteRootMappingRunner struct {
	pulls    int
	mappings int
	cancel   context.CancelFunc
	replace  string
}

func (r *sqliteRootMappingRunner) Run(_ context.Context, path string, args ...string) (string, error) {
	if path != "podman" || len(args) != 2 || args[0] != "pull" || args[1] != data.MappingProbeImage {
		return "", data.ErrInvalid
	}
	r.pulls++
	return "pinned", nil
}
func (r *sqliteRootMappingRunner) CaptureStdout(_ context.Context, _ int, path string, args ...string) (localexec.Capture, error) {
	if path != "podman" {
		return localexec.Capture{}, data.ErrInvalid
	}
	r.mappings++
	var directory string
	for _, arg := range args {
		if strings.HasPrefix(arg, "--volume=") {
			directory = strings.TrimSuffix(strings.TrimPrefix(arg, "--volume="), ":/data:rw")
		}
	}
	if directory == "" {
		return localexec.Capture{}, data.ErrInvalid
	}
	file := filepath.Join(directory, "probe")
	if r.replace == "member" {
		if err := os.Rename(file, file+"-owned"); err != nil {
			return localexec.Capture{}, err
		}
	}
	if err := os.WriteFile(file, []byte("container"), 0600); err != nil {
		return localexec.Capture{}, err
	}
	if r.cancel != nil {
		r.cancel()
	}
	return localexec.Capture{Stdout: "mapped\n"}, nil
}
func sqliteRootHostTask(t *testing.T, state *store.Store, p plan.Plan, requester string) string {
	t.Helper()
	op, _, err := state.CreateOperation(t.Context(), ops.Intent{Kind: ops.Deploy, PlanID: p.Hash}, requester, "root-qualification")
	if err != nil {
		t.Fatal(err)
	}
	if err = state.SetOperationState(t.Context(), op.ID, ops.Preflight); err != nil {
		t.Fatal(err)
	}
	if err = state.SetOperationState(t.Context(), op.ID, ops.Preparing); err != nil {
		t.Fatal(err)
	}
	if _, err = state.AppendEvent(t.Context(), op.ID, ops.Event{Kind: "step", Payload: []byte(`{"step":"prepare_data","outcome":"intent"}`)}); err != nil {
		t.Fatal(err)
	}
	return op.ID
}
func testSQLiteRootConnectedAllocation(t *testing.T, required bool) {
	t.Helper()
	r, p, _, _ := connectedPreparationRig(t)
	planned := r.call(t, "data_prepare_plan", dispatch.PlanArgs{Spec: r.spec}).Data.(dispatch.Planned)
	plan, desired, err := r.store.LoadPlan(t.Context(), planned.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	p.ProbeRoot = nil
	p.ProbeMapping = nil
	runner := &sqliteRootMappingRunner{}
	p.Runner = runner
	operation := sqliteRootHostTask(t, r.store, plan, r.service.Requester)
	lock, err := r.store.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	if err = p.PreparePersistent(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, plan, desired); err != nil {
		t.Fatal(err)
	}
	database := plan.DataAllocations[0].Database
	qualification, err := r.store.ReadSQLiteRootQualification(t.Context(), operation, database.DatabaseID)
	if errors.Is(err, store.ErrNotFound) && !required {
		h, e := data.RetainSQLiteRoot(t.Context(), string(database.Root))
		if e != nil {
			t.Fatal(e)
		}
		_, unsupported := sqliteChangeCaptureFileIdentity(h.File())
		_ = h.Close()
		if !errors.Is(unsupported, errSQLiteStagingLimit) {
			t.Fatal("qualification missing on supported root", unsupported)
		}
		t.Log("ordinary allocation preserved; stronger metadata unsupported and unqualified")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if qualification.Origin != "allocation" || qualification.Observation.RootKey.Validate() != nil || qualification.Observation.DirectoryKey.Validate() != nil || !data.ValidSQLiteBootID(qualification.Observation.BootID) {
		t.Fatal("invalid connected observation")
	}
	if err = p.PreparePersistent(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, plan, desired); err != nil {
		t.Fatal("lost-result readback", err)
	}
	if runner.pulls != 1 || runner.mappings != 1 {
		t.Fatal("readback repeated unknown effects", runner.pulls, runner.mappings)
	}
	if err = sqliteRecheckRecordedRoot(t.Context(), database, qualification.Observation, desired.MinimumFreeDiskBytes); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(string(database.Root))
	if err != nil || len(entries) != 1 || entries[0].Name() != "apps" {
		t.Fatal("probe cleanup", err)
	}
	t.Log("real held-root effects and Store capture passed with scripted container exchange")
}
func TestSQLiteRootQualificationConnectedAllocation(t *testing.T) {
	testSQLiteRootConnectedAllocation(t, false)
}
func TestSQLiteRootQualificationProbeCancellation(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runner := &sqliteRootMappingRunner{cancel: cancel}
	p := DataPreparation{Runner: runner}
	if _, err := p.newSQLiteRootProbe(ctx, data.PersistentRoot(root), data.RuntimeIdentity{UID: 10001, GID: 10001}, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("cancel cleanup", err)
	}
}
func TestSQLiteRootQualificationRejectedProbeMember(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	p := DataPreparation{Runner: &sqliteRootMappingRunner{replace: "member"}}
	if _, err := p.newSQLiteRootProbe(t.Context(), data.PersistentRoot(root), data.RuntimeIdentity{UID: 10001, GID: 10001}, true); err == nil {
		t.Fatal("substituted exchange accepted")
	}
	// Deliberately substituted names belong to this test, not production cleanup.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err = os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
}
func TestSQLiteRootQualificationLostRootDescriptor(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	p := DataPreparation{Runner: &sqliteRootMappingRunner{}}
	probe, err := p.newSQLiteRootProbe(t.Context(), data.PersistentRoot(root), data.RuntimeIdentity{UID: 10001, GID: 10001}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = probe.held.Close(); err != nil {
		t.Fatal(err)
	}
	if err = probe.recheck(t.Context()); err == nil {
		t.Fatal("released root accepted")
	}
}

func TestSQLiteRootQualificationConnectedDeploymentBaseline(t *testing.T) {
	f := newPreparationFixture(t)
	p := f.planned
	p.SchemaVersion = plan.SchemaVersion
	p.App = string(f.desired.Name)
	p.Kind = plan.Create
	p.Runtime = f.desired.Runtime
	p.PolicyHash = f.desired.PolicyHash
	p.PolicyVersion = f.desired.PolicyVersion
	raw, err := f.desired.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	p.DesiredHash = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	p.Hash = "sha256:" + strings.Repeat("f", 64)
	if _, err = f.preparation.State.SavePlan(t.Context(), p, f.desired); err != nil {
		t.Fatal(err)
	}
	operation := sqliteRootHostTask(t, f.preparation.State, p, "fixture")
	f.preparation.ProbeRoot = nil
	f.preparation.ProbeMapping = nil
	runner := &sqliteRootMappingRunner{}
	f.preparation.Runner = runner
	lock, err := f.preparation.State.AcquireHostLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	if err = f.preparation.PreparePersistent(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, p, f.desired); err != nil {
		t.Fatal(err)
	}
	database := p.DataMounts[0].Database
	q, err := f.preparation.State.ReadSQLiteRootQualification(t.Context(), operation, database.DatabaseID)
	if errors.Is(err, store.ErrNotFound) {
		h, e := data.RetainSQLiteRoot(t.Context(), string(database.Root))
		if e != nil {
			t.Fatal(e)
		}
		_, unsupported := sqliteChangeCaptureFileIdentity(h.File())
		_ = h.Close()
		if !errors.Is(unsupported, errSQLiteStagingLimit) {
			t.Fatal("missing supported baseline", unsupported)
		}
		t.Log("ordinary deployment preserved with explicitly unsupported stronger metadata")
		return
	}
	if err != nil || q.Origin != "release_baseline" {
		t.Fatal("missing release baseline", err)
	}
	if _, err = f.preparation.State.ReadSQLiteReleaseRootQualification(t.Context(), p.App, operation, database.DatabaseID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("uncommitted baseline became selectable", err)
	}
	if _, err = f.preparation.State.ReadSQLiteAllocationQualification(t.Context(), database.DatabaseID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("new baseline backfilled original allocation", err)
	}
	if err = f.preparation.PreparePersistent(t.Context(), data.PersistentExecution{ExecutingOperationID: operation, SourceOperationID: operation}, p, f.desired); err != nil {
		t.Fatal(err)
	}
	if runner.mappings != 1 {
		t.Fatal("repeated mapping after lost result", runner.mappings)
	}
}
