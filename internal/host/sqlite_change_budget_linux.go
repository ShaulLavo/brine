//go:build linux

package host

import (
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/store"
	"golang.org/x/sys/unix"
)

func (s *sqliteChangeSource) observeBudget() (*store.SQLiteChangeBudgetObservation, error) {
	budget, err := sqliteChangeBudget(s.limits)
	if err != nil {
		return nil, errSQLiteStagingLimit
	}
	var fs unix.Statfs_t
	if err = unix.Fstatfs(int(s.tree.root.Fd()), &fs); err != nil || fs.Bsize <= 0 {
		return nil, errSQLiteStagingLimit
	}
	block := uint64(fs.Bsize) //nolint:gosec // Positive kernel block size.
	if fs.Bavail > math.MaxUint64/block {
		return nil, errSQLiteStagingLimit
	}
	location, err := sqliteSwapLocation(s.tree.root)
	if err != nil {
		return nil, err
	}
	memory, err := sqliteChangeAvailableMemory()
	if err != nil {
		return nil, err
	}
	return &store.SQLiteChangeBudgetObservation{Budget: budget, Device: location.Device, MountID: location.MountID, FreeBytes: fs.Bavail * block, FreeInodes: fs.Ffree, AvailableMemoryBytes: memory}, nil
}
func sqliteChangeAvailableMemory() (uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, errSQLiteStagingLimit
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 16385))
	if err = f.Close(); readErr != nil || err != nil || len(raw) > 16384 {
		return 0, errSQLiteStagingLimit
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "MemAvailable:" || fields[2] != "kB" {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || value > math.MaxUint64/1024 {
			return 0, errSQLiteStagingLimit
		}
		return value * 1024, nil
	}
	return 0, errSQLiteStagingLimit
}
