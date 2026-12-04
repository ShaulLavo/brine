//go:build linux

package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/store"
)

// The proof enrollment reads from --inspect must retire the real store through --undo-proof.
func TestHostInitStoreUndoProofRetiresRealStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	proof, err := store.InspectInitializedStore(ctx, dir)
	if err != nil || proof == nil || proof.Partial {
		t.Fatalf("inspect: %+v %v", proof, err)
	}
	raw, err := store.EncodeBootstrapProof(*proof)
	if err != nil {
		t.Fatal(err)
	}
	deps := initStoreDeps(func(ctx context.Context, proof store.BootstrapProof) error {
		return store.RemoveInitializedStore(ctx, dir, proof)
	})
	if err := Execute(deps, []string{"host", "init-store", "--undo-proof", string(raw)}); err != nil {
		t.Fatalf("undo-proof %s: %v", raw, err)
	}
	after, err := store.InspectInitializedStore(ctx, dir)
	if err != nil || after != nil {
		t.Fatalf("store survived undo: %+v %v", after, err)
	}
}
