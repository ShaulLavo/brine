package hostupgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/buildsource"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

// DefaultDrainTimeout bounds the wait for running workers, readers and
// launches to release their shared admission leases.
const DefaultDrainTimeout = 10 * time.Minute

// Fixed refusal reasons returned in UpgradeDiagnostics.Reason at StepStage.
const (
	ReasonDowngrade                 = "downgrade"
	ReasonInstalledVersionUnknown   = "installed_version_unknown"
	ReasonSameVersionSourceMismatch = "same_version_source_mismatch"
)

// Paths are the fixed host locations an upgrade touches.
type Paths struct {
	// Binary is the installed executable at the forced command's fixed path.
	Binary string
	// Dir is root-owned: upgrade.json, stage/ and rollback/.
	Dir string
	// StateDir is the runner's control store directory.
	StateDir string
}

func (p Paths) record() string     { return filepath.Join(p.Dir, "upgrade.json") }
func (p Paths) rollback() string   { return filepath.Join(p.Dir, "rollback") }
func (p Paths) prevBinary() string { return filepath.Join(p.rollback(), "brine.prev") }
func (p Paths) prevStore() string  { return filepath.Join(p.rollback(), "control.db.prev") }
func (p Paths) liveStore() string  { return filepath.Join(p.StateDir, "control.db") }
func (p Paths) stagedStore() string {
	return filepath.Join(p.StateDir, store.UpgradeStageName)
}

// StageDir holds the uploaded binaries. Each upload attempt writes its own
// fresh file there. Its updater removes it on exit, and the next updater that
// takes the enrollment lock removes any a killed attempt left.
func (p Paths) StageDir() string { return filepath.Join(p.Dir, "stage") }

// stagedName is the name mktemp gives an upload: brine. and random letters.
var stagedName = regexp.MustCompile(`^brine\.[A-Za-z0-9]{8,}$`)

// IsStaged reports whether path is one upload attempt's file in StageDir.
func (p Paths) IsStaged(path string) bool {
	return filepath.Dir(path) == p.StageDir() && stagedName.MatchString(filepath.Base(path))
}

// Lease is the exclusive admission lease the updater holds from the drain
// until it reopens admission.
type Lease interface {
	io.Closer
	// File is the locked description the staging child inherits.
	File() *os.File
}

// Host performs the steps that need other identities or processes.
type Host interface {
	// LockEnrollment excludes enrollment, undo and other upgrades.
	LockEnrollment(context.Context) (io.Closer, error)
	AdmissionOpen(context.Context) (bool, error)
	SetAdmission(ctx context.Context, open bool) error
	// Drain takes the exclusive admission flock, waiting until ctx ends.
	Drain(context.Context) (Lease, error)
	// StageStore runs binary as the runner to stage the migrated store and
	// hands it lease as descriptor 3. The child refuses unless that
	// descriptor holds the exclusive admission lease and admission is
	// closed. It returns *store.UnfinishedError when operations are not
	// settled.
	StageStore(ctx context.Context, binary string, lease *os.File) error
	// CheckStore runs the installed binary's open-time store check as the runner.
	CheckStore(context.Context) error
	// Ping and FollowUp send a request to the installed binary as the
	// runner through the forced command's dispatch entry point.
	Ping(context.Context) (dispatch.PingData, error)
	FollowUp(ctx context.Context, source string) error
	// Runner returns the runner's uid and gid; Owner is root's.
	Runner() (uid, gid int, err error)
	Owner() (uid, gid int)
}

// Request describes the binary that drives this upgrade: this attempt's
// running staged executable, its expected SHA-256, its source identity, and
// whether the client downloaded it from a tagged release.
type Request struct {
	Staged      string
	Build       string
	Source      string
	FromRelease bool
}

// Outcome reports a finished upgrade.
type Outcome struct {
	Source  string `json:"source"`
	Build   string `json:"build"`
	Changed bool   `json:"changed"`
}

