//go:build linux

package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
)

func storedArchivePlan(t *testing.T, s *Store) archive.Plan {
	t.Helper()
	ctx := context.Background()
	req := dataRequest()
	r, err := s.ReserveDatabase(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	a := data.AllocationReceipt{DatabaseID: r.Database.DatabaseID, IncarnationID: r.Database.IncarnationID, RootDevice: 1, RootInode: 2, DirectoryDevice: 1, DirectoryInode: 3, AllocatedAt: now.Add(-time.Minute)}
	if err = s.RecordAllocation(ctx, a); err != nil {
		t.Fatal(err)
	}
	c, err := s.ArchiveCandidate(ctx, req.App)
	if err != nil {
		t.Fatal(err)
	}
	c.Databases[0] = c.Databases[0].WithRetention([]data.RetentionEvidence{{Destination: req.Destination.Reference, Endpoint: req.Destination.Endpoint, Bucket: req.Destination.Bucket, BasePrefix: req.Destination.BasePrefix, VerificationID: strings.Repeat("f", 32), VerifiedAt: now.Format(time.RFC3339Nano), FreshnessSeconds: 3600, NoObjectExpiration: true}})
	id, err := data.NewID()
	if err != nil {
		t.Fatal(err)
	}
	p := archive.Plan{ArchiveID: data.ArchiveID(id), Requester: "deploy:" + strings.Repeat("a", 64), PolicyHash: req.PolicyHash, TargetHash: "sha256:" + strings.Repeat("b", 64), CreatedAt: now, Candidate: c, Trees: []data.ArchiveTree{{Root: r.Database.Root, RootDevice: 1, RootInode: 2, SourceDevice: 1, SourceInode: 4, SourceRelative: "apps/" + string(c.Incarnation), ArchiveRelative: "archives/" + id}}}
	p.ID, err = p.Fingerprint()
	if err != nil || !p.Valid() {
		t.Fatal("invalid plan", err)
	}
	if err = s.SaveArchivePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestArchiveJournalPreparationAndImmutableHistory(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	p := storedArchivePlan(t, s)
	o, err := s.ClaimArchive(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := s.ReadReplicaPermit(ctx, sqliteArchiveDatabase(t, p.Candidate.Databases[0]).Binding.DatabaseID)
	if err != nil || permit.FenceState != "held" {
		t.Fatal("no durable fence", permit, err)
	}
	if _, err = s.ClaimArchive(ctx, p); err == nil {
		t.Fatal("second attempt claimed")
	}
	stale := o
	if _, err = s.AdvanceArchive(ctx, o, archive.CoverageIntent); !errors.Is(err, ErrConflict) {
		t.Fatal("skipped boundary admitted", err)
	}
	for _, stage := range []archive.Stage{archive.WritersStopIntent, archive.WritersStopped, archive.CoverageIntent} {
		o, err = s.AdvanceArchive(ctx, o, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.AdvanceArchive(ctx, stale, archive.WritersStopIntent); !errors.Is(err, ErrConflict) {
		t.Fatal("stale operation admitted", err)
	}
	d := sqliteArchiveDatabase(t, p.Candidate.Databases[0])
	now := time.Now().UTC()
	fresh := *d.Allocation
	fresh.AllocatedAt = now
	coverage := []archive.Coverage{archive.SQLiteCoverageVariant(archive.SQLiteCoverage{DatabaseID: d.Binding.DatabaseID, WritersQuiescedAt: now, Empty: &fresh, Observation: data.SQLiteSchemaObservation{DatabaseID: d.Binding.DatabaseID, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: now}})}
	o, err = s.SaveArchiveCoverage(ctx, o, coverage)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []archive.Stage{archive.ReplicaStopIntent, archive.Quiesced} {
		o, err = s.AdvanceArchive(ctx, o, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	m := archive.Manifest{Plan: p, OperationID: o.ID, Coverage: coverage, QuiescedAt: time.Now().UTC(), PreparedAt: time.Now().UTC()}
	o, err = s.SaveArchiveManifest(ctx, o, m)
	if err != nil {
		t.Fatal(err)
	}
	read, exists, err := s.ReadArchiveOperation(ctx, p.ID)
	if err != nil || !exists || !reflect.DeepEqual(o, read) {
		t.Fatal("operation changed", err)
	}
	restored, err := s.ReadArchiveManifest(ctx, p.ArchiveID)
	if err != nil || !reflect.DeepEqual(restored, m) {
		t.Fatal("manifest changed", err)
	}
	if _, err = s.ArchiveCandidate(ctx, p.Candidate.App); !errors.Is(err, ErrConflict) {
		t.Fatal("fenced data became eligible again", err)
	}
	var active string
	if err = s.db.QueryRowContext(ctx, "SELECT id FROM apps WHERE name=? AND retired_at IS NULL", p.Candidate.App).Scan(&active); err != nil || active != string(p.Candidate.Incarnation) {
		t.Fatal("preparation retired incarnation", err)
	}
}
func TestArchiveCandidateRefusesUnsettledInitialization(t *testing.T) {
	s := openTest(t)
	p, _ := storeInitPlan(t, s)
	startTestInitOp(t, s, p, "archive-unsettled-init")
	if _, err := s.ClaimInitialization(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveCandidate(context.Background(), p.Request.App); !errors.Is(err, ErrConflict) {
		t.Fatal("unsettled initialization admitted", err)
	}
}
func TestArchiveManifestCannotReplaceVerifiedCoverage(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	p := storedArchivePlan(t, s)
	o, err := s.ClaimArchive(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []archive.Stage{archive.WritersStopIntent, archive.WritersStopped, archive.CoverageIntent} {
		o, err = s.AdvanceArchive(ctx, o, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	d := sqliteArchiveDatabase(t, p.Candidate.Databases[0])
	now := time.Now().UTC()
	fresh := *d.Allocation
	fresh.AllocatedAt = now
	coverage := []archive.Coverage{archive.SQLiteCoverageVariant(archive.SQLiteCoverage{DatabaseID: d.Binding.DatabaseID, WritersQuiescedAt: now, Empty: &fresh, Observation: data.SQLiteSchemaObservation{DatabaseID: d.Binding.DatabaseID, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: now}})}
	o, err = s.SaveArchiveCoverage(ctx, o, coverage)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []archive.Stage{archive.ReplicaStopIntent, archive.Quiesced} {
		o, err = s.AdvanceArchive(ctx, o, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(coverage)
	coverage = nil
	if err = json.Unmarshal(raw, &coverage); err != nil {
		t.Fatal(err)
	}
	changed, _ := coverage[0].SQLite()
	changed.Observation.ObservedAt = now.Add(time.Nanosecond)
	coverage[0] = archive.SQLiteCoverageVariant(changed)
	m := archive.Manifest{Plan: p, OperationID: o.ID, Coverage: coverage, QuiescedAt: time.Now().UTC(), PreparedAt: time.Now().UTC()}
	if _, err = s.SaveArchiveManifest(ctx, o, m); !errors.Is(err, ErrConflict) {
		t.Fatal("changed coverage admitted", err)
	}
}

func explainQueryPlanDetails(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(query, err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "\n")
}

func TestArchiveLookupsUseIndexesAndPlansStayImmutable(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	p := storedArchivePlan(t, s)
	o, err := s.ClaimArchive(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	var planCount int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM plans").Scan(&planCount); err != nil || planCount != 1 {
		t.Fatalf("unexpected plans row count %d (expected only immutable archive_plan): %v", planCount, err)
	}
	cases := []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{
			name:  "plan_by_archive_id",
			query: "SELECT id,canonical,content_hash FROM plans WHERE kind=? AND archive_id=?",
			args:  []any{archivePlanKind, p.ArchiveID},
			want:  "plans_archive_id",
		},
		{
			name:  "attempt_by_archive_id",
			query: "SELECT id,archive_op_id FROM operations WHERE archive_id=?",
			args:  []any{p.ArchiveID},
			want:  "operations_archive_id",
		},
		{
			name:  "attempt_by_plan_id",
			query: "SELECT id,archive_op_id FROM operations WHERE archive_plan_id=?",
			args:  []any{p.ID},
			want:  "operations_archive_plan_id",
		},
		{
			name:  "attempt_by_operation_id",
			query: "SELECT id,archive_op_id FROM operations WHERE archive_op_id=?",
			args:  []any{o.ID},
			want:  "operations_archive_op_id",
		},
		{
			name:  "claims_by_app_id",
			query: "SELECT archive_claim FROM operations WHERE app_id=? AND archive_id IS NOT NULL ORDER BY id",
			args:  []any{p.Candidate.Incarnation},
			want:  "operations_app_archive",
		},
		{
			name:  "events_by_operation",
			query: "SELECT payload,created_at FROM events WHERE operation_id=? AND kind=? ORDER BY seq",
			args:  []any{o.ID, archiveStageEvent},
			want:  "PRIMARY KEY",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			planText := explainQueryPlanDetails(t, s, tc.query, tc.args...)
			if strings.Contains(planText, "SCAN plans") || strings.Contains(planText, "SCAN operations") || strings.Contains(planText, "SCAN events") {
				t.Fatalf("%s performed table scan: %s", tc.name, planText)
			}
			if !strings.Contains(planText, tc.want) {
				t.Fatalf("%s did not use expected index %q: %s", tc.name, tc.want, planText)
			}
		})
	}
}

func TestClaimArchiveProducesValidOperationForPollingAndListUnfinished(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	p := storedArchivePlan(t, s)
	o, err := s.ClaimArchive(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s.GetOperation(ctx, o.ID)
	if err != nil || loaded.ID != o.ID {
		t.Fatalf("GetOperation failed for claimed archive: %+v %v", loaded, err)
	}
	unfinished, err := s.ListUnfinished(ctx)
	if err != nil || len(unfinished) != 1 || unfinished[0].ID != o.ID {
		t.Fatalf("ListUnfinished failed for claimed archive: %+v %v", unfinished, err)
	}
	events, err := s.EventsAfter(ctx, o.ID, 0, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("EventsAfter failed or leaked internal archive events: %+v %v", events, err)
	}
}
