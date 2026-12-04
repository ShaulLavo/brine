package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/quadlet"
)

type acceptUnits struct{}

func (acceptUnits) Validate(context.Context, quadlet.Candidate) error { return nil }

// A delivered-file cleanup failure never fails a unit removal: the store is a
// cache that nothing reads once the unit is gone. RemoveArchived shares
// removeFiles, which has no error to propagate.
func TestUnitRemovalIgnoresFileCleanupFailure(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, appfiles.Directory), 0o700); err != nil {
		t.Fatal(err)
	}
	// A non-directory app entry makes store cleanup fail.
	if err := os.WriteFile(filepath.Join(home, appfiles.Directory, "relay"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if (appfiles.Store{Home: home}).Remove(t.Context(), "relay") == nil {
		t.Fatal("fixture did not break store cleanup")
	}
	u := lazyUnits{home: home, validator: acceptUnits{}}
	hash := "sha256:" + strings.Repeat("e", 64)
	if err := u.Remove(t.Context(), "relay.container", hash); err != nil {
		t.Fatalf("removal failed on file cleanup: %v", err)
	}
}
