//go:build linux

package host

import (
	"os"
	"path/filepath"
	"testing"
)

// The unit cgroup systemd reports for a Quadlet app running as the runner.
const notesUnitCgroup = "/user.slice/user-1001.slice/user@1001.service/app.slice/notes.service"

func TestWriterOwnershipFollowsTheUnitCgroup(t *testing.T) {
	cases := []struct {
		name, cgroup string
		owned        bool
	}{
		{"unit cgroup", "0::" + notesUnitCgroup + "\n", true},
		// Podman moves conmon, the Quadlet unit's main process, into this child.
		{"podman conmon", "0::" + notesUnitCgroup + "/runtime\n", true},
		{"deeper descendant", "0::" + notesUnitCgroup + "/runtime/payload\n", true},
		{"sibling unit", "0::/user.slice/user-1001.slice/user@1001.service/app.slice/fixture.service\n", false},
		{"prefix lookalike", "0::" + notesUnitCgroup + "-evil\n", false},
		{"lookalike child", "0::" + notesUnitCgroup + "-evil/runtime\n", false},
		{"parent slice", "0::/user.slice/user-1001.slice/user@1001.service/app.slice\n", false},
		{"outside the unit", "0::/system.slice/sshd.service\n", false},
		{"dot segments", "0::" + notesUnitCgroup + "/../fixture.service\n", false},
		{"trailing slash", "0::" + notesUnitCgroup + "/\n", false},
		{"cgroup v1 line", "1:name=systemd:" + notesUnitCgroup + "\n", false},
		{"second line", "0::" + notesUnitCgroup + "\n0::/system.slice\n", false},
		{"missing", "", false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assertWriterOwnership(t, tt.cgroup, tt.owned)
		})
	}
}

func assertWriterOwnership(t *testing.T, cgroup string, owned bool) {
	t.Helper()
	g := &sqliteHostGuard{host: sqlitePreparationHost{procRoot: procWithCgroup(t, cgroup)}}
	unit := unitState{Load: "loaded", Active: "active", Sub: "running", MainPID: 7508, ControlGroup: notesUnitCgroup}
	if got := g.processInUnit(unit, "notes.service"); got != owned {
		t.Fatalf("processInUnit = %v, want %v", got, owned)
	}
}

// procWithCgroup is a /proc where PID 7508 reports cgroup, or has no entry
// when cgroup is empty.
func procWithCgroup(t *testing.T, cgroup string) string {
	t.Helper()
	proc := t.TempDir()
	if cgroup == "" {
		return proc
	}
	if err := os.MkdirAll(filepath.Join(proc, "7508"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "7508", "cgroup"), []byte(cgroup), 0o600); err != nil {
		t.Fatal(err)
	}
	return proc
}

// The unit's own reported cgroup must name the unit, so a process cannot
// borrow another unit's state.
func TestWriterOwnershipNeedsTheNamedUnit(t *testing.T) {
	g := &sqliteHostGuard{host: sqlitePreparationHost{procRoot: procWithCgroup(t, "0::"+notesUnitCgroup+"/runtime\n")}}
	for _, group := range []string{"", notesUnitCgroup + "-evil", "/user.slice/../" + notesUnitCgroup[1:], "user.slice/notes.service"} {
		unit := unitState{Load: "loaded", Active: "active", Sub: "running", MainPID: 7508, ControlGroup: group}
		if g.processInUnit(unit, "notes.service") {
			t.Errorf("unit cgroup %q admitted", group)
		}
	}
}