// Engine runs one upgrade. Crash, when set, is called at each named point so
// tests can kill the process there; Fault, when set, can fail a named point.
type Engine struct {
	Paths        Paths
	Host         Host
	DrainTimeout time.Duration
	Crash        func(point string)
	Fault        func(point string) error
	drain        Lease
}

func (e *Engine) crash(point string) {
	if e.Crash != nil {
		e.Crash(point)
	}
}

func (e *Engine) fault(point string) error {
	if e.Fault != nil {
		return e.Fault(point)
	}
	return nil
}

// Run finishes or rolls back a recorded upgrade if one exists; otherwise it
// upgrades to the request's binary.
func (e *Engine) Run(ctx context.Context, req Request) (Outcome, error) {
	if !e.Paths.IsStaged(req.Staged) {
		return Outcome{}, result.UpgradeError(result.UpgradeRefused, errors.New("host upgrade runs only from a staged upload"), result.UpgradeDiagnostics{Step: StepStage})
	}
	// Only this attempt's own upload is removed; a concurrent attempt that
	// loses the enrollment lock never touches the running one's file.
	defer func() { _ = removeFile(req.Staged) }()
	lock, err := e.Host.LockEnrollment(ctx)
	if err != nil {
		return Outcome{}, result.UpgradeError(result.Conflict, err, result.UpgradeDiagnostics{Step: StepFence})
	}
	defer func() { _ = lock.Close() }()
	e.collectStage(req.Staged)
	record, found, err := readRecord(e.Paths.record())
	if err != nil {
		return Outcome{}, result.UpgradeError(result.RecoveryRequired, err, result.UpgradeDiagnostics{Step: StepFence})
	}
	if found {
		return e.resume(ctx, record)
	}
	return e.upgrade(ctx, req)
}

// resume acts on a record found on disk. The record may be visible only
// because its file is in the page cache: an earlier attempt can have failed
// to sync the directory, then died. Rewriting it durably first means no later
// crash can bring back an older record after admission reopened.
// collectStage removes every upload but this attempt's. A second attempt
// that cannot take the enrollment lock exits at once, so under the lock each
// other file is an upload a killed attempt left, or one still arriving. The
// latter's attempt then fails its checksum or hash check before it changes
// anything. Collection is best effort: a file left here only costs space.
func (e *Engine) collectStage(keep string) {
	entries, err := os.ReadDir(e.Paths.StageDir())
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(e.Paths.StageDir(), entry.Name())
		if path != keep && e.Paths.IsStaged(path) {
			_ = removeFile(path)
		}
	}
}

func (e *Engine) resume(ctx context.Context, r Record) (Outcome, error) {
	if err := e.journal(r); err != nil {
		return Outcome{}, unknownRecord(StepFence, err)
	}
	e.crash("settled")
	switch r.State {
	case Publishing:
		// The marker is still closed; draining again keeps any brief
		// shared lock out while the files are restored.
		if err := e.fence(ctx); err != nil {
			return Outcome{}, result.UpgradeError(result.RecoveryRequired, err, result.UpgradeDiagnostics{Step: StepRollback})
		}
		defer func() { _ = e.release() }()
		return Outcome{}, e.rollback(ctx, r, StepInterrupted)
	case RolledBack:
		return Outcome{}, e.finishRollback(ctx, r)
	default:
		return e.resumeCommitted(ctx, r)
	}
}

func (e *Engine) resumeCommitted(ctx context.Context, r Record) (Outcome, error) {
	open, err := e.Host.AdmissionOpen(ctx)
	if err != nil {
		return Outcome{}, result.UpgradeError(result.UpgradeUnverified, err, result.UpgradeDiagnostics{Step: StepVerify})
	}
	if open {
		return e.finish(ctx, r)
	}
	// Admission is still closed since the commit. Prove the published pair
	// again before anything is admitted to it.
	if err := e.verify(ctx, r); err != nil {
		return Outcome{}, result.UpgradeError(result.UpgradeUnverified, err, result.UpgradeDiagnostics{Step: StepVerify})
	}
	return e.finish(ctx, r)
}

