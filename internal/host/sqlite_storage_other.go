//go:build !linux

package host

import (
	"context"

	"github.com/ShaulLavo/brine/internal/data"
)

func inspectSQLiteStorage(_ context.Context, _ data.SQLiteDatabaseBinding) (data.SQLiteStorageObservation, error) {
	return data.SQLiteStorageObservation{}, data.ErrInvalid
}
