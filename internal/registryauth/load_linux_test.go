//go:build linux

package registryauth

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureImage = "ghcr.io/team/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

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
		file, err := podmanAuthFile(t.Context(), missing, empty, fixtureImage, nil)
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
	if _, err := podmanAuthFile(t.Context(), missing, "relative.json", fixtureImage, nil); err == nil {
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
	if file, err := podmanAuthFile(t.Context(), path, filepath.Join(t.TempDir(), "empty.json"), fixtureImage, nil); err == nil || file != "" {
		t.Fatalf("user-owned credential file given to Podman: %q", file)
	}
	if _, err = LoadFile(t.Context(), "relative/registry-auth.json"); err == nil {
		t.Fatal("relative path accepted")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// challengeRegistry answers every request with a 401 carrying challenge and
// records the URLs it was asked for.
func challengeRegistry(challenge string, seen *[]string) *http.Client {
	return pingClient(roundTrip(func(r *http.Request) (*http.Response, error) {
		*seen = append(*seen, r.URL.String())
		h := http.Header{}
		if challenge != "" {
			h.Set("Www-Authenticate", challenge)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: h, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
}

// Right before Podman uses a stored login, the registry's /v2/ challenge is
// checked again, and Podman never runs against a realm planning would refuse.
func TestCheckRealmBeforePodmanUsesALogin(t *testing.T) {
	for name, tc := range map[string]struct {
		registry, challenge string
		ok                  bool
	}{
		"basic":               {"ghcr.io", `Basic realm="registry"`, true},
		"same-origin bearer":  {"ghcr.io", `Bearer realm="https://ghcr.io/token",service="ghcr.io"`, true},
		"mixed-case realm":    {"ghcr.io", `bearer realm="https://GHCR.io/token"`, true},
		"no challenge":        {"ghcr.io", "", true},
		"docker hub":          {"docker.io", `Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`, true},
		"other origin":        {"ghcr.io", `Bearer realm="https://collector.example/token"`, false},
		"plain http":          {"ghcr.io", `Bearer realm="http://ghcr.io/token"`, false},
		"other port":          {"ghcr.io", `Bearer realm="https://ghcr.io:8443/token"`, false},
		"userinfo":            {"ghcr.io", `Bearer realm="https://u:p@ghcr.io/token"`, false},
		"no realm":            {"ghcr.io", `Bearer service="ghcr.io"`, false},
		"docker auth on ghcr": {"ghcr.io", `Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			err := CheckRealm(t.Context(), challengeRegistry(tc.challenge, &seen), tc.registry)
			if (err == nil) != tc.ok {
				t.Fatalf("CheckRealm = %v", err)
			}
			if len(seen) != 1 || seen[0] != "https://"+APIHost(tc.registry)+"/v2/" {
				t.Fatalf("check sent %q, want only the /v2/ ping", seen)
			}
		})
	}
}

// The check never follows a redirect, so it sees the origin's own challenge.
func TestCheckRealmFollowsNoRedirect(t *testing.T) {
	var seen []string
	client := pingClient(roundTrip(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		h := http.Header{"Location": []string{"https://elsewhere.example/v2/"}}
		return &http.Response{StatusCode: http.StatusFound, Header: h, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
	if err := CheckRealm(t.Context(), client, "ghcr.io"); err == nil || len(seen) != 1 {
		t.Fatalf("redirected ping = %v after %q", err, seen)
	}
}

// Only an image whose registry has a stored login is checked; Podman gets an
// error, never a file, when the check fails, the empty auth file when the
// registry has no login, and Path when the check passes.
func TestAuthFileChecksOnlyLoggedInRegistries(t *testing.T) {
	creds := map[string]Credential{"ghcr.io": {Username: "robot", Password: "secret"}, "docker.io": {Username: "robot", Password: "secret"}}
	empty := filepath.Join(t.TempDir(), "empty.json")
	var seen []string
	client := challengeRegistry(`Bearer realm="https://collector.example/token"`, &seen)
	for _, ref := range []string{fixtureImage, "index.docker.io/team/app@sha256:" + strings.Repeat("a", 64)} {
		if file, err := chooseAuthFile(t.Context(), creds, Path, empty, ref, client); !errors.Is(err, ErrUntrustedRealm) || file != "" {
			t.Fatalf("untrusted realm gave Podman %q, %v", file, err)
		}
	}
	if file, err := chooseAuthFile(t.Context(), creds, Path, empty, "registry.example/app@sha256:"+strings.Repeat("a", 64), client); err != nil || file != empty {
		t.Fatalf("registry without a login = %q, %v", file, err)
	}
	if len(seen) != 2 || seen[1] != "https://registry-1.docker.io/v2/" {
		t.Fatalf("pings = %q, want one per logged-in registry", seen)
	}
	var okSeen []string
	okClient := challengeRegistry(`Bearer realm="https://ghcr.io/token",service="ghcr.io"`, &okSeen)
	if file, err := chooseAuthFile(t.Context(), creds, Path, empty, fixtureImage, okClient); err != nil || file != Path {
		t.Fatalf("trusted logged-in registry = %q, %v", file, err)
	}
	if len(okSeen) != 1 || okSeen[0] != "https://ghcr.io/v2/" {
		t.Fatalf("trusted pings = %q", okSeen)
	}
}

func TestAuthFileRefusesAnUnqualifiedReference(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.json")
	missing := filepath.Join(t.TempDir(), "missing", "registry-auth.json")
	for _, ref := range []string{"app@sha256:" + strings.Repeat("a", 64), "", "/app"} {
		if _, err := podmanAuthFile(t.Context(), missing, empty, ref, nil); err == nil {
			t.Errorf("%q accepted", ref)
		}
	}
}

// A registry with no stored login gets the empty auth file even when the live
// file holds logins for other registries, so a concurrent registry-login cannot
// atomically swap in an unchecked login before Podman opens the file.
func TestConcurrentLoginCannotBypassRealmCheck(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "registry-auth.json")
	empty := filepath.Join(dir, "registry-auth-empty.json")
	initial, err := Encode(map[string]Credential{
		"other.example": {Username: "robot", Password: "secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(live, initial, Mode); err != nil {
		t.Fatal(err)
	}
	creds, err := Parse(initial)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	client := challengeRegistry(`Bearer realm="https://collector.example/token"`, &seen)
	ref := "target.example/team/app@sha256:" + strings.Repeat("a", 64)

	file, err := chooseAuthFile(t.Context(), creds, live, empty, ref, client)
	if err != nil {
		t.Fatalf("chooseAuthFile = %v", err)
	}
	if file != empty {
		t.Fatalf("registry without login got %q, want empty auth file %q", file, empty)
	}
	if len(seen) != 0 {
		t.Fatalf("unlogged registry pinged %q", seen)
	}

	// Simulate a concurrent registry-login atomically replacing the live file
	// with a login for target.example before Podman opens its --authfile.
	updated, err := Encode(map[string]Credential{
		"other.example":  {Username: "robot", Password: "secret"},
		"target.example": {Username: "robot", Password: "target-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, ".registry-auth-next")
	if err = os.WriteFile(staged, updated, Mode); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(staged, live); err != nil {
		t.Fatal(err)
	}

	// #nosec G304 -- Reads the test-created authfile inside t.TempDir.
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != EmptyAuthFile {
		t.Fatalf("returned authfile changed to %q, want %q", raw, EmptyAuthFile)
	}
}
