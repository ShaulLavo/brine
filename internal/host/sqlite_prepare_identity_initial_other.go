//go:build linux && !amd64 && !arm64

package host

import (
	"github.com/ShaulLavo/brine/internal/data"
	"os"
)

func sqlitePreparationInitialIdentity(*os.File) (data.SQLiteFileIdentity, bool, error) {
	return data.SQLiteFileIdentity{}, true, nil
}
