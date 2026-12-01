//go:build unix

package transport

import (
	"errors"
	"os"
	"syscall"
)

func checkOwnedByEffectiveUser(info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("unable to verify control socket ownership")
	}
	if int(stat.Uid) != os.Geteuid() {
		return errors.New("control socket path is not owned by the effective user")
	}
	return nil
}
