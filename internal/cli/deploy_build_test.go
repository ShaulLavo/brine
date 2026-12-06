package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ShaulLavo/brine/internal/buildimage"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/target"
	"github.com/ShaulLavo/brine/internal/transport"
)

type buildDeployHost struct {
	mu               sync.Mutex
	t                *testing.T
	arch             string
	hostSource       string
	hostVersion      string
	deployedImage    string
	opsCalled        []string
	receivedWireSpec string
	receivedFiles    []spec.DeliveredFile
	applyCount       int
	accepted         map[string]jobs.Status
	planned          map[string]dispatch.Planned
}

func (h *buildDeployHost) Call(_ context.Context, _ transport.Target, r dispatch.Request) (result.Envelope, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opsCalled = append(h.opsCalled, r.Op)
	success := func(value any) (result.Envelope, error) { return result.Success("brine host "+r.Op, value), nil }
	reviewHash := "sha256:" + strings.Repeat("a", 64)

	switch r.Op {
	case "ping":
		src := h.hostSource
		return success(dispatch.PingData{ServerVersion: h.hostVersion, Source: &src})
	case "inventory":
		return success(target.Snapshot{SchemaVersion: target.SchemaVersion, Arch: h.arch})
	case "deploy_state":
		var args dispatch.PlanArgs
		if err := json.Unmarshal(r.Args, &args); err != nil {
			h.t.Fatalf("invalid deploy_state args: %v", err)
		}
		// Host parser must accept the rewritten wire TOML.
		if _, err := spec.Parse([]byte(args.Spec)); err != nil {
			h.t.Fatalf("host spec.Parse rejected wire TOML: %v\n%s", err, args.Spec)
		}
		h.receivedWireSpec = args.Spec
		h.receivedFiles = args.Files
		return success(dispatch.DeploymentState{ReviewHash: reviewHash, Databases: []dispatch.DeploymentDatabase{}})
	case "plan":
		var args dispatch.PlanArgs
		if err := json.Unmarshal(r.Args, &args); err != nil {
			h.t.Fatalf("invalid plan args: %v", err)
		}
		parsed, err := spec.Parse([]byte(args.Spec))
		if err != nil {
			h.t.Fatalf("host spec.Parse rejected plan wire TOML: %v", err)
		}
		kind := plan.Create
		if h.deployedImage == string(parsed.Image) {
			kind = plan.NoOp
		} else if h.deployedImage != "" {
			kind = plan.Update
		}
		sum := sha256.Sum256([]byte(args.Spec))
		id := "sha256:" + strings.Repeat("0", 64-len("abcd")) + "abcd"
		_ = sum
		if kind == plan.Update {
			id = "sha256:" + strings.Repeat("1", 64)
		}
		p := dispatch.Planned{PlanID: id, Kind: kind, Conflicts: []plan.Diagnostic{}}
		h.planned[p.PlanID] = p
		return success(p)
	case "deploy_checkpoint":
		var args dispatch.DeploymentCheckpointArgs
		if err := json.Unmarshal(r.Args, &args); err != nil {
			h.t.Fatalf("invalid checkpoint args: %v", err)
		}
		p, ok := h.planned[args.PlanID]
		if !ok {
			return result.Envelope{}, result.New(result.Conflict, nil)
		}
		return success(dispatch.DeploymentCheckpoint{PlanID: args.PlanID, ReviewHash: reviewHash, Planned: &p})
	case "apply":
		var args dispatch.ApplyArgs
		if err := json.Unmarshal(r.Args, &args); err != nil {
			h.t.Fatalf("invalid apply args: %v", err)
		}
		h.applyCount++
		opID := fmt.Sprintf("release-op-%d", h.applyCount)
		parsed, err := spec.Parse([]byte(h.receivedWireSpec))
		if err != nil {
			h.t.Fatal(err)
		}
		h.deployedImage = string(parsed.Image)
		h.accepted[opID] = jobs.Status{
			Operation: ops.Operation{ID: opID, Kind: ops.Deploy, App: string(parsed.Name), PlanID: args.PlanID, State: ops.Succeeded},
			Events:    []ops.Event{},
		}
		return success(jobs.Accepted{Status: "accepted", OperationID: opID})
	case "operation":
		var args dispatch.OperationArgs
		if err := json.Unmarshal(r.Args, &args); err != nil {
			h.t.Fatalf("invalid operation args: %v", err)
		}
		st, ok := h.accepted[args.OperationID]
		if !ok {
			h.t.Fatalf("unknown operation %q", args.OperationID)
		}
		return success(st)
	default:
		h.t.Fatalf("unexpected RPC %q", r.Op)
	}
	return result.Envelope{}, nil
}

