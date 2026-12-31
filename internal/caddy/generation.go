package caddy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ShaulLavo/brine/internal/spec"
)

const (
	maxFileBytes   = 1 << 20
	maxSetBytes    = 16 << 20
	commandTimeout = 10 * time.Second
)

// Validator validates and adapts the same candidate through Caddy.
// Validate runs caddy validate --adapter caddyfile --config candidate.
// Adapt runs caddy adapt --adapter caddyfile --config candidate and returns
// only its JSON stdout, bounded to 16 MiB (diagnostics are not JSON).
// Implementations must use bounded subprocess output and honor the context.
type Validator interface {
	Validate(ctx context.Context, candidate string) error
	Adapt(ctx context.Context, candidate string) ([]byte, error)
}

// MainConfig reads the current main Caddyfile. Operators edit that file without
// the host lock, so the manager reads it again around every reload.
type MainConfig func(context.Context) ([]byte, error)

// Reloader runs only systemctl reload caddy.service, never reload-or-restart.
type Reloader interface {
	Reload(ctx context.Context) error
}

type Outcome string

const (
	Unchanged        Outcome = "unchanged"
	Applied          Outcome = "applied"
	RolledBack       Outcome = "rolled_back"
	Unknown          Outcome = "unknown_outcome"
	RecoveryRequired Outcome = "recovery_required"
)

// State is supplied from committed control state, not invented from live files.
// Files maps app filenames (including .caddy) to sha256:<lowercase hex>.
// Sites binds those files to policy-validated routing expectations. Observe
// leaves Sites unset; callers restore it from committed desired state, never
// from parsing the observed files. Apply verifies each rendered Site byte-for-byte.
type State struct {
	Generation uint64
	Files      map[string]string
	Sites      map[string]Site
}

type Result struct {
	Outcome  Outcome
	Previous uint64
	Current  uint64
	Next     State
	Stage    string
}

type OperationError struct {
	Stage string
	Cause error
}

func (e *OperationError) Error() string { return "caddy: operation failed at " + e.Stage }
func (e *OperationError) Unwrap() error { return e.Cause }

type UnknownOutcomeError struct {
	Stage string
	Cause error
}

func (e *UnknownOutcomeError) Error() string {
	return "caddy: reload outcome unknown; reconciliation required"
}
func (e *UnknownOutcomeError) Unwrap() error { return e.Cause }

type Change struct {
	name spec.Name
	site Site
}

func Put(site Site) Change         { return Change{name: site.name, site: site} }
func Remove(name spec.Name) Change { return Change{name: name} }

var (
	appFile        = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.caddy$`)
	generationName = regexp.MustCompile(`^gen-(0|[1-9][0-9]*)$`)
	safeRoot       = regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`)
)

var errRootChanged = errors.New("caddy: root config changed since validation")

// Purposes of a private candidate that exists only while Caddy checks it.
const (
	restorePurpose   = "restore"
	rollbackPurpose  = "rollback"
	reconcilePurpose = "reconcile"
)

var privateCandidate = regexp.MustCompile(`^(?:` + restorePurpose + `|` + rollbackPurpose + `|` + reconcilePurpose + `)-gen-(?:0|[1-9][0-9]*)-[0-9]+\.caddy$`)

// Manager confines all filesystem operations to an existing owned directory.
// The caller must hold the host mutation lock through Observe/Apply and commit.
// The mutex only serializes calls on this handle, not independent processes.
type Manager struct {
	root       *os.Root
	path       string
	validator  Validator
	reloader   Reloader
	mu         sync.Mutex
	stopped    bool
	checkpoint func(string) error
}

func NewManager(root string, validator Validator, reloader Reloader) (*Manager, error) {
	if root == "/" || filepath.Clean(root) != root || !safeRoot.MatchString(root) || validator == nil || reloader == nil {
		return nil, errors.New("caddy: owned root and adapters required")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return nil, errors.New("caddy: owned root must not contain symlinks")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, &OperationError{Stage: "open", Cause: err}
	}
	return &Manager{root: r, path: root, validator: validator, reloader: reloader}, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = true
	return m.root.Close()
}

