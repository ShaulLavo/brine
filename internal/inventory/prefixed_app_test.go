package inventory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

const (
	quadletDir = "/home/brine/.config/containers/systemd"
	listAll    = "podman --remote=false ps --all --format " + containerInventoryFormat
)

// addListener makes a process of the named service listen on a loopback port.
func addListener(f fixtureFS, r *batchFakeRunner, service string, port int) {
	pid := fmt.Sprint(port)
	f.files["/proc/"+pid+"/cgroup"] = "0::/user.slice/user-1001.slice/user@1001.service/app.slice/" + service + "/runtime\n"
	f.files["/proc/"+pid+"/stat"] = pid + " (pasta) S " + strings.Repeat("0 ", 18) + "123 0\n"
	f.links["/proc/"+pid+"/fd/6"] = "socket:[" + pid + "]"
	r.base["ss -H -ltnpe"] += fmt.Sprintf("\nLISTEN 0 128 127.0.0.1:%d 0.0.0.0:* users:((\"pasta\",pid=%s,fd=6)) ino:%s sk:1", port, pid, pid)
}

// addRunningApp adds a committed app with its rendered unit, container and
// listener.
func addRunningApp(f fixtureFS, r *batchFakeRunner, control *target.ControlInventory, name string, port int) {
	f.dirs[quadletDir] = append(f.dirs[quadletDir], fixtureEntry(name+".container"))
	f.files[quadletDir+"/"+name+".container"] = fmt.Sprintf("# Brine-owned plan=sha256:%s\n[Container]\nPublishPort=127.0.0.1:%d:8080\n", strings.Repeat("a", 64), port)
	r.unitStates[name+".service"] = "active"
	r.base[listAll] += fmt.Sprintf("{\"name\":\"systemd-%s\",\"unit\":\"%s.service\"}\n", name, name)
	r.inspectRecords["systemd-"+name] = fmt.Sprintf(`{"name":"systemd-%s","running":true,"unit":"%s.service","network":"pasta","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}`, name, name, port)
	addListener(f, r, name+".service", port)
	control.Apps = append(control.Apps, target.ControlApp{Name: name, Status: target.KnownStatus})
}

func planFixtureApp(t *testing.T, f fixtureFS, r *batchFakeRunner, control target.ControlInventory, in plan.Input, app string) (plan.Plan, target.Snapshot) {
	t.Helper()
	c := Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil }}
	snap, err := c.CollectPlan(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	in.Desired.Name = spec.Name(app)
	in.Snapshot, in.State.Target, in.State.Generation = snap, snap.Identity, *snap.Generation.Value
	p, err := plan.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	return p, snap
}

// A running app named brine-NAME owns its own container, unit and listener. An
// app NAME without units, or a stopped one, must not claim them.
func TestRunningPrefixedAppDoesNotBlockNewApps(t *testing.T) {
	for _, tc := range []struct {
		name, app string
		change    func(*batchFakeRunner, *target.ControlInventory)
	}{
		{name: "without releases", app: "retired-app"},
		{name: "secret only", app: "draft", change: func(r *batchFakeRunner, _ *target.ControlInventory) {
			r.base["podman --remote=false secret ls --format {{.ID}} {{.Name}}"] += "draft-id brine.draft.token.v1\n"
		}},
		{name: "stopped", app: "app-00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, control, in := manyAppParityFixture(t)
			addRunningApp(f, r, &control, "brine-"+tc.app, 20110)
			if tc.change != nil {
				tc.change(r, &control)
			}
			if p, _ := planFixtureApp(t, f, r, control, in, "newapp"); p.Kind != plan.Create {
				t.Fatalf("new app blocked: %+v", p.Conflicts)
			}
			if tc.app == "app-00" {
				return
			}
			if p, _ := planFixtureApp(t, f, r, control, in, tc.app); p.Kind != plan.Create {
				t.Fatalf("%s blocked: %+v", tc.app, p.Conflicts)
			}
		})
	}
}

func TestUnprovenPrefixedRemnantStillBlocksNewApps(t *testing.T) {
	const name = "brine-retired-app"
	for _, tc := range []struct {
		name   string
		change func(fixtureFS, *batchFakeRunner, *target.ControlInventory)
	}{
		{"uncommitted app", func(_ fixtureFS, _ *batchFakeRunner, c *target.ControlInventory) {
			c.Apps[len(c.Apps)-1].Status = target.Unknown
		}},
		{"stopped container without unit file", func(f fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			r.base["ss -H -ltnpe"] = ""
			f.dirs[quadletDir] = f.dirs[quadletDir][:len(f.dirs[quadletDir])-1]
		}},
		{"container of the short name", func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			r.base[listAll] += `{"name":"systemd-retired-app","unit":""}` + "\n"
		}},
		{"service of the short name", func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			r.base[listAll] += `{"name":"renamed","unit":"retired-app.service"}` + "\n"
		}},
		{"second container with the prefixed service", func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			r.base[listAll] += `{"name":"renamed-old","unit":"brine-retired-app.service"}` + "\n"
		}},
		{"prefixed container without its service", func(_ fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			r.base[listAll] = strings.Replace(r.base[listAll], `"unit":"brine-retired-app.service"`, `"unit":""`, 1)
		}},
		{"unpublished listener of the prefixed service", func(f fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			addListener(f, r, name+".service", 20111)
		}},
		{"listener of the short name", func(f fixtureFS, r *batchFakeRunner, _ *target.ControlInventory) {
			addListener(f, r, "retired-app.service", 20111)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, control, in := manyAppParityFixture(t)
			addRunningApp(f, r, &control, name, 20110)
			tc.change(f, r, &control)
			p, snap := planFixtureApp(t, f, r, control, in, "newapp")
			if !slices.Contains(p.Conflicts, plan.Diagnostic{Code: plan.UnknownFacts, Field: "apps.port"}) {
				t.Fatalf("new app accepted: %s %+v", p.Kind, p.Conflicts)
			}
			for _, app := range *snap.Apps.Value {
				if app.Name == "retired-app" && app.AllocatedHostPort.Status != target.Unknown {
					t.Fatalf("retired app port is %s despite the remnant", app.AllocatedHostPort.Status)
				}
			}
		})
	}
}
