//go:build linux

package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/podman"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
)

type imageRunner struct {
	fakeRunner
	results map[string]string
}

func (r imageRunner) Execute(ctx context.Context, cmd localexec.Command) (localexec.Result, error) {
	if cmd.Mutation || len(cmd.Stdin) > 0 {
		return localexec.Result{}, fmt.Errorf("mutation refused")
	}
	// Model a registry read longer than the three-second local-probe budget.
	timeout := cmd.Timeout
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		timeout = time.Until(deadline)
	}
	if len(cmd.Args) > 0 && cmd.Args[0] == "manifest" && timeout < 4*time.Second {
		return localexec.Result{}, &localexec.Error{Kind: localexec.Timeout}
	}
	out, ok := r.results[strings.Join(cmd.Args, " ")]
	if !ok {
		return localexec.Result{}, &localexec.Error{Kind: localexec.Failed, ExitCode: 1}
	}
	if strings.HasPrefix(out, "Error: parsing manifest blob ") {
		return localexec.Result{Stderr: out, ExitCode: 125}, &localexec.Error{Kind: localexec.Failed, ExitCode: 125}
	}
	return localexec.Result{Stdout: out}, nil
}

func TestInstalledImageObservationAndPlanning(t *testing.T) {
	read := func(path string) []byte {
		t.Helper()
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	const repository = "registry.example/app@"
	index := "sha256:" + strings.Repeat("a", 64)
	manifest := "sha256:" + strings.Repeat("b", 64)
	imageID := "748902c9f9368aa7437b05e353c23968266b0bc882ac1d74067fc1768a102ba6"
	for _, tc := range []struct {
		name       string
		change     func(map[string]string)
		known      bool
		unitChange func(string) string
		inactive   string
	}{
		{"matching", nil, true, nil, ""},
		{"running local pins without registry", func(m map[string]string) { delete(m, manifestInspect+repository+index) }, true, nil, ""},
		{"running after deploy within request budget", nil, true, nil, ""},
		{"running single manifest without registry", func(m map[string]string) {
			delete(m, manifestInspect+repository+index)
			delete(m, manifestInspect+repository+manifest)
		}, true, func(s string) string { return strings.ReplaceAll(s, "# IndexDigest="+index, "# IndexDigest="+manifest) }, ""},
		{"running missing selected manifest", func(m map[string]string) { delete(m, "image inspect "+repository+manifest) }, false, nil, ""},
		{"running mismatched selected image", func(m map[string]string) {
			m["image inspect "+repository+manifest] = strings.ReplaceAll(m["image inspect "+repository+manifest], imageID, strings.Repeat("f", 64))
		}, false, nil, ""},
		{"different container image", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(m["container inspect systemd-hello"], imageID, strings.Repeat("f", 64))
		}, false, nil, ""},
		{"missing container", func(m map[string]string) { delete(m, "container exists systemd-hello") }, false, nil, ""},
		{"unreadable image", func(m map[string]string) { delete(m, "image inspect "+repository+index) }, false, nil, ""},
		{"unreadable manifest with verified local pins", func(m map[string]string) { delete(m, manifestInspect+repository+index) }, true, nil, ""},
		{"stopped", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`)
		}, false, nil, ""},
		{"unit pin mismatch", nil, false, func(s string) string {
			return strings.ReplaceAll(s, "Image="+repository+manifest, "Image="+repository+index)
		}, ""},
		{"unit platform mismatch", nil, false, func(s string) string {
			return strings.ReplaceAll(s, "# Platform=linux/arm64", "# Platform=linux/amd64")
		}, ""},
		{"missing index", nil, false, func(s string) string { return strings.ReplaceAll(s, "# IndexDigest="+index+"\n", "") }, ""},
		{"duplicate pin", nil, false, func(s string) string { return s + "Image=" + repository + manifest + "\n" }, ""},
		{"custom container name", nil, false, func(s string) string { return s + "ContainerName=foreign\n" }, ""},
		{"unbound index", nil, false, func(s string) string {
			return strings.ReplaceAll(s, "# IndexDigest="+index, "# IndexDigest=sha256:"+strings.Repeat("e", 64))
		}, ""},
		{"inactive stored image", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`), `"Status":"running"`, `"Status":"exited"`)
			delete(m, manifestInspect+repository+index)
		}, true, nil, "inactive"},
		{"inactive multi-platform primary manifest alias", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`), `"Status":"running"`, `"Status":"exited"`)
			m["image inspect "+repository+index] = m["image inspect "+repository+manifest]
			delete(m, manifestInspect+repository+index)
		}, true, nil, "inactive"},

		{"inactive missing index association stays unknown", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`), `"Status":"running"`, `"Status":"exited"`)
			var rows []map[string]any
			if err := json.Unmarshal([]byte(m["image inspect "+repository+manifest]), &rows); err != nil {
				t.Fatal(err)
			}
			rows[0]["RepoDigests"] = []string{repository + manifest}
			raw, err := json.Marshal(rows)
			if err != nil {
				t.Fatal(err)
			}
			m["image inspect "+repository+index] = string(raw)
			m["image inspect "+repository+manifest] = string(raw)
		}, false, nil, "inactive"},

		{"inactive but running container", nil, false, nil, "inactive"},
		{"inactive missing container", func(m map[string]string) {
			delete(m, "container exists systemd-hello")
			delete(m, manifestInspect+repository+index)
		}, true, nil, "inactive"},
		{"inactive wrong stored ID", func(m map[string]string) {
			m["image inspect "+repository+manifest] = strings.ReplaceAll(m["image inspect "+repository+manifest], imageID, strings.Repeat("f", 64))
		}, false, nil, "inactive"},
		{"inactive platform lookup with primary index alias", func(m map[string]string) {
			m["image inspect "+repository+manifest] = strings.ReplaceAll(m["image inspect "+repository+manifest], `"Digest": "`+manifest, `"Digest": "`+index)
			m["container inspect systemd-hello"] = strings.ReplaceAll(strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`), `"Status":"running"`, `"Status":"exited"`)
		}, true, nil, "inactive"},
		{"inactive foreign container", func(m map[string]string) {
			m["container inspect systemd-hello"] = strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(m["container inspect systemd-hello"], `"Running":true`, `"Running":false`), `"Status":"running"`, `"Status":"exited"`), `"hello.service"`, `"foreign.service"`)
		}, false, nil, "inactive"},
		{"deactivating running container", nil, false, nil, "deactivating"},

		{"inactive missing local manifest", func(m map[string]string) { delete(m, "image inspect "+repository+manifest) }, false, nil, "inactive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := secretOnlyFixture()
			dir := "/home/brine/.config/containers/systemd"
			f.dirs[dir] = []fs.DirEntry{fixtureEntry("hello.container")}
			f.files[dir+"/hello.container"] = "# Brine-owned plan=" + index + "\n# IndexDigest=" + index + "\n# PlatformManifestDigest=" + manifest + "\n# Platform=linux/arm64\n\n[Container]\nImage=" + repository + manifest + "\nPublishPort=127.0.0.1:20000:8080\n"
			if tc.unitChange != nil {
				f.files[dir+"/hello.container"] = tc.unitChange(f.files[dir+"/hello.container"])
			}
			results := map[string]string{
				"container exists systemd-hello":         "",
				"container inspect systemd-hello":        `[{"Name":"systemd-hello","Image":"` + imageID + `","Config":{"Labels":{"PODMAN_SYSTEMD_UNIT":"hello.service"}},"State":{"Status":"running","Running":true}}]`,
				"image exists " + repository + index:     "",
				"image exists " + repository + manifest:  "",
				"image inspect " + repository + index:    string(read("../podman/testdata/image-inspect.json")),
				manifestInspect + repository + index:     string(read("../podman/testdata/manifest-inspect.json")),
				manifestInspect + repository + manifest:  string(read("../podman/testdata/platform-manifest.stderr")),
				"image inspect " + repository + manifest: string(read("../podman/testdata/platform-image-inspect.json")),
			}
			if tc.change != nil {
				tc.change(results)
			}
			r := imageRunner{fakeRunner: fakeRunner{
				"podman --remote=false secret ls --format {{.ID}} {{.Name}}":                                      "",
				"podman --remote=false inspect --type container --format " + runtimePortFormat + " systemd-hello": `{"name":"systemd-hello","running":true,"unit":"hello.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"20000"}]}}`,
			}, results: results}
			if tc.inactive != "" {
				r.fakeRunner["systemctl --user show --property=Id,ActiveState -- hello.service"] = "Id=hello.service\nActiveState=" + tc.inactive + "\n"
				r.fakeRunner["podman --remote=false inspect --type container --format "+runtimePortFormat+" systemd-hello"] = `{"name":"systemd-hello","running":false,"unit":"hello.service","ports":{}}`
			}
			snapshot, e := target.Decode(read("../target/testdata/one-app.json"))
			if e != nil {
				t.Fatal(e)
			}
			if tc.inactive != "" {
				snapshot.UsedPorts = target.Known([]target.Port{})
				snapshot.PortOwners = target.Known([]target.PortOwner{})
			}
			collector := Collector{FS: f, Runner: r, RunnerUser: "brine", RegistryAuth: fixtureRegistryAuth}
			artifacts := collector.discoverApps(context.Background(), &snapshot, "/home/brine", true, nil)
			collector.enrichRuntime(context.Background(), &snapshot, "/home/brine", collectionRequest{mode: collectFull}, &artifacts, nil)
			imageContext := context.Background()
			if tc.name == "running after deploy within request budget" {
				var cancel context.CancelFunc
				imageContext, cancel = context.WithTimeout(imageContext, 3*time.Second)
				defer cancel()
				session, err := localexec.NewSession(r, 1001, "/home/brine", 30*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				pin, err := podman.ParseImage(repository + manifest)
				if err != nil {
					t.Fatal(err)
				}
				legacy := podman.New(session).WithRegistryAuth(fixtureRegistryAuth)
				_, err = legacy.Inspect(imageContext, pin)
				var failure *localexec.Error
				if !errors.As(err, &failure) || failure.Kind != localexec.Timeout {
					t.Fatal("registry inspection did not exhaust request slice", err)
				}
				info, err := legacy.Inspect(context.Background(), pin)
				if err != nil || info.ManifestDigest != manifest {
					t.Fatal("long-budget inspection did not recognize OCI capability refusal", info, err)
				}
			}
			collector.images(imageContext, &snapshot, "/home/brine", collectionRequest{mode: collectFull}, artifacts)
			app := (*snapshot.Apps.Value)[0]
			if (app.Image.Status == target.KnownStatus) != tc.known {
				t.Fatalf("image=%+v", app.Image)
			}
			expectedIndex := index
			if tc.name == "running single manifest without registry" {
				expectedIndex = manifest
			}
			if tc.known && (app.Image.Value.Digest != expectedIndex || app.Image.Value.Platform.Arch != "arm64") {
				t.Fatalf("image=%+v", app.Image)
			}
			operator, e := policy.Parse(bytes.ReplaceAll(read("../policy/testdata/operator.toml"), []byte("Registry.Example.com:5000"), []byte("ghcr.io")))
			if e != nil {
				t.Fatal(e)
			}
			parsed, e := spec.Parse(bytes.ReplaceAll(read("../spec/testdata/valid-minimal.toml"), []byte("example/hello"), []byte("team/hello")))
			if e != nil {
				t.Fatal(e)
			}
			desired, e := policy.Normalize(parsed, operator)
			if e != nil {
				t.Fatal(e)
			}
			desired.Image = spec.ImageReference(strings.ReplaceAll(string(desired.Image), index, expectedIndex))
			plannedImage := plan.Image{Digest: expectedIndex, Platform: target.Platform{OS: "linux", Arch: "arm64"}, ManifestDigest: target.Known(manifest)}
			state := plan.BrineState{Target: snapshot.Identity, Generation: *snapshot.Generation.Value, Releases: []plan.CurrentRelease{{App: "hello", ID: "release-0001", Desired: desired, Image: plannedImage, HostPort: 20000, Secrets: []plan.SecretBinding{}, Units: *app.QuadletUnits.Value, CaddyFile: snapshot.CaddyConfig.Value.Files[0]}}}
			in := plan.Input{Desired: desired, Snapshot: snapshot, Image: plannedImage, State: state}
			p, e := plan.Build(in)
			if e != nil {
				t.Fatal(e)
			}
			if !tc.known {
				if p.Kind != plan.Conflict || len(p.Changes) != 0 {
					t.Fatalf("unsafe plan=%+v", p)
				}
				found := false
				for _, d := range p.Conflicts {
					if d.Field == "app.image" && d.Code == plan.UnknownFacts {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing image conflict=%+v", p.Conflicts)
				}
				return
			}
			if tc.name == "running after deploy within request budget" {
				firstRemove, err := plan.BuildRemove(in)
				if err != nil || firstRemove.Kind != plan.Update {
					t.Fatal(firstRemove, err)
				}
				firstStop, err := plan.BuildLifecycle(in, plan.StopApp)
				if err != nil || firstStop.Kind != plan.Update {
					t.Fatal(firstStop, err)
				}
				artifacts = collector.discoverApps(context.Background(), &snapshot, "/home/brine", true, nil)
				collector.enrichRuntime(context.Background(), &snapshot, "/home/brine", collectionRequest{mode: collectFull}, &artifacts, nil)
				collector.images(context.Background(), &snapshot, "/home/brine", collectionRequest{mode: collectFull}, artifacts)
				in.Snapshot = snapshot
				next, err := plan.Build(in)
				if err != nil || next.Hash != p.Hash {
					t.Fatal("after-deploy image facts differ between request and worker", err)
				}
				nextRemove, err := plan.BuildRemove(in)
				if err != nil || nextRemove.Hash != firstRemove.Hash {
					t.Fatal("remove image facts differ between request and worker", err)
				}
				nextStop, err := plan.BuildLifecycle(in, plan.StopApp)
				if err != nil || nextStop.Hash != firstStop.Hash {
					t.Fatal("stop image facts differ between request and worker", err)
				}
			}
			if tc.inactive != "" {
				running := in
				raw, err := target.Encode(in.Snapshot)
				if err != nil {
					t.Fatal(err)
				}
				running.Snapshot, err = target.Decode(raw)
				if err != nil {
					t.Fatal(err)
				}
				unitActive := target.Known(true)
				(*running.Snapshot.Apps.Value)[0].UnitActive = &unitActive
				running.Snapshot.UsedPorts = target.Known([]target.Port{20000})
				running.Snapshot.PortOwners = target.Known([]target.PortOwner{{Port: 20000, App: "hello"}})
				firstStop, err := plan.BuildLifecycle(running, plan.StopApp)
				if err != nil || firstStop.Kind != plan.Update {
					t.Fatal("first stop refused", firstStop, err)
				}

				if app.AllocatedHostPort.Status != target.KnownStatus || *app.AllocatedHostPort.Value != 20000 {
					t.Fatal("stopped port unknown", app.AllocatedHostPort)
				}
				for _, action := range []plan.ChangeKind{plan.StartApp, plan.RestartApp, plan.StopApp} {
					lifecycle, err := plan.BuildLifecycle(in, action)
					if err != nil || lifecycle.Kind != plan.Update {
						t.Fatal("stopped lifecycle refused", action, lifecycle.Conflicts, err)
					}
				}
				foreign := in
				foreign.Snapshot.UsedPorts = target.Known([]target.Port{20000})
				foreign.Snapshot.PortOwners = target.Known([]target.PortOwner{{Port: 20000, App: "foreign"}})
				refused, err := plan.BuildLifecycle(foreign, plan.StartApp)
				if err != nil || refused.Kind != plan.Conflict {
					t.Fatal("foreign listener accepted", refused, err)
				}
				foreign.Snapshot.PortOwners = target.Known([]target.PortOwner{{Port: 20000, App: "hello"}})
				refused, err = plan.BuildLifecycle(foreign, plan.StartApp)
				if err != nil || refused.Kind != plan.Conflict {
					t.Fatal("contradictory stopped listener accepted", refused, err)
				}

			}

			if p.Kind != plan.NoOp {
				t.Fatalf("no-op=%+v", p)
			}
			in.Desired.Environment = []policy.Environment{{Name: "APP_ENV", Value: "production"}}
			p, e = plan.Build(in)
			if e != nil || p.Kind != plan.Update {
				t.Fatalf("update=%+v error=%v", p, e)
			}
			in.Desired.Environment = desired.Environment
			in.Desired.Image = spec.ImageReference(strings.ReplaceAll(string(desired.Image), expectedIndex, "sha256:"+strings.Repeat("e", 64)))
			in.Image.Digest = "sha256:" + strings.Repeat("e", 64)
			in.Image.ManifestDigest = target.Known("sha256:" + strings.Repeat("f", 64))
			p, e = plan.Build(in)
			if e != nil || p.Kind != plan.Update {
				t.Fatalf("image update=%+v error=%v", p, e)
			}
		})
	}
}

