//go:build linux

package dropops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

func (f *Filesystem) dispose(ctx context.Context, upload, incarnation string, s Seal) error {
	source, target := "content/"+incarnation, "trash/"+incarnation
	current, err := f.census(ctx, source, len(s.Members))
	if err == nil {
		if !sameSealedMembers(current, s.Members) {
			return refuse()
		}
		held, err := f.open(source, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		err = held.Chmod(0700)
		err = errors.Join(err, held.Close())
		if err != nil {
			return err
		}
		if err = unix.Renameat2(int(f.file.Fd()), source, int(f.file.Fd()), target, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = f.removeSealed(ctx, target, s); err != nil {
		return err
	}
	if err = f.removeInput(upload, s.Upload); err != nil {
		return err
	}
	for _, path := range []string{source, target, "uploads/" + upload} {
		file, err := f.open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if file != nil {
			_ = file.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return refuse()
		}
	}
	return unix.Syncfs(int(f.file.Fd()))
}
func (f *Filesystem) removeSealed(ctx context.Context, path string, s Seal) error {
	actual, err := f.cleanupCensus(ctx, path, len(s.Members))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	expected := make(map[string]SealMember, len(s.Members))
	for _, m := range s.Members {
		expected[m.Path] = m
	}
	if len(actual) == 0 {
		return refuse()
	}
	for _, m := range actual {
		if !cleanupMemberEqual(m, expected[m.Path]) {
			return refuse()
		}
	}
	// Opened directories regain owner-write only after the entire remaining tree
	// matches its original members. Unknown links, mounts or foreign files refuse.
	for _, m := range actual {
		if m.Identity.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		if err = f.writeDirectory(path, m); err != nil {
			return err
		}
	}
	slices.SortFunc(actual, func(a, b SealMember) int { return len(b.Path) - len(a.Path) })
	for _, m := range actual {
		if err = f.removeMember(path, m); err != nil {
			return err
		}
	}
	return nil
}
func cleanupMemberEqual(actual, expected SealMember) bool {
	if actual.Identity.Mode == unix.S_IFDIR|0700 {
		actual.Identity.Mode = unix.S_IFDIR | 0555
	}
	return actual == expected
}
func (f *Filesystem) writeDirectory(path string, m SealMember) error {
	dir, err := f.open(filepath.Join(path, m.Path), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	id, err := identity(dir)
	if err != nil || id != m.Identity {
		return refuse()
	}
	return dir.Chmod(0700)
}
func (f *Filesystem) removeMember(path string, m SealMember) error {
	file, err := f.open(filepath.Join(path, m.Path), unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	id, err := identity(file)
	_ = file.Close()
	original := m.Identity
	flags := 0
	if original.Mode&unix.S_IFMT == unix.S_IFDIR {
		original.Mode = unix.S_IFDIR | 0700
		flags = unix.AT_REMOVEDIR
	}
	if err != nil || id != original {
		return refuse()
	}
	return unix.Unlinkat(int(f.file.Fd()), filepath.Join(path, m.Path), flags)
}
func (f *Filesystem) removeInput(upload string, expected UploadFiles) error {
	file, err := f.archive(upload, expected)
	if err == nil {
		_ = file.Close()
		if err = unix.Unlinkat(int(f.file.Fd()), "uploads/"+upload+"/input", 0); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir, err := f.open("uploads/"+upload, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	id, err := identity(dir)
	_ = dir.Close()
	if err != nil || id != expected.Directory {
		return refuse()
	}
	return unix.Unlinkat(int(f.file.Fd()), "uploads/"+upload, unix.AT_REMOVEDIR)
}
func (f *Filesystem) cleanupCensus(ctx context.Context, path string, max int) ([]SealMember, error) {
	if !strings.HasPrefix(path, "trash/") {
		return nil, refuse()
	}
	return f.walkCensus(ctx, path, max, true)
}

func (f *Filesystem) cleanWorkspace(ctx context.Context, path string, expected Identity, max int) error {
	root, err := f.open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	got, err := identity(root)
	if got.Mode != unix.S_IFDIR|0700 && got.Mode != unix.S_IFDIR|0555 {
		return refuse()
	}
	got.Mode = unix.S_IFDIR | 0700
	if err != nil || got != expected {
		return refuse()
	}
	members, err := f.walkCensus(ctx, path, max, true)
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.Identity.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		if err = f.writeDirectory(path, m); err != nil {
			return err
		}
	}
	slices.SortFunc(members, func(a, b SealMember) int { return len(b.Path) - len(a.Path) })
	for _, m := range members {
		if m.Path == "." {
			continue
		}
		if err = f.removeMember(path, m); err != nil {
			return err
		}
	}
	return root.Sync()
}