type fakePodmanExec struct {
	mu         sync.Mutex
	real       localexec.Executor
	builds     int
	pushes     int
	platforms  []string
	nextDigest string
}

func (f *fakePodmanExec) Execute(ctx context.Context, c localexec.Command) (localexec.Result, error) {
	if filepath.Base(c.Path) == "git" {
		return f.real.Execute(ctx, c)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(c.Args) > 0 && c.Args[0] == "build" {
		f.builds++
		idx := slices.Index(c.Args, "--platform")
		if idx >= 0 && idx+1 < len(c.Args) {
			f.platforms = append(f.platforms, c.Args[idx+1])
		}
		return localexec.Result{}, nil
	}
	if len(c.Args) > 0 && c.Args[0] == "push" {
		f.pushes++
		idx := slices.Index(c.Args, "--digestfile")
		if idx >= 0 && idx+1 < len(c.Args) {
			if err := os.WriteFile(c.Args[idx+1], []byte(f.nextDigest+"\n"), 0600); err != nil {
				return localexec.Result{}, err
			}
		}
		return localexec.Result{}, nil
	}
	return localexec.Result{}, errors.New("unexpected command")
}

func initTestBuildRepo(t *testing.T, specContent string, extraFiles map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...) // #nosec G204 -- Fixed git binary with test-controlled arguments in a temp dir.
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	specPath := filepath.Join(dir, "brine.toml")
	if err := os.WriteFile(specPath, []byte(specContent), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for rel, body := range extraFiles {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir, specPath
}

type countingBuilder struct {
	calls int
}

func (b *countingBuilder) Resolve(_ context.Context, _ buildimage.Request) (buildimage.Result, error) {
	b.calls++
	return buildimage.Result{}, errors.New("builder must not be called on host version mismatch")
}

func TestDeployBuildProbesHostVersionBeforePodman(t *testing.T) {
	specContent := `schema_version = 1
name = "maple"
container_port = 3000
domains = ["maple.example.com"]

[build]
repository = "ghcr.io/example/maple"
`
	_, specPath := initTestBuildRepo(t, specContent, nil)
	configDir := filepath.Join(t.TempDir(), "targets")
	out, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	deps := testDependencies(t, out, stderr)
	deps.Version = "0.1.78"
	deps.BuildSettings = []debug.BuildSetting{
		{Key: "vcs.revision", Value: strings.Repeat("2", 40)},
		{Key: "vcs.modified", Value: "false"},
	}
	host := &buildDeployHost{
		t:           t,
		arch:        "amd64",
		hostVersion: "0.1.77",
		hostSource:  "0.1.77+" + strings.Repeat("1", 40),
		accepted:    map[string]jobs.Status{},
		planned:     map[string]dispatch.Planned{},
	}
	builder := &countingBuilder{}
	deps.LoadOperationTarget = func(string, string) (transport.Target, error) { return transport.Target{Name: "vps"}, nil }
	deps.OperationClient = checkHostSource(deps, configDir, host)
	deps.ImageBuilder = builder

	err := Execute(deps, []string{"deploy", specPath, "--target", "vps", "--config-dir", configDir, "--yes", "--json"})
	if !result.HasCode(err, result.HostVersionMismatch) {
		t.Fatalf("err = %v, want host_version_mismatch", err)
	}
	if builder.calls != 0 {
		t.Fatalf("builder invoked %d times on host version mismatch, want 0", builder.calls)
	}
	if slices.Contains(host.opsCalled, "inventory") || slices.Contains(host.opsCalled, "plan") {
		t.Fatalf("unexpected RPCs after version mismatch: %v", host.opsCalled)
	}
	if !strings.Contains(out.String(), "brine upgrade") {
		t.Fatalf("mismatch JSON missing upgrade remedy: %s", out.String())
	}
}

func TestDeployBuildEndToEndPlatformRewriteOutcomeAndRerunCache(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			specContent := `schema_version = 1
name = "maple"
container_port = 3000
domains = ["maple.example.com"]

[build]
context = "."
dockerfile = "Dockerfile"
repository = "ghcr.io/example/maple"

[health]
path = "/healthz"

[[files]]
path = "/etc/maple/config.json"
source = "config.json"
`
			repoDir, specPath := initTestBuildRepo(t, specContent, map[string]string{
				"config.json": `{"env":"prod"}`,
			})
			origDiskBytes, err := os.ReadFile(specPath) // #nosec G304 -- Test-owned fixture file in t.TempDir.
			if err != nil {
				t.Fatal(err)
			}
			configDir := filepath.Join(t.TempDir(), "targets")
			clientRev := strings.Repeat("a", 40)
			clientSource := "0.1.78+" + clientRev
			digest1 := "sha256:" + strings.Repeat("c", 64)

			podmanFake := &fakePodmanExec{real: localexec.ExecRunner{}, nextDigest: digest1}
			host := &buildDeployHost{
				t:           t,
				arch:        arch,
				hostVersion: "0.1.78",
				hostSource:  clientSource,
				accepted:    map[string]jobs.Status{},
				planned:     map[string]dispatch.Planned{},
			}

			makeDeps := func(out, stderr *bytes.Buffer) Dependencies {
				deps := testDependencies(t, out, stderr)
				deps.Version = "0.1.78"
				deps.BuildSettings = []debug.BuildSetting{
					{Key: "vcs.revision", Value: clientRev},
					{Key: "vcs.modified", Value: "false"},
				}
				deps.LoadOperationTarget = func(string, string) (transport.Target, error) { return transport.Target{Name: "vps"}, nil }
				deps.OperationClient = checkHostSource(deps, configDir, host)
				deps.ImageBuilder = buildimage.Builder{
					Exec: podmanFake,
					LookPath: func(name string) (string, error) {
						if name == "git" {
							return exec.LookPath("git")
						}
						return "/fake/podman", nil
					},
				}
				return deps
			}

			// 1. First deploy (--json): builds for host arch, pushes, rewrites wire TOML, delivers files, commits.
			out1, err1 := &bytes.Buffer{}, &bytes.Buffer{}
			if err := Execute(makeDeps(out1, err1), []string{"deploy", specPath, "--target", "vps", "--config-dir", configDir, "--yes", "--json"}); err != nil {
				t.Fatalf("first deploy failed: %v\nstderr: %s", err, err1.String())
			}
			wantPlatform := "linux/" + arch
			if podmanFake.builds != 1 || podmanFake.pushes != 1 || len(podmanFake.platforms) != 1 || podmanFake.platforms[0] != wantPlatform {
				t.Fatalf("unexpected podman calls: builds=%d pushes=%d platforms=%v", podmanFake.builds, podmanFake.pushes, podmanFake.platforms)
			}
			if len(host.receivedFiles) != 1 || host.receivedFiles[0].Path != "/etc/maple/config.json" || string(host.receivedFiles[0].Content) != `{"env":"prod"}` {
				t.Fatalf("delivered files lost after build rewrite: %+v", host.receivedFiles)
			}
			var env1 struct {
				OK   bool             `json:"ok"`
				Data deploymentReport `json:"data"`
			}
			if err := json.Unmarshal(out1.Bytes(), &env1); err != nil || !env1.OK {
				t.Fatalf("bad JSON envelope: %v\n%s", err, out1.String())
			}
			if env1.Data.Build == nil || env1.Data.Build.Cached || env1.Data.Build.Platform != wantPlatform || env1.Data.Build.Digest != digest1 {
				t.Fatalf("unexpected build report: %+v", env1.Data.Build)
			}
			if env1.Data.Outcome == nil || env1.Data.Outcome.OperationID != "release-op-1" || env1.Data.Outcome.Digest != digest1 || env1.Data.Outcome.RoutedHTTPSHealth != "verified" || env1.Data.Outcome.NoOp {
				t.Fatalf("unexpected committed outcome: %+v", env1.Data.Outcome)
			}
			if len(env1.Data.Outcome.HealthEndpoints) != 1 || env1.Data.Outcome.HealthEndpoints[0] != "https://maple.example.com/healthz" {
				t.Fatalf("unexpected health endpoints: %+v", env1.Data.Outcome.HealthEndpoints)
			}
			// Disk brine.toml must stay completely untouched.
			afterDisk, err := os.ReadFile(specPath) // #nosec G304 -- Test-owned fixture file in t.TempDir.
			if err != nil || !bytes.Equal(origDiskBytes, afterDisk) {
				t.Fatal("brine.toml on disk was modified")
			}

			// 2. Rerun on same commit (human mode): cache hit (0 rebuilds), hits deploy no-op, prints outcome cleanly.
			out2, err2 := &bytes.Buffer{}, &bytes.Buffer{}
			if err := Execute(makeDeps(out2, err2), []string{"deploy", specPath, "--target", "vps", "--config-dir", configDir, "--yes"}); err != nil {
				t.Fatalf("rerun deploy failed: %v\nstderr: %s", err, err2.String())
			}
			if podmanFake.builds != 1 || podmanFake.pushes != 1 || host.applyCount != 1 {
				t.Fatalf("rerun rebuilt or reapplied: builds=%d pushes=%d apply=%d", podmanFake.builds, podmanFake.pushes, host.applyCount)
			}
			humanOut := out2.String()
			for _, want := range []string{"Deployment completed.", "cached", "Operation ID:", "Image digest: " + digest1, "Routed HTTPS health: unchanged (https://maple.example.com/healthz)"} {
				if !strings.Contains(humanOut, want) {
					t.Fatalf("human output missing %q:\n%s", want, humanOut)
				}
			}

			// 3. New commit (human mode): rebuilds, pushes new digest, deploys update, prints verified outcome.
			if err := os.WriteFile(filepath.Join(repoDir, "Dockerfile"), []byte("FROM scratch\nLABEL v=2\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, gitArgs := range [][]string{{"add", "Dockerfile"}, {"commit", "-m", "v2"}} {
				cmd := exec.Command("git", gitArgs...) // #nosec G204 -- Fixed git binary with test-controlled arguments in a temp dir.
				cmd.Dir = repoDir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", gitArgs, err, out)
				}
			}
			digest2 := "sha256:" + strings.Repeat("d", 64)
			podmanFake.nextDigest = digest2
			out3, err3 := &bytes.Buffer{}, &bytes.Buffer{}
			if err := Execute(makeDeps(out3, err3), []string{"deploy", specPath, "--target", "vps", "--config-dir", configDir, "--yes"}); err != nil {
				t.Fatalf("v2 deploy failed: %v\nstderr: %s", err, err3.String())
			}
			if podmanFake.builds != 2 || podmanFake.pushes != 2 || host.applyCount != 2 {
				t.Fatalf("new commit did not rebuild/deploy: builds=%d pushes=%d apply=%d", podmanFake.builds, podmanFake.pushes, host.applyCount)
			}
			humanOut3 := out3.String()
			for _, want := range []string{"built and pushed", "Operation ID: release-op-2", "Image digest: " + digest2, "Routed HTTPS health: verified before commit (https://maple.example.com/healthz)"} {
				if !strings.Contains(humanOut3, want) {
					t.Fatalf("human v2 output missing %q:\n%s", want, humanOut3)
				}
			}
		})
	}
}

