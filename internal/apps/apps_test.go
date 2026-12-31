package apps

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	invpkg "github.com/ShaulLavo/brine/internal/inventory"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type fakeStore struct {
	releaseReads []string
	state        plan.BrineState
	previous     ops.Release
	releases     map[string]ops.Release
	desired      map[string]policy.Desired
	plans        map[string]plan.Plan
	last         ops.Operation
	saved        []plan.Plan
}

func (s *fakeStore) LoadBrineState(_ context.Context, id target.Identity, gen uint64) (plan.BrineState, error) {
	s.state.Target = id
	s.state.Generation = gen
	return s.state, nil
}
func (s *fakeStore) PreviousRelease(context.Context, string) (ops.Release, error) {
	if s.previous.ID == "" {
		return ops.Release{}, store.ErrNotFound
	}
	return s.previous, nil
}
func (s *fakeStore) ReleaseByID(_ context.Context, _ string, id string) (ops.Release, error) {
	s.releaseReads = append(s.releaseReads, id)
	if r, ok := s.releases[id]; ok {
		return r, nil
	}
	return ops.Release{}, store.ErrNotFound
}
func (s *fakeStore) LastOperation(context.Context, string) (ops.Operation, error) {
	if s.last.ID == "" {
		return ops.Operation{Kind: ops.Deploy}, store.ErrNotFound
	}
	return s.last, nil
}
func (s *fakeStore) LoadPlan(_ context.Context, id string) (plan.Plan, policy.Desired, error) {
	d, ok := s.desired[id]
	if !ok {
		return plan.Plan{}, d, store.ErrNotFound
	}
	return s.plans[id], d, nil
}
func (s *fakeStore) SavePlan(_ context.Context, p plan.Plan, d policy.Desired) (string, error) {
	s.saved = append(s.saved, p)
	s.desired[p.Hash] = d
	return p.Hash, nil
}

type inventory struct{ snapshot target.Snapshot }

func (i inventory) Collect(context.Context) (target.Snapshot, error) { return i.snapshot, nil }

func loadPolicy(p policy.Policy) func(context.Context) (policy.Policy, error) {
	return func(context.Context) (policy.Policy, error) { return p, nil }
}

// editedPolicy is the fixture policy after an operator replaced from with to.
func editedPolicy(t *testing.T, from, to string) policy.Policy {
	t.Helper()
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("Registry.Example.com:5000"), []byte("ghcr.io"))
	edited := bytes.Replace(raw, []byte(from), []byte(to), 1)
	if bytes.Equal(edited, raw) {
		t.Fatal("policy edit changed nothing")
	}
	pol, err := policy.Parse(edited)
	if err != nil {
		t.Fatal(err)
	}
	return pol
}

