//go:build linux

package enroll

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ShaulLavo/brine/internal/registryauth"
)

// fixtureWriter writes into a private directory. Its loader skips the root
// ownership checks a test user cannot satisfy; registryauth tests own those.
func fixtureWriter(t *testing.T) (registryLoginWriter, *[]int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry-auth.json")
	owners := &[]int{}
	return registryLoginWriter{
		path: path,
		gid:  os.Getgid(),
		load: func(_ context.Context, path string) (map[string]registryauth.Credential, error) {
			// #nosec G304 -- Reads the fixture file inside t.TempDir.
			raw, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				return map[string]registryauth.Credential{}, nil
			}
			if err != nil {
				return nil, err
			}
			return registryauth.Parse(raw)
		},
		chown: func(_ *os.File, uid, gid int) error {
			*owners = append(*owners, uid, gid)
			return nil
		},
	}, owners
}

func TestRegistryLoginWriterStoresRotatesAndKeepsOtherLogins(t *testing.T) {
	w, owners := fixtureWriter(t)
	// store checks root-owned parents first, which a test directory is not.
	store := func(registry string, credential registryauth.Credential) bool {
		changed, err := w.merge(t.Context(), registry, credential)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	first := registryauth.Credential{Username: "robot", Password: loginPassword}
	if !store("ghcr.io", first) {
		t.Fatal("first login not written")
	}
	if store("ghcr.io", first) {
		t.Fatal("unchanged login rewritten")
	}
	if !store("registry.example:5000", registryauth.Credential{Username: "smoke", Password: "other"}) {
		t.Fatal("second registry not written")
	}
	rotated := registryauth.Credential{Username: "robot", Password: "rotated-token"}
	if !store("ghcr.io", rotated) {
		t.Fatal("rotation not written")
	}
	creds, err := w.load(t.Context(), w.path)
	if err != nil || len(creds) != 2 || creds["ghcr.io"] != rotated || creds["registry.example:5000"].Username != "smoke" {
		t.Fatalf("stored logins %v, %v", creds, err)
	}
	info, err := os.Lstat(w.path)
	if err != nil || info.Mode().Perm() != registryauth.Mode || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Fatalf("credential file mode %v, %v", info.Mode(), err)
	}
	// Each write stages as root:root, then hands the file to the runner's
	// group only after every byte is written.
	if len(*owners) != 12 || (*owners)[0] != 0 || (*owners)[1] != 0 || (*owners)[2] != 0 || (*owners)[3] != w.gid {
		t.Fatalf("each write must stage root-only, then chown root:runner, got %v", *owners)
	}
	entries, err := os.ReadDir(filepath.Dir(w.path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestRegistryLoginWriterRefusesUnprotectedDirectory(t *testing.T) {
	w, _ := fixtureWriter(t)
	if _, err := w.store(t.Context(), "ghcr.io", registryauth.Credential{Username: "robot", Password: loginPassword}); err == nil {
		t.Fatal("credential written under a user-owned directory")
	}
	if _, err := os.Lstat(w.path); !os.IsNotExist(err) {
		t.Fatal("credential file created")
	}
}

func TestRegistryLoginHostOperationRequiresRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root test user")
	}
	request := loginRequest()
	request.IdentityKey = make([]byte, 32)
	if _, err := RegistryLoginHostOperation(t.Context(), request); err == nil {
		t.Fatal("non-root helper accepted a login")
	}
	if string(request.Password) == loginPassword {
		t.Fatal("password not cleared")
	}
}

// A login interrupted mid-write leaves a staging copy. The next login, under
// the enrollment lock, removes it, and a crash before the copy is complete
// leaves it root-only.
func TestRegistryLoginSweepsInterruptedStaging(t *testing.T) {
	w, _ := fixtureWriter(t)
	dir := filepath.Dir(w.path)
	stale := filepath.Join(dir, registryAuthStaging+"123")
	if err := os.WriteFile(stale, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.merge(t.Context(), "ghcr.io", registryauth.Credential{Username: "robot", Password: loginPassword}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("stale staging copy survived a login")
	}
	if _, err := os.Lstat(keep); err != nil {
		t.Fatal("sweep removed an unrelated file")
	}
	if err := sweepStaging(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("sweep of a missing directory reported success")
	}
}

func TestRegistryLoginStagingStaysRootOnlyUntilComplete(t *testing.T) {
	w, _ := fixtureWriter(t)
	var staged os.FileMode
	w.chown = func(f *os.File, uid, gid int) error {
		if gid == 0 {
			return nil
		}
		// The handoff to the runner's group comes after the secret is written.
		info, err := f.Stat()
		if err != nil || info.Size() == 0 {
			t.Fatal("runner group set before the secret was written")
		}
		staged = info.Mode().Perm()
		return nil
	}
	if _, err := w.merge(t.Context(), "ghcr.io", registryauth.Credential{Username: "robot", Password: loginPassword}); err != nil {
		t.Fatal(err)
	}
	if staged != 0o600 {
		t.Fatalf("staging copy was %v while the secret was written, want 0600", staged)
	}
}

// A login that changes nothing still removes an interrupted login's staging
// copy.
func TestRegistryLoginNoOpStillSweepsStaging(t *testing.T) {
	w, _ := fixtureWriter(t)
	login := registryauth.Credential{Username: "robot", Password: loginPassword}
	if _, err := w.merge(t.Context(), "ghcr.io", login); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(filepath.Dir(w.path), registryAuthStaging+"456")
	if err := os.WriteFile(stale, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := w.merge(t.Context(), "ghcr.io", login)
	if err != nil || changed {
		t.Fatalf("repeat login = %v, %v", changed, err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("a no-op login left a staging copy behind")
	}
}
