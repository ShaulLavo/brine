// Package buildimage implements client-side container image builds and digest caching
// for brine.toml [build] declarations.
package buildimage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
)

const (
	defaultGitTimeout   = 30 * time.Second
	defaultBuildTimeout = 15 * time.Minute
	defaultPushTimeout  = 10 * time.Minute
	maxDigestFileBytes  = 256
)

var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	digestPattern    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	toolSearchDirs   = []string{"/usr/bin", "/usr/local/bin", "/opt/homebrew/bin", "/bin"}
)

// Request describes one client-side [build] resolution for a target host platform.
type Request struct {
	Target   string
	App      string
	SpecPath string
	Build    spec.BuildConfig
	Platform string
	CacheDir string
}

// Result is the digest-pinned image obtained from cache or a fresh Podman build and push.
type Result struct {
	Image     string
	Digest    string
	CommitSHA string
	Platform  string
	Cached    bool
}

// Builder enforces a clean Git build context, reuses cached digests per commit and input
// tuple, and builds and pushes images with Podman on cache misses.
type Builder struct {
	Exec         localexec.Executor
	LookPath     func(string) (string, error)
	GitTimeout   time.Duration
	BuildTimeout time.Duration
	PushTimeout  time.Duration
	Now          func() time.Time
}

// PlatformForArch maps a supported host inventory architecture to a Linux OCI platform.
func PlatformForArch(arch string) (string, error) {
	switch arch {
	case "amd64":
		return "linux/amd64", nil
	case "arm64":
		return "linux/arm64", nil
	default:
		return "", result.New(result.TransportInvalidResponse, fmt.Errorf("unsupported host architecture %q", arch))
	}
}

// Resolve checks git cleanliness, consults the client build record cache, and runs
// podman build + podman push when no matching record exists.
func (b Builder) Resolve(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	specDir, contextPath, dockerfilePath, err := resolvePaths(req.SpecPath, req.Build)
	if err != nil {
		return Result{}, err
	}
	commitSHA, err := b.checkCleanGit(ctx, specDir, contextPath, dockerfilePath)
	if err != nil {
		return Result{}, err
	}
	key := cacheKey{
		Target:     req.Target,
		App:        req.App,
		CommitSHA:  commitSHA,
		Platform:   req.Platform,
		Repository: req.Build.Repository,
		Context:    req.Build.Context,
		Dockerfile: req.Build.Dockerfile,
	}
	keyHash, err := key.hash()
	if err != nil {
		return Result{}, err
	}
	cached, found, err := loadRecord(req.CacheDir, keyHash, key)
	if err != nil {
		return Result{}, err
	}
	if found {
		return Result{
			Image:     cached.Image,
			Digest:    cached.Digest,
			CommitSHA: commitSHA,
			Platform:  req.Platform,
			Cached:    true,
		}, nil
	}
	digest, err := b.buildAndPush(ctx, specDir, contextPath, dockerfilePath, req.Build.Repository, commitSHA, req.Platform)
	if err != nil {
		return Result{}, err
	}
	pinnedImage := req.Build.Repository + "@" + digest
	record := Record{
		Target:     key.Target,
		App:        key.App,
		CommitSHA:  key.CommitSHA,
		Platform:   key.Platform,
		Repository: key.Repository,
		Context:    key.Context,
		Dockerfile: key.Dockerfile,
		Digest:     digest,
		Image:      pinnedImage,
		CreatedAt:  b.now().UTC(),
	}
	if err := saveRecord(req.CacheDir, keyHash, record); err != nil {
		return Result{}, err
	}
	return Result{
		Image:     pinnedImage,
		Digest:    digest,
		CommitSHA: commitSHA,
		Platform:  req.Platform,
		Cached:    false,
	}, nil
}

func validateRequest(req Request) error {
	if req.Target == "" || req.App == "" || req.SpecPath == "" || req.CacheDir == "" {
		return result.New(result.InvalidUsage, errors.New("incomplete build request"))
	}
	if req.Platform != "linux/amd64" && req.Platform != "linux/arm64" {
		return result.New(result.InvalidUsage, fmt.Errorf("unsupported build platform %q", req.Platform))
	}
	if req.Build.Repository == "" || req.Build.Context == "" || req.Build.Dockerfile == "" {
		return result.New(result.InvalidUsage, errors.New("incomplete build configuration"))
	}
	return nil
}