func fixture(t *testing.T) (Service, *fakeStore, target.Snapshot) {
	t.Helper()
	read := func(path string) []byte {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	snap, e := target.Decode(read("../target/testdata/one-app.json"))
	if e != nil {
		t.Fatal(e)
	}
	pol, e := policy.Parse(bytes.ReplaceAll(read("../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
	if e != nil {
		t.Fatal(e)
	}
	app, e := spec.Parse(bytes.ReplaceAll(read("../spec/testdata/valid-minimal.toml"), []byte("example/hello"), []byte("team/hello")))
	if e != nil {
		t.Fatal(e)
	}
	d, e := policy.Normalize(app, pol)
	if e != nil {
		t.Fatal(e)
	}
	a := (*snap.Apps.Value)[0]
	image := plan.Image{Digest: a.Image.Value.Digest, Platform: a.Image.Value.Platform, ManifestDigest: target.Observation[string]{Status: target.Unknown}}
	current := plan.CurrentRelease{App: "hello", ID: "current", PlanID: "current-plan", Desired: d, Image: image, HostPort: *a.AllocatedHostPort.Value, Secrets: []plan.SecretBinding{}, Units: append([]target.Unit{}, (*a.QuadletUnits.Value)...), CaddyFile: snap.CaddyConfig.Value.Files[0]}
	old := d
	old.Image = spec.ImageReference(strings.ReplaceAll(string(d.Image), strings.Repeat("a", 64), strings.Repeat("e", 64)))
	oldImage := image
	oldImage.Digest = "sha256:" + strings.Repeat("e", 64)
	previous := ops.Release{ID: "previous", PlanID: "old-plan", Image: oldImage}
	s := &fakeStore{state: plan.BrineState{Releases: []plan.CurrentRelease{current}}, previous: previous, releases: map[string]ops.Release{"previous": previous, "current": {ID: "current", PlanID: "current-plan"}}, desired: map[string]policy.Desired{"old-plan": old}, plans: map[string]plan.Plan{"old-plan": {App: "hello", Target: snap.Identity, Image: oldImage}}}
	older := previous
	older.ID = "older"
	older.PlanID = "older-plan"
	s.releases["older"] = older
	s.desired["older-plan"] = old
	s.plans["older-plan"] = s.plans["old-plan"]
	return Service{Store: s, Inventory: inventory{snap}, LoadPolicy: loadPolicy(pol), Probe: probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) { return true, nil })}, s, snap
}
func TestStatus(t *testing.T) {
	for _, kind := range []string{"healthy", "drifted", "failed", "empty", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			service, s, snap := fixture(t)
			active := target.Known(true)
			(*snap.Apps.Value)[0].UnitActive = &active
			if kind == "drifted" {
				(*(*snap.Apps.Value)[0].QuadletUnits.Value)[0].Hash = "sha256:" + strings.Repeat("f", 64)
			}
			if kind == "failed" {
				s.last = ops.Operation{Kind: ops.Deploy, ID: "failed-op", State: ops.Failed}
			}
			if kind == "empty" {
				s.state.Releases = []plan.CurrentRelease{}
			}
			if kind == "unknown" {
				snap.Apps = target.Observation[[]target.App]{Status: target.Unknown}
			}
			service.Inventory = inventory{snap}
			got, e := service.Status(context.Background(), "")
			if e != nil {
				t.Fatal(e)
			}
			if len(s.saved) != 0 {
				t.Fatal("status saved a plan")
			}
			if kind == "empty" {
				if len(got.Apps) != 0 || got.Apps == nil {
					t.Fatal(got)
				}
				return
			}
			a := got.Apps[0]
			if a.Current.ID != "current" || a.Previous.ID != "previous" {
				t.Fatal(a)
			}
			if kind == "healthy" && (a.Health.Direct != "healthy" || a.Drift.State != "in_sync" || a.Health.UnitActive.Value == nil || !*a.Health.UnitActive.Value) {
				t.Fatal(a)
			}
			if kind == "drifted" && a.Drift.State != "drifted" {
				t.Fatal(a)
			}
			if kind == "failed" && a.LastOperation.State != ops.Failed {
				t.Fatal(a)
			}
			if kind == "unknown" && a.Drift.State != "unknown" {
				t.Fatal(a)
			}
		})
	}
}
func TestRollback(t *testing.T) {
	for _, id := range []string{"", "older"} {
		t.Run("target_"+id, func(t *testing.T) {
			service, s, _ := fixture(t)
			got, e := service.Rollback(context.Background(), "hello", id)
			if e != nil {
				t.Fatal(e)
			}
			if got.PlanID == "" || got.ReleaseID != expectedRelease(id) || got.Compatibility != "stateless_compatible" || len(s.saved) != 1 || s.saved[0].Kind != plan.Update {
				t.Fatal(got, s.saved)
			}
			diff := got.Diff.Image
			if diff == nil || diff.From.Digest == diff.To.Digest {
				t.Fatal(got.Diff)
			}
		})
	}
	for _, kind := range []string{"unknown", "current", "compatibility", "persistent_target", "persistent_current", "app", "no_previous"} {
		t.Run("refuse_"+kind, func(t *testing.T) {
			service, s, _ := fixture(t)
			id := ""
			app := "hello"
			switch kind {
			case "unknown":
				id = "missing"
			case "current":
				id = "current"
			case "compatibility":
				d := s.desired["old-plan"]
				d.SchemaVersion = 2
				s.desired["old-plan"] = d
			case "persistent_target":
				d := s.desired["old-plan"]
				d.Runtime = &data.RuntimeIdentity{UID: 1000, GID: 1000}
				s.desired["old-plan"] = d
			case "persistent_current":
				s.state.Releases[0].Desired.Runtime = &data.RuntimeIdentity{UID: 1000, GID: 1000}
			case "app":
				app = "other"
			case "no_previous":
				s.previous = ops.Release{}
			}
			_, e := service.Rollback(context.Background(), app, id)
			var domain *result.Error
			if !errors.As(e, &domain) || len(s.saved) != 0 {
				t.Fatal(e, s.saved)
			}
			if slices.Contains([]string{"compatibility", "persistent_target", "persistent_current"}, kind) && domain.Code() != result.RecoveryRequired {
				t.Fatal(e)
			}
		})
	}
}

