// Package buildimage implements client-side container image builds and digest caching
// for brine.toml [build] declarations.
package buildimage

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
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
	maxTokenFileBytes   = 256
	maxArchiveBytes     = 2 << 30
	maxSymlinkHops      = 40
)

var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	imageIDPattern   = regexp.MustCompile(`^(?:sha256:)?[a-f0-9]{64}$`)
	digestPattern    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	toolSearchDirs   = []string{"/usr/bin", "/usr/local/bin", "/opt/homebrew/bin", "/bin"}
)

// BuildPlan describes the concrete image build and registry push about to run on a cache miss.
type BuildPlan struct {
	Repository    string
	CommitSHA     string
	Platform      string
	RelContext    string
	RelDockerfile string
}

// Request describes one client-side [build] resolution for a target host platform.
type Request struct {
	Target       string
	App          string
	SpecPath     string
	Build        spec.BuildConfig
	Platform     string
	CacheDir     string
	ApproveBuild func(BuildPlan) error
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

type gitInputs struct {
	gitPath       string
	repoRoot      string
	gitCommonDir  string
	objectFormat  string
	commitSHA     string
	relContext    string
	relDockerfile string
	pathspecs     []string
}

type resolvedBuildPaths struct {
	specDir        string
	evalContext    string
	evalDockerfile string
	symlinkHops    []string
}

// Resolve checks git cleanliness, consults the client build record cache, and runs
// podman build + podman push against a committed Git archive when no matching record exists.
func (b Builder) Resolve(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	paths, err := resolvePaths(req.SpecPath, req.Build)
	if err != nil {
		return Result{}, err
	}
	gitState, err := b.checkCleanGit(ctx, paths)
	if err != nil {
		return Result{}, err
	}
	key := cacheKey{
		Target:     req.Target,
		App:        req.App,
		CommitSHA:  gitState.commitSHA,
		Platform:   req.Platform,
		Repository: req.Build.Repository,
		Context:    gitState.relContext,
		Dockerfile: gitState.relDockerfile,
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
			CommitSHA: gitState.commitSHA,
			Platform:  req.Platform,
			Cached:    true,
		}, nil
	}
	if err := approveCacheMiss(req, gitState); err != nil {
		return Result{}, err
	}
	digest, err := b.buildAndPush(ctx, gitState, req.Build.Repository, req.Platform)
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
		CommitSHA: gitState.commitSHA,
		Platform:  req.Platform,
		Cached:    false,
	}, nil
}

func approveCacheMiss(req Request, gitState gitInputs) error {
	if req.ApproveBuild == nil {
		return nil
	}
	return req.ApproveBuild(BuildPlan{
		Repository:    req.Build.Repository,
		CommitSHA:     gitState.commitSHA,
		Platform:      req.Platform,
		RelContext:    gitState.relContext,
		RelDockerfile: gitState.relDockerfile,
	})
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

func resolvePaths(specPath string, cfg spec.BuildConfig) (resolvedBuildPaths, error) {
	absSpec, err := filepath.Abs(specPath)
	if err != nil {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, err)
	}
	rawSpecDir := filepath.Dir(absSpec)
	specDir, err := filepath.EvalSymlinks(rawSpecDir)
	if err != nil {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, err)
	}
	evalContext, ctxHops, err := resolvePathWithHops(specDir, rawSpecDir, cfg.Context)
	if err != nil {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, errors.New("build context is missing or escapes spec directory"))
	}
	ctxInfo, err := os.Stat(evalContext)
	if err != nil || !ctxInfo.IsDir() {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, errors.New("build context is not a directory"))
	}
	evalDockerfile, dfHops, err := resolvePathWithHops(specDir, rawSpecDir, cfg.Dockerfile)
	if err != nil {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, errors.New("build dockerfile is missing or escapes spec directory"))
	}
	dfInfo, err := os.Stat(evalDockerfile)
	if err != nil || !dfInfo.Mode().IsRegular() {
		return resolvedBuildPaths{}, result.New(result.InvalidUsage, errors.New("build dockerfile is not a regular file"))
	}
	return resolvedBuildPaths{
		specDir:        specDir,
		evalContext:    evalContext,
		evalDockerfile: evalDockerfile,
		symlinkHops:    append(ctxHops, dfHops...),
	}, nil
}

