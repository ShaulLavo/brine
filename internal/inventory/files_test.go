package inventory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ShaulLavo/brine/internal/appfiles"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestDiscoverAppsObservesDeliveredFiles(t *testing.T) {
	f := baseFixture()
	f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
	f.files["/proc/self/status"] = "Uid:\t1001\t1001\t1001\t1001\n"
	r := fakeRunner{"podman --remote=false secret ls --format {{.ID}} {{.Name}}": "immutable-secret brine.relay.token.v1\n"}
	s := target.Snapshot{Runner: target.Runner{User: target.Known("brine")}, Apps: unknown[[]target.App]()}
	(Collector{FS: f, Runner: r, RunnerUser: "brine"}).discoverApps(context.Background(), &s, "/home/brine", true, nil)
	if s.Apps.Value == nil || len(*s.Apps.Value) != 1 {
		t.Fatalf("apps %+v", s.Apps)
	}
	// The fixture home does not exist on test machines: a known empty store.
	if files := (*s.Apps.Value)[0].Files; files == nil || files.Status != target.KnownStatus || files.Value == nil || len(*files.Value) != 0 {
		t.Fatalf("files %+v", files)
	}
}

func TestMeasureFilesReportsContentAndSeal(t *testing.T) {
	content := `{"port":8787}`
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	home := t.TempDir()
	file := policy.File{Path: "/etc/relay.json", SHA256: "sha256:" + name, Content: []byte(content)}
	if err := (appfiles.Store{Home: home}).Publish(t.Context(), "relay", []policy.File{file}); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(home, appfiles.Directory, "relay", name)
	if err := os.WriteFile(filepath.Join(home, appfiles.Directory, "relay", ".pending"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sealed := fmt.Sprint([]target.File{{Name: name, Hash: file.SHA256, Sealed: true}})
	unsealed := fmt.Sprint([]target.File{{Name: name}})
	if got := measureFiles(t.Context(), home, "relay"); got.Status != target.KnownStatus || fmt.Sprint(*got.Value) != sealed {
		t.Fatalf("sealed store %+v", got)
	}
	if err := os.Chmod(entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := measureFiles(t.Context(), home, "relay"); got.Status != target.KnownStatus || fmt.Sprint(*got.Value) != unsealed {
		t.Fatalf("private entry %+v", got)
	}
	if got := measureFiles(t.Context(), home, "absent"); got.Status != target.KnownStatus || len(*got.Value) != 0 {
		t.Fatalf("absent store %+v", got)
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	// A directory at an entry name is a known unsealed entry, not an unknown store.
	if got := measureFiles(t.Context(), home, "relay"); got.Status != target.KnownStatus || fmt.Sprint(*got.Value) != unsealed {
		t.Fatalf("directory entry %+v", got)
	}
	if err := os.Chmod(filepath.Join(home, appfiles.Directory, "relay"), 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(filepath.Join(home, appfiles.Directory, "relay"), 0o700) }() //nolint:gosec // Restores traversal of a test-owned directory.
	if os.Geteuid() != 0 {
		if got := measureFiles(t.Context(), home, "relay"); got.Status != target.Unknown {
			t.Fatalf("unreadable store %+v", got)
		}
	}
}