func TestRollbackIsAuthorizedByCurrentPolicy(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"unrelated edit", `hello = ["hello-token"]`, "hello = [\"hello-token\"]\nother = [\"other-token\"]"},
		{"registry revoked", `["team"]`, `["elsewhere"]`},
		{"domain revoked", `"*.Example.com", `, ""},
		{"memory ceiling lowered", "memory_mb = 512", "memory_mb = 256"},
		{"secret revoked", `["hello-token"]`, `["another-token"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, s, snap := fixture(t)
			recorded := s.desired["old-plan"]
			recorded.Secrets = []policy.Secret{{Name: "TOKEN", Reference: "hello-token"}}
			s.desired["old-plan"] = recorded
			version := target.Secret{Name: "brine.hello.hello-token.v1", ID: "fixture-token-001"}
			s.previous.Secrets = []plan.SecretBinding{{Environment: "TOKEN", Reference: "hello-token", VersionName: version.Name, ID: version.ID}}
			(*snap.Apps.Value)[0].Secrets = target.Known([]target.Secret{version})
			pol := editedPolicy(t, tc.from, tc.to)
			service.LoadPolicy = loadPolicy(pol)
			got, err := service.Rollback(t.Context(), "hello", "")
			if tc.name != "unrelated edit" {
				var refused *policy.Refusal
				if !errors.As(err, &refused) || len(s.saved) != 0 {
					t.Fatalf("revoked release planned %+v with %v, saved %d", got, err, len(s.saved))
				}
				return
			}
			if err != nil || got.Kind != plan.Update || len(s.saved) != 1 {
				t.Fatal(got, err)
			}
			want := recorded
			want.PolicyVersion, want.PolicyHash = pol.Version(), pol.Hash()
			if desired := s.desired[got.PlanID]; !reflect.DeepEqual(desired, want) {
				t.Fatalf("rollback plans %+v, want the recorded input under the current policy %+v", desired, want)
			}
			if p := s.saved[0]; p.PolicyHash != pol.Hash() || !reflect.DeepEqual(p.Image, s.previous.Image) || !reflect.DeepEqual(p.Secrets, s.previous.Secrets) {
				t.Fatalf("rollback changed recorded evidence: %+v", p)
			}
		})
	}
}

type probeFunc func(context.Context, target.Port, policy.Health) (bool, error)

func (f probeFunc) Check(c context.Context, p target.Port, h policy.Health) (bool, error) {
	return f(c, p, h)
}
func TestStatusProbeBounds(t *testing.T) {
	service, _, snap := fixture(t)
	active := target.Known(true)
	(*snap.Apps.Value)[0].UnitActive = &active
	service.Inventory = inventory{snap}
	calls := 0
	service.Probe = probeFunc(func(c context.Context, p target.Port, h policy.Health) (bool, error) {
		calls++
		deadline, ok := c.Deadline()
		if !ok || time.Until(deadline) > DirectProbeTimeout {
			t.Fatal("unbounded probe")
		}
		return false, errors.New("failed")
	})
	got, e := service.Status(context.Background(), "hello")
	if e != nil || calls != 1 || got.Apps[0].Health.Direct != "unhealthy" {
		t.Fatal(got, e, calls)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	got, e = service.Status(ctx, "hello")
	if e != nil || calls != 1 || got.Apps[0].Health.Direct != "not_checked" {
		t.Fatal(got, e, calls)
	}
}

func expectedRelease(id string) string {
	if id == "" {
		return "previous"
	}
	return id
}

func TestRollbackNoOpAndDriftedPlanning(t *testing.T) {
	for _, kind := range []string{"no_op", "drift"} {
		t.Run(kind, func(t *testing.T) {
			service, s, snap := fixture(t)
			if kind == "no_op" {
				current := s.state.Releases[0]
				s.previous.Image = current.Image
				s.desired["old-plan"] = current.Desired
				if _, e := service.Rollback(context.Background(), "hello", ""); result.Classify(e).Code() != result.RollbackNoOp || len(s.saved) != 0 {
					t.Fatal(e, s.saved)
				}
			} else {
				(*(*snap.Apps.Value)[0].QuadletUnits.Value)[0].Hash = "sha256:" + strings.Repeat("f", 64)
				service.Inventory = inventory{snap}
				got, e := service.Rollback(context.Background(), "hello", "")
				if e != nil || got.Kind != plan.Conflict || len(s.saved) != 1 || len(s.saved[0].Changes) != 0 {
					t.Fatal(got, e)
				}
				encoded, e := json.Marshal(got)
				if e != nil {
					t.Fatal(e)
				}
				if _, e := DecodeRollback(encoded); e != nil {
					t.Fatal(e, string(encoded))
				}
			}
		})
	}
}

func TestStatusUnattributedLiveRoutesAreUnknownNotAppDrift(t *testing.T) {
	service, _, snap := fixture(t)
	active := target.Known(true)
	(*snap.Apps.Value)[0].UnitActive = &active
	snap.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{{Name: "file-" + strings.Repeat("b", 64), App: "", Domains: target.Known([]string{"hello.example.com", "unrelated.example.net"})}})
	service.Inventory = inventory{snap}
	calls := 0
	service.Probe = probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) { calls++; return true, nil })
	got, e := service.Status(context.Background(), "hello")
	if e != nil {
		t.Fatal(e)
	}
	status := got.Apps[0]
	if status.Drift.State != "unknown" || len(status.Drift.Fields) != 0 || status.Health.Direct != "healthy" || calls != 1 {
		t.Fatalf("unattributed collector routes are not app drift: %+v; probes=%d", status, calls)
	}
}

func TestStatusOnlyComparesOwnAttributedRoutes(t *testing.T) {
	for _, own := range []string{"hello.example.com", "changed.example.com"} {
		t.Run(own, func(t *testing.T) {
			service, _, snap := fixture(t)
			snap.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{
				{Name: "hello.caddy", App: "hello", Domains: target.Known([]string{own})},
				{Name: "other.caddy", App: "other", Domains: target.Known([]string{"other.example.net"})},
				{Name: "file-" + strings.Repeat("b", 64), App: "", Domains: target.Known([]string{"unrelated.example.net"})},
			})
			service.Inventory = inventory{snap}
			got, e := service.Status(context.Background(), "hello")
			if e != nil {
				t.Fatal(e)
			}
			drift := got.Apps[0].Drift
			if own == "hello.example.com" {
				if drift.State != "in_sync" || len(drift.Fields) != 0 {
					t.Fatal(drift)
				}
			} else if drift.State != "drifted" || !slices.Equal(drift.Fields, []string{"domains"}) {
				t.Fatal(drift)
			}
		})
	}
}

func TestStatusManagedRouteMissingVersusUnobservable(t *testing.T) {
	for _, kind := range []string{"absent", "missing_file", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			service, _, snap := fixture(t)
			switch kind {
			case "absent":
				snap.CaddyConfig = target.Observation[target.CaddyConfigSet]{Status: target.Absent}
			case "missing_file":
				snap.CaddyConfig = target.Known(target.CaddyConfigSet{Generation: 4, Files: []target.CaddyFile{{Name: "other.caddy", Hash: "sha256:" + strings.Repeat("b", 64)}}})
			case "unknown":
				snap.CaddyConfig = target.Observation[target.CaddyConfigSet]{Status: target.Unknown}
			}
			service.Inventory = inventory{snap}
			got, e := service.Status(context.Background(), "hello")
			if e != nil {
				t.Fatal(e)
			}
			drift := got.Apps[0].Drift
			if kind == "unknown" {
				if drift.State != "unknown" || len(drift.Fields) != 0 {
					t.Fatal(drift)
				}
			} else if drift.State != "drifted" || !slices.Equal(drift.Fields, []string{"caddy"}) {
				t.Fatalf("missing managed route must be affirmative drift: %+v", drift)
			}
		})
	}
}

func TestStatusCurrentPlanIDWithoutReleaseReload(t *testing.T) {
	service, state, _ := fixture(t)
	other := state.state.Releases[0]
	other.App = "zeta"
	other.ID = "zeta-current"
	other.PlanID = "zeta-plan"
	state.state.Releases = []plan.CurrentRelease{other, state.state.Releases[0]}
	state.previous = ops.Release{}
	state.releases[other.ID] = ops.Release{ID: other.ID, PlanID: other.PlanID}
	report, err := service.Status(context.Background(), "")
	if err != nil {
		t.Fatalf("status error %v; reads %v", err, state.releaseReads)
	}
	if len(state.releaseReads) != 0 || len(report.Apps) != 2 {
		t.Fatalf("current release reads %v; report %+v", state.releaseReads, report)
	}
	if report.Apps[0].App != "hello" || report.Apps[0].Current.PlanID != "current-plan" || report.Apps[1].App != "zeta" || report.Apps[1].Current.PlanID != "zeta-plan" {
		t.Fatalf("current metadata crossed apps: %+v", report.Apps)
	}
	if report.Apps[0].Previous != nil || report.Apps[0].LastOperation != nil {
		t.Fatalf("missing history invented metadata: %+v", report.Apps[0])
	}
	state.state.Releases[0].PlanID = ""
	report, err = service.Status(context.Background(), "hello")
	if err != nil || len(report.Apps) != 1 || report.Apps[0].Current.PlanID != "current-plan" || len(state.releaseReads) != 0 {
		t.Fatalf("filtered status %+v; error %v; reads %v", report, err, state.releaseReads)
	}
}

func TestStatusMissingCurrentPlanIDConflictsWithoutReload(t *testing.T) {
	service, state, _ := fixture(t)
	state.state.Releases[0].PlanID = ""
	_, err := service.Status(context.Background(), "hello")
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.Conflict || len(state.releaseReads) != 0 {
		t.Fatalf("missing live metadata error %v; reads %v", err, state.releaseReads)
	}
}

type scopedInventory struct {
	full        target.Snapshot
	statusSnap  target.Snapshot
	planSnap    target.Snapshot
	fullCalls   int
	statusCalls []string
	planCalls   []string
}

func (s *scopedInventory) Collect(context.Context) (target.Snapshot, error) {
	s.fullCalls++
	return s.full, nil
}

func (s *scopedInventory) CollectStatus(_ context.Context, app string) (target.Snapshot, error) {
	s.statusCalls = append(s.statusCalls, app)
	return s.statusSnap, nil
}

func (s *scopedInventory) CollectPlan(_ context.Context, app string) (target.Snapshot, error) {
	s.planCalls = append(s.planCalls, app)
	return s.planSnap, nil
}

func omitUnrelatedDetails(snap target.Snapshot, keep string) target.Snapshot {
	if snap.Apps.Value == nil {
		return snap
	}
	cloned := make([]target.App, len(*snap.Apps.Value))
	copy(cloned, *snap.Apps.Value)
	for i := range cloned {
		if cloned[i].Name == keep {
			continue
		}
		cloned[i].UnitActive = nil
		cloned[i].Image = target.Observation[target.Image]{Status: target.Unknown}
		cloned[i].AllocatedHostPort = target.Observation[target.Port]{Status: target.Unknown}
		cloned[i].UDPPublication = target.Observation[target.UDPPublication]{Status: target.Unknown}
	}
	snap.Apps = target.Known(cloned)
	return snap
}

func TestNamedStatusMatchesAllAppStatusAndUsesScopedCollection(t *testing.T) {
	type scenario struct {
		name      string
		setup     func(t *testing.T) (Service, *fakeStore, target.Snapshot)
		wantProbe int
	}
	withSecondApp := func(service Service, st *fakeStore, snap target.Snapshot) (Service, *fakeStore, target.Snapshot) {
		otherRel := st.state.Releases[0]
		otherRel.App = "other"
		otherRel.ID = "other-current"
		otherRel.PlanID = "other-plan"
		otherRel.HostPort = 20001
		otherRel.UDP = nil
		st.state.Releases = append(st.state.Releases, otherRel)
		st.last = ops.Operation{Kind: ops.Deploy, ID: "op-last", State: ops.Succeeded}
		otherApp := (*snap.Apps.Value)[0]
		otherApp.Name = "other"
		port := target.Port(20001)
		otherApp.AllocatedHostPort = target.Known(port)
		active := target.Known(true)
		otherApp.UnitActive = &active
		appsList := append(slices.Clone(*snap.Apps.Value), otherApp)
		snap.Apps = target.Known(appsList)
		return service, st, snap
	}
	cases := []scenario{
		{
			name: "ordinary_running",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := fixture(t)
				active := target.Known(true)
				(*snap.Apps.Value)[0].UnitActive = &active
				return withSecondApp(service, st, snap)
			},
			wantProbe: 1,
		},
		{
			name: "ordinary_stopped",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := fixture(t)
				inactive := target.Known(false)
				(*snap.Apps.Value)[0].UnitActive = &inactive
				return withSecondApp(service, st, snap)
			},
			wantProbe: 0,
		},
		{
			name: "foreign_route_and_port_visible",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := fixture(t)
				active := target.Known(true)
				(*snap.Apps.Value)[0].UnitActive = &active
				snap.LiveCaddyFiles = target.Known([]target.LiveCaddyFile{
					{Name: "file-" + strings.Repeat("b", 64), App: "", Domains: target.Known([]string{"hello.example.com"})},
				})
				snap.UsedPorts = target.Known([]target.Port{20000, 20099})
				return withSecondApp(service, st, snap)
			},
			wantProbe: 1,
		},
		{
			name: "udp_ready",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := udpFixture(t)
				return withSecondApp(service, st, snap)
			},
			wantProbe: 1,
		},
		{
			name: "udp_stopped",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := udpFixture(t)
				inactive := target.Known(false)
				(*snap.Apps.Value)[0].UnitActive = &inactive
				(*snap.Apps.Value)[0].UDPPublication = target.Observation[target.UDPPublication]{Status: target.Absent}
				snap.UDPSockets = target.Known([]target.UDPSocket{})
				return withSecondApp(service, st, snap)
			},
			wantProbe: 0,
		},
		{
			name: "udp_foreign_overlap",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := udpFixture(t)
				snap.UDPSockets = target.Known([]target.UDPSocket{
					{Address: "203.0.113.10", Port: 4433, App: "hello", Unit: "hello.service", Process: "pasta"},
					{Address: "0.0.0.0", Port: 4433, App: ""},
				})
				return withSecondApp(service, st, snap)
			},
			wantProbe: 1,
		},
		{
			name: "udp_unknown",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := udpFixture(t)
				snap.UDPSockets = target.Observation[[]target.UDPSocket]{Status: target.Unknown}
				return withSecondApp(service, st, snap)
			},
			wantProbe: 1,
		},
		{
			name: "reservation_only",
			setup: func(t *testing.T) (Service, *fakeStore, target.Snapshot) {
				service, st, snap := udpFixture(t)
				st.state.Releases = nil
				st.state.UDP.Reservations[0].State = "staged"
				st.state.UDP.Reservations[0].Owner = "op-stage"
				return service, st, snap
			},
			wantProbe: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, _, fullSnap := tc.setup(t)
			inv := &scopedInventory{
				full:       fullSnap,
				statusSnap: omitUnrelatedDetails(fullSnap, "hello"),
				planSnap:   fullSnap,
			}
			service.Inventory = inv
			allProbes := 0
			service.Probe = probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) {
				allProbes++
				return true, nil
			})
			allReport, err := service.Status(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if inv.fullCalls != 1 || len(inv.statusCalls) != 0 {
				t.Fatalf("all-app status used wrong collector: full=%d status=%v", inv.fullCalls, inv.statusCalls)
			}
			namedProbes := 0
			service.Probe = probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) {
				namedProbes++
				return true, nil
			})
			namedReport, err := service.Status(t.Context(), "hello")
			if err != nil {
				t.Fatal(err)
			}
			if inv.fullCalls != 1 || !slices.Equal(inv.statusCalls, []string{"hello"}) {
				t.Fatalf("named status did not use CollectStatus: full=%d status=%v", inv.fullCalls, inv.statusCalls)
			}
			if namedProbes != tc.wantProbe {
				t.Fatalf("named probes=%d want %d (allProbes=%d)", namedProbes, tc.wantProbe, allProbes)
			}
			if len(namedReport.Apps) != 1 {
				t.Fatalf("named report len=%d", len(namedReport.Apps))
			}
			var fromAll Status
			found := false
			for _, item := range allReport.Apps {
				if item.App == "hello" {
					fromAll = item
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("hello missing from all-app report: %+v", allReport)
			}
			gotBytes, err := json.Marshal(namedReport.Apps[0])
			if err != nil {
				t.Fatal(err)
			}
			wantBytes, err := json.Marshal(fromAll)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("named status diverged from all-app status:\ngot:  %s\nwant: %s", gotBytes, wantBytes)
			}
		})
	}

	t.Run("missing_app_uses_scoped_status_and_returns_not_found", func(t *testing.T) {
		service, _, snap := fixture(t)
		inv := &scopedInventory{full: snap, statusSnap: omitUnrelatedDetails(snap, "missing"), planSnap: snap}
		service.Inventory = inv
		probes := 0
		service.Probe = probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) { probes++; return true, nil })
		_, err := service.Status(t.Context(), "missing")
		if result.Classify(err).Code() != result.AppNotFound || probes != 0 || inv.fullCalls != 0 || !slices.Equal(inv.statusCalls, []string{"missing"}) {
			t.Fatalf("missing app behavior wrong: err=%v probes=%d full=%d status=%v", err, probes, inv.fullCalls, inv.statusCalls)
		}
	})

	t.Run("rollback_and_config_canonical_plan_parity_with_production_collector", func(t *testing.T) {
		collector, pol, desired := productionPlanCollectorFixture(t)
		fullSnap, err := collector.Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		planSnap, err := collector.CollectPlan(t.Context(), "hello")
		if err != nil {
			t.Fatal(err)
		}
		assertDistinctPlanObservations(t, fullSnap, planSnap)
		t.Run("config", func(t *testing.T) {
			compareProductionPlanMode(t, "config", collector, fullSnap, pol, desired)
		})
		t.Run("rollback", func(t *testing.T) {
			compareProductionPlanMode(t, "rollback", collector, fullSnap, pol, desired)
		})
	})
}

func compareProductionPlanMode(t *testing.T, mode string, collector invpkg.Collector, fullSnap target.Snapshot, pol policy.Policy, desired policy.Desired) {
	t.Helper()
	fullSvc, fullStore := serviceFromSnapshot(t, fullSnap, pol, desired, inventory{fullSnap})
	spy := &productionPlanSpy{collector: collector}
	scopedSvc, scopedStore := serviceFromSnapshot(t, fullSnap, pol, desired, spy)
	if mode == "config" {
		compareConfigParity(t, fullSvc, scopedSvc)
	} else {
		compareRollbackParity(t, fullSvc, scopedSvc)
	}
	if spy.fullCalls != 0 || !slices.Equal(spy.planCalls, []string{"hello"}) {
		t.Fatalf("%s did not use CollectPlan: full=%d plan=%v", mode, spy.fullCalls, spy.planCalls)
	}
	assertEqualCanonicalPlans(t, mode, scopedStore.saved, fullStore.saved)
}

func compareConfigParity(t *testing.T, fullSvc, scopedSvc Service) {
	t.Helper()
	edits := []Edit{{Key: "resources.memory_mb", Value: "256"}}
	fullRes, err := fullSvc.ConfigSet(t.Context(), "hello", edits)
	if err != nil {
		t.Fatal(err)
	}
	scopedRes, err := scopedSvc.ConfigSet(t.Context(), "hello", edits)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scopedRes, fullRes) {
		t.Fatalf("config result diverged: got=%+v want=%+v", scopedRes, fullRes)
	}
}

func compareRollbackParity(t *testing.T, fullSvc, scopedSvc Service) {
	t.Helper()
	fullRes, err := fullSvc.Rollback(t.Context(), "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	scopedRes, err := scopedSvc.Rollback(t.Context(), "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scopedRes, fullRes) {
		t.Fatalf("rollback result diverged: got=%+v want=%+v", scopedRes, fullRes)
	}
}

type productionPlanSpy struct {
	collector invpkg.Collector
	fullCalls int
	planCalls []string
}

func (s *productionPlanSpy) Collect(ctx context.Context) (target.Snapshot, error) {
	s.fullCalls++
	return s.collector.Collect(ctx)
}

func (s *productionPlanSpy) CollectPlan(ctx context.Context, app string) (target.Snapshot, error) {
	s.planCalls = append(s.planCalls, app)
	return s.collector.CollectPlan(ctx, app)
}

type appsFixtureEntry string

func (e appsFixtureEntry) Name() string               { return string(e) }
func (e appsFixtureEntry) IsDir() bool                { return false }
func (e appsFixtureEntry) Type() fs.FileMode          { return 0 }
func (e appsFixtureEntry) Info() (fs.FileInfo, error) { return nil, nil }

type appsCollectorFS struct {
	files map[string]string
	dirs  map[string][]fs.DirEntry
	links map[string]string
}

func (f appsCollectorFS) ReadFile(_ context.Context, path string) ([]byte, error) {
	data, ok := f.files[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(data), nil
}

func (f appsCollectorFS) ReadDir(_ context.Context, path string) ([]fs.DirEntry, error) {
	entries, ok := f.dirs[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return entries, nil
}

func (f appsCollectorFS) Readlink(_ context.Context, path string) (string, error) {
	link, ok := f.links[path]
	if !ok {
		return "", fs.ErrNotExist
	}
	return link, nil
}

type appsCollectorRunner struct {
	base           map[string]string
	inspectRecords map[string]string
	execResults    map[string]string
}

func (r appsCollectorRunner) CaptureStdout(_ context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	if p == "systemctl" && len(args) >= 5 && args[0] == "--user" && args[1] == "show" && args[3] == "--" {
		return captureAppsSystemdShow(limit, args[4:]), nil
	}
	if p == "podman" && len(args) >= 7 && args[0] == "--remote=false" && args[1] == "inspect" {
		return r.captureAppsPodmanInspect(limit, args[6:])
	}
	full := strings.Join(append([]string{p}, args...), " ")
	out, ok := r.base[full]
	if !ok {
		return localexec.Capture{}, fs.ErrNotExist
	}
	return localexec.Capture{Stdout: out, Overflow: len(out) > limit}, nil
}

func captureAppsSystemdShow(limit int, units []string) localexec.Capture {
	blocks := make([]string, 0, len(units))
	for _, unit := range units {
		blocks = append(blocks, "Id="+unit+"\nActiveState=active")
	}
	out := strings.Join(blocks, "\n\n") + "\n"
	return localexec.Capture{Stdout: out, Overflow: len(out) > limit}
}

func (r appsCollectorRunner) captureAppsPodmanInspect(limit int, names []string) (localexec.Capture, error) {
	lines := make([]string, 0, len(names))
	for _, name := range names {
		rec, ok := r.inspectRecords[name]
		if !ok {
			return localexec.Capture{}, errors.New("no such object: " + name)
		}
		lines = append(lines, rec)
	}
	out := strings.Join(lines, "\n") + "\n"
	return localexec.Capture{Stdout: out, Overflow: len(out) > limit}, nil
}

func (r appsCollectorRunner) Execute(_ context.Context, cmd localexec.Command) (localexec.Result, error) {
	key := strings.Join(cmd.Args, " ")
	out, ok := r.execResults[key]
	if !ok {
		return localexec.Result{}, &localexec.Error{Kind: localexec.Failed, ExitCode: 1}
	}
	return localexec.Result{Stdout: out}, nil
}

func productionPlanCollectorFixture(t *testing.T) (invpkg.Collector, policy.Policy, policy.Desired) {
	t.Helper()
	read := func(path string) string {
		b, err := os.ReadFile(path) //nolint:gosec // Path is a checked-in test fixture.
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	pol, err := policy.Parse(bytes.ReplaceAll([]byte(read("../policy/testdata/operator.toml")), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
	if err != nil {
		t.Fatal(err)
	}
	appSpec, err := spec.Parse(bytes.ReplaceAll([]byte(read("../spec/testdata/valid-minimal.toml")), []byte("example/hello"), []byte("team/hello")))
	if err != nil {
		t.Fatal(err)
	}
	desired, err := policy.Normalize(appSpec, pol)
	if err != nil {
		t.Fatal(err)
	}
	indexDigest := "sha256:" + strings.Repeat("a", 64)
	manifestDigest := "sha256:" + strings.Repeat("b", 64)
	hostKey := make([]byte, 51)
	hostKey[3] = 11
	copy(hostKey[4:15], "ssh-ed25519")
	hostKey[18] = 32
	dir := "/home/brine/.config/containers/systemd"
	unitBody := func(port string) string {
		return "# Brine-owned plan=" + indexDigest + "\n# IndexDigest=" + indexDigest + "\n# PlatformManifestDigest=" + manifestDigest + "\n# Platform=linux/arm64\n[Container]\nImage=ghcr.io/team/hello@" + manifestDigest + "\nPublishPort=127.0.0.1:" + port + ":3000\n"
	}
	fsys := appsCollectorFS{
		files: map[string]string{
			"/etc/os-release":                      "ID=debian\nVERSION_ID=13\n",
			"/etc/machine-id":                      strings.Repeat("1", 32) + "\n",
			"/proc/self/status":                    "Uid:\t1001\t1001\t1001\t1001\n",
			"/var/lib/systemd/linger/brine":        "",
			"/sys/fs/cgroup/cgroup.controllers":    "cpu memory",
			dir + "/hello.container":               unitBody("20000"),
			dir + "/other.container":               unitBody("20001"),
			"/etc/caddy/Caddyfile":                 "{\n local_certs\n}\nimport /etc/caddy/brine/current/*.caddy\n",
			"/etc/caddy/brine/current/hello.caddy": "hello.example.com {\n\treverse_proxy 127.0.0.1:20000\n}\n",
		},
		dirs: map[string][]fs.DirEntry{
			dir:                        {appsFixtureEntry("hello.container"), appsFixtureEntry("other.container")},
			"/etc/caddy/brine/current": {appsFixtureEntry("hello.caddy")},
			"/home/brine/.local/state": {},
		},
		links: map[string]string{
			"/etc/caddy/brine/current": "gen-1",
		},
	}
	fsys.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
	fsys.files["/etc/ssh/ssh_host_ed25519_key.pub"] = "ssh-ed25519 " + base64.StdEncoding.EncodeToString(hostKey) + " fixture\n"
	globalJSON := read("../inventory/testdata/import-global.json")
	siteJSON := read("../inventory/testdata/import-site.json")
	imgInspect := strings.ReplaceAll(read("../podman/testdata/image-inspect.json"), "registry.example/app", "ghcr.io/team/hello")
	platInspect := strings.ReplaceAll(read("../podman/testdata/platform-image-inspect.json"), "registry.example/app", "ghcr.io/team/hello")
	manifestInspect := strings.ReplaceAll(read("../podman/testdata/manifest-inspect.json"), "registry.example/app", "ghcr.io/team/hello")
	const imageID = "748902c9f9368aa7437b05e353c23968266b0bc882ac1d74067fc1768a102ba6"
	const psCmd = `podman --remote=false ps --all --format {"name":{{json .Names}},"unit":{{json (.Label "PODMAN_SYSTEMD_UNIT")}}}`
	runner := appsCollectorRunner{
		base: map[string]string{
			"uname -m":                     "aarch64",
			"systemctl --version":          "systemd 257 (257.2-1)",
			"podman version --format json": `{"Client":{"Version":"5.4.2"}}`,
			"passt --version":              "passt 0.0~git20250503.587980c",
			"caddy version":                "2.6.2",
			"df -B1 --output=avail /home/brine/.local/state": "Avail\n10737418240\n",
			"ip -j addr show": "[]",
			"ss -H -ltnpe":    "LISTEN 0 128 127.0.0.1:20000 0.0.0.0:*\nLISTEN 0 128 127.0.0.1:20001 0.0.0.0:*",
			"ss -H -lunpe":    "",
			"podman --remote=false secret ls --format {{.ID}} {{.Name}}": "",
			psCmd: `{"name":"systemd-hello","unit":"hello.service"}` + "\n" + `{"name":"systemd-other","unit":"other.service"}` + "\n",
			"curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/": globalJSON,
			"caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile":                         globalJSON,
			"caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile":         siteJSON,
		},
		inspectRecords: map[string]string{
			"systemd-hello": `{"name":"systemd-hello","running":true,"unit":"hello.service","network":"pasta","ports":{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":"20000"}]}}`,
			"systemd-other": `{"name":"systemd-other","running":true,"unit":"other.service","network":"pasta","ports":{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":"20001"}]}}`,
		},
		execResults: map[string]string{
			"container exists systemd-hello":                     "",
			"container exists systemd-other":                     "",
			"container inspect systemd-hello":                    `[{"Name":"systemd-hello","Image":"` + imageID + `","Config":{"Labels":{"PODMAN_SYSTEMD_UNIT":"hello.service"}},"State":{"Status":"running","Running":true}}]`,
			"container inspect systemd-other":                    `[{"Name":"systemd-other","Image":"` + imageID + `","Config":{"Labels":{"PODMAN_SYSTEMD_UNIT":"other.service"}},"State":{"Status":"running","Running":true}}]`,
			"image exists ghcr.io/team/hello@" + indexDigest:     "",
			"image exists ghcr.io/team/hello@" + manifestDigest:  "",
			"image inspect ghcr.io/team/hello@" + indexDigest:    imgInspect,
			"image inspect ghcr.io/team/hello@" + manifestDigest: platInspect,
			"manifest inspect ghcr.io/team/hello@" + indexDigest: manifestInspect,
		},
	}
	control := target.ControlInventory{
		Generation: 1,
		Apps: []target.ControlApp{
			{Name: "hello", Status: target.KnownStatus},
			{Name: "other", Status: target.KnownStatus},
		},
	}
	collector := invpkg.Collector{
		FS:             fsys,
		Runner:         runner,
		IdentityKey:    []byte("fixture-only-key"),
		StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
	}
	return collector, pol, desired
}