type pathWalker struct {
	specDir    string
	rawSpecDir string
	cur        string
	queue      []string
	hops       []string
	followed   int
}

// resolvePathWithHops resolves rel inside specDir component by component,
// returning the final symlink-free path and every symlink hop traversed
// (including chained symlinks) without adding ordinary parent directories.
func resolvePathWithHops(specDir, rawSpecDir, rel string) (string, []string, error) {
	w := pathWalker{
		specDir:    specDir,
		rawSpecDir: rawSpecDir,
		cur:        specDir,
		queue:      splitPathParts(rel),
	}
	for len(w.queue) > 0 {
		if err := w.step(); err != nil {
			return "", nil, err
		}
	}
	return w.cur, w.hops, nil
}

func (w *pathWalker) step() error {
	part := w.queue[0]
	w.queue = w.queue[1:]
	if part == "." {
		return requireDir(w.cur)
	}
	if part == ".." {
		return w.stepParent()
	}
	return w.stepChild(part)
}

func (w *pathWalker) stepParent() error {
	if err := requireDir(w.cur); err != nil {
		return err
	}
	parent := filepath.Dir(w.cur)
	if !withinDir(w.specDir, parent) {
		return errors.New("path escapes spec directory")
	}
	w.cur = parent
	return nil
}

func (w *pathWalker) stepChild(part string) error {
	if err := requireDir(w.cur); err != nil {
		return err
	}
	next := filepath.Join(w.cur, part)
	if !withinDir(w.specDir, next) {
		return errors.New("path escapes spec directory")
	}
	info, err := os.Lstat(next)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		w.cur = next
		return nil
	}
	return w.followSymlink(next)
}

func (w *pathWalker) followSymlink(linkPath string) error {
	w.followed++
	if w.followed > maxSymlinkHops {
		return errors.New("too many symlink hops")
	}
	w.hops = append(w.hops, linkPath)
	target, err := os.Readlink(linkPath)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		w.queue = append(splitPathParts(target), w.queue...)
		return nil
	}
	remainder, ok := stripSpecPrefix(target, w.specDir, w.rawSpecDir)
	if !ok {
		return errors.New("symlink target escapes spec directory")
	}
	w.cur = w.specDir
	w.queue = append(splitPathParts(remainder), w.queue...)
	return nil
}

func stripSpecPrefix(target, specDir, rawSpecDir string) (string, bool) {
	if rem, ok := stripAbsPrefix(target, specDir); ok {
		return rem, true
	}
	if rawSpecDir == specDir {
		return "", false
	}
	return stripAbsPrefix(target, rawSpecDir)
}

func stripAbsPrefix(target, prefix string) (string, bool) {
	if target == prefix {
		return "", true
	}
	sep := prefix + string(filepath.Separator)
	if !strings.HasPrefix(target, sep) {
		return "", false
	}
	return target[len(sep):], true
}

func requireDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}

