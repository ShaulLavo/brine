package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

type preparationRig struct {
	p      Plan
	op     Operation
	m      Manifest
	events []string
	fail   string
}

func (r *preparationRig) event(name string) error {
	r.events = append(r.events, name)
	if r.fail == name {
		return errors.New(name)
	}
	return nil
}
func (r *preparationRig) SaveArchivePlan(_ context.Context, p Plan) error       { r.p = p; return nil }
func (r *preparationRig) LoadArchivePlan(context.Context, string) (Plan, error) { return r.p, nil }
func (r *preparationRig) ReadArchiveOperation(context.Context, string) (Operation, bool, error) {
	return r.op, r.op.ID != "", nil
}
func (r *preparationRig) AdvanceArchive(_ context.Context, o Operation, s Stage) (Operation, error) {
	if err := r.event(string(s)); err != nil {
		return o, err
	}
	o.Stage, o.Sequence = s, o.Sequence+1
	r.op = o
	return o, nil
}
func (r *preparationRig) SaveArchiveCoverage(ctx context.Context, o Operation, _ []Coverage) (Operation, error) {
	return r.AdvanceArchive(ctx, o, CoverageVerified)
}
func (r *preparationRig) SaveArchiveManifest(ctx context.Context, o Operation, m Manifest) (Operation, error) {
	o, err := r.AdvanceArchive(ctx, o, Prepared)
	if err == nil {
		r.m = m
	}
	return o, err
}
func (r *preparationRig) ReadArchiveManifest(context.Context, data.ArchiveID) (Manifest, error) {
	return r.m, nil
}
func (r *preparationRig) Facts(context.Context, string) (Plan, error) { return r.p, r.event("facts") }
func (r *preparationRig) StopWriters(context.Context, Plan) error     { return r.event("stop writers") }
func (r *preparationRig) WritersStopped(context.Context, Plan) (bool, error) {
	return true, r.event("inspect writers")
}
func (r *preparationRig) Cover(_ context.Context, _ Plan, d Database, _ string, at time.Time) (Coverage, error) {
	s, _ := d.SQLite()
	fresh := *s.Allocation
	fresh.AllocatedAt = at
	return SQLiteCoverageVariant(SQLiteCoverage{DatabaseID: s.Binding.DatabaseID, WritersQuiescedAt: at, Empty: &fresh, Observation: data.SQLiteSchemaObservation{DatabaseID: s.Binding.DatabaseID, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: at}}), r.event("cover")
}
func (r *preparationRig) StopReplicas(context.Context, Plan) error { return r.event("stop replicas") }
func (r *preparationRig) ReplicasStopped(context.Context, Plan) (bool, error) {
	return true, r.event("inspect replicas")
}
func (r *preparationRig) AcquireLifetimeLocks(context.Context, Plan) (func() error, error) {
	if err := r.event("lock replicas"); err != nil {
		return nil, err
	}
	return func() error { return r.event("unlock replicas") }, nil
}
func preparationFixture(t *testing.T) (Service, *preparationRig) {
	t.Helper()
	p := archivePlan(t)
	root := t.TempDir()
	// #nosec G302 -- Private fixture root requires owner traversal.
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	d := &p.Candidate.Databases[0].sqlite
	d.Binding.Root = data.PersistentRoot(root)
	if err := os.MkdirAll(filepath.Join(root, d.Binding.RelativeDirectory), 0700); err != nil {
		t.Fatal(err)
	}
	allocation, err := data.CaptureAllocation(d.Binding)
	if err != nil {
		t.Fatal(err)
	}
	d.Allocation = &allocation
	tree, err := data.CaptureArchiveTree(d.Binding.Root, p.Candidate.Incarnation, p.ArchiveID)
	if err != nil {
		t.Fatal(err)
	}
	p.Trees = []data.ArchiveTree{tree}
	p.ID, err = p.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	r := &preparationRig{p: p}
	s := Service{Journal: r, Host: r, Requester: p.Requester, Authorize: func(context.Context) error { return nil }, Lock: func(context.Context) (func() error, error) {
		return func() error { return r.event("unlock host") }, nil
	}}
	return s, r
}

