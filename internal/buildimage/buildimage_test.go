package buildimage

import (
	"archive/tar"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
)

type hybridExecutor struct {
	mu                  sync.Mutex
	real                localexec.Executor
	podmanCalls         []localexec.Command
	imageID             string
	digest              string
	buildErr            error
	pushErr             error
	skipIID             bool
	skipDigest          bool
	iidPath             string
	digestPath          string
	buildContextDir     string
	buildContextModes   map[string]fs.FileMode
	buildContextSymlink map[string]string
}

func (e *hybridExecutor) Execute(ctx context.Context, c localexec.Command) (localexec.Result, error) {
	if filepath.Base(c.Path) == "git" {
		return e.real.Execute(ctx, c)
	}
	e.mu.Lock()
	e.podmanCalls = append(e.podmanCalls, c)
	e.mu.Unlock()

	if len(c.Args) > 0 && c.Args[0] == "build" {
		return e.executeBuild(c)
	}
	if len(c.Args) > 0 && c.Args[0] == "push" {
		return e.executePush(c)
	}
	return localexec.Result{}, errors.New("unexpected command")
}

func (e *hybridExecutor) executeBuild(c localexec.Command) (localexec.Result, error) {
	e.mu.Lock()
	imageID := e.imageID
	if imageID == "" {
		imageID = "sha256:" + strings.Repeat("9", 64)
	}
	buildErr := e.buildErr
	skipIID := e.skipIID
	e.mu.Unlock()

	contextDir := c.Args[len(c.Args)-1]
	modes, symlinks := snapshotBuildContext(contextDir)
	e.mu.Lock()
	e.buildContextDir = contextDir
	e.buildContextModes = modes
	e.buildContextSymlink = symlinks
	e.mu.Unlock()

	idx := slices.Index(c.Args, "--iidfile")
	if idx < 0 || idx+1 >= len(c.Args) {
		return localexec.Result{ExitCode: 1}, errors.New("missing --iidfile")
	}
	iidPath := c.Args[idx+1]
	e.mu.Lock()
	e.iidPath = iidPath
	e.mu.Unlock()
	if buildErr != nil {
		return localexec.Result{ExitCode: 1}, buildErr
	}
	if skipIID {
		return localexec.Result{}, nil
	}
	if err := os.WriteFile(iidPath, []byte(imageID+"\n"), 0600); err != nil {
		return localexec.Result{}, err
	}
	return localexec.Result{}, nil
}

func (e *hybridExecutor) executePush(c localexec.Command) (localexec.Result, error) {
	e.mu.Lock()
	digest := e.digest
	pushErr := e.pushErr
	skipDigest := e.skipDigest
	e.mu.Unlock()

	idx := slices.Index(c.Args, "--digestfile")
	if idx < 0 || idx+1 >= len(c.Args) {
		return localexec.Result{ExitCode: 1}, errors.New("missing --digestfile")
	}
	digestPath := c.Args[idx+1]
	e.mu.Lock()
	e.digestPath = digestPath
	e.mu.Unlock()
	if pushErr != nil {
		return localexec.Result{ExitCode: 1}, pushErr
	}
	if skipDigest {
		return localexec.Result{}, nil
	}
	if err := os.WriteFile(digestPath, []byte(digest+"\n"), 0600); err != nil {
		return localexec.Result{}, err
	}
	return localexec.Result{}, nil
}

func snapshotBuildContext(root string) (map[string]fs.FileMode, map[string]string) {
	modes := map[string]fs.FileMode{}
	symlinks := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		return recordContextEntry(root, p, d, err, modes, symlinks)
	})
	return modes, symlinks
}

func recordContextEntry(root, p string, _ fs.DirEntry, walkErr error, modes map[string]fs.FileMode, symlinks map[string]string) error {
	if walkErr != nil {
		return walkErr
	}
	if p == root {
		return nil
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return err
	}
	slashRel := filepath.ToSlash(rel)
	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	modes[slashRel] = info.Mode()
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	target, err := os.Readlink(p)
	if err != nil {
		return err
	}
	symlinks[slashRel] = target
	return nil
}

func (e *hybridExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.podmanCalls)
}

func initGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	runGitCmd(t, dir, "init")
	runGitCmd(t, dir, "config", "user.email", "test@example.com")
	runGitCmd(t, dir, "config", "user.name", "Test")
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runGitCmd(t, dir, "add", ".")
	runGitCmd(t, dir, "commit", "-m", "initial")
	return strings.TrimSpace(runGitCmd(t, dir, "rev-parse", "HEAD"))
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) // #nosec G204 -- Fixed git binary with test-controlled arguments in a temp dir.
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func testBuilder(exec *hybridExecutor) Builder {
	return Builder{
		Exec: exec,
		LookPath: func(name string) (string, error) {
			if name == "git" {
				return execLookPath("git")
			}
			if name == "podman" {
				return "/fake/podman", nil
			}
			return "", errors.New("not found")
		},
		Now: func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
	}
}

func execLookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func TestPlatformForArch(t *testing.T) {
	if got, err := PlatformForArch("amd64"); err != nil || got != "linux/amd64" {
		t.Fatalf("amd64 = %q, %v", got, err)
	}
	if got, err := PlatformForArch("arm64"); err != nil || got != "linux/arm64" {
		t.Fatalf("arm64 = %q, %v", got, err)
	}
	if _, err := PlatformForArch("riscv64"); !result.HasCode(err, result.TransportInvalidResponse) {
		t.Fatalf("riscv64 error = %v, want transport_invalid_response", err)
	}
}

func TestResolveCleanGitBuildCacheAndNewCommit(t *testing.T) {
	repoDir := t.TempDir()
	commit1 := initGitRepo(t, repoDir, map[string]string{
		"Dockerfile": "FROM scratch\n",
		"brine.toml": "schema_version = 1\n",
		"main.go":    "package main\n",
	})
	cacheDir := filepath.Join(t.TempDir(), "builds")
	digest1 := "sha256:" + strings.Repeat("1", 64)
	imageID1 := "sha256:" + strings.Repeat("a", 64)
	fake := &hybridExecutor{real: localexec.ExecRunner{}, imageID: imageID1, digest: digest1}
	builder := testBuilder(fake)

	req := Request{
		Target:   "vps",
		App:      "maple",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/maple"},
		Platform: "linux/amd64",
		CacheDir: cacheDir,
	}

	res1, err := builder.Resolve(context.Background(), req)
	if err != nil {
		t.Fatalf("first Resolve failed: %v", err)
	}
	if res1.Cached || res1.CommitSHA != commit1 || res1.Digest != digest1 || res1.Image != "ghcr.io/example/maple@"+digest1 {
		t.Fatalf("unexpected first result: %+v", res1)
	}
	if fake.callCount() != 2 {
		t.Fatalf("expected 2 podman calls (build+push), got %d", fake.callCount())
	}
	buildArgs := fake.podmanCalls[0].Args
	if len(buildArgs) != 8 || buildArgs[0] != "build" || buildArgs[1] != "--platform" || buildArgs[2] != "linux/amd64" || buildArgs[3] != "--iidfile" || buildArgs[5] != "-f" || slices.Contains(buildArgs, "-t") {
		t.Fatalf("unexpected podman build args: %v", buildArgs)
	}
	pushArgs := fake.podmanCalls[1].Args
	wantDest := "docker://ghcr.io/example/maple:" + commit1
	if len(pushArgs) != 5 || pushArgs[0] != "push" || pushArgs[1] != "--digestfile" || pushArgs[3] != imageID1 || pushArgs[4] != wantDest {
		t.Fatalf("unexpected podman push args: %v (want imageID=%q dest=%q)", pushArgs, imageID1, wantDest)
	}
	// Temp IID, digest, and exported archive context must all be cleaned up.
	for _, tempPath := range []string{fake.iidPath, fake.digestPath, fake.buildContextDir} {
		if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp path %q not cleaned up: %v", tempPath, err)
		}
	}
	// Cache dir must be 0700 and record file 0600.
	dirInfo, err := os.Lstat(cacheDir)
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("cache dir perms = %v, %v", dirInfo, err)
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache entries = %v, %v", entries, err)
	}
	fileInfo, err := entries[0].Info()
	if err != nil || fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("cache file perms = %v, %v", fileInfo, err)
	}

	// Second call on same commit hits cache and skips Podman completely.
	res2, err := builder.Resolve(context.Background(), req)
	if err != nil {
		t.Fatalf("cached Resolve failed: %v", err)
	}
	if !res2.Cached || res2.Digest != digest1 || res2.Image != res1.Image {
		t.Fatalf("expected cache hit, got %+v", res2)
	}
	if fake.callCount() != 2 {
		t.Fatalf("cache hit invoked podman: calls=%d", fake.callCount())
	}

	// Different platform misses cache and builds for arm64.
	digestArm := "sha256:" + strings.Repeat("2", 64)
	fake.digest = digestArm
	armReq := req
	armReq.Platform = "linux/arm64"
	resArm, err := builder.Resolve(context.Background(), armReq)
	if err != nil {
		t.Fatalf("arm64 Resolve failed: %v", err)
	}
	if resArm.Cached || resArm.Digest != digestArm || fake.callCount() != 4 {
		t.Fatalf("expected arm64 rebuild, got %+v calls=%d", resArm, fake.callCount())
	}

	// New commit misses cache and rebuilds for amd64.
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main // v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "main.go")
	runGitCmd(t, repoDir, "commit", "-m", "v2")
	commit2 := strings.TrimSpace(runGitCmd(t, repoDir, "rev-parse", "HEAD"))
	digest2 := "sha256:" + strings.Repeat("3", 64)
	fake.digest = digest2

	res3, err := builder.Resolve(context.Background(), req)
	if err != nil {
		t.Fatalf("new commit Resolve failed: %v", err)
	}
	if res3.Cached || res3.CommitSHA != commit2 || res3.Digest != digest2 || fake.callCount() != 6 {
		t.Fatalf("expected rebuild on new commit, got %+v calls=%d", res3, fake.callCount())
	}
}

