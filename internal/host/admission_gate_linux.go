//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/hostupgrade"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
	"golang.org/x/sys/unix"
)

const admissionRoot = "/var/lib/brine-admission"

// emptyControlStore serves passive app/index reads for a verified empty private
// state directory before store initialization, without creating or chmodding files.
type emptyControlStore struct {
	lease interface{ Close() error }
	once  sync.Once
	err   error
}

func (s *emptyControlStore) Close() error {
	s.once.Do(func() { s.err = s.lease.Close() })
	return s.err
}
func (*emptyControlStore) AppNames(context.Context) ([]string, error) { return []string{}, nil }
func (*emptyControlStore) RecentOperations(context.Context, string, int) ([]ops.OperationRecord, error) {
	return []ops.OperationRecord{}, nil
}
func (*emptyControlStore) CurrentRelease(context.Context, string) (ops.Release, error) {
	return ops.Release{}, store.ErrNotFound
}
func (*emptyControlStore) PreviousRelease(context.Context, string) (ops.Release, error) {
	return ops.Release{}, store.ErrNotFound
}
func (*emptyControlStore) ReleaseByID(context.Context, string, string) (ops.Release, error) {
	return ops.Release{}, store.ErrNotFound
}
func (*emptyControlStore) LastOperation(context.Context, string) (ops.Operation, error) {
	return ops.Operation{}, store.ErrNotFound
}
func (*emptyControlStore) LoadPlan(context.Context, string) (plan.Plan, policy.Desired, error) {
	return plan.Plan{}, policy.Desired{}, store.ErrNotFound
}
func (*emptyControlStore) LoadBrineState(_ context.Context, id target.Identity, generation uint64) (plan.BrineState, error) {
	if generation != 0 {
		return plan.BrineState{}, store.ErrConflict
	}
	return plan.BrineState{Target: id, Generation: 0, Releases: []plan.CurrentRelease{}}, nil
}
func (*emptyControlStore) UDPHistory(context.Context, string) (store.UDPHistory, error) {
	return store.UDPHistory{Endpoints: []plan.UDPEndpoint{}, Complete: true}, nil
}
func (*emptyControlStore) SavePlan(context.Context, plan.Plan, policy.Desired) (string, error) {
	return "", result.New(result.DispatchOperationRefused, nil)
}
func (*emptyControlStore) InventoryState(context.Context) (target.ControlInventory, error) {
	return target.ControlInventory{Apps: []target.ControlApp{}}, nil
}

var udpAppName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func acquireStateLease(ctx context.Context) (*admission.Lease, error) {
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		return nil, err
	}
	lease, err := directory.Acquire(ctx)
	closeErr := directory.Close()
	if err != nil || closeErr != nil {
		if lease != nil {
			closeErr = errors.Join(closeErr, lease.Close())
		}
		return nil, errors.Join(err, closeErr)
	}
	if err := runsInstalledBinary(); err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	return lease, nil
}

// executables names the file this process runs and the file the forced
// command runs now. Tests point both at files they control.
var executables = struct{ running, installed string }{"/proc/self/exe", hostupgrade.Binary}

// runsInstalledBinary refuses a dispatcher that outlived an upgrade. Its
// request passed the source check against the old build, but the updater has
// since renamed another build over the installed path and reopened admission.
// Under the lease the installed file cannot change, so a match here holds for
// every store access the lease covers.
func runsInstalledBinary() error {
	running, err := os.Stat(executables.running)
	if err != nil {
		return err
	}
	installed, err := os.Stat(executables.installed)
	if err != nil {
		return err
	}
	if !os.SameFile(running, installed) {
		return result.New(result.HostVersionMismatch, nil)
	}
	return nil
}

func openState(ctx context.Context, dir string, mode stateMode) (*gatedStore, error) {
	lease, err := acquireStateLease(ctx)
	if err != nil {
		return nil, err
	}
	return openLeasedState(ctx, dir, mode, lease)
}

func wrapStateOpenError(err error, fallback result.Code) error {
	if result.HasCode(err, result.HostVersionMismatch) {
		return err
	}
	return result.New(fallback, err)
}

func openPassiveState(ctx context.Context, dir string) (passiveControlStore, error) {
	lease, err := acquireStateLease(ctx)
	if err != nil {
		return nil, err
	}
	empty, err := store.EmptyStateDirectory(ctx, dir)
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	if empty {
		return &emptyControlStore{lease: lease}, nil
	}
	return openLeasedState(ctx, dir, stateReadOnly, lease)
}