func TestArchivePlanCreatesIndependentIdentityWithoutStopping(t *testing.T) {
	s, r := preparationFixture(t)
	old := r.p.ArchiveID
	p, err := s.Plan(context.Background(), r.p.Candidate.App)
	if err != nil || !p.Valid() || p.ArchiveID == old || !reflect.DeepEqual(r.events, []string{"facts", "unlock host"}) {
		t.Fatal("plan changed host or reused identity", err, r.events)
	}
}

func TestArchiveNonRemovalPlansRefusedByWorkflowMethods(t *testing.T) {
	s, r := preparationFixture(t)
	if _, err := s.Prepare(context.Background(), r.p.Candidate.App, r.p.ID); !errors.Is(err, ErrRefused) {
		t.Fatalf("Prepare admitted non-removal plan: %v", err)
	}
	if _, err := s.Retire(context.Background(), r.p.ArchiveID); !errors.Is(err, ErrRefused) {
		t.Fatalf("Retire admitted non-removal plan: %v", err)
	}
	if _, err := s.Abandon(context.Background(), r.p.ArchiveID); !errors.Is(err, ErrRefused) {
		t.Fatalf("Abandon admitted non-removal plan: %v", err)
	}
	if _, err := s.Inspect(context.Background(), r.p.ArchiveID); !errors.Is(err, ErrRefused) {
		t.Fatalf("Inspect admitted non-removal plan: %v", err)
	}
	if _, err := s.Reconcile(context.Background(), r.p.ArchiveID); !errors.Is(err, ErrRefused) {
		t.Fatalf("Reconcile admitted non-removal plan: %v", err)
	}
	if len(r.events) != 0 {
		t.Fatalf("refused non-removal calls caused side effects: %v", r.events)
	}
}

func TestArchiveUnauthorizedRequesterCannotTakeHostLock(t *testing.T) {
	s, r := preparationFixture(t)
	s.Authorize = func(context.Context) error { return ErrRefused }
	if _, err := s.Plan(context.Background(), r.p.Candidate.App); !errors.Is(err, ErrRefused) || len(r.events) != 0 {
		t.Fatal("unauthorized effects", err, r.events)
	}
}

func multiEpochPreparationPlan(t *testing.T, p Plan, written bool) Plan {
	t.Helper()
	p.Candidate.Databases = append([]Database(nil), p.Candidate.Databases...)
	d := &p.Candidate.Databases[0]
	d.sqlite.Written = written
	epoch := d.sqlite.Epochs[0]
	epoch.EpochID = data.ReplicaEpochID(strings.Repeat("f", 32))
	var err error
	epoch.RemotePrefix, err = data.RemotePrefix(epoch.Destination.BasePrefix, d.sqlite.Binding.IncarnationID, d.sqlite.Binding.DatabaseID, epoch.EpochID)
	if err != nil {
		t.Fatal(err)
	}
	d.sqlite.Epochs = append(append([]data.ReplicaBinding(nil), d.sqlite.Epochs...), epoch)
	d.sqlite.Retention = append(append([]data.RetentionEvidence(nil), d.sqlite.Retention...), d.sqlite.Retention[0])
	p.ID, err = p.Fingerprint()
	if err != nil || !p.Valid() {
		t.Fatal("invalid multi-epoch fixture", err)
	}
	return p
}

func TestArchiveUnsupportedEpochCoverageRefusesBeforeEffects(t *testing.T) {
	s, r := preparationFixture(t)
	unsupported := multiEpochPreparationPlan(t, r.p, true)
	r.p = unsupported
	retained := r.p
	_, err := s.Plan(context.Background(), r.p.Candidate.App)
	if !errors.Is(err, ErrRefused) || r.op.ID != "" || !reflect.DeepEqual(r.p, retained) || !reflect.DeepEqual(r.events, []string{"facts", "unlock host"}) {
		t.Fatal("unsupported coverage caused an outage or saved a plan", err, r.op, r.events)
	}
}

func TestArchiveNeverWrittenMultiEpochPlanningRemainsSupported(t *testing.T) {
	s, r := preparationFixture(t)
	r.p = multiEpochPreparationPlan(t, r.p, false)
	if _, err := s.Plan(context.Background(), r.p.Candidate.App); err != nil {
		t.Fatal(err)
	}
}
