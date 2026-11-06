//go:build linux

package store

import (
	"context"
	"testing"
)

func TestDropSchemaExists(t *testing.T) {
	s := openTest(t)
	for _, name := range []string{"drop_names", "drop_incarnations", "drop_plans", "drop_uploads", "drop_reservations", "drop_grants", "drop_gateway_heads"} {
		var count int
		if err := s.db.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count); err != nil || count != 1 {
			t.Fatalf("missing durable table %s: %d %v", name, count, err)
		}
	}
}