func splitPathParts(p string) []string {
	slashed := filepath.ToSlash(p)
	raw := strings.Split(slashed, "/")
	out := make([]string, 0, len(raw)+1)
	for _, part := range raw {
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	if strings.HasSuffix(slashed, "/") {
		out = append(out, ".")
	}
	return out
}

func withinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (b Builder) checkCleanGit(ctx context.Context, paths resolvedBuildPaths) (gitInputs, error) {
	gitPath, err := b.findTool("git")
	if err != nil {
		return gitInputs{}, err
	}
	topOut, err := b.runGit(ctx, gitPath, paths.specDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return gitInputs{}, err
	}
	repoRoot, err := filepath.EvalSymlinks(strings.TrimSpace(topOut))
	if err != nil {
		return gitInputs{}, result.New(result.BuildContextDirty, err)
	}
	gitCommonDir, objectFormat, err := b.gitRepositoryMeta(ctx, gitPath, paths.specDir)
	if err != nil {
		return gitInputs{}, err
	}
	relContext, relDockerfile, archiveSpecs, err := gitRelativePaths(repoRoot, paths.evalContext, paths.evalDockerfile)
	if err != nil {
		return gitInputs{}, err
	}
	statusSpecs, err := gitStatusPathspecs(repoRoot, paths, archiveSpecs)
	if err != nil {
		return gitInputs{}, err
	}
	headOut, err := b.runGit(ctx, gitPath, repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return gitInputs{}, err
	}
	commitSHA := strings.TrimSpace(headOut)
	if !commitSHAPattern.MatchString(commitSHA) {
		return gitInputs{}, result.New(result.BuildContextDirty, errors.New("git HEAD commit SHA is invalid"))
	}
	args := append([]string{"status", "--porcelain=v1", "--untracked-files=all", "--"}, statusSpecs...)
	res, err := b.executor().Execute(ctx, localexec.Command{
		Path:    gitPath,
		Args:    args,
		Dir:     repoRoot,
		Timeout: b.gitTimeout(),
	})
	if err != nil {
		return gitInputs{}, classifyGitError(ctx, err)
	}
	if res.Truncated || strings.TrimSpace(res.Stdout) != "" {
		return gitInputs{}, result.New(result.BuildContextDirty, errors.New("uncommitted or untracked changes under build inputs"))
	}
	return gitInputs{
		gitPath:       gitPath,
		repoRoot:      repoRoot,
		gitCommonDir:  gitCommonDir,
		objectFormat:  objectFormat,
		commitSHA:     commitSHA,
		relContext:    relContext,
		relDockerfile: relDockerfile,
		pathspecs:     archiveSpecs,
	}, nil
}

func (b Builder) gitRepositoryMeta(ctx context.Context, gitPath, dir string) (string, string, error) {
	commonOut, err := b.runGit(ctx, gitPath, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	commonRaw := strings.TrimSpace(commonOut)
	if !filepath.IsAbs(commonRaw) {
		commonRaw = filepath.Join(dir, commonRaw)
	}
	gitCommonDir, err := filepath.EvalSymlinks(commonRaw)
	if err != nil {
		return "", "", result.New(result.BuildContextDirty, err)
	}
	formatOut, err := b.runGit(ctx, gitPath, dir, "rev-parse", "--show-object-format")
	if err != nil {
		return "", "", err
	}
	format := strings.TrimSpace(formatOut)
	if format != "sha1" && format != "sha256" {
		return "", "", result.New(result.BuildContextDirty, fmt.Errorf("unsupported git object format %q", format))
	}
	return gitCommonDir, format, nil
}

// gitStatusPathspecs covers the resolved build targets plus every symlink hop
// traversed from specDir, without adding recursive scopes for ordinary parent
// directories.
func gitStatusPathspecs(repoRoot string, paths resolvedBuildPaths, archiveSpecs []string) ([]string, error) {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(archiveSpecs)+len(paths.symlinkHops))
	add := func(spec string) {
		if _, ok := seen[spec]; ok {
			return
		}
		seen[spec] = struct{}{}
		out = append(out, spec)
	}
	for _, s := range archiveSpecs {
		add(s)
	}
	for _, hop := range paths.symlinkHops {
		if !withinDir(repoRoot, hop) {
			return nil, result.New(result.BuildContextDirty, errors.New("build symlink hop escapes git repository"))
		}
		rel, err := filepath.Rel(repoRoot, hop)
		if err != nil {
			return nil, result.New(result.BuildContextDirty, err)
		}
		add(filepath.ToSlash(rel))
	}
	return out, nil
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

func gitRelativePaths(repoRoot, contextPath, dockerfilePath string) (string, string, []string, error) {
	if !withinDir(repoRoot, contextPath) || !withinDir(repoRoot, dockerfilePath) {
		return "", "", nil, result.New(result.BuildContextDirty, errors.New("build inputs are outside the git repository"))
	}
	relContext, err := filepath.Rel(repoRoot, contextPath)
	if err != nil {
		return "", "", nil, result.New(result.BuildContextDirty, err)
	}
	relDockerfile, err := filepath.Rel(repoRoot, dockerfilePath)
	if err != nil {
		return "", "", nil, result.New(result.BuildContextDirty, err)
	}
	ctxSpec := filepath.ToSlash(relContext)
	dfSpec := filepath.ToSlash(relDockerfile)
	if ctxSpec == "" || dfSpec == "" || ctxSpec == ".." || strings.HasPrefix(ctxSpec, "../") || dfSpec == ".." || strings.HasPrefix(dfSpec, "../") {
		return "", "", nil, result.New(result.BuildContextDirty, errors.New("build inputs escape the git repository"))
	}
	if ctxSpec == "." || dfSpec == ctxSpec || strings.HasPrefix(dfSpec, ctxSpec+"/") {
		return ctxSpec, dfSpec, []string{ctxSpec}, nil
	}
	return ctxSpec, dfSpec, []string{ctxSpec, dfSpec}, nil
}

func (b Builder) buildAndPush(ctx context.Context, gitState gitInputs, repository, platform string) (string, error) {
	podmanPath, err := b.findTool("podman")
	if err != nil {
		return "", err
	}
	workDir, err := os.MkdirTemp("", "brine-build-")
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	exportContext, exportDockerfile, err := b.exportCommittedTree(ctx, gitState, workDir)
	if err != nil {
		return "", err
	}
	iidFile := filepath.Join(workDir, "iid")
	_, err = b.executor().Execute(ctx, localexec.Command{
		Path:    podmanPath,
		Args:    []string{"build", "--platform", platform, "--iidfile", iidFile, "-f", exportDockerfile, exportContext},
		Dir:     exportContext,
		Timeout: b.buildTimeout(),
	})
	if err != nil {
		return "", classifyPodmanError(ctx, err)
	}
	imageID, err := readTokenFile(workDir, "iid", imageIDPattern, "podman build did not produce a valid image ID")
	if err != nil {
		return "", err
	}
	digestFile := filepath.Join(workDir, "digest")
	destRef := "docker://" + repository + ":" + gitState.commitSHA
	_, err = b.executor().Execute(ctx, localexec.Command{
		Path:     podmanPath,
		Args:     []string{"push", "--digestfile", digestFile, imageID, destRef},
		Dir:      exportContext,
		Timeout:  b.pushTimeout(),
		Mutation: true,
	})
	if err != nil {
		return "", classifyPodmanError(ctx, err)
	}
	return readTokenFile(workDir, "digest", digestPattern, "podman push did not produce a valid sha256 digest")
}

func (b Builder) exportCommittedTree(ctx context.Context, gitState gitInputs, workDir string) (string, string, error) {
	isoGit, err := createIsolatedGitDir(workDir, gitState.gitCommonDir, gitState.objectFormat)
	if err != nil {
		return "", "", result.New(result.BuildFailed, err)
	}
	tarPath := filepath.Join(workDir, "archive.tar")
	args := append([]string{"--git-dir=" + isoGit, "-c", "core.attributesFile=/dev/null", "archive", "--format=tar", "--output", tarPath, gitState.commitSHA, "--"}, gitState.pathspecs...)
	if _, err := b.runGit(ctx, gitState.gitPath, workDir, args...); err != nil {
		return "", "", err
	}
	treeDir := filepath.Join(workDir, "tree")
	if err := os.Mkdir(treeDir, 0700); err != nil {
		return "", "", result.New(result.BuildFailed, err)
	}
	if err := extractTarArchive(workDir, "archive.tar", treeDir); err != nil {
		return "", "", result.New(result.BuildFailed, err)
	}
	_ = os.Remove(tarPath)

	evalTree, err := filepath.EvalSymlinks(treeDir)
	if err != nil {
		return "", "", result.New(result.BuildFailed, err)
	}
	exportContext := filepath.Join(evalTree, filepath.FromSlash(gitState.relContext))
	evalContext, err := filepath.EvalSymlinks(exportContext)
	if err != nil || !withinDir(evalTree, evalContext) {
		return "", "", result.New(result.BuildContextDirty, errors.New("committed build context is missing or escapes archive"))
	}
	ctxInfo, err := os.Stat(evalContext)
	if err != nil || !ctxInfo.IsDir() {
		return "", "", result.New(result.BuildContextDirty, errors.New("committed build context is not a directory"))
	}
	exportDockerfile := filepath.Join(evalTree, filepath.FromSlash(gitState.relDockerfile))
	evalDockerfile, err := filepath.EvalSymlinks(exportDockerfile)
	if err != nil || !withinDir(evalTree, evalDockerfile) {
		return "", "", result.New(result.BuildContextDirty, errors.New("committed dockerfile is missing or escapes archive"))
	}
	dfInfo, err := os.Stat(evalDockerfile)
	if err != nil || !dfInfo.Mode().IsRegular() {
		return "", "", result.New(result.BuildContextDirty, errors.New("committed dockerfile is not a regular file"))
	}
	return evalContext, evalDockerfile, nil
}

// createIsolatedGitDir builds a minimal bare GIT_DIR whose object store points
// at the repository's common objects directory via alternates, isolating git
// archive from local .git/info/attributes and local repository config.
func createIsolatedGitDir(workDir, gitCommonDir, objectFormat string) (string, error) {
	isoGit := filepath.Join(workDir, "gitdir")
	if err := os.MkdirAll(filepath.Join(isoGit, "objects", "info"), 0700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(isoGit, "refs"), 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(isoGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		return "", err
	}
	alternates := filepath.Join(gitCommonDir, "objects") + "\n"
	if err := os.WriteFile(filepath.Join(isoGit, "objects", "info", "alternates"), []byte(alternates), 0600); err != nil {
		return "", err
	}
	if objectFormat == "sha256" {
		cfg := "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha256\n"
		if err := os.WriteFile(filepath.Join(isoGit, "config"), []byte(cfg), 0600); err != nil {
			return "", err
		}
	}
	return isoGit, nil
}

func extractTarArchive(srcDir, archiveName, destDir string) error {
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	archiveFile, err := srcRoot.Open(archiveName)
	if err != nil {
		return err
	}
	defer func() { _ = archiveFile.Close() }()

	destRoot, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer func() { _ = destRoot.Close() }()

	tr := tar.NewReader(archiveFile)
	remaining := int64(maxArchiveBytes)
	var symlinks []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return verifyExtractedSymlinks(destDir, symlinks)
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		cleanName, err := cleanArchivePath(hdr.Name)
		if err != nil {
			return err
		}
		if err := extractTarEntry(destRoot, cleanName, hdr, tr, &remaining, &symlinks); err != nil {
			return err
		}
	}
}

func extractTarEntry(root *os.Root, cleanName string, hdr *tar.Header, tr io.Reader, remaining *int64, symlinks *[]string) error {
	switch hdr.Typeflag {
	case tar.TypeDir:
		if cleanName == "." {
			return nil
		}
		mode := hdr.FileInfo().Mode().Perm() | 0700
		return root.MkdirAll(cleanName, mode)
	case tar.TypeReg:
		return extractTarFile(root, cleanName, hdr, tr, remaining)
	case tar.TypeSymlink:
		if err := extractTarSymlink(root, cleanName, hdr.Linkname); err != nil {
			return err
		}
		*symlinks = append(*symlinks, cleanName)
		return nil
	default:
		return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, cleanName)
	}
}

func ensureArchiveParent(root *os.Root, cleanName string) error {
	parent := filepath.Dir(cleanName)
	if parent == "." {
		return nil
	}
	return root.MkdirAll(parent, 0700)
}

func extractTarFile(root *os.Root, cleanName string, hdr *tar.Header, tr io.Reader, remaining *int64) error {
	if cleanName == "." || hdr.Size < 0 || hdr.Size > *remaining {
		return errors.New("tar file entry is invalid or exceeds size limit")
	}
	if err := ensureArchiveParent(root, cleanName); err != nil {
		return err
	}
	mode := hdr.FileInfo().Mode().Perm()
	if mode == 0 {
		mode = 0600
	}
	file, err := root.OpenFile(cleanName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode|0600)
	if err != nil {
		return err
	}
	written, copyErr := io.CopyN(file, tr, hdr.Size)
	chmodErr := file.Chmod(mode)
	closeErr := file.Close()
	if err := errors.Join(copyErr, chmodErr, closeErr); err != nil {
		return err
	}
	*remaining -= written
	return nil
}

func extractTarSymlink(root *os.Root, cleanName, linkTarget string) error {
	if err := validateSymlinkTarget(cleanName, linkTarget); err != nil {
		return err
	}
	if err := ensureArchiveParent(root, cleanName); err != nil {
		return err
	}
	return root.Symlink(linkTarget, cleanName)
}

func verifyExtractedSymlinks(destDir string, symlinks []string) error {
	if len(symlinks) == 0 {
		return nil
	}
	evalRoot, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return err
	}
	for _, rel := range symlinks {
		if err := verifyOneSymlink(evalRoot, rel); err != nil {
			return err
		}
	}
	return nil
}