// Observe describes disk only. It does not prove which generation Caddy serves.
func (m *Manager) Observe() (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return State{}, errors.New("caddy: manager closed or requires reconciliation")
	}
	state, _, err := m.observe()
	return state, err
}
func (m *Manager) CheckDrift(expected State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return errors.New("caddy: manager closed or requires reconciliation")
	}
	observed, _, err := m.observe()
	if err != nil {
		return err
	}
	return compareState(observed, expected)
}
func compareState(observed, expected State) error {
	if expected.Files == nil || observed.Generation != expected.Generation || !maps.Equal(observed.Files, expected.Files) {
		return errors.New("caddy: generation drift")
	}
	return nil
}

func (m *Manager) observe() (State, map[string][]byte, error) {
	n, err := m.selected()
	if err != nil {
		return State{}, nil, err
	}
	files, err := m.readGeneration(gen(n))
	if err != nil {
		return State{}, nil, err
	}
	return State{Generation: n, Files: hashFiles(files)}, files, nil
}

// selected reads which generation current points to.
func (m *Manager) selected() (uint64, error) {
	target, err := m.root.Readlink("current")
	if err != nil {
		return 0, err
	}
	if filepath.IsAbs(target) {
		if filepath.Dir(target) != m.path {
			return 0, errors.New("caddy: current escapes owned root")
		}
		target = filepath.Base(target)
	}
	return generationNumber(target)
}

// evidence is everything on disk that a validated candidate stands for.
type evidence struct {
	config      MainConfig
	main        []byte
	generations []State
}

// verify compares the evidence with the disk again. It runs after validation
// and before current moves, right before Caddy reloads, and right after, because
// a reload reads the files that are on disk at that moment. An edit inside the
// reload itself cannot be prevented, only reported. The main config is read
// last because operators edit it far more often than a managed file.
func (m *Manager) verify(ctx context.Context, e evidence, selected uint64) error {
	n, err := m.selected()
	if err != nil {
		return err
	}
	if n != selected {
		return errors.New("caddy: generation drift")
	}
	for _, want := range e.generations {
		files, err := m.readGeneration(gen(want.Generation))
		if err != nil {
			return err
		}
		if !maps.Equal(hashFiles(files), want.Files) {
			return errors.New("caddy: generation drift")
		}
	}
	main, err := e.config(ctx)
	if err != nil {
		return err
	}
	if !bytes.Equal(main, e.main) {
		return errRootChanged
	}
	return nil
}
func generationNumber(name string) (uint64, error) {
	if !generationName.MatchString(name) {
		return 0, errors.New("caddy: invalid generation")
	}
	return strconv.ParseUint(strings.TrimPrefix(name, "gen-"), 10, 64)
}
func gen(n uint64) string { return "gen-" + strconv.FormatUint(n, 10) }

// candidateName is the saved root config that a generation was published with.
func candidateName(generation string) string { return "candidate-" + generation + ".caddy" }
func hashFiles(files map[string][]byte) map[string]string {
	hashes := make(map[string]string, len(files))
	for name, content := range files {
		hashes[name] = fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	}
	return hashes
}
func (m *Manager) readGeneration(name string) (map[string][]byte, error) {
	info, err := m.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("caddy: generation is not a directory")
	}
	dir, err := m.root.Open(name)
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(entries) > 4096 {
		return nil, errors.New("caddy: too many files")
	}
	files := make(map[string][]byte, len(entries))
	total := 0
	for _, entry := range entries {
		if !appFile.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			return nil, errors.New("caddy: unexpected generation entry")
		}
		path := name + "/" + entry.Name()
		info, err := m.root.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > maxFileBytes {
			return nil, errors.New("caddy: unsafe generation file")
		}
		f, err := m.root.Open(path)
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		total += len(b)
		if len(b) > maxFileBytes || total > maxSetBytes {
			return nil, errors.New("caddy: generation exceeds size limit")
		}
		files[entry.Name()] = b
	}
	return files, nil
}