func (e *Engine) upgrade(ctx context.Context, req Request) (Outcome, error) {
	refuse := func(step string, err error) (Outcome, error) {
		return Outcome{}, result.UpgradeError(result.UpgradeRefused, err, result.UpgradeDiagnostics{Step: step})
	}
	if req.Source == "" || !hashPattern.MatchString(req.Build) {
		return refuse(StepStage, errors.New("the staged binary claims no clean source"))
	}
	if staged, err := buildsource.FileSHA256(req.Staged); err != nil || staged != req.Build {
		return refuse(StepStage, errors.Join(errors.New("staged binary hash mismatch"), err))
	}
	installed, err := buildsource.FileSHA256(e.Paths.Binary)
	if err != nil {
		return refuse(StepStage, err)
	}
	if installed == req.Build {
		return e.alreadyCurrent(ctx, req)
	}
	if err := e.refuseDowngrade(ctx, req); err != nil {
		return Outcome{}, err
	}
	if err := e.fence(ctx); err != nil {
		return refuse(StepFence, errors.Join(err, e.reopen(ctx)))
	}
	defer func() { _ = e.release() }()
	e.crash("fenced")
	record, err := e.stage(ctx, req, installed)
	if err != nil {
		return Outcome{}, e.discard(ctx, err)
	}
	e.crash("staged")
	if err := e.journal(record); err != nil {
		return Outcome{}, unknownRecord(StepBackup, err)
	}
	e.crash("publishing")
	if err := e.publish(req); err != nil {
		return Outcome{}, e.rollback(ctx, record, StepPublish)
	}
	if err := e.verify(ctx, record); err != nil {
		return Outcome{}, e.rollback(ctx, record, StepVerify)
	}
	e.crash("verified")
	record.State = Committed
	if err := e.journal(record); err != nil {
		return Outcome{}, unknownRecord(StepVerify, err)
	}
	e.crash("committed")
	return e.finish(ctx, record)
}

// journal writes upgrade.json durably. After an error the disk may hold the
// old or the new record, so nothing may act on either one's assumption.
func (e *Engine) journal(r Record) error {
	if err := replaceRecord(e.Paths.record(), r); err != nil {
		return err
	}
	if err := e.fault("journal_renamed:" + string(r.State)); err != nil {
		return err
	}
	return syncDir(e.Paths.Dir)
}

// unknownRecord reports a record write whose outcome is unknown. Admission
// stays closed and every backup and staged file is kept, so a rerun under the
// enrollment lock reconciles from whichever record the disk holds: none
// restarts the upgrade, publishing rolls both files back, and committed
// finishes. No rollback starts here, since a committed record may already be
// durable.
func unknownRecord(step string, err error) error {
	return result.UpgradeError(result.RecoveryRequired, errors.Join(errors.New("upgrade record state unknown; run brine upgrade again to reconcile"), err), result.UpgradeDiagnostics{Step: step})
}

// refuseDowngrade refuses a staged binary that would move a host backwards.
// On the default release path (FromRelease), pre-upgrade ping must answer with
// a parseable version, staged must not be older than installed, and an equal
// version with a missing or differing source is refused so a release never
// overwrites a newer local build of the same version. On the explicit
// --host-binary path (FromRelease == false), an unresponsive or non-release
// host binary can still be repaired, and a same-version test build can be
// replaced deliberately.
func refuseStageReason(reason string, cause error) error {
	return result.UpgradeError(result.UpgradeRefused, cause, result.UpgradeDiagnostics{Step: StepStage, Reason: reason})
}

func (e *Engine) refuseDowngrade(ctx context.Context, req Request) error {
	ping, pingErr := e.Host.Ping(ctx)
	if pingErr != nil && req.FromRelease {
		return refuseStageReason(ReasonInstalledVersionUnknown, fmt.Errorf("cannot verify installed version before release upgrade: %w", pingErr))
	}
	if pingErr == nil {
		return checkStagedVersion(req, ping)
	}
	return nil
}

