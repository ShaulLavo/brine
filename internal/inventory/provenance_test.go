package inventory

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

func productionRoutes(t *testing.T, operator bool) (fixtureFS, fakeRunner) {
	t.Helper()
	read := func(name string) string {
		b, e := os.ReadFile("testdata/" + name)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	f := baseFixture()
	f.files["/etc/caddy/Caddyfile"] = "{\n local_certs\n}\nimport /etc/caddy/brine/current/*.caddy\n"
	f.files["/etc/caddy/brine/current/hello.caddy"] = "hello.example.com {\n\treverse_proxy 127.0.0.1:20000\n\theader X-Content-Type-Options nosniff\n\theader Referrer-Policy no-referrer\n}\n"
	f.links["/etc/caddy/brine/current"] = "gen-1"
	f.dirs["/etc/caddy/brine/current"] = []os.DirEntry{fixtureEntry("hello.caddy")}
	whole := read("import-global.json")
	if operator {
		whole = read("import-operator.json")
		f.files["/etc/caddy/Caddyfile"] = "{\n local_certs\n}\noperator.example.test {\n respond ok\n}\nimport /etc/caddy/brine/current/*.caddy\n"
	}
	return f, fakeRunner{"caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile": whole, "caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile": read("import-site.json"), "curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/": whole}
}

func measureRoutes(t *testing.T, f fixtureFS, r fakeRunner) target.Snapshot {
	t.Helper()
	r["uname -m"] = "aarch64"
	s, e := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture-only-key")}).Collect(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return s
}

func TestProductionImportedRouteProvenance(t *testing.T) {
	for _, operator := range []bool{false, true} {
		t.Run(map[bool]string{false: "global", true: "operator"}[operator], func(t *testing.T) {
			f, r := productionRoutes(t, operator)
			s := measureRoutes(t, f, r)
			if s.LiveCaddyFiles.Value == nil {
				t.Fatal("routes unknown")
			}
			own, root := false, false
			for _, file := range *s.LiveCaddyFiles.Value {
				if file.Domains.Value == nil {
					t.Fatalf("unknown source domains: %+v", file)
				}
				if file.App == "hello" {
					own = file.Name == "hello.caddy" && strings.Join(*file.Domains.Value, ",") == "hello.example.com"
				} else {
					expected := ""
					if operator {
						expected = "operator.example.test"
					}
					root = strings.Join(*file.Domains.Value, ",") == expected
				}
			}
			if !own || !root {
				t.Fatalf("missing provenance: %+v", *s.LiveCaddyFiles.Value)
			}
		})
	}
}

func routePlanInput(t *testing.T, name string) plan.Input {
	t.Helper()
	read := func(p string) []byte {
		b, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	s, e := target.Decode(read("../target/testdata/" + name + ".json"))
	if e != nil {
		t.Fatal(e)
	}
	p, e := policy.Parse(bytes.ReplaceAll(read("../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
	if e != nil {
		t.Fatal(e)
	}
	a, e := spec.Parse(bytes.ReplaceAll(read("../spec/testdata/valid-minimal.toml"), []byte("example/hello"), []byte("team/hello")))
	if e != nil {
		t.Fatal(e)
	}
	d, e := policy.Normalize(a, p)
	if e != nil {
		t.Fatal(e)
	}
	image := plan.Image{Digest: strings.Split(string(d.Image), "@")[1], Platform: target.Platform{OS: "linux", Arch: s.Arch}, ManifestDigest: unknown[string]()}
	return plan.Input{Desired: d, Snapshot: s, Image: image, State: plan.BrineState{Target: s.Identity, Generation: *s.Generation.Value, Releases: []plan.CurrentRelease{}}}
}

func TestDeployThenUpdatePlanWithProductionInventory(t *testing.T) {
	in := routePlanInput(t, "ready-arm64")
	freshFS, freshRunner := productionRoutes(t, false)
	freshFS.links["/etc/caddy/brine/current"] = "gen-0"
	freshFS.dirs["/etc/caddy/brine/current"] = []os.DirEntry{}
	empty, e := os.ReadFile("testdata/import-empty.json")
	if e != nil {
		t.Fatal(e)
	}
	freshRunner["caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile"] = string(empty)
	freshRunner["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = string(empty)
	fresh := measureRoutes(t, freshFS, freshRunner)
	in.Snapshot.CaddyConfig = fresh.CaddyConfig
	in.Snapshot.LiveCaddyFiles = fresh.LiveCaddyFiles
	created, e := plan.Build(in)
	if e != nil || created.Kind != plan.Create {
		t.Fatalf("first deploy: %+v %v", created, e)
	}
	in = routePlanInput(t, "one-app")
	f, r := productionRoutes(t, false)
	measured := measureRoutes(t, f, r)
	in.Snapshot.CaddyConfig = measured.CaddyConfig
	in.Snapshot.LiveCaddyFiles = measured.LiveCaddyFiles
	app := (*in.Snapshot.Apps.Value)[0]
	in.State.Releases = []plan.CurrentRelease{{App: "hello", ID: "release-0001", Desired: in.Desired, Image: in.Image, HostPort: created.HostPort, Secrets: []plan.SecretBinding{}, Units: *app.QuadletUnits.Value, CaddyFile: measured.CaddyConfig.Value.Files[0]}}
	in.Desired.Environment = []policy.Environment{{Name: "RELEASE", Value: "two"}}
	updated, e := plan.Build(in)
	if e != nil || updated.Kind != plan.Update {
		t.Fatalf("later update: %+v %v", updated, e)
	}
	for _, test := range []struct {
		name string
		edit func(fixtureFS, fakeRunner)
	}{
		{"tampered", func(f fixtureFS, r fakeRunner) { f.files["/etc/caddy/brine/current/hello.caddy"] += "# tampered\n" }},
		{"changed valid renderer output", func(f fixtureFS, r fakeRunner) {
			f.files["/etc/caddy/brine/current/hello.caddy"] = strings.ReplaceAll(f.files["/etc/caddy/brine/current/hello.caddy"], "20000", "20001")
			for key, value := range r {
				r[key] = strings.ReplaceAll(value, "20000", "20001")
			}
		}},
		{"adapt failure", func(f fixtureFS, r fakeRunner) {
			delete(r, "caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile")
		}},
		{"live mismatch", func(f fixtureFS, r fakeRunner) {
			r["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = "{}"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, r := productionRoutes(t, false)
			test.edit(f, r)
			s := measureRoutes(t, f, r)
			bad := in
			bad.Snapshot.CaddyConfig = s.CaddyConfig
			bad.Snapshot.LiveCaddyFiles = s.LiveCaddyFiles
			p, e := plan.Build(bad)
			if e != nil || p.Kind != plan.Conflict {
				t.Fatalf("unsafe update: %+v %v", p, e)
			}
		})
	}
}

func TestOperatorRootDomainsStillRefusePlans(t *testing.T) {
	for _, test := range []struct{ name, fixture, site, domain string }{
		{"separate site", "import-operator.json", "operator.example.test", "operator.example.test"},
		{"same domain on HTTP", "import-overlap.json", "http://hello.example.com", "hello.example.com"},
		{"catchall", "import-catchall.json", ":8443", "hello.example.com"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, r := productionRoutes(t, false)
			whole, e := os.ReadFile("testdata/" + test.fixture)
			if e != nil {
				t.Fatal(e)
			}
			response := "protected"
			if test.fixture == "import-operator.json" {
				response = "ok"
			}
			f.files["/etc/caddy/Caddyfile"] = "{\n local_certs\n}\n" + test.site + " {\n respond " + response + "\n}\nimport /etc/caddy/brine/current/*.caddy\n"
			r["caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile"] = string(whole)
			r["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = string(whole)
			s := measureRoutes(t, f, r)
			in := routePlanInput(t, "ready-arm64")
			in.Desired.Name = "newapp"
			in.Desired.Domains = []spec.Domain{spec.Domain(test.domain)}
			in.Snapshot.CaddyConfig = s.CaddyConfig
			in.Snapshot.LiveCaddyFiles = s.LiveCaddyFiles
			p, e := plan.Build(in)
			if e != nil {
				t.Fatal(e)
			}
			found := false
			for _, conflict := range p.Conflicts {
				if conflict.Code == plan.DomainOwned {
					found = true
				}
			}
			if p.Kind != plan.Conflict || !found {
				t.Fatalf("foreign domain accepted: %+v", p)
			}
		})
	}
}

func TestCaddyProvenanceFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(fixtureFS, fakeRunner)
	}{
		{"unmatched imported route", func(f fixtureFS, r fakeRunner) {
			r["caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile"] = strings.ReplaceAll(r["caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile"], "127.0.0.1:20000", "127.0.0.1:20001")
		}},
		{"null imported server", func(f fixtureFS, r fakeRunner) {
			r["caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile"] = `{"apps":{"http":{"servers":{"srv0":null}}}}`
		}},
		{"null live server", func(f fixtureFS, r fakeRunner) {
			cfg := `{"apps":{"http":{"servers":{"srv0":null}}}}`
			r["caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile"] = cfg
			r["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = cfg
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, r := productionRoutes(t, false)
			test.edit(f, r)
			s := measureRoutes(t, f, r)
			if s.LiveCaddyFiles.Status != target.Unknown {
				t.Fatalf("ambiguous routes trusted: %+v", s.LiveCaddyFiles)
			}
		})
	}
}

func TestGenerationFileMustMatchRendererAndMeasuredHash(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(fixtureFS)
	}{
		{"operator file using app name", func(f fixtureFS) {
			f.files["/etc/caddy/brine/current/hello.caddy"] = "hello.example.com {\n respond protected\n}\n"
		}},
		{"comment appended", func(f fixtureFS) { f.files["/etc/caddy/brine/current/hello.caddy"] += "# operator\n" }},
		{"unknown generation", func(f fixtureFS) { f.links["/etc/caddy/brine/current"] = "not-a-generation" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, r := productionRoutes(t, false)
			test.edit(f)
			s := measureRoutes(t, f, r)
			if s.LiveCaddyFiles.Value == nil {
				return
			}
			for _, file := range *s.LiveCaddyFiles.Value {
				if file.App != "" {
					t.Fatalf("unattributable file trusted: %+v", file)
				}
			}
		})
	}
}

func TestImportedOperatorFileCannotBorrowAppProvenance(t *testing.T) {
	f, r := productionRoutes(t, false)
	f.files["/etc/caddy/Caddyfile"] = "{\n local_certs\n}\nimport /etc/caddy/operator.caddy\n"
	f.files["/etc/caddy/operator.caddy"] = f.files["/etc/caddy/brine/current/hello.caddy"]
	f.dirs["/etc/caddy"] = []os.DirEntry{fixtureEntry("operator.caddy")}
	r["caddy adapt --config /etc/caddy/operator.caddy --adapter caddyfile"] = r["caddy adapt --config /etc/caddy/brine/current/hello.caddy --adapter caddyfile"]
	s := measureRoutes(t, f, r)
	if s.LiveCaddyFiles.Value == nil {
		t.Fatal("foreign file not observed")
	}
	for _, file := range *s.LiveCaddyFiles.Value {
		if file.App != "" {
			t.Fatalf("foreign file attributed: %+v", file)
		}
	}
	in := routePlanInput(t, "ready-arm64")
	in.Desired.Name = "newapp"
	in.Snapshot.CaddyConfig = s.CaddyConfig
	in.Snapshot.LiveCaddyFiles = s.LiveCaddyFiles
	p, e := plan.Build(in)
	if e != nil {
		t.Fatal(e)
	}
	for _, conflict := range p.Conflicts {
		if conflict.Code == plan.DomainOwned {
			return
		}
	}
	t.Fatalf("foreign file ownership lost: %+v", p)
}

func TestUnusedSnippetCannotClaimRootRoute(t *testing.T) {
	f, r := productionRoutes(t, false)
	f.files["/etc/caddy/Caddyfile"] = "{\n local_certs\n}\n(unused) {\n import /etc/caddy/brine/current/*.caddy\n}\n" + f.files["/etc/caddy/brine/current/hello.caddy"]
	whole, e := os.ReadFile("testdata/unused-snippet.json")
	if e != nil {
		t.Fatal(e)
	}
	r["caddy adapt --config /etc/caddy/Caddyfile --adapter caddyfile"] = string(whole)
	r["curl --disable --noproxy * --silent --fail --max-time 2 http://127.0.0.1:2019/config/"] = string(whole)
	s := measureRoutes(t, f, r)
	in := routePlanInput(t, "one-app")
	in.Snapshot.CaddyConfig = s.CaddyConfig
	in.Snapshot.LiveCaddyFiles = s.LiveCaddyFiles
	app := (*in.Snapshot.Apps.Value)[0]
	in.State.Releases = []plan.CurrentRelease{{App: "hello", ID: "release-0001", Desired: in.Desired, Image: in.Image, HostPort: *app.AllocatedHostPort.Value, Secrets: []plan.SecretBinding{}, Units: *app.QuadletUnits.Value, CaddyFile: s.CaddyConfig.Value.Files[0]}}
	in.Desired.Environment = []policy.Environment{{Name: "RELEASE", Value: "two"}}
	p, e := plan.Build(in)
	if e != nil || p.Kind != plan.Conflict || s.LiveCaddyFiles.Status != target.Unknown {
		t.Fatalf("unused import authorized update: %+v %v; observed routes %+v", p, e, s.LiveCaddyFiles)
	}
}

func TestBrineImportRequiresRootExecutionContext(t *testing.T) {
	for _, test := range []struct{ name, root string }{
		{"unused snippet", "(unused) {\n import /etc/caddy/brine/current/*.caddy\n}\n"},
		{"site block", "hello.example.com {\n import /etc/caddy/brine/current/*.caddy\n}\n"},
		{"named route", "&(unused) {\n import /etc/caddy/brine/current/*.caddy\n}\n"},
		{"additional root import", "import /etc/caddy/brine/current/*.caddy\nimport /etc/caddy/operator.caddy\n"},
		{"another file", "import /etc/caddy/operator.caddy\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, r := productionRoutes(t, false)
			f.files["/etc/caddy/Caddyfile"] = test.root
			f.dirs["/etc/caddy"] = []os.DirEntry{fixtureEntry("operator.caddy")}
			f.files["/etc/caddy/operator.caddy"] = "(unused) {\n import /etc/caddy/brine/current/*.caddy\n}\n"
			s := measureRoutes(t, f, r)
			if s.LiveCaddyFiles.Status != target.Unknown {
				t.Fatalf("ambiguous import executed: %+v", s.LiveCaddyFiles)
			}
		})
	}
}

func manyAppParityFixture(t *testing.T) (fixtureFS, *batchFakeRunner, target.ControlInventory, plan.Input) {
	t.Helper()
	f, r, control := manyAppFixture(t, 5)
	routesFS, routesRunner := productionRoutes(t, false)
	for k, v := range routesFS.files {
		if strings.HasPrefix(k, "/etc/caddy") {
			f.files[k] = v
		}
	}
	for k, v := range routesFS.dirs {
		if strings.HasPrefix(k, "/etc/caddy") {
			f.dirs[k] = v
		}
	}
	for k, v := range routesFS.links {
		if strings.HasPrefix(k, "/etc/caddy") {
			f.links[k] = v
		}
	}
	for k, v := range routesRunner {
		r.base[k] = v
	}
	r.base["systemctl --version"] = "systemd 257 (257.2-1)"
	r.base["podman version --format json"] = `{"Client":{"Version":"5.4.2"}}`
	r.base["passt --version"] = "passt 0.0~git20250503.587980c"
	r.base["caddy version"] = "2.6.2"
	const repository = "registry.example/app@"
	index := "sha256:" + strings.Repeat("a", 64)
	manifest := "sha256:" + strings.Repeat("b", 64)
	imageInspect, err := os.ReadFile("../podman/testdata/image-inspect.json")
	if err != nil {
		t.Fatal(err)
	}
	platformInspect, err := os.ReadFile("../podman/testdata/platform-image-inspect.json")
	if err != nil {
		t.Fatal(err)
	}
	r.execResults["image exists "+repository+index] = ""
	r.execResults["image exists "+repository+manifest] = ""
	r.execResults["image inspect "+repository+index] = string(imageInspect)
	r.execResults["image inspect "+repository+manifest] = string(platformInspect)
	// Give app-00 (inactive, uncommitted) a rendered unit on port 20000 so stopped-image fallback retains 20000.
	dir := "/home/brine/.config/containers/systemd"
	f.files[dir+"/app-00.container"] = "# Brine-owned plan=" + index + "\n# IndexDigest=" + index + "\n# PlatformManifestDigest=" + manifest + "\n# Platform=linux/arm64\n[Container]\nImage=" + repository + manifest + "\nPublishPort=127.0.0.1:20000:8080\n"
	// Put active app-01 on port 20001 and expose a busy TCP listener on 20001.
	f.files[dir+"/app-01.container"] = "# Brine-owned plan=" + index + "\n[Container]\nPublishPort=127.0.0.1:20001:8080\n"
	r.inspectRecords["systemd-app-01"] = `{"name":"systemd-app-01","running":true,"unit":"app-01.service","network":"pasta","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20001"}]}}`
	r.base["ss -H -ltnpe"] = "LISTEN 0 128 127.0.0.1:20001 0.0.0.0:*"
	in := routePlanInput(t, "ready-arm64")
	in.Desired.Name = "newapp"
	in.Desired.Domains = []spec.Domain{"newapp.example.com"}
	in.State.Generation = 1
	return f, r, control, in
}

func TestManyAppConnectedPlanAndApplyParity(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(fixtureFS, *batchFakeRunner, *target.ControlInventory, *plan.Input)
		wantKind plan.Kind
		wantPort target.Port
		wantCode plan.ConflictCode
	}{
		{
			name:     "busy_port_and_inactive_uncommitted_retained_port",
			mutate:   func(fixtureFS, *batchFakeRunner, *target.ControlInventory, *plan.Input) {},
			wantKind: plan.Create,
			wantPort: 20002, // skips 20000 (inactive uncommitted app-00 retained port) and 20001 (busy app-01 port)
		},
		{
			name: "unknown_allocation_on_other_app",
			mutate: func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory, _ *plan.Input) {
				delete(r.inspectRecords, "systemd-app-03")
			},
			wantKind: plan.Conflict,
			wantCode: plan.UnknownFacts,
		},
		{
			name: "caddy_domain_claim",
			mutate: func(_ fixtureFS, _ *batchFakeRunner, _ *target.ControlInventory, in *plan.Input) {
				in.Desired.Domains = []spec.Domain{"hello.example.com"}
			},
			wantKind: plan.Conflict,
			wantCode: plan.DomainOwned,
		},
		{
			name: "udp_current_overlap",
			mutate: func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory, in *plan.Input) {
				in.Desired.UDP = &policy.UDPDesired{
					ContainerPort: 7777,
					Exposure:      spec.UDPPublic,
					Grant: policy.UDPGrant{
						App:           "newapp",
						Exposure:      spec.UDPPublic,
						BindAddress:   "192.0.2.10",
						ClientAddress: "relay.example.test",
						HostPorts:     policy.PortRange{Min: 4433, Max: 4433},
					},
				}
				in.State.UDP = &plan.UDPState{
					Incarnations: []plan.AppIncarnation{{App: "app-02", ID: strings.Repeat("b", 32)}},
					Reservations: []plan.UDPReservation{{
						ID: "udp-other", App: "app-02", Incarnation: strings.Repeat("b", 32),
						State: "active", Endpoint: plan.UDPEndpoint{Family: "ipv4", BindAddress: "192.0.2.10", HostPort: 4433},
					}},
				}
				r.base["ss -H -lunpe"] = `UNCONN 0 0 192.0.2.10:4433 0.0.0.0:*`
			},
			wantKind: plan.Conflict,
			wantCode: plan.UDPPortOwned,
		},
		{
			name: "udp_past_remnant_overlap",
			mutate: func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory, in *plan.Input) {
				in.Desired.UDP = &policy.UDPDesired{
					ContainerPort: 7777,
					Exposure:      spec.UDPPublic,
					Grant: policy.UDPGrant{
						App:           "newapp",
						Exposure:      spec.UDPPublic,
						BindAddress:   "192.0.2.10",
						ClientAddress: "relay.example.test",
						HostPorts:     policy.PortRange{Min: 4433, Max: 4433},
					},
				}
				in.State.UDP = &plan.UDPState{
					Incarnations: []plan.AppIncarnation{{App: "retired-app", ID: strings.Repeat("d", 32)}},
					Reservations: []plan.UDPReservation{{
						ID: "udp-old", App: "retired-app", Incarnation: strings.Repeat("d", 32),
						State: "releasing", Owner: "op-remove", Endpoint: plan.UDPEndpoint{Family: "ipv4", BindAddress: "192.0.2.10", HostPort: 4433},
					}},
				}
				r.base["ss -H -lunpe"] = `UNCONN 0 0 0.0.0.0:4433 0.0.0.0:*`
			},
			wantKind: plan.Conflict,
			wantCode: plan.UDPPortOwned,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, r, control, baseIn := manyAppParityFixture(t)
			tc.mutate(f, r, &control, &baseIn)
			var gotOpID, gotPlanID string
			c := Collector{
				FS:             f,
				Runner:         r,
				IdentityKey:    []byte("fixture-only-key"),
				StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
				OperationState: func(_ context.Context, id, planID string) (target.ControlInventory, error) {
					gotOpID, gotPlanID = id, planID
					return control, nil
				},
			}
			fullSnap, err := c.Collect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			planSnap, err := c.CollectPlan(t.Context(), string(baseIn.Desired.Name))
			if err != nil {
				t.Fatal(err)
			}
			opSnap, err := c.CollectPlanFor(t.Context(), "op-parity", "plan-parity", string(baseIn.Desired.Name))
			if err != nil {
				t.Fatal(err)
			}
			if gotOpID != "op-parity" || gotPlanID != "plan-parity" {
				t.Fatalf("CollectPlanFor forwarded (%q, %q)", gotOpID, gotPlanID)
			}
			buildFor := func(snap target.Snapshot) plan.Plan {
				in := baseIn
				in.Snapshot = snap
				in.State.Target = snap.Identity
				in.State.Generation = *snap.Generation.Value
				p, buildErr := plan.Build(in)
				if buildErr != nil {
					t.Fatal(buildErr)
				}
				return p
			}
			fullPlan := buildFor(fullSnap)
			scopedPlan := buildFor(planSnap)
			opPlan := buildFor(opSnap)
			if fullPlan.Kind != tc.wantKind {
				t.Fatalf("kind=%s want %s (conflicts=%+v)", fullPlan.Kind, tc.wantKind, fullPlan.Conflicts)
			}
			if tc.wantPort != 0 && fullPlan.HostPort != tc.wantPort {
				t.Fatalf("hostPort=%d want %d", fullPlan.HostPort, tc.wantPort)
			}
			if tc.wantCode != "" {
				found := false
				for _, conflict := range fullPlan.Conflicts {
					if conflict.Code == tc.wantCode {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing expected conflict %s in %+v", tc.wantCode, fullPlan.Conflicts)
				}
			}
			for label, candidate := range map[string]plan.Plan{"CollectPlan": scopedPlan, "CollectPlanFor": opPlan} {
				if candidate.Kind != fullPlan.Kind || candidate.Hash != fullPlan.Hash || candidate.HostPort != fullPlan.HostPort {
					t.Fatalf("%s diverged from Collect: got=(%s %s port=%d) want=(%s %s port=%d)", label, candidate.Kind, candidate.Hash, candidate.HostPort, fullPlan.Kind, fullPlan.Hash, fullPlan.HostPort)
				}
				if !bytes.Equal(candidate.DecisionInput(), fullPlan.DecisionInput()) {
					t.Fatalf("%s canonical decision input diverged from Collect:\ngot:  %s\nwant: %s", label, candidate.DecisionInput(), fullPlan.DecisionInput())
				}
				if !reflect.DeepEqual(candidate.Conflicts, fullPlan.Conflicts) {
					t.Fatalf("%s conflicts diverged: got=%+v want=%+v", label, candidate.Conflicts, fullPlan.Conflicts)
				}
			}
		})
	}

	t.Run("apply_drift_refusal_parity_after_busy_port_change", func(t *testing.T) {
		f, r, control, baseIn := manyAppParityFixture(t)
		c := Collector{
			FS:             f,
			Runner:         r,
			IdentityKey:    []byte("fixture-only-key"),
			StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
			OperationState: func(context.Context, string, string) (target.ControlInventory, error) { return control, nil },
		}
		initialSnap, err := c.CollectPlan(t.Context(), "newapp")
		if err != nil {
			t.Fatal(err)
		}
		in := baseIn
		in.Snapshot = initialSnap
		in.State.Target = initialSnap.Identity
		in.State.Generation = *initialSnap.Generation.Value
		planned, err := plan.Build(in)
		if err != nil || planned.Kind != plan.Create || planned.HostPort != 20002 {
			t.Fatalf("initial plan=%+v err=%v", planned, err)
		}
		// Simulate a foreign listener seizing port 20002 before apply executes.
		r.base["ss -H -ltnpe"] = "LISTEN 0 128 127.0.0.1:20001 0.0.0.0:*\nLISTEN 0 128 127.0.0.1:20002 0.0.0.0:*"
		fullAfter, err := c.Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		opAfter, err := c.CollectPlanFor(t.Context(), "op-drift", planned.Hash, "newapp")
		if err != nil {
			t.Fatal(err)
		}
		inFull := baseIn
		inFull.Snapshot = fullAfter
		inFull.State.Target = fullAfter.Identity
		inFull.State.Generation = *fullAfter.Generation.Value
		rebuiltFull, err := plan.Build(inFull)
		if err != nil {
			t.Fatal(err)
		}
		inOp := baseIn
		inOp.Snapshot = opAfter
		inOp.State.Target = opAfter.Identity
		inOp.State.Generation = *opAfter.Generation.Value
		rebuiltOp, err := plan.Build(inOp)
		if err != nil {
			t.Fatal(err)
		}
		if rebuiltFull.Hash == planned.Hash || rebuiltOp.Hash != rebuiltFull.Hash || !bytes.Equal(rebuiltOp.DecisionInput(), rebuiltFull.DecisionInput()) {
			t.Fatalf("apply drift rebuild diverged: planned=%s full=%s op=%s", planned.Hash, rebuiltFull.Hash, rebuiltOp.Hash)
		}
		driftFull, err := plan.CompareDecisionInputs(planned.DecisionInput(), rebuiltFull.DecisionInput())
		if err != nil {
			t.Fatal(err)
		}
		driftOp, err := plan.CompareDecisionInputs(planned.DecisionInput(), rebuiltOp.DecisionInput())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(driftOp, driftFull) || driftOp.Changed == 0 {
			t.Fatalf("drift paths diverged: op=%+v full=%+v", driftOp, driftFull)
		}
	})

	t.Run("foreign_listener_taken_during_inspect_changes_rebuilt_plan_hash", testForeignListenerTakenDuringInspectChangesRebuiltPlanHash)
}

