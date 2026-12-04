//go:build linux

package appfiles

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/policy"
	"golang.org/x/sys/unix"
)

// denyACL encodes a POSIX ACL that keeps mode r--r--r-- but denies one uid.
func denyACL(uid uint32) []byte {
	const undefined = 0xffffffff
	raw := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 4, undefined}, {0x02, 0, uid}, {0x04, 4, undefined}, {0x10, 4, undefined}, {0x20, 4, undefined}} {
		raw = binary.LittleEndian.AppendUint16(raw, e.tag)
		raw = binary.LittleEndian.AppendUint16(raw, e.perm)
		raw = binary.LittleEndian.AppendUint32(raw, e.id)
	}
	return raw
}

func setACL(t *testing.T, p, attribute string) {
	t.Helper()
	err := unix.Setxattr(p, attribute, denyACL(65532), 0)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("filesystem has no POSIX ACL support: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func requireNoACL(t *testing.T, p, attribute string) {
	t.Helper()
	if _, err := unix.Getxattr(p, attribute, nil); !errors.Is(err, unix.ENODATA) {
		t.Fatalf("%s keeps %s: %v", p, attribute, err)
	}
}

// An access ACL can deny uid 65532 an inode whose mode still reads 0444.
func TestACLUnsealsEntryAndPublishClearsIt(t *testing.T) {
	home := t.TempDir()
	s := Store{Home: home}
	a := file("alpha")
	if err := s.Publish(t.Context(), "relay", []policy.File{a}); err != nil {
		t.Fatal(err)
	}
	p := entryPath(home, a)
	setACL(t, p, accessACL)
	if info, err := os.Lstat(p); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("fixture changed mode: %v %v", info, err)
	}
	name := strings.TrimPrefix(a.SHA256, "sha256:")
	if got := measure(t, home, "relay")[name]; got.Sealed || got.Unreadable {
		t.Fatalf("ACL entry measured %+v", got)
	}
	if err := s.Publish(t.Context(), "relay", []policy.File{a}); err != nil {
		t.Fatal(err)
	}
	requireNoACL(t, p, accessACL)
	if got := measure(t, home, "relay")[name]; !got.Sealed || got.Digest != a.SHA256 {
		t.Fatalf("republished entry %+v", got)
	}
}

// A default ACL on the app directory would hand every new entry an access ACL.
func TestPublishClearsInheritedDefaultACL(t *testing.T) {
	home := t.TempDir()
	directory := filepath.Join(home, Directory, "relay")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	setACL(t, filepath.Join(home, Directory), defaultACL)
	setACL(t, directory, defaultACL)
	a := file("alpha")
	if err := (Store{Home: home}).Publish(t.Context(), "relay", []policy.File{a}); err != nil {
		t.Fatal(err)
	}
	requireNoACL(t, filepath.Join(home, Directory), defaultACL)
	requireNoACL(t, directory, defaultACL)
	requireNoACL(t, entryPath(home, a), accessACL)
	if got := measure(t, home, "relay")[strings.TrimPrefix(a.SHA256, "sha256:")]; !got.Sealed {
		t.Fatalf("entry %+v", got)
	}
}