type stalledImagesRunner struct {
	imageRunner
	manifestCalls int
	localCalls    int
}

func (r *stalledImagesRunner) CaptureStdout(ctx context.Context, limit int, p string, args ...string) (localexec.Capture, error) {
	if err := ctx.Err(); err != nil {
		return localexec.Capture{}, err
	}
	return r.fakeRunner.CaptureStdout(ctx, limit, p, args...)
}
func (r *stalledImagesRunner) Execute(ctx context.Context, cmd localexec.Command) (localexec.Result, error) {
	if len(cmd.Args) > 0 && cmd.Args[0] == "manifest" {
		r.manifestCalls++
		return localexec.Result{}, fmt.Errorf("inventory registry request refused")
	}
	if len(cmd.Args) > 1 && cmd.Args[0] == "image" && cmd.Args[1] == "inspect" {
		r.localCalls++
		<-ctx.Done()
		return localexec.Result{}, &localexec.Error{Kind: localexec.Timeout}
	}
	if err := ctx.Err(); err != nil {
		return localexec.Result{}, err
	}
	return r.imageRunner.Execute(ctx, cmd)
}

func TestUnavailableImagesDoNotExhaustCollection(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile("../podman/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	f := secretOnlyFixture()
	dir := "/home/brine/.config/containers/systemd"
	f.dirs[dir] = []fs.DirEntry{}
	index := "sha256:" + strings.Repeat("a", 64)
	manifest := "sha256:" + strings.Repeat("b", 64)
	var rows []map[string]any
	if err := json.Unmarshal([]byte(read("platform-image-inspect.json")), &rows); err != nil {
		t.Fatal(err)
	}
	rows[0]["RepoDigests"] = []string{"registry.example/app@" + manifest}
	local, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	r := &stalledImagesRunner{imageRunner: imageRunner{fakeRunner: fakeRunner{"uname -m": "aarch64", "ss -H -ltnpe": "", "ss -H -lunpe": "", "podman --remote=false secret ls --format {{.ID}} {{.Name}}": ""}, results: map[string]string{"image exists registry.example/app@" + index: "", "image inspect registry.example/app@" + index: string(local), "image inspect registry.example/app@" + manifest: string(local)}}}
	var inspectLines []string
	for i, name := range []string{"api", "web", "worker"} {
		f.dirs[dir] = append(f.dirs[dir], fixtureEntry(name+".container"))
		f.files[dir+"/"+name+".container"] = "# Brine-owned plan=" + index + "\n# IndexDigest=" + index + "\n# PlatformManifestDigest=" + manifest + "\n# Platform=linux/arm64\n[Container]\nImage=registry.example/app@" + manifest + "\n"
		r.results["container exists systemd-"+name] = ""
		r.results["container inspect systemd-"+name] = `[{"Name":"systemd-` + name + `","Image":"748902c9f9368aa7437b05e353c23968266b0bc882ac1d74067fc1768a102ba6","Config":{"Labels":{"PODMAN_SYSTEMD_UNIT":"` + name + `.service"}},"State":{"Status":"running","Running":true}}]`
		inspectLines = append(inspectLines, fmt.Sprintf(`{"name":"systemd-%s","running":true,"unit":"%s.service","ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}`, name, name, 20080+i))
	}
	r.fakeRunner["podman --remote=false inspect --type container --format "+runtimePortFormat+" systemd-api systemd-web systemd-worker"] = strings.Join(inspectLines, "\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := (Collector{FS: f, Runner: r, IdentityKey: []byte("fixture"), RegistryAuth: fixtureRegistryAuth}).Collect(ctx)
	if err != nil {
		t.Fatalf("image probes exhausted inventory: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("caller deadline consumed")
	}
	if r.localCalls != 3 || r.manifestCalls != 0 {
		t.Fatalf("local attempts=%d, want 3; registry attempts=%d, want 0", r.localCalls, r.manifestCalls)
	}
	if s.Apps.Value == nil || len(*s.Apps.Value) != 3 || s.PortOwners.Status != target.KnownStatus || s.UsedPorts.Status != target.KnownStatus {
		t.Fatalf("required facts lost: %+v", s)
	}
	for _, app := range *s.Apps.Value {
		if app.Image.Status != target.Unknown || app.AllocatedHostPort.Status != target.KnownStatus {
			t.Fatalf("image failure lost unrelated app facts: %+v", app)
		}
	}
}

func TestCollectPlanStoppedImageFallbackAndSelectedPriority(t *testing.T) {
	imageInspect, err := os.ReadFile("../podman/testdata/image-inspect.json")
	if err != nil {
		t.Fatal(err)
	}
	platformInspect, err := os.ReadFile("../podman/testdata/platform-image-inspect.json")
	if err != nil {
		t.Fatal(err)
	}
	const repository = "registry.example/app@"
	index := "sha256:" + strings.Repeat("a", 64)
	manifest := "sha256:" + strings.Repeat("b", 64)
	imageID := "748902c9f9368aa7437b05e353c23968266b0bc882ac1d74067fc1768a102ba6"
	f, r, control := manyAppFixture(t, 4)
	dir := "/home/brine/.config/containers/systemd"
	for i := range 4 {
		name := fmt.Sprintf("app-%02d", i)
		port := 20100 + i
		f.files[dir+"/"+name+".container"] = "# Brine-owned plan=" + index + "\n# IndexDigest=" + index + "\n# PlatformManifestDigest=" + manifest + "\n# Platform=linux/arm64\n[Container]\nImage=" + repository + manifest + fmt.Sprintf("\nPublishPort=127.0.0.1:%d:8080\n", port)
	}
	// app-00 is inactive with no container (stopped-image port fallback must establish port 20100).
	// app-01 is active (selected app, must be image-probed FIRST).
	// app-02, app-03 are active unrelated apps (must NOT be image-probed in CollectPlan or CollectStatus).
	r.execResults["image exists "+repository+index] = ""
	r.execResults["image exists "+repository+manifest] = ""
	r.execResults["image inspect "+repository+index] = string(imageInspect)
	r.execResults["image inspect "+repository+manifest] = string(platformInspect)
	for _, name := range []string{"app-01", "app-02", "app-03"} {
		r.execResults["container exists systemd-"+name] = ""
		r.execResults["container inspect systemd-"+name] = `[{"Name":"systemd-` + name + `","Image":"` + imageID + `","Config":{"Labels":{"PODMAN_SYSTEMD_UNIT":"` + name + `.service"}},"State":{"Status":"running","Running":true}}]`
	}
	c := Collector{
		FS:             f,
		Runner:         r,
		IdentityKey:    []byte("fixture"),
		StateInventory: func(context.Context) (target.ControlInventory, error) { return control, nil },
		RegistryAuth:   fixtureRegistryAuth,
	}
	snap, err := c.CollectPlan(t.Context(), "app-02")
	if err != nil {
		t.Fatal(err)
	}
	// app-02 (selected) must be probed before app-00 (inactive retained-port fallback);
	// active unrelated app-01 and app-03 must never be probed in CollectPlan.
	if len(r.imageCalls) == 0 || r.imageCalls[0] != "systemd-app-02" {
		t.Fatalf("selected app-02 was not prioritized first in image probes: %v", r.imageCalls)
	}
	for _, called := range r.imageCalls {
		if called == "systemd-app-01" || called == "systemd-app-03" {
			t.Fatalf("unrelated active app %s should not be image-probed in CollectPlan: %v", called, r.imageCalls)
		}
	}
	byName := map[string]target.App{}
	for _, a := range *snap.Apps.Value {
		byName[a.Name] = a
	}
	if byName["app-02"].Image.Status != target.KnownStatus {
		t.Fatalf("selected app-02 missing image: %+v", byName["app-02"])
	}
	if byName["app-00"].Image.Status != target.KnownStatus || byName["app-00"].AllocatedHostPort.Value == nil || *byName["app-00"].AllocatedHostPort.Value != 20100 {
		t.Fatalf("inactive app-00 stopped-image retained port fallback failed: %+v", byName["app-00"])
	}
	if byName["app-01"].Image.Status != target.Unknown || byName["app-01"].AllocatedHostPort.Value == nil || *byName["app-01"].AllocatedHostPort.Value != 20101 {
		t.Fatalf("active other app-01 should keep allocated port without image probe: %+v", byName["app-01"])
	}
	// CollectStatus probes ONLY app-02 (neither app-00 nor app-01/app-03).
	r.imageCalls = nil
	statusSnap, err := c.CollectStatus(t.Context(), "app-02")
	if err != nil {
		t.Fatal(err)
	}
	for _, called := range r.imageCalls {
		if called != "systemd-app-02" {
			t.Fatalf("CollectStatus probed unrelated app %s: %v", called, r.imageCalls)
		}
	}
	for _, a := range *statusSnap.Apps.Value {
		if a.Name == "app-02" && a.Image.Status != target.KnownStatus {
			t.Fatalf("CollectStatus missed selected app-02 image: %+v", a)
		}
		if a.Name == "app-00" && a.Image.Status != target.Unknown {
			t.Fatalf("CollectStatus should not probe inactive unrelated app-00: %+v", a)
		}
	}
}

// manifestInspect is the argv prefix of a registry read: it always names the
// registry auth file, never Podman's defaults.
const manifestInspect = "manifest inspect --authfile /etc/brine/registry-auth.json "

func fixtureRegistryAuth(context.Context, string) (string, error) {
	return "/etc/brine/registry-auth.json", nil
}