func candidateRoot(main []byte, root, next string) ([]byte, error) {
	if len(main) == 0 || len(main) > maxFileBytes {
		return nil, errors.New("caddy: root config exceeds size limit")
	}
	// Caddy expands environment variables before tokenizing. Such expansion
	// would invalidate source spans and can introduce imports absent from disk.
	if bytes.Contains(main, []byte("{$")) {
		return nil, errors.New("caddy: root environment substitution is unsupported")
	}
	tokens, err := rootTokens(main)
	if err != nil {
		return nil, err
	}
	wanted := root + "/current/*.caddy"
	found, depth := -1, 0
	snippets := []string{}
	importArguments := map[string]bool{}
	for i, token := range tokens {
		if token.quote != 0 && (token.text == "{" || token.text == "}" || token.text == "{}") {
			return nil, errors.New("caddy: ambiguous quoted root brace")
		}
		lineStart := i == 0 || tokens[i-1].line+strings.Count(tokens[i-1].text, "\n") < token.line
		directiveStart := lineStart || (depth > 0 && i > 0 && tokens[i-1].text == "{" && tokens[i-1].quote == 0)
		if depth == 0 && lineStart && strings.HasPrefix(token.text, "(") && strings.HasSuffix(token.text, ")") && i+1 < len(tokens) && tokens[i+1].text == "{" {
			snippet := token.text[1 : len(token.text)-1]
			if strings.ContainsAny(snippet, "/*") {
				return nil, errors.New("caddy: path-like snippet declaration refused")
			}
			snippets = append(snippets, snippet)
		}
		if token.text == "import" && directiveStart {
			if i+1 == len(tokens) || tokens[i+1].line != token.line {
				return nil, errors.New("caddy: import argument missing")
			}
			argument := tokens[i+1]
			importArguments[argument.text] = true
			// Other file imports can declare path-like snippets outside this root.
			// Their resolution cannot be proved from root bytes or adapted JSON alone.
			if argument.text != wanted {
				return nil, errors.New("caddy: additional root imports refused")
			}

			if depth != 0 || !lineStart || found != -1 {
				return nil, errors.New("caddy: Brine import must be unique and top-level")
			}
			if i+2 < len(tokens) && tokens[i+2].line == argument.line+strings.Count(argument.text, "\n") {
				return nil, errors.New("caddy: Brine import must have exactly one argument")
			}
			if token.quote != 0 || argument.quote != 0 || string(main[argument.start:argument.end]) != wanted {
				return nil, errors.New("caddy: Brine import must use literal unquoted tokens")
			}
			physicalLine := bytes.Count(main[:token.start], []byte("\n")) + 1
			lineBegin := bytes.LastIndexByte(main[:token.start], '\n') + 1
			lineEnd := bytes.IndexByte(main[token.start:], '\n')
			if lineEnd < 0 {
				lineEnd = len(main)
			} else {
				lineEnd += token.start
			}
			source := main[lineBegin:lineEnd]
			if lineBegin == 0 {
				source = bytes.TrimPrefix(source, []byte{0xef, 0xbb, 0xbf})
			}
			if token.line != physicalLine || string(bytes.TrimSpace(source)) != "import "+wanted {
				return nil, errors.New("caddy: Brine import must be a standalone physical line")
			}
			found = i + 1
		}
		if token.quote == 0 && token.text == "{" {
			depth++
		}
		if token.quote == 0 && token.text == "}" {
			depth--
			if depth < 0 {
				return nil, errors.New("caddy: unmatched root brace")
			}
		}
	}
	if found == -1 || depth != 0 {
		return nil, errors.New("caddy: top-level Brine import missing or root braces unmatched")
	}
	for _, snippet := range snippets {
		if importArguments[snippet] {
			return nil, errors.New("caddy: snippet shadows import argument")
		}
	}
	for i, token := range tokens {
		if i != found && strings.Contains(token.text, root) {
			return nil, errors.New("caddy: additional Brine root reference refused")
		}
	}
	argument := tokens[found]
	replacement := root + "/" + next + "/*.caddy"
	candidate := make([]byte, 0, len(main)+len(replacement))
	candidate = append(candidate, main[:argument.start]...)
	candidate = append(candidate, replacement...)
	candidate = append(candidate, main[argument.end:]...)
	return candidate, nil
}

// generations lists every retained generation in ascending order.
func (m *Manager) generations() ([]uint64, error) {
	dir, err := m.root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	numbers := []uint64{}
	for _, entry := range entries {
		if !generationName.MatchString(entry.Name()) {
			continue
		}
		n, err := generationNumber(entry.Name())
		if err != nil {
			return nil, err
		}
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil, errors.New("caddy: unsafe generation entry")
		}
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	return numbers, nil
}

