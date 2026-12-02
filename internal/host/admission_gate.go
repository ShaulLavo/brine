package host

import (
	"context"
	"errors"
	"sync"

	"github.com/ShaulLavo/brine/internal/apps"
	"github.com/ShaulLavo/brine/internal/diagnose"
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