func verifyOneSymlink(evalRoot, rel string) error {
	fullPath := filepath.Join(evalRoot, rel)
	linkTarget, err := os.Readlink(fullPath)
	if err != nil {
		return err
	}
	cur, err := filepath.EvalSymlinks(filepath.Dir(fullPath))
	if err != nil || !withinDir(evalRoot, cur) {
		return errors.New("extracted symlink parent escapes archive root")
	}
	for _, seg := range strings.Split(linkTarget, "/") {
		cur, err = stepSymlinkSegment(evalRoot, cur, seg)
		if err != nil {
			return err
		}
	}
	return nil
}

func stepSymlinkSegment(evalRoot, cur, seg string) (string, error) {
	if seg == "" || seg == "." {
		return cur, nil
	}
	if seg == ".." {
		parent := filepath.Dir(cur)
		if !withinDir(evalRoot, parent) {
			return "", errors.New("extracted symlink escapes archive root")
		}
		return parent, nil
	}
	next := filepath.Join(cur, seg)
	evalNext, err := filepath.EvalSymlinks(next)
	if errors.Is(err, os.ErrNotExist) {
		return next, nil
	}
	if err != nil || !withinDir(evalRoot, evalNext) {
		return "", errors.New("extracted symlink escapes archive root")
	}
	return evalNext, nil
}