func TestResolveGitContextEnforcement(t *testing.T) {
	t.Run("dirty tracked file refused", func(t *testing.T) {
		repoDir := t.TempDir()
		initGitRepo(t, repoDir, map[string]string{
			"Dockerfile": "FROM scratch\n",
			"brine.toml": "schema_version = 1\n",
			"app.txt":    "v1\n",
		})
		if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("dirty\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("a", 64)}
		_, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "app", SpecPath: filepath.Join(repoDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/app"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if !result.HasCode(err, result.BuildContextDirty) || fake.callCount() != 0 {
			t.Fatalf("err=%v calls=%d, want build_context_dirty with 0 podman calls", err, fake.callCount())
		}
	})

	t.Run("staged change refused", func(t *testing.T) {
		repoDir := t.TempDir()
		initGitRepo(t, repoDir, map[string]string{
			"Dockerfile": "FROM scratch\n",
			"brine.toml": "schema_version = 1\n",
			"app.txt":    "v1\n",
		})
		if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("staged\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, repoDir, "add", "app.txt")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("a", 64)}
		_, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "app", SpecPath: filepath.Join(repoDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/app"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if !result.HasCode(err, result.BuildContextDirty) || fake.callCount() != 0 {
			t.Fatalf("err=%v calls=%d, want build_context_dirty with 0 podman calls", err, fake.callCount())
		}
	})

	t.Run("untracked file under context refused", func(t *testing.T) {
		repoDir := t.TempDir()
		initGitRepo(t, repoDir, map[string]string{
			"Dockerfile": "FROM scratch\n",
			"brine.toml": "schema_version = 1\n",
		})
		if err := os.WriteFile(filepath.Join(repoDir, "stray.txt"), []byte("untracked\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("a", 64)}
		_, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "app", SpecPath: filepath.Join(repoDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/app"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if !result.HasCode(err, result.BuildContextDirty) || fake.callCount() != 0 {
			t.Fatalf("err=%v calls=%d, want build_context_dirty with 0 podman calls", err, fake.callCount())
		}
	})

	t.Run("unrelated dirty file outside subdir context allowed", func(t *testing.T) {
		repoDir := t.TempDir()
		initGitRepo(t, repoDir, map[string]string{
			"README.md":               "root doc\n",
			"brine.toml":              "schema_version = 1\n",
			"services/api/Dockerfile": "FROM scratch\n",
			"services/api/main.go":    "package main\n",
		})
		// Dirty tracked + untracked files outside services/api.
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("edited\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "notes.txt"), []byte("untracked\n"), 0600); err != nil {
			t.Fatal(err)
		}
		digest := "sha256:" + strings.Repeat("c", 64)
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: digest}
		res, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "api", SpecPath: filepath.Join(repoDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: "services/api", Dockerfile: "services/api/Dockerfile", Repository: "ghcr.io/example/api"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if err != nil || res.Digest != digest {
			t.Fatalf("unrelated dirty file outside context blocked build: res=%+v err=%v", res, err)
		}
	})

	t.Run("dirty dockerfile outside subdir context refused", func(t *testing.T) {
		repoDir := t.TempDir()
		initGitRepo(t, repoDir, map[string]string{
			"brine.toml":            "schema_version = 1\n",
			"docker/api.Dockerfile": "FROM scratch\n",
			"services/api/main.go":  "package main\n",
		})
		if err := os.WriteFile(filepath.Join(repoDir, "docker/api.Dockerfile"), []byte("FROM alpine\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("d", 64)}
		_, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "api", SpecPath: filepath.Join(repoDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: "services/api", Dockerfile: "docker/api.Dockerfile", Repository: "ghcr.io/example/api"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if !result.HasCode(err, result.BuildContextDirty) || fake.callCount() != 0 {
			t.Fatalf("err=%v calls=%d, want build_context_dirty with 0 podman calls", err, fake.callCount())
		}
	})

	t.Run("non-git directory refused", func(t *testing.T) {
		nonGitDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(nonGitDir, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nonGitDir, "brine.toml"), []byte("schema_version = 1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("e", 64)}
		_, err := testBuilder(fake).Resolve(context.Background(), Request{
			Target: "vps", App: "app", SpecPath: filepath.Join(nonGitDir, "brine.toml"),
			Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/app"},
			Platform: "linux/amd64", CacheDir: filepath.Join(t.TempDir(), "builds"),
		})
		if !result.HasCode(err, result.BuildContextDirty) || fake.callCount() != 0 {
			t.Fatalf("err=%v calls=%d, want build_context_dirty with 0 podman calls", err, fake.callCount())
		}
	})
}

func TestResolvePodmanFailuresAndInvalidDigest(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"Dockerfile": "FROM scratch\n",
		"brine.toml": "schema_version = 1\n",
	})
	baseReq := Request{
		Target: "vps", App: "app", SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/app"},
		Platform: "linux/amd64",
	}

	t.Run("build error", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, buildErr: &localexec.Error{Kind: localexec.Failed, ExitCode: 1}}
		_, err := testBuilder(fake).Resolve(context.Background(), req)
		if !result.HasCode(err, result.BuildFailed) {
			t.Fatalf("err = %v, want build_failed", err)
		}
	})

	t.Run("push error cleans temp files", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, pushErr: &localexec.Error{Kind: localexec.Failed, ExitCode: 1}}
		_, err := testBuilder(fake).Resolve(context.Background(), req)
		if !result.HasCode(err, result.BuildFailed) {
			t.Fatalf("err = %v, want build_failed", err)
		}
		assertPathRemoved(t, fake.iidPath)
		assertPathRemoved(t, fake.digestPath)
		assertPathRemoved(t, fake.buildContextDir)
	})

	t.Run("invalid image ID refused", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, imageID: "ghcr.io/example/app:mutable"}
		_, err := testBuilder(fake).Resolve(context.Background(), req)
		if !result.HasCode(err, result.BuildFailed) || fake.callCount() != 1 {
			t.Fatalf("err=%v calls=%d, want build_failed after build only", err, fake.callCount())
		}
		assertPathRemoved(t, fake.iidPath)
	})

	t.Run("invalid digest refused", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:nothex"}
		_, err := testBuilder(fake).Resolve(context.Background(), req)
		if !result.HasCode(err, result.BuildFailed) {
			t.Fatalf("err = %v, want build_failed", err)
		}
	})

	t.Run("missing podman returns dependency_missing", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}}
		builder := Builder{Exec: fake, LookPath: lookPathWithoutPodman}
		_, err := builder.Resolve(context.Background(), req)
		if !result.HasCode(err, result.DependencyMissing) {
			t.Fatalf("err = %v, want dependency_missing", err)
		}
	})
}

