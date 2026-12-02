package host

import (
	"context"
	"errors"
	"os"

	"github.com/ShaulLavo/brine/internal/admission"
	"github.com/ShaulLavo/brine/internal/reconcile"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

type controlPreview struct{ state string }

func (p controlPreview) DryRun(context.Context) (reconcile.Report, error) {
	return reconcile.Report{DryRun: true, ControlState: p.state, Outcomes: []reconcile.Outcome{}}, nil
}
func (controlPreview) Reconcile(context.Context) (reconcile.Report, error) {
	return reconcile.Report{}, result.New(result.DispatchOperationRefused, nil)
}

// openPreviewState never falls back to writable initialization or migration.
// Missing/older state is an explicit preview result, not an empty success claim.
func openPreviewState(ctx context.Context, dir string) (*Runtime, error) {
	s, err := openState(ctx, dir, statePreview)
	if err != nil {
		state, failure := previewControlState(err)
		if failure != nil {
			return nil, failure
		}

		return &Runtime{Reconciler: controlPreview{state}, close: func() error { return nil }}, nil
	}
	return &Runtime{close: s.Close, previewStore: s.Store}, nil
}

func previewControlState(err error) (string, error) {
	var schema *store.SchemaError
	switch {
	case errors.Is(err, admission.ErrUnavailable):
		return "", err
	case errors.Is(err, store.ErrPreviewUnavailable):
		return "preview_unavailable", nil
	case errors.Is(err, os.ErrNotExist):
		return "database_missing", nil
	case errors.As(err, &schema):
		return "schema_unsupported", nil
	default:
		return "", err
	}
}
