//go:build !linux

package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

func openState(context.Context, string, stateMode) (*gatedStore, error) {
	return nil, admission.ErrUnavailable
}
func openPassiveState(context.Context, string) (passiveControlStore, error) {
	return nil, admission.ErrUnavailable
}
func readControlInventory(context.Context, string) (target.ControlInventory, error) {
	return target.ControlInventory{}, admission.ErrUnavailable
}
func UDPGrantHeld(context.Context, string) (bool, error) { return false, admission.ErrUnavailable }

func InitializeStore(context.Context, bool) error { return admission.ErrUnavailable }

func StageUpgradeStore(context.Context) error { return admission.ErrUnavailable }

func InspectInitializedStore(context.Context) (*store.BootstrapProof, error) {
	return nil, admission.ErrUnavailable
}

func UndoInitializedStore(context.Context, store.BootstrapProof) error {
	return admission.ErrUnavailable
}