func resolvePaths(specPath string, cfg spec.BuildConfig) (string, string, string, error) {
	absSpec, err := filepath.Abs(specPath)
	if err != nil {
		return "", "", "", result.New(result.InvalidUsage, err)
	}
	specDir, err := filepath.EvalSymlinks(filepath.Dir(absSpec))
	if err != nil {
		return "", "", "", result.New(result.InvalidUsage, err)
	}
	contextPath := filepath.Join(specDir, filepath.FromSlash(cfg.Context))
	evalContext, err := filepath.EvalSymlinks(contextPath)
	if err != nil || !withinDir(specDir, evalContext) {
		return "", "", "", result.New(result.InvalidUsage, errors.New("build context is missing or escapes spec directory"))
	}
	ctxInfo, err := os.Stat(evalContext)
	if err != nil || !ctxInfo.IsDir() {
		return "", "", "", result.New(result.InvalidUsage, errors.New("build context is not a directory"))
	}
	dockerfilePath := filepath.Join(specDir, filepath.FromSlash(cfg.Dockerfile))
	evalDockerfile, err := filepath.EvalSymlinks(dockerfilePath)
	if err != nil || !withinDir(specDir, evalDockerfile) {
		return "", "", "", result.New(result.InvalidUsage, errors.New("build dockerfile is missing or escapes spec directory"))
	}
	dfInfo, err := os.Stat(evalDockerfile)
	if err != nil || !dfInfo.Mode().IsRegular() {
		return "", "", "", result.New(result.InvalidUsage, errors.New("build dockerfile is not a regular file"))
	}
	return specDir, evalContext, evalDockerfile, nil
}

func withinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (b Builder) checkCleanGit(ctx context.Context, specDir, contextPath, dockerfilePath string) (string, error) {
	gitPath, err := b.findTool("git")
	if err != nil {
		return "", err
	}
	topOut, err := b.runGit(ctx, gitPath, specDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	repoRoot, err := filepath.EvalSymlinks(strings.TrimSpace(topOut))
	if err != nil {
		return "", result.New(result.BuildContextDirty, err)
	}
	if !withinDir(repoRoot, contextPath) || !withinDir(repoRoot, dockerfilePath) {
		return "", result.New(result.BuildContextDirty, errors.New("build inputs are outside the git repository"))
	}
	headOut, err := b.runGit(ctx, gitPath, repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	commitSHA := strings.TrimSpace(headOut)
	if !commitSHAPattern.MatchString(commitSHA) {
		return "", result.New(result.BuildContextDirty, errors.New("git HEAD commit SHA is invalid"))
	}
	pathspecs, err := gitPathspecs(repoRoot, contextPath, dockerfilePath)
	if err != nil {
		return "", err
	}
	args := append([]string{"status", "--porcelain=v1", "--untracked-files=all", "--"}, pathspecs...)
	res, err := b.executor().Execute(ctx, localexec.Command{
		Path:    gitPath,
		Args:    args,
		Dir:     repoRoot,
		Timeout: b.gitTimeout(),
	})
	if err != nil {
		return "", classifyGitError(ctx, err)
	}
	if res.Truncated || strings.TrimSpace(res.Stdout) != "" {
		return "", result.New(result.BuildContextDirty, errors.New("uncommitted or untracked changes under build inputs"))
	}
	return commitSHA, nil
}

func (b Builder) runGit(ctx context.Context, gitPath, dir string, args ...string) (string, error) {
	res, err := b.executor().Execute(ctx, localexec.Command{
		Path:    gitPath,
		Args:    args,
		Dir:     dir,
		Timeout: b.gitTimeout(),
	})
	if err != nil {
		return "", classifyGitError(ctx, err)
	}
	if res.Truncated {
		return "", result.New(result.BuildContextDirty, errors.New("git output truncated"))
	}
	return res.Stdout, nil
}

func classifyGitError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return result.New(result.Interrupted, ctx.Err())
	}
	var execErr *localexec.Error
	if errors.As(err, &execErr) && execErr.Kind == localexec.NotFound {
		return result.New(result.DependencyMissing, err)
	}
	return result.New(result.BuildContextDirty, err)
}