func cleanArchivePath(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, '\x00') || strings.ContainsRune(name, '\\') || strings.HasPrefix(name, "/") {
		return "", errors.New("tar entry path is invalid")
	}
	cleaned := path.Clean(name)
	if cleaned == "." {
		return ".", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("tar entry escapes archive root")
	}
	for _, segment := range strings.Split(cleaned, "/") {
		if segment == "" || segment == ".." {
			return "", errors.New("tar entry contains traversal segment")
		}
	}
	return filepath.FromSlash(cleaned), nil
}

func validateSymlinkTarget(cleanName, linkTarget string) error {
	if cleanName == "." || linkTarget == "" || strings.ContainsRune(linkTarget, '\x00') || strings.ContainsRune(linkTarget, '\\') || strings.HasPrefix(linkTarget, "/") || filepath.IsAbs(linkTarget) {
		return errors.New("tar symlink target is invalid")
	}
	resolved := path.Clean(path.Join(path.Dir(filepath.ToSlash(cleanName)), linkTarget))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return errors.New("tar symlink escapes archive root")
	}
	return nil
}

func readTokenFile(dir, name string, pattern *regexp.Regexp, invalidMsg string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTokenFileBytes {
		return "", result.New(result.BuildFailed, errors.New(invalidMsg))
	}
	file, err := root.Open(name)
	if err != nil {
		return "", result.New(result.BuildFailed, err)
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxTokenFileBytes+1))
	if err != nil || len(raw) > maxTokenFileBytes {
		return "", result.New(result.BuildFailed, errors.New(invalidMsg))
	}
	token := strings.TrimSpace(string(raw))
	if !pattern.MatchString(token) {
		return "", result.New(result.BuildFailed, errors.New(invalidMsg))
	}
	return token, nil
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
