//go:build !linux

package host

import (
	"context"
	"github.com/ShaulLavo/brine/internal/data"
)

func runSQLiteChangeHelper(context.Context, sqliteChangeHelperInput) (data.SQLiteSchemaObservation, error) {
	return data.SQLiteSchemaObservation{}, errSQLiteStagingLimit
}
