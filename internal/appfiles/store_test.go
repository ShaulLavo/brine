package appfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/policy"
)

func file(content string) policy.File {
	return policy.File{Path: "/etc/app/" + content, SHA256: digest([]byte(content)), Content: []byte(content)}
}

func entryPath(home string, f policy.File) string {
	return filepath.Join(home, Directory, "relay", strings.TrimPrefix(f.SHA256, "sha256:"))
}

// measure inspects an app directory the way inventory does.
func measure(t *testing.T, home, app string) map[string]Entry {
	t.Helper()
	entries, err := (Store{Home: home}).Inspect(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Entry{}
	for _, entry := range entries {
		out[entry.Name] = entry
	}
	return out
}

// sqliteTree places a database directory and an unrelated file inside the
// app's store directory, as an overlapping persistent root admitted before the
// store was reserved would.
func sqliteTree(t *testing.T, home, app string) []string {
	t.Helper()
	directory := filepath.Join(home, Directory, app)
	database := filepath.Join(directory, strings.Repeat("d", 64), "main")
	if err := os.MkdirAll(database, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(database, "app.db"), filepath.Join(directory, "notes.txt")}
	for _, p := range paths {
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

func requireIntact(t *testing.T, paths []string) {
	t.Helper()
	for _, p := range paths {
		got, err := os.ReadFile(p) // #nosec G304 -- Test-owned temporary tree.
		if err != nil || string(got) != "data" {
			t.Fatalf("cleanup touched %s: %q %v", p, got, err)
		}
	}
}

func TestPublishWritesReadOnlyEntriesAndIsIdempotent(t *testing.T) {
	home := t.TempDir()
	s := Store{Home: home}
	a, empty := file("alpha"), policy.File{Path: "/etc/empty", SHA256: digest(nil)}
	for range 2 {
		if err := s.Publish(t.Context(), "relay", []policy.File{a, empty}); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(entryPath(home, a))
	if err != nil || info.Mode().Perm() != 0o444 || !info.Mode().IsRegular() {
		t.Fatalf("entry mode %v: %v", info, err)
	}
	dir, err := os.Lstat(filepath.Join(home, Directory, "relay"))
	if err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v: %v", dir, err)
	}
	if got, _ := os.ReadFile(entryPath(home, a)); string(got) != "alpha" {
		t.Fatalf("content %q", got)
	}
	if got, err := os.ReadFile(entryPath(home, empty)); err != nil || len(got) != 0 {
		t.Fatalf("empty entry %q: %v", got, err)
	}
	entries, _ := os.ReadDir(filepath.Join(home, Directory, "relay"))
	if len(entries) != 2 {
		t.Fatalf("left temporary files: %v", entries)
	}
}

func TestPublishRepairsDriftedEntry(t *testing.T) {
	a := file("alpha")
	name := strings.TrimPrefix(a.SHA256, "sha256:")
	for label, drift := range map[string]func(t *testing.T, p string){
		"content": func(t *testing.T, p string) {
			if err := os.Chmod(p, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("tampered"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"mode": func(t *testing.T, p string) {
			if err := os.Chmod(p, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"link": func(t *testing.T, p string) {
			if err := os.Link(p, filepath.Join(t.TempDir(), "alias")); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
		},
	} {
		t.Run(label, func(t *testing.T) {
			home := t.TempDir()
			s := Store{Home: home}
			if err := s.Publish(t.Context(), "relay", []policy.File{a}); err != nil {
				t.Fatal(err)
			}
			if got := measure(t, home, "relay")[name]; !got.Sealed || got.Digest != a.SHA256 {
				t.Fatalf("published entry %+v", got)
			}
			drift(t, entryPath(home, a))
			if got := measure(t, home, "relay")[name]; got.Sealed && got.Digest == a.SHA256 {
				t.Fatalf("drift not observed: %+v", got)
			}
			if err := s.Publish(t.Context(), "relay", []policy.File{a}); err != nil {
				t.Fatal(err)
			}
			if measured := measure(t, home, "relay"); len(measured) != 1 || !measured[name].Sealed || measured[name].Digest != a.SHA256 {
				t.Fatalf("drift not repaired: %+v", measured)
			}
		})
	}
}

func TestPublishRefusesForgedDigestAndBadApp(t *testing.T) {
	s := Store{Home: t.TempDir()}
	forged := file("alpha")
	forged.Content = []byte("beta")
	if s.Publish(t.Context(), "relay", []policy.File{forged}) == nil {
		t.Fatal("published bytes that do not match their digest")
	}
	for _, app := range []string{"", "../x", "Relay", "a/b"} {
		if s.Publish(t.Context(), app, []policy.File{file("alpha")}) == nil {
			t.Fatalf("accepted app %q", app)
		}
	}
}

func TestPublishRefusesSymlinkedStore(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local/share/brine"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, Directory)); err != nil {
		t.Fatal(err)
	}
	if (Store{Home: home}).Publish(t.Context(), "relay", []policy.File{file("alpha")}) == nil {
		t.Fatal("followed a symlinked store directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside the store: %v", entries)
	}
}

func TestPruneKeepsOnlyListedDigestsPerApp(t *testing.T) {
	home := t.TempDir()
	s := Store{Home: home}
	a, b, c := file("alpha"), file("beta"), file("gamma")
	if err := s.Publish(t.Context(), "relay", []policy.File{a, b, c}); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(t.Context(), "other", []policy.File{a}); err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(home, Directory, "relay", ".ABCDEFGHIJKLMNOPQRSTUVWXYZ.tmp")
	if err := os.WriteFile(abandoned, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(t.Context(), "relay", []string{b.SHA256, c.SHA256}); err != nil {
		t.Fatal(err)
	}
	measured := measure(t, home, "relay")
	if len(measured) != 2 || measured[strings.TrimPrefix(b.SHA256, "sha256:")].Digest != b.SHA256 || measured[strings.TrimPrefix(c.SHA256, "sha256:")].Digest != c.SHA256 {
		t.Fatalf("pruned to %+v", measured)
	}
	if _, err := os.Lstat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned temporary file remains: %v", err)
	}
	if other := measure(t, home, "other"); len(other) != 1 {
		t.Fatalf("pruned another app: %+v", other)
	}
	if err := s.Prune(t.Context(), "absent", nil); err != nil {
		t.Fatalf("missing directory: %v", err)
	}
}

func TestCleanupNeverRemovesOverlappingData(t *testing.T) {
	home := t.TempDir()
	s := Store{Home: home}
	a := file("alpha")
	if err := s.Publish(t.Context(), "relay", []policy.File{a}); err != nil {
		t.Fatal(err)
	}
	data := sqliteTree(t, home, "relay")
	if err := s.Prune(t.Context(), "relay", nil); err != nil {
		t.Fatal(err)
	}
	requireIntact(t, data)
	if _, err := os.Lstat(entryPath(home, a)); !os.IsNotExist(err) {
		t.Fatalf("unretained entry remains: %v", err)
	}
	if err := s.Remove(t.Context(), "relay"); err != nil {
		t.Fatalf("remove with unrelated data: %v", err)
	}
	requireIntact(t, data)
}

func TestRemoveDeletesOnlyThatApp(t *testing.T) {
	home := t.TempDir()
	s := Store{Home: home}
	for _, app := range []string{"relay", "other"} {
		if err := s.Publish(t.Context(), app, []policy.File{file("alpha")}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.Remove(t.Context(), "relay"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, Directory, "relay")); !os.IsNotExist(err) {
		t.Fatalf("app directory remains: %v", err)
	}
	if other := measure(t, home, "other"); len(other) != 1 {
		t.Fatal("removed another app's files")
	}
	if err := (Store{Home: t.TempDir()}).Remove(t.Context(), "relay"); err != nil {
		t.Fatalf("remove without a store: %v", err)
	}
}

func TestInspectMissingStoreIsEmpty(t *testing.T) {
	for _, home := range []string{t.TempDir(), filepath.Join(t.TempDir(), "absent")} {
		entries, err := (Store{Home: home}).Inspect(t.Context(), "relay")
		if err != nil || entries == nil || len(entries) != 0 {
			t.Fatalf("inspect %q: %+v %v", home, entries, err)
		}
	}
}

func TestPublishCreatesPrivateStoreDirectories(t *testing.T) {
	home := t.TempDir()
	if err := (Store{Home: home}).Publish(t.Context(), "relay", []policy.File{file("alpha")}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".local", ".local/share", ".local/share/brine", Directory, Directory + "/relay"} {
		info, err := os.Lstat(filepath.Join(home, p))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("store component %s: %v %v", p, info, err)
		}
	}
}

func TestHostPath(t *testing.T) {
	f := file("alpha")
	p, err := HostPath("relay", f.SHA256)
	if err != nil || p != "/home/brine/.local/share/brine/files/relay/"+strings.TrimPrefix(f.SHA256, "sha256:") || !IsHostPath("relay", p) {
		t.Fatalf("host path %q: %v", p, err)
	}
	if IsHostPath("other", p) || IsHostPath("relay", p+"x") || IsHostPath("relay", "/srv/data") {
		t.Fatal("accepted a foreign path")
	}
	if _, err := HostPath("relay", "sha256:short"); err == nil {
		t.Fatal("accepted invalid digest")
	}
}
