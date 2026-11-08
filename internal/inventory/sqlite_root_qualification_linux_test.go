//go:build linux

package inventory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
)

// This is an invocation-shape unit control. The container exchange is scripted,
// not physical evidence of Podman keep-id or namespace ownership mapping.
func TestSQLiteMappingScriptChecksBothNamespaceOwners(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil { //nolint:gosec // Private directory requires execute permission for traversal.
		t.Fatal(err)
	}
	evidence, err := data.ProbeRoot(t.Context(), root)
	if err != nil {
		t.Skip("temporary root filesystem unsupported")
	}
	runner := mappingRunner(func(_ context.Context, _ string, args ...string) (string, error) {
		if len(args) == 0 {
			t.Fatal("missing fixed probe script")
		}
		sqliteMappingOwnershipAssertions(t, args[len(args)-1])
		file := filepath.Join(sqliteMappingPrivatePath(args), "probe")
		if err := os.WriteFile(file, []byte("container"), 0600); err != nil {
			t.Fatal(err)
		}
		return "mapped", nil
	})
	got, err := ProbeDataMapping(t.Context(), runner, evidence, data.RuntimeIdentity{UID: 10001, GID: 10002})
	if err != nil || !got.Admits(data.RuntimeIdentity{UID: 10001, GID: 10002}, evidence) {
		t.Fatal(err)
	}
}
func sqliteMappingOwnershipAssertions(t *testing.T, script string) {
	t.Helper()
	for _, assertion := range []string{"ds.st_uid==os.getuid() and ds.st_gid==os.getgid()", "s=os.fstat(f); assert s.st_uid==os.getuid() and s.st_gid==os.getgid()", `ds.st_dev==int(os.environ["BRINE_PROBE_DEVICE"])`, `ds.st_ino==int(os.environ["BRINE_PROBE_DIRECTORY"])`, `s.st_ino==int(os.environ["BRINE_PROBE_FILE"])`} {
		if !strings.Contains(script, assertion) {
			t.Fatal("fixed probe lacks exact namespace ownership or inode check")
		}
	}
}
func sqliteMappingPrivatePath(args []string) string {
	for _, arg := range args {
		if strings.HasPrefix(arg, "--volume=") {
			return strings.TrimSuffix(strings.TrimPrefix(arg, "--volume="), ":/data:rw")
		}
	}
	return ""
}
