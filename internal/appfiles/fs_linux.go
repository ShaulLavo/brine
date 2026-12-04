//go:build linux

package appfiles

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	accessACL  = "system.posix_acl_access"
	defaultACL = "system.posix_acl_default"
)

// clearACL removes one POSIX ACL attribute. A filesystem without ACL support
// has none to remove.
func clearACL(f *os.File, attribute string) error {
	err := control(f, func(fd int) error { return unix.Fremovexattr(fd, attribute) })
	if err == nil || errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	return err
}

// hasACL reports whether an extended POSIX ACL attribute is present.
func hasACL(f *os.File, attribute string) (bool, error) {
	err := control(f, func(fd int) error {
		_, err := unix.Fgetxattr(fd, attribute, nil)
		return err
	})
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return false, nil
	}
	return err == nil, err
}

func control(f *os.File, fn func(fd int) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var result error
	if err := raw.Control(func(fd uintptr) { result = fn(int(fd)) }); err != nil {
		return err
	}
	return result
}

// removeDirectory removes the empty directory name relative to the verified
// parent descriptor. AT_REMOVEDIR never unlinks a file or symlink swapped in.
func removeDirectory(parent *os.Root, name string) error {
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return control(dir, func(fd int) error { return unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) })
}
