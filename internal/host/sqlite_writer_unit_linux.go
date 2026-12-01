//go:build linux

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ShaulLavo/brine/internal/localexec"
	"github.com/ShaulLavo/brine/internal/quadlet"
	"github.com/ShaulLavo/brine/internal/systemd"
)

var errSQLiteUnit = errors.New("SQLite unit identity could not be verified")

func verifySQLiteWriterUnitLoaded(ctx context.Context, session localexec.Session, home, app string) error {
	unit, err := systemd.ParseUnit(app + ".service")
	if err != nil {
		return errSQLiteUnit
	}
	source := filepath.Join(home, quadlet.ActiveDirectory, app+".container")
	fragment := filepath.Join("/run/user", strconv.Itoa(os.Geteuid()), "systemd/generator", unit.String())
	return verifyLoadedSQLiteUnit(ctx, session, unit, fragment, source)
}

func verifySQLiteReplicaUnitLoaded(ctx context.Context, session localexec.Session, home string, unit systemd.Unit) error {
	fragment := filepath.Join(home, ".config/systemd/user", unit.String())
	return verifyLoadedSQLiteUnit(ctx, session, unit, fragment, "")
}

func verifyLoadedSQLiteUnit(ctx context.Context, session localexec.Session, unit systemd.Unit, fragment, source string) error {
	properties := "FragmentPath,DropInPaths,NeedDaemonReload"
	want := map[string]string{"FragmentPath": fragment, "DropInPaths": "", "NeedDaemonReload": "no"}
	if source != "" {
		properties = "SourcePath," + properties
		want["SourcePath"] = source
	}
	result, err := session.Execute(ctx, "/usr/bin/systemctl", []string{"--user", "show", unit.String(), "--all", "--property=" + properties}, nil, false)
	if err != nil {
		return errSQLiteUnit
	}
	for _, line := range strings.Split(strings.TrimSpace(result.Stdout), "\n") {
		key, value, valid := strings.Cut(line, "=")
		expected, present := want[key]
		if !valid || !present || value != expected {
			return errSQLiteUnit
		}
		delete(want, key)
	}
	if len(want) != 0 {
		return errSQLiteUnit
	}
	return ctx.Err()
}
