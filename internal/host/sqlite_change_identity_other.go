//go:build !linux || (!amd64 && !arm64)

package host

import (
	"os"

	"github.com/ShaulLavo/brine/internal/data"
)

func sqliteChangeCaptureFileIdentity(_ *os.File) (data.SQLiteFileIdentity, error) {
	return data.SQLiteFileIdentity{}, errSQLiteStagingLimit
}