func gitPathspecs(repoRoot, contextPath, dockerfilePath string) ([]string, error) {
	relContext, err := filepath.Rel(repoRoot, contextPath)
	if err != nil {
		return nil, result.New(result.BuildContextDirty, err)
	}
	relDockerfile, err := filepath.Rel(repoRoot, dockerfilePath)
	if err != nil {
		return nil, result.New(result.BuildContextDirty, err)
	}
	ctxSpec := filepath.ToSlash(relContext)
	dfSpec := filepath.ToSlash(relDockerfile)
	if ctxSpec == "." || dfSpec == ctxSpec || strings.HasPrefix(dfSpec, ctxSpec+"/") {
		return []string{ctxSpec}, nil
	}
	return []string{ctxSpec, dfSpec}, nil
}

func (b Builder) buildAndPush(ctx context.Context, specDir, contextPath, dockerfilePath, repository, commitSHA, platform string) (string, error) {
	podmanPath, err := b.findTool("podman")
	if err != nil {
		return "", err
	}
	tagRef := repository + ":" + commitSHA
	_, err = b.executor().Execute(ctx, localexec.Command{
		Path:    podmanPath,
		Args:    []string{"build", "--platform", platform, "-f", dockerfilePath, "-t", tagRef, contextPath},
		Dir:     specDir,
		Timeout: b.buildTimeout(),
	})
	if err != nil {
		return "", classifyPodmanError(ctx, err)
	}
	tmpDir, err := os.MkdirTemp("", "brine-digest-")
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	digestFile := filepath.Join(tmpDir, "digest")
	_, err = b.executor().Execute(ctx, localexec.Command{
		Path:     podmanPath,
		Args:     []string{"push", "--digestfile", digestFile, tagRef},
		Dir:      specDir,
		Timeout:  b.pushTimeout(),
		Mutation: true,
	})
	if err != nil {
		return "", classifyPodmanError(ctx, err)
	}
	return readDigestFile(tmpDir, "digest")
}

func readDigestFile(dir, name string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDigestFileBytes {
		return "", result.New(result.BuildFailed, errors.New("podman push did not produce a valid digest file"))
	}
	file, err := root.Open(name)
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxDigestFileBytes+1))
	if err != nil || len(raw) > maxDigestFileBytes {
		return "", result.New(result.BuildFailed, errors.New("podman digest file unreadable or too large"))
	}
	digest := strings.TrimSpace(string(raw))
	if !digestPattern.MatchString(digest) {
		return "", result.New(result.BuildFailed, errors.New("podman push returned an invalid sha256 digest"))
	}
	return digest, nil
}

func classifyPodmanError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return result.New(result.Interrupted, ctx.Err())
	}
	var execErr *localexec.Error
	if errors.As(err, &execErr) && execErr.Kind == localexec.NotFound {
		return result.New(result.DependencyMissing, err)
	}
	return result.New(result.BuildFailed, err)
}

func (b Builder) findTool(name string) (string, error) {
	if b.LookPath != nil {
		path, err := b.LookPath(name)
		if err != nil {
			return "", result.New(result.DependencyMissing, err)
		}
		return path, nil
	}
	for _, dir := range toolSearchDirs {
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, nil
		}
	}
	return "", result.New(result.DependencyMissing, fmt.Errorf("%s executable not found", name))
}

func (b Builder) executor() localexec.Executor {
	if b.Exec != nil {
		return b.Exec
	}
	return localexec.ExecRunner{}
}

func (b Builder) gitTimeout() time.Duration {
	if b.GitTimeout > 0 {
		return b.GitTimeout
	}
	return defaultGitTimeout
}

func (b Builder) buildTimeout() time.Duration {
	if b.BuildTimeout > 0 {
		return b.BuildTimeout
	}
	return defaultBuildTimeout
}

func (b Builder) pushTimeout() time.Duration {
	if b.PushTimeout > 0 {
		return b.PushTimeout
	}
	return defaultPushTimeout
}

func (b Builder) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}
