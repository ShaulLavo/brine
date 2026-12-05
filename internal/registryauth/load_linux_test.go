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
}

// Without stored logins Podman still gets an explicit file: an empty one in
// the runner's runtime directory, so it never reads its own default auth files.
func TestPodmanGetsAnEmptyAuthFileWithoutLogins(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing", "registry-auth.json")
	empty := filepath.Join(dir, "registry-auth-empty.json")
	for _, seed := range []func(){
		func() {},
		func() { _ = os.WriteFile(empty, []byte(`{"auths":{"ghcr.io":{"auth":"cm9ib3Q6eA=="}}}`), 0o600) },
		func() { _ = os.Remove(empty); _ = os.Symlink(filepath.Join(dir, "elsewhere"), empty) },
	} {
		seed()
		file, err := podmanAuthFile(t.Context(), missing, empty)
		if err != nil || file != empty {
			t.Fatalf("Podman got %q, %v", file, err)
		}
		info, err := os.Lstat(empty)
		// #nosec G304 -- Reads the fixture file inside t.TempDir.
		raw, readErr := os.ReadFile(empty)
		if err != nil || readErr != nil || !info.Mode().IsRegular() || string(raw) != EmptyAuthFile {
			t.Fatalf("empty auth file = %q, %v %v", raw, err, readErr)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "elsewhere")); !os.IsNotExist(err) {
		t.Fatal("empty auth file followed a symlink")
	}
	if _, err := podmanAuthFile(t.Context(), missing, "relative.json"); err == nil {
		t.Fatal("relative empty auth path accepted")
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
	if file, err := podmanAuthFile(t.Context(), path, filepath.Join(t.TempDir(), "empty.json")); err == nil || file != "" {
		t.Fatalf("user-owned credential file given to Podman: %q", file)
	}
	if _, err = LoadFile(t.Context(), "relative/registry-auth.json"); err == nil {
		t.Fatal("relative path accepted")
	}
}