func assertPathRemoved(t *testing.T, p string) {
	t.Helper()
	if p == "" {
		return
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp path %q left behind: %v", p, err)
	}
}

func lookPathWithoutPodman(name string) (string, error) {
	if name == "git" {
		return execLookPath("git")
	}
	return "", errors.New("podman missing")
}

func TestResolveSubdirSpecsDistinctCacheKeys(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"apps/a/brine.toml": "schema_version = 1\n",
		"apps/a/Dockerfile": "FROM scratch\nLABEL app=a\n",
		"apps/a/main.go":    "package main // a\n",
		"apps/b/brine.toml": "schema_version = 1\n",
		"apps/b/Dockerfile": "FROM scratch\nLABEL app=b\n",
		"apps/b/main.go":    "package main // b\n",
	})
	cacheDir := filepath.Join(t.TempDir(), "builds")
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: digestA}
	builder := testBuilder(fake)

	reqA := Request{
		Target:   "vps",
		App:      "svc",
		SpecPath: filepath.Join(repoDir, "apps", "a", "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/svc"},
		Platform: "linux/amd64",
		CacheDir: cacheDir,
	}
	reqB := reqA
	reqB.SpecPath = filepath.Join(repoDir, "apps", "b", "brine.toml")

	resA1, err := builder.Resolve(context.Background(), reqA)
	if err != nil || resA1.Cached || resA1.Digest != digestA {
		t.Fatalf("apps/a cold resolve = %+v, %v", resA1, err)
	}
	if _, ok := fake.buildContextModes["main.go"]; !ok {
		t.Fatalf("apps/a build context missing main.go: %+v", fake.buildContextModes)
	}

	fake.digest = digestB
	resB1, err := builder.Resolve(context.Background(), reqB)
	if err != nil || resB1.Cached || resB1.Digest != digestB {
		t.Fatalf("apps/b must not reuse apps/a cache: %+v, %v", resB1, err)
	}
	if fake.callCount() != 4 {
		t.Fatalf("expected 4 podman calls across distinct subdirs, got %d", fake.callCount())
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 distinct cache records, got %d (%v)", len(entries), err)
	}

	resA2, err := builder.Resolve(context.Background(), reqA)
	if err != nil || !resA2.Cached || resA2.Digest != digestA {
		t.Fatalf("apps/a warm resolve = %+v, %v", resA2, err)
	}
	resB2, err := builder.Resolve(context.Background(), reqB)
	if err != nil || !resB2.Cached || resB2.Digest != digestB {
		t.Fatalf("apps/b warm resolve = %+v, %v", resB2, err)
	}
	if fake.callCount() != 4 {
		t.Fatalf("warm subdir lookups invoked podman: calls=%d", fake.callCount())
	}
}

