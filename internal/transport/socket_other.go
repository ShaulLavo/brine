//go:build !unix

package transport

import "os"

func checkOwnedByEffectiveUser(os.FileInfo) error {
	return nil
}