func checkStagedVersion(req Request, ping dispatch.PingData) error {
	stagedRaw, _, _ := strings.Cut(req.Source, "+")
	staged, stagedOK := parseRelease(stagedRaw)
	installed, installedOK := parseRelease(ping.ServerVersion)
	if (!stagedOK || !installedOK) && req.FromRelease {
		return refuseStageReason(ReasonInstalledVersionUnknown, fmt.Errorf("cannot compare staged release %q with installed version %q", stagedRaw, ping.ServerVersion))
	}
	if !stagedOK || !installedOK {
		return nil
	}
	cmp := compareRelease(staged, installed)
	if cmp < 0 {
		return refuseStageReason(ReasonDowngrade, fmt.Errorf("the staged release %s is older than the installed %s", stagedRaw, ping.ServerVersion))
	}
	if cmp == 0 && req.FromRelease && (ping.Source == nil || *ping.Source != req.Source) {
		return refuseStageReason(ReasonSameVersionSourceMismatch, fmt.Errorf("installed host already runs version %s from another build; pass --host-binary to replace it", ping.ServerVersion))
	}
	return nil
}

type releaseVersion struct {
	parts [3]int
	dev   bool
}

// compareRelease orders MAJOR.MINOR.PATCH[-dev] versions. A -dev pre-release
// sorts before its matching release (0.1.76-dev < 0.1.76 < 0.1.78).
func compareRelease(a, b releaseVersion) int {
	if cmp := slices.Compare(a.parts[:], b.parts[:]); cmp != 0 {
		return cmp
	}
	if a.dev == b.dev {
		return 0
	}
	if a.dev {
		return -1
	}
	return 1
}

func parseRelease(v string) (releaseVersion, bool) {
	base, dev := strings.CutSuffix(v, "-dev")
	parts := strings.Split(base, ".")
	if len(parts) != 3 {
		return releaseVersion{}, false
	}
	var version releaseVersion
	version.dev = dev
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return releaseVersion{}, false
		}
		version.parts[i] = n
	}
	return version, true
}

// alreadyCurrent covers a rerun after success and a kill before publishing,
// which may have left admission closed.
func (e *Engine) alreadyCurrent(ctx context.Context, req Request) (Outcome, error) {
	if err := e.reopen(ctx); err != nil {
		return Outcome{}, result.UpgradeError(result.UpgradeUnverified, err, result.UpgradeDiagnostics{Step: StepReopen})
	}
	return Outcome{Source: req.Source, Build: req.Build}, nil
}

// fence closes the marker, then waits for every shared lease to drain.
func (e *Engine) fence(ctx context.Context) error {
	if err := e.Host.SetAdmission(ctx, false); err != nil {
		return err
	}
	return e.drainLeases(ctx)
}