func TestResolveBuildsFromGitArchiveIgnoringGitIgnoredFiles(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		".gitignore": ".env\nlocal-out/\n",
		"Dockerfile": "FROM scratch\n",
		"brine.toml": "schema_version = 1\n",
		"main.go":    "package main\n",
	})
	scriptPath := filepath.Join(repoDir, "entrypoint.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil { // #nosec G306 -- Test executable fixture.
		t.Fatal(err)
	}
	if err := os.Symlink("main.go", filepath.Join(repoDir, "link.go")); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "entrypoint.sh", "link.go")
	runGitCmd(t, repoDir, "commit", "-m", "add script and symlink")

	// Add git-ignored secrets and build outputs under the build context before the cold build.
	if err := os.WriteFile(filepath.Join(repoDir, ".env"), []byte("SECRET=topsecret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "local-out"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "local-out", "artifact.bin"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(t.TempDir(), "builds")
	digest1 := "sha256:" + strings.Repeat("5", 64)
	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: digest1}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "maple",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/maple"},
		Platform: "linux/amd64",
		CacheDir: cacheDir,
	}

	res1, err := builder.Resolve(context.Background(), req)
	if err != nil || res1.Cached || res1.Digest != digest1 {
		t.Fatalf("cold archive resolve failed: res=%+v err=%v", res1, err)
	}
	evalRepo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if fake.buildContextDir == "" || fake.buildContextDir == evalRepo || fake.buildContextDir == repoDir {
		t.Fatalf("podman build received live worktree %q instead of git archive export", fake.buildContextDir)
	}
	assertPathRemoved(t, fake.buildContextDir)
	if _, leaked := fake.buildContextModes[".env"]; leaked {
		t.Fatalf("git-ignored .env leaked into podman build context: %+v", fake.buildContextModes)
	}
	if _, leaked := fake.buildContextModes["local-out/artifact.bin"]; leaked {
		t.Fatalf("git-ignored local-out/artifact.bin leaked into podman build context: %+v", fake.buildContextModes)
	}
	if mode, ok := fake.buildContextModes["entrypoint.sh"]; !ok || mode.Perm()&0111 == 0 {
		t.Fatalf("committed executable mode not preserved: ok=%v mode=%v", ok, mode)
	}
	if target, ok := fake.buildContextSymlink["link.go"]; !ok || target != "main.go" {
		t.Fatalf("committed symlink not preserved: ok=%v target=%q", ok, target)
	}

	// Adding or editing git-ignored files under context must keep the cache hit valid.
	if err := os.WriteFile(filepath.Join(repoDir, ".env"), []byte("SECRET=changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "local-out", "extra.bin"), []byte("more"), 0600); err != nil {
		t.Fatal(err)
	}
	res2, err := builder.Resolve(context.Background(), req)
	if err != nil || !res2.Cached || res2.Digest != digest1 || fake.callCount() != 2 {
		t.Fatalf("git-ignored change invalidated cache hit: res=%+v err=%v calls=%d", res2, err, fake.callCount())
	}
}

