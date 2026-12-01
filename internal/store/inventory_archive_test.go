//go:build linux

package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/target"
)

func retireEmptyRemoval(t *testing.T, r *removalFixture, s *Store, p archive.Plan) {
	t.Helper()
	ctx := context.Background()
	r.plan = p
	r.task = r.createTask(ops.SQLiteRetire, "", "")
	o := r.claim()
	for _, stage := range []archive.Stage{archive.WritersStopIntent, archive.WritersStopped, archive.CoverageIntent} {
		var err error
		o, err = s.AdvanceArchive(ctx, o, stage)
		if err != nil {
			t.Fatal(err)
		}
	}
	d := sqliteArchiveDatabase(t, p.Candidate.Databases[0])
	fresh := *d.Allocation
	fresh.AllocatedAt = time.Now().UTC()
	coverage := []archive.Coverage{archive.SQLiteCoverageVariant(archive.SQLiteCoverage{DatabaseID: d.Binding.DatabaseID, WritersQuiescedAt: fresh.AllocatedAt, Empty: &fresh, Observation: data.SQLiteSchemaObservation{DatabaseID: d.Binding.DatabaseID, State: data.AllocatedEmpty, Marker: data.EmptyMarker, CatalogSHA256: data.EmptyCatalogSHA256, ObservedAt: fresh.AllocatedAt}})}
	var err error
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
	old := removalReadyToFinish(t, r, o)
	done := archive.Disposition{ArchiveID: p.ArchiveID, Sequence: old.Sequence + 1, Stage: archive.Retired}
	if _, _, err = s.FinishRemoval(ctx, r.task.ID, o, old, done, r.guard); err != nil {
		t.Fatal(err)
	}
	if err = r.guard.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveOnlyRetirementThroughProductionCollector(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(map[bool]string{false: "prepared only", true: "published"}[published], func(t *testing.T) {
			ctx := context.Background()
			base := newRemovalFixtureMode(t, false, false)
			s := openTest(t)
			collector, runner, _, _, _ := inventoryLifecycleFixture(t, s)
			runner["podman --remote=false secret ls --format {{.ID}} {{.Name}}"] = ""
			initial, err := collector.Collect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			req := dataRequest()
			req.PolicyHash = base.policy.Hash()
			reserved, err := s.ReserveDatabase(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			loc := sqliteprep.Location{Device: 7, Inode: 9, MountID: 1, Mode: 0700}
			allocation := data.AllocationReceipt{DatabaseID: reserved.Database.DatabaseID, IncarnationID: reserved.Database.IncarnationID, RootDevice: 7, RootInode: 8, DirectoryDevice: loc.Device, DirectoryInode: loc.Inode, AllocatedAt: time.Now().UTC().Add(-time.Minute)}
			if err = s.RecordAllocation(ctx, allocation); err != nil {
				t.Fatal(err)
			}
			fx := &prepFixture{t: t, s: s, app: req.App, reserved: reserved, location: loc, bundle: sqliteprep.StoppedBundle{Location: loc, DB: sqliteprep.Member{Presence: sqliteprep.Absent}, WAL: sqliteprep.Member{Presence: sqliteprep.Absent}, SHM: sqliteprep.Member{Presence: sqliteprep.Absent}, Journal: sqliteprep.Member{Presence: sqliteprep.Absent}}}
			if err = os.Mkdir(filepath.Join(s.dir, "replica-locks"), 0700); err != nil {
				t.Fatal(err)
			}
			fx.commitReplica()
			fx.recordCredential(time.Now().UTC().Add(2 * time.Hour))
			r := &removalFixture{t: t, fx: fx, databases: []*prepFixture{fx}, policy: base.policy}
			if published {
				in := fixture(t)
				in.Snapshot = initial
				in.State.Target = initial.Identity
				in.Desired.Name = spec.Name(req.App)
				in.Desired.Secrets = []policy.Secret{}
				created, err := plan.Build(in)
				if err != nil || created.Kind != plan.Create {
					t.Fatal(created.Conflicts, err)
				}
				planID, err := s.SavePlan(ctx, created, in.Desired)
				if err != nil {
					t.Fatal(err)
				}
				rel := Release{ID: "archived-release", PlanID: planID, Image: created.Image, HostPort: created.HostPort, Secrets: created.Secrets, Units: []target.Unit{{Name: req.App + ".container", Hash: "sha256:" + strings.Repeat("b", 64)}}, CaddyFile: target.CaddyFile{Name: req.App + ".caddy", Hash: "sha256:" + strings.Repeat("c", 64)}}
				commitTestRelease(t, s, req.App, rel, "archived-release")
			}
			candidate, refs, err := s.RemovalCandidate(ctx, req.App)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			bounds, _ := r.policy.SQLiteRemovalBounds()
			candidate.Databases[0] = candidate.Databases[0].WithRetention(base.plan.Candidate.Databases[0].Retention())
			// Update policy retention to match candidate retention.
			id, err := data.NewID()
			if err != nil {
				t.Fatal(err)
			}
			gen, err := s.Generation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			p := archive.Plan{ArchiveID: data.ArchiveID(id), Requester: prepRequester, PolicyHash: r.policy.Hash(), TargetHash: "sha256:" + strings.Repeat("b", 64), Generation: gen, CreatedAt: now, Candidate: candidate, Removal: &archive.Removal{Bounds: bounds, Points: refs, ExpiresAt: now.Add(15 * time.Minute)}, Trees: []data.ArchiveTree{{Root: candidate.Databases[0].Reference().Root, RootDevice: 7, RootInode: 8, SourceDevice: 7, SourceInode: 4, SourceRelative: "apps/" + string(candidate.Incarnation), ArchiveRelative: "archives/" + id}}}
			p.ID, err = p.Fingerprint()
			if err != nil || !p.Valid() {
				t.Fatal("invalid removal plan", err)
			}
			if err = s.SaveArchivePlan(ctx, p); err != nil {
				t.Fatal(err)
			}
			retireEmptyRemoval(t, r, s, p)

			control, err := s.InventoryState(ctx)
			if err != nil || published && (control.Target == nil || *control.Target != initial.Identity) {
				t.Fatal("archive retirement lost deployment target", control, err)
			}
			var removals int
			if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM apps WHERE retired_at IS NOT NULL AND archive_id IS NULL").Scan(&removals); err != nil || removals != 0 {
				t.Fatal("archive-only fixture has non-archive removal receipts", removals, err)
			}
			in := fixture(t)
			in.Desired.Name = spec.Name(p.Candidate.App)
			in.Desired.Secrets = []policy.Secret{}
			for _, recreate := range []bool{false, true} {
				if recreate {
					if _, err = s.ReserveDatabase(ctx, dataRequest()); err != nil {
						t.Fatal(err)
					}
				}
				observed, err := collector.Collect(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, app := range *observed.Apps.Value {
					if app.Name == p.Candidate.App && app.AllocatedHostPort.Status != target.Absent {
						t.Fatalf("retired app still reserves a port (recreated=%t): %+v", recreate, app)
					}
				}
				in.Snapshot = observed
				in.State, err = s.LoadBrineState(ctx, observed.Identity, *observed.Generation.Value)
				if err != nil {
					t.Fatal(err)
				}
				in.Desired.Name = "another"
				created, err := plan.Build(in)
				if err != nil || created.Kind != plan.Create || created.HostPort != 20000 {
					t.Fatalf("archive-only history blocked another app (recreated=%t): %+v %v", recreate, created, err)
				}
			}
			if published {
				runner[`podman --remote=false ps --all --format {"name":{{json .Names}},"unit":{{json (.Label "PODMAN_SYSTEMD_UNIT")}}}`] = `{"name":"systemd-` + p.Candidate.App + `","unit":"` + p.Candidate.App + `.service"}`
				in.Snapshot, err = collector.Collect(ctx)
				if err != nil {
					t.Fatal(err)
				}
				in.Desired.Name = spec.Name(p.Candidate.App)
				own, err := plan.Build(in)
				if err != nil || own.Kind != plan.Conflict {
					t.Fatal("unknown own runtime accepted", own.Conflicts, err)
				}
				unknownPort := false
				for _, conflict := range own.Conflicts {
					if conflict.Code == "unknown_facts" && conflict.Field == "app.port" {
						unknownPort = true
					}
				}
				if !unknownPort {
					t.Fatal("own runtime port was not unknown", own.Conflicts)
				}
				collector.IdentityKey = []byte("another-fixture-target")
				foreign, err := collector.Collect(ctx)
				if err != nil || foreign.Generation.Status != target.Unknown {
					t.Fatal("archive retirement trusted on another target", foreign.Generation, err)
				}
			}
		})
	}
}

func TestPreparedOnlyAppAlongsideCommittedRelease(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	storedArchivePlan(t, s)
	collector, _, _, _, _ := inventoryLifecycleFixture(t, s)
	in := fixture(t)
	var err error
	in.Snapshot, err = collector.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in.State.Target = in.Snapshot.Identity
	created, err := plan.Build(in)
	if err != nil || created.Kind != plan.Create {
		t.Fatal(created.Conflicts, err)
	}
	id, err := s.SavePlan(ctx, created, in.Desired)
	if err != nil {
		t.Fatal(err)
	}
	r := Release{ID: "deployed-release", PlanID: id, Image: created.Image, HostPort: created.HostPort, Secrets: created.Secrets, Units: []target.Unit{{Name: "hello.container", Hash: "sha256:" + strings.Repeat("b", 64)}}, CaddyFile: target.CaddyFile{Name: "hello.caddy", Hash: "sha256:" + strings.Repeat("c", 64)}}
	r = commitTestRelease(t, s, "hello", r, "deployed-release")
	in.Snapshot, err = collector.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in.State, err = s.LoadBrineState(ctx, in.Snapshot.Identity, *in.Snapshot.Generation.Value)
	if err != nil {
		t.Fatal(err)
	}
	in.Snapshot.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: r.CaddyGeneration, Files: []target.CaddyFile{r.CaddyFile}})
	in.Snapshot.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{{Name: r.CaddyFile.Name, App: "hello", Domains: target.Known([]string{"hello.example.com"})}})
	in.Desired.Name, in.Desired.Secrets = "another", []policy.Secret{}
	in.Desired.Domains = []spec.Domain{"another.example.test"}
	created, err = plan.Build(in)
	if err != nil || created.Kind != plan.Create || created.HostPort == r.HostPort {
		t.Fatal("prepared app blocked admission or committed port reused", created, err)
	}
}
