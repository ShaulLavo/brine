package buildimage

import (
	"context"
	"errors"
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
	mu          sync.Mutex
	real        localexec.Executor
	podmanCalls []localexec.Command
	digest      string
	buildErr    error
	pushErr     error
	skipDigest  bool
	digestPath  string
}

func (e *hybridExecutor) Execute(ctx context.Context, c localexec.Command) (localexec.Result, error) {
	if filepath.Base(c.Path) == "git" {
		return e.real.Execute(ctx, c)
	}
	e.mu.Lock()
	e.podmanCalls = append(e.podmanCalls, c)
	digest := e.digest
	buildErr := e.buildErr
	pushErr := e.pushErr
	skipDigest := e.skipDigest
	e.mu.Unlock()

	if len(c.Args) > 0 && c.Args[0] == "build" {
		if buildErr != nil {
			return localexec.Result{ExitCode: 1}, buildErr
		}
		return localexec.Result{}, nil
	}
	if len(c.Args) > 0 && c.Args[0] == "push" {
		idx := slices.Index(c.Args, "--digestfile")
		if idx >= 0 && idx+1 < len(c.Args) {
			e.mu.Lock()
			e.digestPath = c.Args[idx+1]
			e.mu.Unlock()
			if pushErr != nil {
				return localexec.Result{ExitCode: 1}, pushErr
			}
			if !skipDigest {
				if err := os.WriteFile(c.Args[idx+1], []byte(digest+"\n"), 0600); err != nil {
					return localexec.Result{}, err
				}
			}
		}
		return localexec.Result{}, pushErr
	}
	return localexec.Result{}, errors.New("unexpected command")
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
	wantTag := "ghcr.io/example/maple:" + commit1
	if buildArgs[0] != "build" || buildArgs[1] != "--platform" || buildArgs[2] != "linux/amd64" || buildArgs[3] != "-f" || buildArgs[5] != "-t" || buildArgs[6] != wantTag {
		t.Fatalf("unexpected podman build args: %v", buildArgs)
	}
	pushArgs := fake.podmanCalls[1].Args
	if pushArgs[0] != "push" || pushArgs[1] != "--digestfile" || pushArgs[3] != wantTag {
		t.Fatalf("unexpected podman push args: %v", pushArgs)
	}
	// Temp digest file must be cleaned up.
	if _, err := os.Stat(fake.digestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp digest file not cleaned up: %v", err)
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

	t.Run("push error cleans digest temp file", func(t *testing.T) {
		req := baseReq
		req.CacheDir = filepath.Join(t.TempDir(), "builds")
		fake := &hybridExecutor{real: localexec.ExecRunner{}, pushErr: &localexec.Error{Kind: localexec.Failed, ExitCode: 1}}
		_, err := testBuilder(fake).Resolve(context.Background(), req)
		if !result.HasCode(err, result.BuildFailed) {
			t.Fatalf("err = %v, want build_failed", err)
		}
		if fake.digestPath != "" {
			if _, statErr := os.Stat(fake.digestPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("temp digest path left behind: %v", statErr)
			}
		}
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
		builder := Builder{
			Exec: fake,
			LookPath: func(name string) (string, error) {
				if name == "git" {
					return execLookPath("git")
				}
				return "", errors.New("podman missing")
			},
		}
		_, err := builder.Resolve(context.Background(), req)
		if !result.HasCode(err, result.DependencyMissing) {
			t.Fatalf("err = %v, want dependency_missing", err)
		}
	})
}
