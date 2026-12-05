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
	if len(*owners) != 6 || (*owners)[0] != 0 || (*owners)[1] != w.gid {
		t.Fatalf("each write must chown root:runner before writing, got %v", *owners)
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