func assertDistinctPlanObservations(t *testing.T, fullSnap, planSnap target.Snapshot) {
	t.Helper()
	var fullOther, planOther, planHello target.App
	for _, a := range *fullSnap.Apps.Value {
		if a.Name == "other" {
			fullOther = a
		}
	}
	for _, a := range *planSnap.Apps.Value {
		if a.Name == "other" {
			planOther = a
		}
		if a.Name == "hello" {
			planHello = a
		}
	}
	if fullOther.Image.Status != target.KnownStatus {
		t.Fatalf("full Collect did not measure unrelated app image: %+v", fullOther.Image)
	}
	if planOther.Image.Status != target.Unknown || planOther.AllocatedHostPort.Value == nil || *planOther.AllocatedHostPort.Value != 20001 {
		t.Fatalf("production CollectPlan did not produce distinct scoped observation: %+v", planOther)
	}
	if planHello.Image.Status != target.KnownStatus {
		t.Fatalf("production CollectPlan missed selected app image: %+v", planHello.Image)
	}
}

func serviceFromSnapshot(t *testing.T, snap target.Snapshot, pol policy.Policy, desired policy.Desired, inv Inventory) (Service, *fakeStore) {
	t.Helper()
	var hello target.App
	for _, a := range *snap.Apps.Value {
		if a.Name == "hello" {
			hello = a
		}
	}
	manifestDigest := "sha256:" + strings.Repeat("b", 64)
	image := plan.Image{Digest: hello.Image.Value.Digest, Platform: hello.Image.Value.Platform, ManifestDigest: target.Known(manifestDigest)}
	current := plan.CurrentRelease{
		App:       "hello",
		ID:        "current",
		PlanID:    "current-plan",
		Desired:   desired,
		Image:     image,
		HostPort:  *hello.AllocatedHostPort.Value,
		Secrets:   []plan.SecretBinding{},
		Units:     slices.Clone(*hello.QuadletUnits.Value),
		CaddyFile: snap.CaddyConfig.Value.Files[0],
	}
	oldDesired := desired
	oldDesired.Image = spec.ImageReference(strings.ReplaceAll(string(desired.Image), strings.Repeat("a", 64), strings.Repeat("e", 64)))
	oldImage := image
	oldImage.Digest = "sha256:" + strings.Repeat("e", 64)
	previous := ops.Release{ID: "previous", PlanID: "old-plan", Image: oldImage}
	db := &fakeStore{
		state:    plan.BrineState{Releases: []plan.CurrentRelease{current}},
		previous: previous,
		releases: map[string]ops.Release{
			"previous": previous,
			"current":  {ID: "current", PlanID: "current-plan"},
		},
		desired: map[string]policy.Desired{
			"current-plan": desired,
			"old-plan":     oldDesired,
		},
		plans: map[string]plan.Plan{
			"current-plan": {App: "hello", Target: snap.Identity, Image: image},
			"old-plan":     {App: "hello", Target: snap.Identity, Image: oldImage},
		},
	}
	svc := Service{
		Store:      db,
		Inventory:  inv,
		LoadPolicy: func(context.Context) (policy.Policy, error) { return pol, nil },
		Probe:      probeFunc(func(context.Context, target.Port, policy.Health) (bool, error) { return true, nil }),
	}
	return svc, db
}

func assertEqualCanonicalPlans(t *testing.T, label string, got, want []plan.Plan) {
	t.Helper()
	if len(got) != 1 || len(want) != 1 {
		t.Fatalf("%s saved counts got=%d want=%d", label, len(got), len(want))
	}
	if got[0].Hash != want[0].Hash || got[0].Kind != want[0].Kind || got[0].HostPort != want[0].HostPort {
		t.Fatalf("%s plan diverged: got=(%s %s port=%d) want=(%s %s port=%d)", label, got[0].Kind, got[0].Hash, got[0].HostPort, want[0].Kind, want[0].Hash, want[0].HostPort)
	}
	if !bytes.Equal(got[0].DecisionInput(), want[0].DecisionInput()) {
		t.Fatalf("%s canonical decision input diverged:\ngot:  %s\nwant: %s", label, got[0].DecisionInput(), want[0].DecisionInput())
	}
	if !reflect.DeepEqual(got[0].Diff, want[0].Diff) || !reflect.DeepEqual(got[0].Conflicts, want[0].Conflicts) {
		t.Fatalf("%s diff/conflicts diverged: got=(%+v %+v) want=(%+v %+v)", label, got[0].Diff, got[0].Conflicts, want[0].Diff, want[0].Conflicts)
	}
}
