//go:build !linux

package appfiles

import "os"

const (
	accessACL  = "system.posix_acl_access"
	defaultACL = "system.posix_acl_default"
)

// The store runs only on Linux hosts. Other builds have no POSIX ACL xattrs.
func clearACL(*os.File, string) error { return nil }

func hasACL(*os.File, string) (bool, error) { return false, nil }

func removeDirectory(parent *os.Root, name string) error { return parent.Remove(name) }