func testForeignListenerTakenDuringInspectChangesRebuiltPlanHash(t *testing.T) {
	f, r, control, baseIn := manyAppParityFixture(t)
	c := Collector{
		FS:             f,
		Runner:         r,
		IdentityKey:    []byte("fixture-only-key"),
		StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
		OperationState: func(context.Context, string, string) (target.ControlInventory, error) { return control, nil },
	}
	initialSnap, err := c.CollectPlan(t.Context(), "newapp")
	if err != nil {
		t.Fatal(err)
	}
	in := baseIn
	in.Snapshot = initialSnap
	in.State.Target = initialSnap.Identity
	in.State.Generation = *initialSnap.Generation.Value
	planned, err := plan.Build(in)
	if err != nil || planned.Kind != plan.Create || planned.HostPort != 20002 {
		t.Fatalf("initial plan=%+v err=%v", planned, err)
	}
	r.commands = nil
	r.onInspect = func(_ context.Context, _ []string) (string, error, bool) {
		r.mu.Lock()
		r.base["ss -H -ltnpe"] = "LISTEN 0 128 127.0.0.1:20001 0.0.0.0:*\nLISTEN 0 128 127.0.0.1:20002 0.0.0.0:*"
		r.mu.Unlock()
		return "", nil, false
	}
	opAfter, err := c.CollectPlanFor(t.Context(), "op-mid-inspect", planned.Hash, "newapp")
	if err != nil {
		t.Fatal(err)
	}
	lastInspect, firstSS := inspectAndListenerOrder(r.commands)
	if lastInspect < 0 || firstSS < 0 || firstSS < lastInspect {
		t.Fatalf("expected ss capture after inspect batches: lastInspect=%d firstSS=%d cmds=%v", lastInspect, firstSS, r.commands)
	}
	if opAfter.UsedPorts.Value == nil || !slices.Contains(*opAfter.UsedPorts.Value, target.Port(20002)) {
		t.Fatalf("operation-bound collection missed foreign listener taken during inspect: used=%+v", opAfter.UsedPorts)
	}
	inAfter := baseIn
	inAfter.Snapshot = opAfter
	inAfter.State.Target = opAfter.Identity
	inAfter.State.Generation = *opAfter.Generation.Value
	rebuilt, err := plan.Build(inAfter)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Hash == planned.Hash || rebuilt.HostPort == planned.HostPort {
		t.Fatalf("rebuilt plan missed port taken during inspect: planned=(%s port=%d) rebuilt=(%s port=%d)", planned.Hash, planned.HostPort, rebuilt.Hash, rebuilt.HostPort)
	}
}

func inspectAndListenerOrder(commands []string) (int, int) {
	lastInspect, firstSS := -1, -1
	for i, cmd := range commands {
		if strings.HasPrefix(cmd, "podman --remote=false inspect ") {
			lastInspect = i
		}
		if firstSS == -1 && strings.HasPrefix(cmd, "ss -H ") {
			firstSS = i
		}
	}
	return lastInspect, firstSS
}
