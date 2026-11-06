//go:build linux

package dropartifact

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrivateEmptyDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("filesystem acceptance tests must run as non-root")
	}
	tests := []struct {
		name    string
		prepare func(*testing.T, string)
	}{
		{"file", func(t *testing.T, p string) { must(t, os.WriteFile(filepath.Join(p, "foreign"), []byte("keep"), 0600)) }},
		{"symlink", func(t *testing.T, p string) { must(t, os.Symlink(t.TempDir(), filepath.Join(p, "foreign"))) }},
		{"public", func(t *testing.T, p string) {
			must(t, os.Chmod(p, 0755)) // #nosec G302 -- Negative control for a non-private staging directory.
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkInvalidDestination(t, tt.prepare)
		})
	}
}
func TestDescriptorNoFollow(t *testing.T) {
	root, p := staging(t)
	d, err := openDestination(root)
	must(t, err)
	defer func() { _ = d.Close() }()
	outside := t.TempDir()
	must(t, os.Symlink(outside, filepath.Join(p, "link")))
	f, err := d.open("link", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if f != nil {
		_ = f.Close()
		t.Fatal("followed link")
	}
	expectRefusal(t, err, "artifact.destination")
	err = d.mkdir("link/child")
	expectRefusal(t, err, "artifact.destination")
	files, err := os.ReadDir(outside)
	must(t, err)
	if len(files) != 0 {
		t.Fatal("wrote through symlink")
	}
}
func TestExistingMountCrossingRefused(t *testing.T) {
	// This reads an existing kernel mount. It never creates or changes a mount.
	f, err := os.Open("/")
	must(t, err)
	defer func() { _ = f.Close() }()
	d := &destination{File: f}
	child, err := d.open("proc", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if child != nil {
		_ = child.Close()
		t.Fatal("crossed existing proc mount")
	}
	if !errors.Is(err, unix.EXDEV) {
		t.Fatalf("expected kernel mount refusal, got %v", err)
	}
}
func TestDescriptorDeviceAndMountIdentity(t *testing.T) {
	root, _ := staging(t)
	d, err := openDestination(root)
	must(t, err)
	defer func() { _ = d.Close() }()
	dev, mount := d.dev, d.mount
	d.dev++
	expectRefusal(t, d.check(int(d.Fd())), "artifact.mount")
	d.dev = dev
	d.mount++
	expectRefusal(t, d.check(int(d.Fd())), "artifact.mount")
	d.mount = mount
	must(t, d.check(int(d.Fd())))
}

func checkInvalidDestination(t *testing.T, prepare func(*testing.T, string)) {
	root, p := staging(t)
	prepare(t, p)
	_, err := Extract(t.Context(), bytes.NewReader(nil), 0, SingleFile, "x", root, Limits{})
	expectRefusal(t, err, "artifact.destination")
	if _, err = os.Stat(filepath.Join(p, "x")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote into rejected destination")
	}
}
