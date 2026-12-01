package host

import (
	"context"
	"errors"
	"sync"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/diagnose"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
)

type stateMode uint8

const (
	stateMutating stateMode = iota
	stateReadOnly
	stateSnapshot
	statePreview
)

// gatedStore owns both SQLite and its admission lease. The lease is released
// only after SQLite and any isolated snapshot have closed.
type gatedStore struct {
	*store.Store
	lease interface{ Close() error }
	once  sync.Once
	err   error
}

func (s *gatedStore) Close() error {
	s.once.Do(func() { s.err = errors.Join(s.Store.Close(), s.lease.Close()) })
	return s.err
}

type passiveControlStore interface {
	diagnose.OpenedStore
	apps.Store
	InventoryState(context.Context) (target.ControlInventory, error)
}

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