func TestValidateAcceptsBuildSpecOffline(t *testing.T) {
	dir := t.TempDir()
	// Deliberately NOT a git repo, proving validate never runs git or Podman.
	specPath := filepath.Join(dir, "brine.toml")
	specRaw := `schema_version = 1
name = "hello"
container_port = 3000
domains = ["hello.example.com"]

[build]
context = "."
dockerfile = "Dockerfile"
repository = "ghcr.io/team/hello"
`
	if err := os.WriteFile(specPath, []byte(specRaw), 0600); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(dir, "policy.toml")
	policyRaw := `schema_version = 1
version = "operator-1"
allowed_domains = ["hello.example.com"]

[[allowed_registries]]
host = "ghcr.io"
repository_prefixes = ["team/hello"]

[resources]
memory_mb = 512
pids_limit = 128
`
	if err := os.WriteFile(policyPath, []byte(policyRaw), 0600); err != nil {
		t.Fatal(err)
	}

	// JSON validation succeeds offline.
	out, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	if err := Execute(testDependencies(t, out, stderr), []string{"validate", specPath, "--policy", policyPath, "--json"}); err != nil {
		t.Fatalf("validate --json failed: %v\n%s", err, stderr.String())
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Name  string            `json:"name"`
			Image string            `json:"image"`
			Build *spec.BuildConfig `json:"build"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || !env.OK {
		t.Fatalf("bad validate JSON: %v\n%s", err, out.String())
	}
	if env.Data.Name != "hello" || env.Data.Image != "" || env.Data.Build == nil || env.Data.Build.Repository != "ghcr.io/team/hello" {
		t.Fatalf("unexpected validate JSON data: %+v", env.Data)
	}

	// Human validation succeeds offline.
	out.Reset()
	stderr.Reset()
	if err := Execute(testDependencies(t, out, stderr), []string{"validate", specPath, "--policy", policyPath}); err != nil {
		t.Fatalf("validate human failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(out.String(), "Build: ghcr.io/team/hello (context ., dockerfile Dockerfile)") {
		t.Fatalf("unexpected human validate output:\n%s", out.String())
	}

	// Policy denying the build repository refuses with exit 4.
	deniedPolicy := strings.ReplaceAll(policyRaw, `"team/hello"`, `"other/app"`)
	deniedPath := filepath.Join(dir, "policy-denied.toml")
	if err := os.WriteFile(deniedPath, []byte(deniedPolicy), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if err := Execute(testDependencies(t, out, stderr), []string{"validate", specPath, "--policy", deniedPath, "--json"}); result.ExitCode(err) != 4 {
		t.Fatalf("denied build repo exit = %d (%v), want 4", result.ExitCode(err), err)
	}
}