// drainLeases takes the exclusive flock once every other holder releases it.
func (e *Engine) drainLeases(ctx context.Context) error {
	timeout := e.DrainTimeout
	if timeout == 0 {
		timeout = DefaultDrainTimeout
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	drain, err := e.Host.Drain(drainCtx)
	if err != nil {
		return err
	}
	e.drain = drain
	return nil
}

// reopen opens the marker and then releases the exclusive flock, so new
// leases see an open marker.
func (e *Engine) reopen(ctx context.Context) error {
	return errors.Join(e.Host.SetAdmission(ctx, true), e.release())
}

func (e *Engine) release() error {
	if e.drain == nil {
		return nil
	}
	drain := e.drain
	e.drain = nil
	return drain.Close()
}

type stepFailure struct {
	step string
	err  error
}

func (f *stepFailure) Error() string { return f.step + ": " + f.err.Error() }
func (f *stepFailure) Unwrap() error { return f.err }

func stepError(step string, err error) error { return &stepFailure{step: step, err: err} }

// stage migrates a copy of the store and makes both rollback sources durable.
// Nothing live changes here: the live store is only checkpointed.
func (e *Engine) stage(ctx context.Context, req Request, installed string) (Record, error) {
	// The child inherits this updater's locked description, so the lease is
	// never released while a stage runs. A stage left running by a killed
	// updater keeps it, and a retry cannot drain until that stage exits.
	if err := e.Host.StageStore(ctx, req.Staged, e.drain.File()); err != nil {
		return Record{}, stepError(StepStage, err)
	}
	record := Record{Version: 1, State: Publishing, Source: req.Source, Build: req.Build, PreviousBuild: installed}
	if err := os.MkdirAll(e.Paths.rollback(), 0700); err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	// Make the upgrade directory's own entry and rollback/ durable before
	// any record names them.
	if err := errors.Join(syncDir(filepath.Dir(e.Paths.Dir)), syncDir(e.Paths.Dir)); err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	rootUID, rootGID := e.Host.Owner()
	if err := copySynced(e.Paths.Binary, e.Paths.prevBinary(), 0700, rootUID, rootGID); err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	if err := copySynced(e.Paths.liveStore(), e.Paths.prevStore(), 0600, rootUID, rootGID); err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	if err := syncDir(e.Paths.rollback()); err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	prevBinary, err := buildsource.FileSHA256(e.Paths.prevBinary())
	if err != nil || prevBinary != installed {
		return Record{}, stepError(StepBackup, errors.Join(errors.New("binary backup differs"), err))
	}
	record.PreviousStore, err = buildsource.FileSHA256(e.Paths.prevStore())
	if err != nil {
		return Record{}, stepError(StepBackup, err)
	}
	return record, nil
}

// discard reopens after a failure before anything live changed.
func (e *Engine) discard(ctx context.Context, err error) error {
	reopen := e.reopen(ctx)
	_ = removeFile(e.Paths.stagedStore())
	_ = os.RemoveAll(e.Paths.rollback())
	diagnostics := result.UpgradeDiagnostics{Step: StepStage}
	var failure *stepFailure
	if errors.As(err, &failure) {
		diagnostics.Step = failure.step
	}
	var unfinished *store.UnfinishedError
	if errors.As(err, &unfinished) {
		diagnostics.Step = StepFence
		diagnostics.Operations = unfinished.Operations
	}
	return result.UpgradeError(result.UpgradeRefused, errors.Join(err, reopen), diagnostics)
}

// publish renames the staged binary and the migrated store into place. A
// recovery from Publishing restores both, so the renames are not journalled.
func (e *Engine) publish(req Request) error {
	uid, _, err := e.Host.Runner()
	if err != nil {
		return err
	}
	rootUID, rootGID := e.Host.Owner()
	if err := copySynced(req.Staged, e.Paths.Binary, 0755, rootUID, rootGID); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(e.Paths.Binary)); err != nil {
		return err
	}
	e.crash("binary_published")
	if !ownedRegular(e.Paths.stagedStore(), uid) {
		return errors.New("staged store is not the runner's regular file")
	}
	if err := e.replaceStore(e.Paths.stagedStore()); err != nil {
		return err
	}
	e.crash("store_published")
	return nil
}

// replaceStore renames a store file over control.db after removing the old
// store's WAL and shared-memory files. Lock files keep their inodes.
func (e *Engine) replaceStore(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := removeFile(e.Paths.liveStore() + suffix); err != nil {
			return err
		}
	}
	if err := os.Rename(path, e.Paths.liveStore()); err != nil {
		return err
	}
	return syncDir(e.Paths.StateDir)
}

func (e *Engine) verify(ctx context.Context, r Record) error {
	if verifyFault {
		return errors.New("verify fault built in with the upgradefault tag")
	}
	if err := e.Host.CheckStore(ctx); err != nil {
		return err
	}
	ping, err := e.Host.Ping(ctx)
	if err != nil {
		return err
	}
	if ping.Source == nil || *ping.Source != r.Source || ping.Build == nil || *ping.Build != r.Build {
		return errors.New("installed binary does not report the staged source and build")
	}
	return nil
}