func TestResolveApproveBuildBoundary(t *testing.T) {
	repoDir := t.TempDir()
	commitSHA := initGitRepo(t, repoDir, map[string]string{
		"Dockerfile": "FROM scratch\n",
		"brine.toml": "schema_version = 1\n",
	})
	cacheDir := filepath.Join(t.TempDir(), "builds")
	digest1 := "sha256:" + strings.Repeat("7", 64)
	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: digest1}
	builder := testBuilder(fake)

	var seenPlan BuildPlan
	req := Request{
		Target:   "vps",
		App:      "maple",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/maple"},
		Platform: "linux/amd64",
		CacheDir: cacheDir,
		ApproveBuild: func(p BuildPlan) error {
			seenPlan = p
			return result.New(result.InputRequired, nil)
		},
	}

	if _, err := builder.Resolve(context.Background(), req); !result.HasCode(err, result.InputRequired) || fake.callCount() != 0 {
		t.Fatalf("cache miss denial: err=%v calls=%d", err, fake.callCount())
	}
	if seenPlan.CommitSHA != commitSHA || seenPlan.Repository != "ghcr.io/example/maple" || seenPlan.RelContext != "." || seenPlan.RelDockerfile != "Dockerfile" {
		t.Fatalf("unexpected BuildPlan: %+v", seenPlan)
	}

	// Populate cache with approval, then confirm a cache hit skips ApproveBuild.
	req.ApproveBuild = nil
	if _, err := builder.Resolve(context.Background(), req); err != nil {
		t.Fatalf("approved resolve failed: %v", err)
	}
	approveCalled := false
	req.ApproveBuild = func(BuildPlan) error {
		approveCalled = true
		return result.New(result.InputRequired, nil)
	}
	res, err := builder.Resolve(context.Background(), req)
	if err != nil || !res.Cached || approveCalled || fake.callCount() != 2 {
		t.Fatalf("cache hit called ApproveBuild or Podman: res=%+v err=%v approveCalled=%v calls=%d", res, err, approveCalled, fake.callCount())
	}
}

