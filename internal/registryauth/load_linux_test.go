//go:build linux

package registryauth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMissingFileMeansAnonymous(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "registry-auth.json")
	creds, err := LoadFile(t.Context(), path)
	if err != nil || len(creds) != 0 {
		t.Fatalf("missing file = %v, %v", creds, err)
	}
	file, err := podmanAuthFile(t.Context(), path)
	if err != nil || file != "" {
		t.Fatalf("missing file gave Podman %q, %v", file, err)
	}
}

// A file the runner or another user could have planted is refused, never
// read as anonymous and never handed to Podman.
func TestUntrustedFileIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ownership checks need a non-root test user")
	}
	raw, err := Encode(map[string]Credential{"ghcr.io": {Username: "robot", Password: "secret"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "registry-auth.json")
	if err = os.WriteFile(path, raw, Mode); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadFile(t.Context(), path); err == nil {
		t.Fatal("user-owned credential file accepted")
	}
	if file, err := podmanAuthFile(t.Context(), path); err == nil || file != "" {
		t.Fatalf("user-owned credential file given to Podman: %q", file)
	}
	if _, err = LoadFile(t.Context(), "relative/registry-auth.json"); err == nil {
		t.Fatal("relative path accepted")
	}
}
