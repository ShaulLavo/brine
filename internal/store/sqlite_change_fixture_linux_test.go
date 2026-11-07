//go:build linux

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/datainit"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/restore"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

type changeFixture struct {
	t         *testing.T
	fx        *prepFixture
	pol       policy.Policy
	policyRaw []byte
	manifest  sqliteswap.Manifest
	planID    string
	op        ops.Operation
	physical  *changeSource
	cap       *SQLiteChangeGuard
	journal   *SQLiteChangeJournal
}

func newChangeFixture(t *testing.T) *changeFixture {
	return newChangeFixtureExpiry(t, nil)
}
func newChangeFixtureExpiry(t *testing.T, sourceExpiry *time.Time) *changeFixture {
	t.Helper()
	fx := newPrepFixtureDelivery(t, false)
	r := &changeFixture{t: t, fx: fx}
	release, err := fx.s.CurrentRelease(t.Context(), fx.app)
	if err != nil {
		t.Fatal(err)
	}
	_, desired, err := fx.s.LoadPlan(t.Context(), release.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("/srv/brine/data"), []byte("/srv/brine-data"))
	e := desired.BackupRetention[0]
	extra := fmt.Sprintf(`
[sqlite_data_changes]
max_backup_age_seconds=300
max_restore_test_age_seconds=300
recovery_window_seconds=86400
[[backup_destinations]]
reference="primary"
endpoint="https://storage.example"
region="region-1"
bucket="backups"
base_prefix="brine"
credential_ref="primary"
[[backup_retention]]
destination="primary"
endpoint="https://storage.example"
bucket="backups"
base_prefix="brine"
verification_id=%q
verified_at=%q
freshness_seconds=86400
no_object_expiration=true
`, e.VerificationID, e.VerifiedAt)
	raw = append(raw, []byte(extra)...)
	r.policyRaw = raw
	r.pol, err = policy.Parse(r.policyRaw)
	if err != nil {
		t.Fatal(err)
	}
	desired.PolicyHash = r.pol.Hash()
	desired.SchemaCompatibility[0].Accepts = []string{"v1", "v2"}
	dest := data.SQLiteSchemaDefinition{Database: "main", Marker: "v2", CatalogSHA256: strings.Repeat("e", 64)}
	desired.SchemaDefinitions = append(desired.SchemaDefinitions, dest)
	if err = fx.s.RegisterSchemaDefinitions(t.Context(), fx.reserved.Database.IncarnationID, []data.SQLiteSchemaDefinition{dest}); err != nil {
		t.Fatal(err)
	}
	req := dataRequest()
	req.App, req.PolicyHash = fx.app, r.pol.Hash()
	if _, err = fx.s.ReserveDatabase(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	in := fixture(t)
	in.Desired = desired
	fx.commitRelease(in, "change-bridge")
	r.deliverSourceUntil(sourceExpiry)
	host := newPrepHost(fx, false)
	observer := func(_ context.Context, b data.SQLiteDatabaseBinding, _ []data.SQLiteSchemaDefinition) data.SQLiteSchemaObservation {
		return data.SQLiteSchemaObservation{DatabaseID: b.DatabaseID, State: data.VerifiedSchema, Marker: "v1", CatalogSHA256: strings.Repeat("d", 64), ObservedAt: time.Now().UTC()}
	}
	if _, _, err = fx.prepare(host, fx.s.SQLiteObservedPreparationJournal(fx.observeLocation, observer), prepID("1"), ""); err != nil {
		t.Fatal("prepare", err)
	}
	facts, err := fx.s.ReadSQLiteChangeFacts(t.Context(), fx.app, fx.reserved.Database.DatabaseID)
	if err != nil {
		t.Fatal("facts", err)
	}
	requester, _ := datainit.ParseRequester(prepRequester)
	budget, err := sqliteswap.NewResourceBudget(sqliteswap.ResourceLimits{SourceBytes: 12288, InputDBBytes: 8192, InputWALBytes: 4096, PrivateSHMBytes: 1 << 20, CandidateBytes: 1 << 20, JournalBytes: 1 << 20, ConstructionBytes: 12288 + (1 << 20) + 8192, MemoryBytes: 64 << 20, FreeFloorBytes: r.pol.MinimumFreeDiskBytes()})
	if err != nil {
		t.Fatal(err)
	}
	review := sqliteswap.Review{BudgetSHA256: changeBudgetHash(budget), Artifact: []byte("CREATE TABLE notes(id INTEGER);"), Migration: data.AdditiveMigration{Database: "main", Source: desired.SchemaDefinitions[0], Destination: dest, Statements: []string{"CREATE TABLE notes ( id INTEGER )"}, Classes: []data.StatementClass{data.CreateTable}, Catalog: []data.CatalogRow{}}}
	reviewed, err := sqliteswap.EncodeReview(review)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(reviewed)
	bounds, _ := r.pol.SQLiteChangeBounds()
	epoch, _ := data.NewID()
	prefix, err := data.RemotePrefix(facts.Replica.Destination.BasePrefix, facts.Facts.IncarnationID, facts.Facts.DatabaseID, data.ReplicaEpochID(epoch))
	if err != nil {
		t.Fatal(err)
	}
	declaration, _ := sqliteswap.CanonicalSHA256(desired.SchemaCompatibility)
	r.manifest = sqliteswap.Manifest{Budget: budget, Purpose: sqliteswap.MigrateSchema, Requester: requester, Facts: facts.Facts, Safety: facts.Safety, Review: sqliteswap.ReviewRef{SHA256: hex.EncodeToString(sum[:]), Size: len(reviewed)}, Source: review.Migration.Source, Destination: dest, Compatible: []sqliteswap.ReleaseRef{{ReleaseID: facts.Facts.ReleaseID, DeclarationSHA256: declaration}}, Bounds: bounds, NewEpoch: data.ReplicaEpochID(epoch), NewPrefix: prefix, RetentionSHA256: facts.Scope.Retention.EvidenceSHA256, IssuedAt: time.Now().UTC(), ExpiresAt: facts.Safety.ExpiresAt}
	r.planID, err = fx.s.SaveSQLiteChangePlan(t.Context(), r.manifest, review)
	if err != nil {
		t.Fatal("save plan", err)
	}
	r.op = r.operation(ops.SQLiteMigrate, "", "")
	r.bind(r.op)
	_, access := r.deliver()
	destination := facts.Replica.Destination
	r.physical.observation.NewPrefix = &SQLiteChangePrefixObservation{EpochID: r.manifest.NewEpoch, Endpoint: destination.Endpoint, Bucket: destination.Bucket, Prefix: r.manifest.NewPrefix, AccessID: access, Probe: restore.RemoteProbe{State: restore.RemoteEmpty, ObservedAt: time.Now().UTC()}}
	return r
}
func (r *changeFixture) operation(kind ops.Kind, original string, disposition sqliteswap.Disposition) ops.Operation {
	r.t.Helper()
	id, err := r.fx.s.SaveSQLiteChangeInput(r.t.Context(), sqliteswap.Input{App: r.fx.app, PlanID: r.planID, OriginalOperationID: original, Disposition: disposition})
	if err != nil {
		r.t.Fatal(err)
	}
	op, _, err := r.fx.s.CreateOperation(r.t.Context(), ops.Intent{Kind: kind, App: r.fx.app, SecretRef: id, RecoveryOf: original}, prepRequester, fmt.Sprintf("change-%d", time.Now().UnixNano()))
	if err != nil {
		r.t.Fatal(err)
	}
	if err = r.fx.s.TransitionOperation(r.t.Context(), op.ID, ops.Queued, ops.Preflight); err != nil {
		r.t.Fatal(err)
	}
	op.State = ops.Preflight
	return op
}

type changeSource struct {
	hold        *SQLiteSourceHold
	guard       *SQLiteMutationGuard
	observation SQLiteChangeObservation
	closed      bool
	now         func() time.Time
	onCheck     func()
}

func (s *changeSource) SQLiteSourceHold() *SQLiteSourceHold { return s.hold }
func (s *changeSource) RecheckSQLiteChange(_ context.Context, c SQLiteChangeCheck) (SQLiteChangeObservation, error) {
	if s.onCheck != nil {
		s.onCheck()
	}
	if s.closed {
		return SQLiteChangeObservation{}, ErrConflict
	}
	o := s.observation
	o.Check, o.ObservedAt = c, time.Now().UTC()
	if s.now != nil {
		o.ObservedAt = s.now()
	}
	return o, nil
}
func (s *changeSource) Close() error {
	return s.hold.ReleaseSource(func() error { s.closed = true; return nil })
}
func (r *changeFixture) bind(op ops.Operation) {
	r.t.Helper()
	g, err := r.fx.s.AcquireSQLiteMutationGuard(r.t.Context(), r.manifest.Facts.DatabaseID)
	if err != nil {
		r.t.Fatal(err)
	}
	hold, err := g.HoldSource(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	source := changeBundle(r.fx.bundle)
	live := r.fx.location
	live.Inode = 5
	ancestor := live
	ancestor.Inode = 4
	attempt := op.ID
	if op.RecoveryOf != "" {
		attempt = op.RecoveryOf
	}
	staged := sqliteswap.Parent{Absence: &sqliteswap.ParentAbsence{Ancestor: ancestor, OperationID: attempt, DatabaseID: r.manifest.Facts.DatabaseID, Branch: sqliteswap.StagingBranch, From: sqliteswap.MissingChanges}}
	preserved := sqliteswap.Parent{Absence: &sqliteswap.ParentAbsence{Ancestor: ancestor, OperationID: attempt, DatabaseID: r.manifest.Facts.DatabaseID, Branch: sqliteswap.PreservingBranch, From: sqliteswap.MissingChanges}}
	layout := sqliteswap.Layout{OperationID: attempt, DatabaseID: r.manifest.Facts.DatabaseID, Source: source, LiveParent: sqliteswap.Parent{Directory: live}, StagedParent: staged, PreservedParent: preserved}
	r.physical = &changeSource{now: r.fx.s.changeNow, hold: hold, guard: g, observation: SQLiteChangeObservation{Budget: &SQLiteChangeBudgetObservation{Device: r.fx.location.Device, MountID: r.fx.location.MountID, Budget: r.manifest.Budget, FreeBytes: 4 << 30, FreeInodes: 1000, AvailableMemoryBytes: 1 << 30}, Stopped: r.fx.bundle, Source: source, Layout: layout, Locations: sqliteswap.LayoutObservation{Live: sqliteswap.ObserveBundle(layout.LiveParent, source), Staged: sqliteswap.ObserveAbsent(staged), Preserved: sqliteswap.ObserveAbsent(preserved)}, Host: sqliteprep.Observation{Replica: sqliteprep.Stopped, WritersStopped: true, JobsAbsent: true, Owned: true, Schema: data.SQLiteSchemaObservation{DatabaseID: r.manifest.Facts.DatabaseID, State: data.VerifiedSchema, Marker: r.manifest.Source.Marker, CatalogSHA256: r.manifest.Source.CatalogSHA256, ObservedAt: time.Now().UTC()}}}}
	r.cap, err = r.fx.s.BindSQLiteChangeSource(r.t.Context(), op.ID, g, r.physical, r.pol, r.manifest.Facts.TargetSHA256)
	if err != nil {
		r.t.Fatal("bind", err)
	}
	r.journal = r.fx.s.SQLiteChangeJournal(r.cap)
	cap := r.cap
	r.t.Cleanup(func() { _ = cap.Close(); _ = g.Release() })
}
func changeBundle(b sqliteprep.StoppedBundle) sqliteswap.BundleSeal {
	return sqliteswap.BundleSeal{Directory: b.Location, DB: changeMember(b.DB), WAL: changeMember(b.WAL), SHM: changeMember(b.SHM), Journal: changeMember(b.Journal), Metadata: sqliteswap.MemberSeal{Kind: sqliteswap.Absent}, OtherNamesSHA256: sqliteswap.EmptyNamesSHA256}
}
func changeMember(m sqliteprep.Member) sqliteswap.MemberSeal {
	if m.Presence == sqliteprep.Absent {
		return sqliteswap.MemberSeal{Kind: sqliteswap.Absent}
	}
	return sqliteswap.MemberSeal{Kind: sqliteswap.Regular, Device: m.Device, Inode: m.Inode, UID: m.UID, GID: m.GID, Mode: m.Mode, Links: m.Links, Size: m.Size, MtimeNS: m.MtimeNS}
}

func (r *changeFixture) deliver() (uint64, string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Join(r.fx.s.dir, "credentials"), 0700); err != nil {
		r.t.Fatal(err)
	}
	journal := r.fx.s.SQLiteChangeCredentials(r.physical.guard, r.pol, r.manifest.Facts.TargetSHA256, r.planID)
	service := backupcredentials.Service{Requester: prepRequester, Journal: journal, Files: backupcredentials.Files{Root: filepath.Join(r.fx.s.dir, "credentials")}, Scope: journal.Scope, Lock: func(context.Context) (func(), error) { return func() {}, nil }}
	plan, err := service.Plan(r.t.Context(), r.fx.app, nil)
	if err != nil {
		r.t.Fatal("delivery plan", err)
	}
	packet, err := backupcredentials.DecodePacket([]byte(`{"access_key_id":"synthetic-key","secret_access_key":"synthetic-secret"}`))
	if err != nil {
		r.t.Fatal(err)
	}
	defer packet.Clear()
	receipt, err := service.Deliver(r.t.Context(), plan, packet)
	if err != nil {
		r.t.Fatal("delivery", err)
	}
	var access string
	if err = r.fx.s.db.QueryRowContext(r.t.Context(), "SELECT id FROM data_sqlite_epoch_access WHERE receipt_id=?", changeCredentialID("receipt", plan.ID)).Scan(&access); err != nil {
		r.t.Fatal(err)
	}
	return receipt.Version, access
}

type sourceCredentialJournal struct {
	state *Store
	plans map[string]backupcredentials.Plan
}

func (j *sourceCredentialJournal) RecordPlan(ctx context.Context, p backupcredentials.Plan) error {
	j.plans[p.ID] = p
	return j.state.SaveCredentialRecord(ctx, changeCredentialRecord(p, "plan"))
}
func (j *sourceCredentialJournal) LoadPlan(_ context.Context, id string) (backupcredentials.Plan, error) {
	return j.plans[id], nil
}
func (j *sourceCredentialJournal) RecordReceipt(ctx context.Context, r backupcredentials.Receipt) error {
	p := j.plans[r.PlanID]
	record := changeCredentialRecord(p, "receipt")
	record.ReceivedAt = r.ReceivedAt
	return j.state.SaveCredentialRecord(ctx, record)
}
func (r *changeFixture) deliverSourceUntil(expiry *time.Time) uint64 {
	r.t.Helper()
	root := filepath.Join(r.fx.s.dir, "credentials")
	if err := os.MkdirAll(root, 0700); err != nil {
		r.t.Fatal(err)
	}
	release, err := r.fx.s.CurrentRelease(r.t.Context(), r.fx.app)
	if err != nil {
		r.t.Fatal(err)
	}
	p, _, err := r.fx.s.LoadPlan(r.t.Context(), release.PlanID)
	if err != nil {
		r.t.Fatal(err)
	}
	target, _ := sqliteswap.CanonicalSHA256(p.Target)
	journal := &sourceCredentialJournal{state: r.fx.s, plans: map[string]backupcredentials.Plan{}}
	service := backupcredentials.Service{Requester: prepRequester, Journal: journal, Files: backupcredentials.Files{Root: root}, Lock: func(context.Context) (func(), error) { return func() {}, nil }, Scope: func(ctx context.Context, app string) (backupcredentials.Scope, error) {
		scopes, err := r.fx.s.ReadCredentialScopes(ctx, app)
		if err != nil {
			return backupcredentials.Scope{}, err
		}
		b := scopes[0].Replica
		return backupcredentials.Scope{TargetHash: "sha256:" + target, App: app, CredentialRef: b.Destination.CredentialRef, Destination: string(b.Destination.Reference), Binding: string(b.BindingID), Epoch: string(b.EpochID), PolicyHash: r.pol.Hash()}, nil
	}}
	plan, err := service.Plan(r.t.Context(), r.fx.app, expiry)
	if err != nil {
		r.t.Fatal(err)
	}
	rawPacket := `{"access_key_id":"synthetic-source","secret_access_key":"synthetic-source-secret"}`
	if expiry != nil {
		rawPacket = fmt.Sprintf(`{"access_key_id":"synthetic-source","secret_access_key":"synthetic-source-secret","expires_at":%q}`, expiry.Format(time.RFC3339Nano))
	}
	packet, err := backupcredentials.DecodePacket([]byte(rawPacket))
	if err != nil {
		r.t.Fatal(err)
	}
	defer packet.Clear()
	receipt, err := service.Deliver(r.t.Context(), plan, packet)
	if err != nil {
		r.t.Fatal(err)
	}
	return receipt.Version
}