func TestExtractTarArchiveRejectsTraversalAndEscapingSymlinks(t *testing.T) {
	cases := []struct {
		name    string
		entries []tar.Header
	}{
		{
			name:    "parent traversal file",
			entries: []tar.Header{{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0600, Size: 0}},
		},
		{
			name:    "absolute path file",
			entries: []tar.Header{{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0600, Size: 0}},
		},
		{
			name:    "escaping relative symlink",
			entries: []tar.Header{{Name: "a/bad", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}},
		},
		{
			name: "chained symlink escape",
			entries: []tar.Header{
				{Name: "a/b", Typeflag: tar.TypeSymlink, Linkname: ".."},
				{Name: "c", Typeflag: tar.TypeSymlink, Linkname: "a/b/../outside"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertTarRejected(t, tc.entries)
		})
	}
}

func assertTarRejected(t *testing.T, entries []tar.Header) {
	t.Helper()
	workDir := t.TempDir()
	tarPath := filepath.Join(workDir, "archive.tar")
	f, err := os.Create(tarPath) // #nosec G304 -- Test-owned temp archive.
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, hdr := range entries {
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(workDir, "tree")
	if err := os.Mkdir(destDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := extractTarArchive(workDir, "archive.tar", destDir); err == nil {
		t.Fatalf("expected extractTarArchive to reject archive")
	}
}

func TestResolveRefusesUncommittedSymlinkRetargetingDockerfile(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml":   "schema_version = 1\n",
		"ctx/main.go":  "package main\n",
		"Dockerfile.a": "FROM scratch\nLABEL ver=a\n",
		"Dockerfile.b": "FROM scratch\nLABEL ver=b\n",
	})
	linkPath := filepath.Join(repoDir, "Dockerfile")
	if err := os.Symlink("Dockerfile.a", linkPath); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "Dockerfile")
	runGitCmd(t, repoDir, "commit", "-m", "add dockerfile symlink")

	// Uncommittedly retarget the Dockerfile symlink to another committed file
	// outside the selected build context.
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Dockerfile.b", linkPath); err != nil {
		t.Fatal(err)
	}

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("5", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "demo",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: "ctx", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/demo"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	_, err := builder.Resolve(context.Background(), req)
	if !result.HasCode(err, result.BuildContextDirty) {
		t.Fatalf("uncommitted symlink retarget err = %v, want build_context_dirty", err)
	}
	if fake.callCount() != 0 {
		t.Fatalf("expected 0 podman calls on dirty symlink, got %d", fake.callCount())
	}
}

func TestResolveIsolatesGitArchiveFromLocalInfoAttributes(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml": "schema_version = 1\n",
		"Dockerfile": "FROM scratch\n",
		"kept.txt":   "kept\n",
		"extra.txt":  "must-stay-in-archive\n",
	})
	infoAttr := filepath.Join(repoDir, ".git", "info", "attributes")
	if err := os.WriteFile(infoAttr, []byte("extra.txt export-ignore\n"), 0600); err != nil {
		t.Fatal(err)
	}

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("6", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "demo",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: ".", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/demo"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	res, err := builder.Resolve(context.Background(), req)
	if err != nil || res.Cached {
		t.Fatalf("Resolve = %+v, %v", res, err)
	}
	if _, ok := fake.buildContextModes["extra.txt"]; !ok {
		t.Fatalf("local .git/info/attributes export-ignore removed extra.txt from archive: %+v", fake.buildContextModes)
	}
	if _, ok := fake.buildContextModes["kept.txt"]; !ok {
		t.Fatalf("kept.txt missing from archive: %+v", fake.buildContextModes)
	}
}

