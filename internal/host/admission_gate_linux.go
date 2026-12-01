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

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

const admissionRoot = "/var/lib/brine-admission"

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
	return lease, nil
}

func openState(ctx context.Context, dir string, mode stateMode) (*gatedStore, error) {
	lease, err := acquireStateLease(ctx)
	if err != nil {
		return nil, err
	}
	return openLeasedState(ctx, dir, mode, lease)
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