// finish reopens admission after a commit and runs the store-backed read.
// From Committed on nothing is rolled back.
func (e *Engine) finish(ctx context.Context, r Record) (Outcome, error) {
	unverified := func(step string, err error) (Outcome, error) {
		return Outcome{}, result.UpgradeError(result.UpgradeUnverified, err, result.UpgradeDiagnostics{Step: step})
	}
	if err := e.reopen(ctx); err != nil {
		return unverified(StepReopen, err)
	}
	e.crash("reopened")
	if err := e.Host.FollowUp(ctx, r.Source); err != nil {
		return unverified(StepFollowUp, err)
	}
	if err := e.cleanup(); err != nil {
		return unverified(StepFollowUp, err)
	}
	return Outcome{Source: r.Source, Build: r.Build, Changed: true}, nil
}

// rollback restores both files from the durable copies, proves the restored
// binary answers, records RolledBack and only then reopens admission.
func (e *Engine) rollback(ctx context.Context, r Record, step string) error {
	stuck := func(err error) error {
		return result.UpgradeError(result.RecoveryRequired, err, result.UpgradeDiagnostics{Step: StepRollback})
	}
	if err := e.restore(r); err != nil {
		return stuck(err)
	}
	ping, err := e.Host.Ping(ctx)
	if err != nil {
		return stuck(err)
	}
	if ping.Build != nil && *ping.Build != r.PreviousBuild {
		return stuck(errors.New("restored binary reports another build"))
	}
	r.State, r.Step = RolledBack, step
	if err := e.journal(r); err != nil {
		return stuck(err)
	}
	e.crash("rolled_back")
	return e.finishRollback(ctx, r)
}

func (e *Engine) restore(r Record) error {
	uid, gid, err := e.Host.Runner()
	if err != nil {
		return err
	}
	rootUID, rootGID := e.Host.Owner()
	if err := copySynced(e.Paths.prevBinary(), e.Paths.Binary, 0755, rootUID, rootGID); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(e.Paths.Binary)); err != nil {
		return err
	}
	e.crash("binary_restored")
	if restored, err := buildsource.FileSHA256(e.Paths.Binary); err != nil || restored != r.PreviousBuild {
		return errors.Join(errors.New("restored binary hash mismatch"), err)
	}
	restoring := filepath.Join(e.Paths.StateDir, ".control.db.restore")
	if err := copySynced(e.Paths.prevStore(), restoring, 0600, uid, gid); err != nil {
		return err
	}
	if restored, err := buildsource.FileSHA256(restoring); err != nil || restored != r.PreviousStore {
		return errors.Join(errors.New("restored store hash mismatch"), err)
	}
	if err := e.replaceStore(restoring); err != nil {
		return err
	}
	e.crash("store_restored")
	return removeFile(e.Paths.stagedStore())
}

// finishRollback never touches the binary or store: a retry that finds
// RolledBack only reopens admission, so writes made after the first reopen
// survive.
func (e *Engine) finishRollback(ctx context.Context, r Record) error {
	if err := e.reopen(ctx); err != nil {
		return result.UpgradeError(result.RecoveryRequired, err, result.UpgradeDiagnostics{Step: StepReopen})
	}
	e.crash("rollback_reopened")
	cleanup := e.cleanup()
	return result.UpgradeError(result.UpgradeRolledBack, cleanup, result.UpgradeDiagnostics{Step: r.Step})
}

// cleanup deletes the record last so the backups outlive it.
func (e *Engine) cleanup() error {
	if err := os.RemoveAll(e.Paths.rollback()); err != nil {
		return err
	}
	if err := removeFile(e.Paths.record()); err != nil {
		return err
	}
	return syncDir(e.Paths.Dir)
}