func TestResolveRefusesChainedSymlinkRetargetingDockerfile(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml":     "schema_version = 1\n",
		"ctx/main.go":    "package main\n",
		"old/Dockerfile": "FROM scratch\nLABEL ver=old\n",
		"new/Dockerfile": "FROM scratch\nLABEL ver=new\n",
	})
	indirectPath := filepath.Join(repoDir, "indirect")
	if err := os.Symlink("old/Dockerfile", indirectPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("indirect", filepath.Join(repoDir, "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "indirect", "Dockerfile")
	runGitCmd(t, repoDir, "commit", "-m", "add chained dockerfile symlinks")

	// Uncommittedly retarget only the second hop ("indirect").
	if err := os.Remove(indirectPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new/Dockerfile", indirectPath); err != nil {
		t.Fatal(err)
	}

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("7", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "demo",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: "ctx", Dockerfile: "Dockerfile", Repository: "ghcr.io/example/demo"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	_, err := builder.Resolve(context.Background(), req)
	if !result.HasCode(err, result.BuildContextDirty) {
		t.Fatalf("chained symlink retarget err = %v, want build_context_dirty", err)
	}
	if fake.callCount() != 0 {
		t.Fatalf("expected 0 podman calls on dirty chained symlink, got %d", fake.callCount())
	}
}

func TestResolveAllowsDirtySiblingDirectoryOutsideNestedContext(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml":              "schema_version = 1\n",
		"services/api/Dockerfile": "FROM scratch\n",
		"services/api/main.go":    "package main\n",
		"services/web/index.html": "<h1>web</h1>\n",
	})
	if err := os.WriteFile(filepath.Join(repoDir, "services", "web", "dirty.txt"), []byte("uncommitted\n"), 0600); err != nil {
		t.Fatal(err)
	}

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("8", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "api",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: "services/api", Dockerfile: "services/api/Dockerfile", Repository: "ghcr.io/example/api"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	res, err := builder.Resolve(context.Background(), req)
	if err != nil || res.Cached {
		t.Fatalf("dirty sibling services/web blocked services/api deploy: res=%+v err=%v", res, err)
	}
}

func TestResolveAbsoluteSymlinkTargetWalksBeforeCleaning(t *testing.T) {
	repoDir := t.TempDir()
	realRepo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml":        "schema_version = 1\n",
		"ctx/main.go":       "package main\n",
		"Dockerfile":        "FROM scratch\nLABEL loc=root\n",
		"nested/Dockerfile": "FROM scratch\nLABEL loc=nested\n",
		"nested/leaf/keep":  "ok\n",
		"other/leaf/keep":   "ok\n",
		"other/Dockerfile":  "FROM scratch\nLABEL loc=other\n",
	})
	aliasPath := filepath.Join(repoDir, "alias")
	if err := os.Symlink("nested/leaf", aliasPath); err != nil {
		t.Fatal(err)
	}
	absTarget := realRepo + "/alias/../Dockerfile"
	if err := os.Symlink(absTarget, filepath.Join(repoDir, "entry-df")); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "alias", "entry-df")
	runGitCmd(t, repoDir, "commit", "-m", "add absolute symlink through alias")

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("9", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "demo",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: "ctx", Dockerfile: "entry-df", Repository: "ghcr.io/example/demo"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	if _, err := builder.Resolve(context.Background(), req); err != nil {
		t.Fatalf("clean resolve failed: %v", err)
	}
	buildArgs := fake.podmanCalls[0].Args
	fIdx := slices.Index(buildArgs, "-f")
	if fIdx < 0 || fIdx+1 >= len(buildArgs) || !strings.HasSuffix(buildArgs[fIdx+1], "/nested/Dockerfile") {
		t.Fatalf("build args = %v, want -f ending in /nested/Dockerfile", buildArgs)
	}

	// Retarget alias without committing; git status must catch the hop.
	if err := os.Remove(aliasPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other/leaf", aliasPath); err != nil {
		t.Fatal(err)
	}
	req.CacheDir = filepath.Join(t.TempDir(), "builds-dirty")
	_, err = builder.Resolve(context.Background(), req)
	if !result.HasCode(err, result.BuildContextDirty) {
		t.Fatalf("dirty alias hop err = %v, want build_context_dirty", err)
	}
}

func TestResolveRejectsNonDirTraversalAndTrailingSlashTargets(t *testing.T) {
	cases := []struct {
		name   string
		target string
	}{
		{name: "file parent traversal", target: "plain-file/../Dockerfile"},
		{name: "file trailing slash", target: "Dockerfile/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertInvalidSymlinkTargetRejected(t, tc.target)
		})
	}
}

func assertInvalidSymlinkTargetRejected(t *testing.T, target string) {
	t.Helper()
	repoDir := t.TempDir()
	initGitRepo(t, repoDir, map[string]string{
		"brine.toml":  "schema_version = 1\n",
		"ctx/main.go": "package main\n",
		"plain-file":  "not a dir\n",
		"Dockerfile":  "FROM scratch\n",
	})
	if err := os.Symlink(target, filepath.Join(repoDir, "bad-df")); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repoDir, "add", "bad-df")
	runGitCmd(t, repoDir, "commit", "-m", "add invalid symlink target")

	fake := &hybridExecutor{real: localexec.ExecRunner{}, digest: "sha256:" + strings.Repeat("a", 64)}
	builder := testBuilder(fake)
	req := Request{
		Target:   "vps",
		App:      "demo",
		SpecPath: filepath.Join(repoDir, "brine.toml"),
		Build:    spec.BuildConfig{Context: "ctx", Dockerfile: "bad-df", Repository: "ghcr.io/example/demo"},
		Platform: "linux/amd64",
		CacheDir: filepath.Join(t.TempDir(), "builds"),
	}
	_, err := builder.Resolve(context.Background(), req)
	if !result.HasCode(err, result.InvalidUsage) {
		t.Fatalf("target %q err = %v, want invalid_usage", target, err)
	}
}
