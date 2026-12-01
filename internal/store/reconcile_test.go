//go:build linux

package store

import (
	"database/sql"
	"testing"

	"github.com/ShaulLavo/brine/internal/ops"
)

func seedV1TransitionEdges(t *testing.T, db *sql.DB, from ops.State, tos []ops.State) {
	t.Helper()
	for _, to := range tos {
		if _, err := db.Exec("INSERT INTO transitions VALUES(?,?)", from, to); err != nil {
			t.Fatal(err)
		}
	}
}