func (m *Manager) nextGeneration(current uint64) (uint64, error) {
	numbers, err := m.generations()
	if err != nil {
		return 0, err
	}
	highest := slices.Max(append(numbers, current))
	if highest == ^uint64(0) {
		return 0, errors.New("caddy: generation exhausted")
	}
	return highest + 1, nil
}
func (m *Manager) write(path string, content []byte, mode os.FileMode) error {
	f, err := m.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Chmod(mode); err != nil {
		return errors.Join(err, f.Close())
	}
	return errors.Join(f.Sync(), f.Close())
}
func (m *Manager) syncDir(path string) error {
	dir, err := m.root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
func (m *Manager) point(target, temporary string, result *Result, prefix string) error {
	if err := m.root.Symlink(target, temporary); err != nil {
		return err
	}
	if err := m.step(result, prefix+"link-created"); err != nil {
		return err
	}
	if err := m.root.Rename(temporary, "current"); err != nil {
		return err
	}
	n, _ := generationNumber(target)
	result.Current = n
	result.Outcome = RecoveryRequired
	if err := m.step(result, prefix+"current-renamed"); err != nil {
		return err
	}
	if err := m.syncDir("."); err != nil {
		return err
	}
	return m.step(result, prefix+"current-synced")
}
func (m *Manager) step(result *Result, name string) error {
	result.Stage = name
	if m.checkpoint != nil {
		return m.checkpoint(name)
	}
	return nil
}
func (m *Manager) validateCandidate(ctx context.Context, candidate string, next, previous map[string]Site, timeout time.Duration, afterValidate func() error) error {
	validateCtx, cancel := context.WithTimeout(ctx, timeout)
	err := m.validator.Validate(validateCtx, candidate)
	if validateCtx.Err() != nil {
		err = errors.Join(err, validateCtx.Err())
	}
	cancel()
	if err != nil {
		return err
	}
	if afterValidate != nil {
		if err := afterValidate(); err != nil {
			return err
		}
	}
	adaptCtx, cancel := context.WithTimeout(ctx, timeout)
	adapted, err := m.validator.Adapt(adaptCtx, candidate)
	if adaptCtx.Err() != nil {
		err = errors.Join(err, adaptCtx.Err())
	}
	cancel()
	if err != nil {
		return err
	}
	return checkAdapted(adapted, next, previous)
}

func (m *Manager) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	err := m.reloader.Reload(ctx)
	if ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	return err
}
func unknown(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (errors.As(err, &timeout) && timeout.Timeout())
}