func openLeasedState(ctx context.Context, dir string, mode stateMode, lease *admission.Lease) (*gatedStore, error) {
	var state *store.Store
	var err error
	switch mode {
	case stateMutating:
		state, err = store.OpenReadWrite(ctx, dir)
	case stateReadOnly:
		state, err = store.OpenReadOnly(ctx, dir)
	case stateSnapshot:
		state, err = store.OpenSnapshotReadOnly(ctx, dir)
	case statePreview:
		state, err = store.OpenPreviewReadOnly(ctx, dir)
	default:
		err = admission.ErrUnavailable
	}
	if err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	return &gatedStore{Store: state, lease: lease}, nil
}

func readControlInventory(ctx context.Context, dir string) (_ target.ControlInventory, err error) {
	lease, err := acquireStateLease(ctx)
	if err != nil {
		return target.ControlInventory{}, err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	empty, err := store.EmptyStateDirectory(ctx, dir)
	if err != nil {
		return target.ControlInventory{}, err
	}
	if empty {
		return target.ControlInventory{Apps: []target.ControlApp{}}, nil
	}
	state, err := openLeasedState(ctx, dir, stateReadOnly, lease)
	if err != nil {
		return target.ControlInventory{}, err
	}
	defer func() { err = errors.Join(err, state.Close()) }()
	return state.InventoryState(ctx)
}

// UDPGrantHeld is the unprivileged child called under the operator's UDP fence.
func UDPGrantHeld(ctx context.Context, app string) (_ bool, err error) {
	identity, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || os.Geteuid() == 0 || identity.Username != "brine" || identity.HomeDir != "/home/brine" || !udpAppName.MatchString(app) {
		return false, admission.ErrUnavailable
	}
	return readUDPGrantHeld(ctx, filepath.Join(identity.HomeDir, ".local/state/brine"), app)
}

func readUDPGrantHeld(ctx context.Context, dir, app string) (_ bool, err error) {
	lease, err := acquireStateLease(ctx)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	// This store reader includes the exact empty-or-mutation-lock initial case.
	return store.ReadUDPGrantHeld(ctx, dir, app)
}

// InitializeStore is a local bootstrap entry point for the enrolled runner.
func InitializeStore(ctx context.Context, check bool) error {
	dir, err := enrolledControlStateDir()
	if err != nil {
		return err
	}
	if !check {
		return store.Initialize(ctx, dir)
	}
	return store.CheckInitialized(ctx, dir)
}

// ErrUpgradeUnfenced refuses store staging without the upgrade fence.
var ErrUpgradeUnfenced = errors.New("store staging needs closed admission and the updater's exclusive admission lease")

// UpgradeLeaseFD is the descriptor on which the root updater hands the
// staging child its locked admission lease.
const UpgradeLeaseFD = 3

// StageUpgradeStore stages the migrated control store for a host upgrade. The
// root updater closes admission, drains every lease, and runs it as the runner
// with its own exclusive lease on UpgradeLeaseFD.
func StageUpgradeStore(ctx context.Context) error {
	dir, err := enrolledControlStateDir()
	if err != nil {
		return err
	}
	return stageUpgradeStore(ctx, dir, UpgradeLeaseFD)
}

// stageUpgradeStore refuses unless lease is a description of the admission
// lock that holds the exclusive lease, and admission is closed. The updater
// never releases that lease while a stage runs, so the stage it publishes was
// written under its own lease: a stage left behind by a killed updater keeps
// the inherited description, and the retry cannot take the lease until that
// stage has exited. The descriptor stays open until this process exits.
func stageUpgradeStore(ctx context.Context, dir string, lease int) error {
	directory, err := admission.OpenDirectory(admissionRoot)
	if err != nil {
		return err
	}
	if err := directory.HoldsExclusive(ctx, lease); err != nil {
		return errors.Join(ErrUpgradeUnfenced, err, directory.Close())
	}
	// Nothing this process starts may inherit the lease.
	unix.CloseOnExec(lease)
	state, err := directory.Read(ctx)
	if err = errors.Join(err, directory.Close()); err != nil {
		return err
	}
	if state.Open {
		return ErrUpgradeUnfenced
	}
	return store.StageUpgrade(ctx, dir)
}

func InspectInitializedStore(ctx context.Context) (*store.BootstrapProof, error) {
	dir, err := enrolledControlStateDir()
	if err != nil {
		return nil, err
	}
	return store.InspectInitializedStore(ctx, dir)
}

func UndoInitializedStore(ctx context.Context, proof store.BootstrapProof) error {
	dir, err := enrolledControlStateDir()
	if err != nil {
		return err
	}
	return store.RemoveInitializedStore(ctx, dir, proof)
}

func enrolledControlStateDir() (string, error) {
	uid := os.Geteuid()
	if uid == 0 {
		return "", admission.ErrUnavailable
	}
	identity, err := user.LookupId(strconv.Itoa(uid))
	if err != nil || identity.Username != "brine" || identity.HomeDir != "/home/brine" {
		return "", admission.ErrUnavailable
	}
	return filepath.Join(identity.HomeDir, ".local/state/brine"), nil
}