func (m *Manager) Apply(ctx context.Context, config MainConfig, expected State, change Change) (result Result, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result = Result{Outcome: Unchanged, Previous: expected.Generation, Current: expected.Generation, Stage: "preflight"}
	defer func() {
		if err != nil {
			var outcome *UnknownOutcomeError
			if !errors.As(err, &outcome) {
				err = &OperationError{Stage: result.Stage, Cause: err}
			}
			if result.Outcome == RecoveryRequired || result.Outcome == Unknown {
				m.stopped = true
			}
		}
	}()
	if m.stopped {
		return result, errors.New("caddy: manager closed or requires reconciliation")
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if !appFile.MatchString(string(change.name) + ".caddy") {
		return result, errors.New("caddy: invalid app change")
	}
	observed, files, err := m.observe()
	if err != nil {
		return result, err
	}
	result.Current = observed.Generation
	if err = compareState(observed, expected); err != nil {
		return result, err
	}
	sites, err := boundSites(expected, files)
	if err != nil {
		return result, err
	}
	next, err := m.nextGeneration(observed.Generation)
	if err != nil {
		return result, err
	}
	previous := State{Generation: observed.Generation, Files: observed.Files, Sites: maps.Clone(sites)}
	main, err := config(ctx)
	if err != nil {
		return result, err
	}
	name := gen(next)
	candidate, err := candidateRoot(main, m.path, name)
	if err != nil {
		return result, err
	}
	app := string(change.name) + ".caddy"
	if change.site.name == "" {
		if _, exists := files[app]; !exists {
			return result, errors.New("caddy: removal requires owned app file")
		}
		delete(files, app)
		delete(sites, app)
	} else {
		content, err := Render(change.site)
		if err != nil {
			return result, err
		}
		files[app] = content
		sites[app] = change.site
	}
	total := 0
	for _, content := range files {
		total += len(content)
		if len(content) > maxFileBytes || total > maxSetBytes || len(files) > 4096 {
			return result, errors.New("caddy: next generation exceeds size limit")
		}
	}
	result.Next = State{Generation: next, Files: hashFiles(files), Sites: sites}
	if err = m.root.Mkdir(name, 0700); err != nil {
		return result, err
	}
	if err = m.root.Chmod(name, 0755); err != nil {
		return result, err
	}
	if err = m.step(&result, "generation-created"); err != nil {
		return result, err
	}
	names := slices.Sorted(maps.Keys(files))
	for _, file := range names {
		if err = m.write(name+"/"+file, files[file], 0644); err != nil {
			return result, err
		}
		if err = m.step(&result, "file-written"); err != nil {
			return result, err
		}
	}
	if err = m.syncDir(name); err != nil {
		return result, err
	}
	if err = m.syncDir("."); err != nil {
		return result, err
	}
	if err = m.step(&result, "generation-synced"); err != nil {
		return result, err
	}
	rootCandidate := candidateName(name)
	if err = m.write(rootCandidate, candidate, 0600); err != nil {
		return result, err
	}
	if err = m.syncDir("."); err != nil {
		return result, err
	}
	if err = m.step(&result, "candidate-written"); err != nil {
		return result, err
	}
	result.Stage = "validate"
	err = m.validateCandidate(ctx, filepath.Join(m.path, rootCandidate), sites, expected.Sites, commandTimeout, func() error {
		if err := m.step(&result, "validated"); err != nil {
			return err
		}
		result.Stage = "adapt"
		return nil
	})
	if err != nil {
		return result, err
	}
	if err = m.step(&result, "adapted"); err != nil {
		return result, err
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	disk := evidence{config: config, main: main, generations: []State{previous, result.Next}}
	if err = m.verify(ctx, disk, previous.Generation); err != nil {
		return result, err
	}
	if err = m.point(name, ".current-"+name, &result, ""); err != nil {
		return result, err
	}
	if err = m.verify(ctx, disk, next); err != nil {
		// Nothing was reloaded, so with current back nothing has changed.
		undoErr := m.undo(next, previous.Generation, &result)
		if undoErr == nil {
			result.Outcome = Unchanged
		}
		return result, errors.Join(err, undoErr)
	}
	result.Stage = "reload"
	if err = m.reload(ctx); err != nil {
		if unknown(err) {
			result.Outcome = Unknown
			return result, &UnknownOutcomeError{Stage: result.Stage, Cause: err}
		}
		reloadErr := err
		// Each command keeps its own timeout, so the fallback stays bounded.
		if err = m.fallBack(context.WithoutCancel(ctx), rollbackPurpose, disk, result.Next, previous, &result); err != nil {
			err = errors.Join(reloadErr, err)
			if result.Stage == rollbackPurpose+"-validate" {
				// Never leave current on a generation that Caddy failed to load.
				err = errors.Join(err, m.undo(next, previous.Generation, &result))
			}
			return result, err
		}
		result.Outcome = RolledBack
		return result, reloadErr
	}
	// A withdrawn route is gone whichever version of the other files Caddy loaded.
	if change.site.name != "" {
		result.Stage = "confirm"
		if err = m.verify(context.WithoutCancel(ctx), disk, next); err != nil {
			return result, err
		}
	}
	result.Outcome = Applied
	if err = m.step(&result, "reloaded"); err != nil {
		return result, err
	}
	if err = m.prune(observed.Generation, next); err != nil {
		return result, err
	}
	err = m.step(&result, "pruned")
	return result, err
}

// undo points current back from a generation that was never served. It leaves a
// pointer that somebody moved elsewhere alone.
func (m *Manager) undo(from, to uint64, result *Result) error {
	n, err := m.selected()
	if err != nil {
		return err
	}
	if n != from {
		return errors.New("caddy: generation drift")
	}
	stage := result.Stage
	err = m.point(gen(to), ".undo-"+gen(from), result, "undo-")
	if err == nil {
		result.Stage = stage
	}
	return err
}

func (m *Manager) prune(previous, current uint64) error {
	dir, err := m.root.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	for _, entry := range entries {
		// An interrupted check leaves its private candidate behind.
		if entry.Type().IsRegular() && privateCandidate.MatchString(entry.Name()) {
			if err := m.root.Remove(entry.Name()); err != nil {
				return err
			}
			continue
		}
		n, err := generationNumber(entry.Name())
		if err != nil || n == previous || n == current || n > current {
			continue
		}
		files, err := m.readGeneration(entry.Name())
		if err != nil {
			return err
		}
		for _, file := range slices.Sorted(maps.Keys(files)) {
			if err := m.root.Remove(entry.Name() + "/" + file); err != nil {
				return err
			}
		}
		if err := m.root.Remove(entry.Name()); err != nil {
			return err
		}
		candidate := candidateName(entry.Name())
		if info, err := m.root.Lstat(candidate); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("caddy: unsafe candidate entry")
			}
			if err := m.root.Remove(candidate); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return m.syncDir(".")
}

// fallBack validates previous as a complete candidate and makes it current
// again. A changed file refuses before current moves. Any later error leaves the
// served generation uncertain.
func (m *Manager) fallBack(ctx context.Context, purpose string, disk evidence, installed, previous State, result *Result) error {
	result.Stage = purpose + "-validate"
	if err := m.validateFresh(ctx, purpose, disk.main, previous.Generation, previous.Sites, installed.Sites); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.verify(ctx, disk, result.Current); err != nil {
		return err
	}
	result.Outcome = RecoveryRequired
	if result.Current != previous.Generation {
		link := "." + purpose + "-" + gen(installed.Generation)
		// An interrupted attempt leaves this link behind. It was never current.
		if err := m.root.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := m.point(gen(previous.Generation), link, result, purpose+"-"); err != nil {
			return err
		}
	}
	if err := m.verify(ctx, disk, previous.Generation); err != nil {
		return err
	}
	result.Stage = purpose + "-reload"
	if err := m.reload(ctx); err != nil {
		if !unknown(err) {
			return err
		}
		result.Outcome = Unknown
		return &UnknownOutcomeError{Stage: result.Stage, Cause: err}
	}
	result.Stage = purpose + "-confirm"
	return m.verify(context.WithoutCancel(ctx), disk, previous.Generation)
}

// Restore validates a retained generation and points current back to it. Both
// installed and retained bytes must still match journaled hashes, even when
// current already selects the retained generation. The main config must be the
// one the installed generation was published with. It may differ from the one
// the retained generation was published with. A failed or interrupted
// publication stops this handle; only reconciliation may continue.
func (m *Manager) Restore(ctx context.Context, config MainConfig, installed, previous State) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if installed.Files == nil || previous.Files == nil {
		return errors.New("caddy: recorded restore generations required")
	}
	if m.stopped {
		return errors.New("caddy: manager closed or requires reconciliation")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	observed, _, err := m.observe()
	if err != nil {
		return err
	}
	if compareState(observed, previous) != nil {
		if err = compareState(observed, installed); err != nil {
			return err
		}
	}
	files, err := m.readGeneration(gen(previous.Generation))
	if err != nil {
		return err
	}
	if !maps.Equal(hashFiles(files), previous.Files) {
		return errors.New("caddy: retained generation drift")
	}
	sites, err := boundSites(previous, files)
	if err != nil {
		return err
	}
	main, err := config(ctx)
	if err != nil {
		return err
	}
	if err = m.checkPublishedRoot(main, installed.Generation); err != nil {
		return err
	}
	previous.Sites = sites
	disk := evidence{config: config, main: main, generations: []State{installed, previous}}
	result := Result{Outcome: Unchanged, Current: observed.Generation}
	err = m.fallBack(ctx, restorePurpose, disk, installed, previous, &result)
	m.stopped = err != nil && result.Outcome != Unchanged
	return err
}

// Interrupted finds the two generations that Restore needs when a publication of
// site or its restore did not finish. committed holds the routes before that
// publication. It only reads. Changed files, a missing generation or an edited
// main config refuse.
func (m *Manager) Interrupted(ctx context.Context, config MainConfig, committed State, site Site) (installed, previous State, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return installed, previous, errors.New("caddy: reopen manager before reconciliation")
	}
	content, err := Render(site)
	if err != nil {
		return installed, previous, err
	}
	numbers, err := m.generations()
	if err != nil {
		return installed, previous, err
	}
	if len(numbers) < 2 {
		return installed, previous, errors.New("caddy: interrupted generations required")
	}
	app, newest := string(site.name)+".caddy", numbers[len(numbers)-1]
	installed = State{Generation: newest, Files: maps.Clone(committed.Files), Sites: maps.Clone(committed.Sites)}
	maps.Copy(installed.Files, hashFiles(map[string][]byte{app: content}))
	installed.Sites[app] = site
	if !m.holds(newest, installed.Files) {
		return installed, previous, errors.New("caddy: published generation drift")
	}
	main, err := config(ctx)
	if err != nil {
		return installed, previous, err
	}
	if err = m.checkPublishedRoot(main, newest); err != nil {
		return installed, previous, err
	}
	current, err := m.selected()
	if err != nil {
		return installed, previous, err
	}
	// current is on the published generation or already back on the previous one.
	for _, n := range slices.Backward(numbers[:len(numbers)-1]) {
		if (current == newest || current == n) && m.holds(n, committed.Files) {
			previous = State{Generation: n, Files: committed.Files, Sites: committed.Sites}
			return installed, previous, nil
		}
	}
	return installed, previous, errors.New("caddy: no retained generation holds the committed routes")
}

func (m *Manager) holds(generation uint64, hashes map[string]string) bool {
	files, err := m.readGeneration(gen(generation))
	return err == nil && maps.Equal(hashFiles(files), hashes)
}

// checkPublishedRoot proves that the main config still holds the bytes that the
// installed generation was validated and published with. Its saved candidate is
// the only record of them, so a missing or different candidate refuses. Only this
// first comparison reads the candidate. From then on the main config itself is
// compared with the bytes that matched, so a candidate removed later is harmless.
func (m *Manager) checkPublishedRoot(main []byte, installed uint64) error {
	want, err := candidateRoot(main, m.path, gen(installed))
	if err != nil {
		return err
	}
	name := candidateName(gen(installed))
	info, err := m.root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
		return errRootChanged
	}
	published, err := m.root.ReadFile(name)
	if err != nil {
		return err
	}
	if !bytes.Equal(published, want) {
		return errRootChanged
	}
	return nil
}

// validateFresh validates a generation that already exists on disk against the
// current main config. The private candidate lives only for this check.
func (m *Manager) validateFresh(ctx context.Context, purpose string, main []byte, generation uint64, next, previous map[string]Site) error {
	candidate, err := candidateRoot(main, m.path, gen(generation))
	if err != nil {
		return err
	}
	name := purpose + "-" + gen(generation) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".caddy"
	if err := m.write(name, candidate, 0600); err != nil {
		return err
	}
	// A leftover private copy is never read again and pruning removes it.
	defer func() { _ = m.root.Remove(name) }()
	return m.validateCandidate(ctx, filepath.Join(m.path, name), next, previous, commandTimeout, nil)
}

// SettleWithdrawal is forward reconciliation, not proof of a previous reload.
// After exact disk read-back it validates the complete candidate again and makes
// a fresh reload-only request. No unit is stopped until this request succeeds.
func (m *Manager) SettleWithdrawal(ctx context.Context, config MainConfig, before, observed State, app spec.Name) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return errors.New("caddy: reopen manager before reconciliation")
	}
	file := string(app) + ".caddy"
	if !appFile.MatchString(file) || before.Files[file] == "" || observed.Generation <= before.Generation {
		return errors.New("caddy: invalid withdrawal evidence")
	}
	wanted := maps.Clone(before.Files)
	delete(wanted, file)
	if !maps.Equal(wanted, observed.Files) {
		return errors.New("caddy: withdrawal drift")
	}
	actual, files, err := m.observe()
	if err != nil {
		return err
	}
	if err = compareState(actual, observed); err != nil {
		return err
	}
	candidateState := State{Generation: observed.Generation, Files: wanted, Sites: maps.Clone(before.Sites)}
	delete(candidateState.Sites, file)
	sites, err := boundSites(candidateState, files)
	if err != nil {
		return err
	}
	main, err := config(ctx)
	if err != nil {
		return err
	}
	if err = m.validateFresh(ctx, reconcilePurpose, main, observed.Generation, sites, before.Sites); err != nil {
		return err
	}
	if err = m.syncDir(gen(observed.Generation)); err != nil {
		return err
	}
	if err = m.syncDir("."); err != nil {
		return err
	}
	disk := evidence{config: config, main: main, generations: []State{observed}}
	if err = m.verify(ctx, disk, observed.Generation); err != nil {
		return err
	}
	if err = m.reload(ctx); err != nil {
		if unknown(err) {
			m.stopped = true
			return &UnknownOutcomeError{Stage: "settle-withdrawal", Cause: err}
		}
		return err
	}
	return nil
}
