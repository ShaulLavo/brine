package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

func TestPublicArchiveCLIStatusReturnsTypedArchiveStatus(t *testing.T) {
	var out, diagnostics bytes.Buffer
	deps := testDependencies(t, &out, &diagnostics)
	deps.LoadOperationTarget = func(string, string) (transport.Target, error) { return transport.Target{Name: "fixture"}, nil }
	archiveID := strings.Repeat("a", 32)
	now := time.Now().UTC()
	status := archive.MaintenanceStatus{ArchiveID: data.ArchiveID(archiveID), State: "retained", ObservedAt: now, RetiredAt: now, RetainUntil: now.Add(30 * 24 * time.Hour)}
	calls := 0
	deps.OperationClient = callFunc(func(_ context.Context, _ transport.Target, r dispatch.Request) (result.Envelope, error) {
		calls++
		var a dispatch.ArchiveMaintenanceStatusArgs
		if r.Op != "archive_status" || json.Unmarshal(r.Args, &a) != nil || string(a.ArchiveID) != archiveID {
			t.Fatal("status request lost archive scope")
		}
		return result.Success("brine host archive_status", status), nil
	})
	if err := Execute(deps, []string{"archive", "status", archiveID, "--target", "fixture", "--json"}); err != nil || calls != 1 {
		t.Fatal("archive status failed", err, calls)
	}
}
func TestPublicArchiveCLIStatusRequiresTargetAndRefusesRetiredMaintain(t *testing.T) {
	var out, diagnostics bytes.Buffer
	deps := testDependencies(t, &out, &diagnostics)
	called := false
	deps.LoadOperationTarget = func(string, string) (transport.Target, error) { called = true; return transport.Target{}, nil }
	if err := Execute(deps, []string{"archive", "status", strings.Repeat("a", 32), "--json"}); err == nil || called {
		t.Fatal("archive status became local host passthrough")
	}
	if err := Execute(deps, []string{"archive", "maintain", "plan", strings.Repeat("a", 32), "--kind", "verify_retention", "--target", "fixture"}); err == nil || called {
		t.Fatal("retired archive maintain command was accepted")
	}
}
func TestPublicArchivedCredentialCLIRejectsUnboundedOrOpenPacketBeforeTarget(t *testing.T) {
	var out, diagnostics bytes.Buffer
	deps := testDependencies(t, &out, &diagnostics)
	deps.Stdin = strings.NewReader(`{"access_key_id":"PLANTED_ACCESS","secret_access_key":"PLANTED_SECRET","activate":true}`)
	called := false
	deps.LoadOperationTarget = func(string, string) (transport.Target, error) { called = true; return transport.Target{}, nil }
	args := []string{"archive", "credentials", "set", strings.Repeat("a", 32), "--binding", strings.Repeat("b", 32), "--epoch", strings.Repeat("c", 32), "--plan", "sha256:" + strings.Repeat("d", 64), "--target", "fixture", "--json"}
	if err := Execute(deps, args); err == nil || called {
		t.Fatal("open renewal packet reached provider or target")
	}
	if strings.Contains(out.String()+diagnostics.String(), "PLANTED") {
		t.Fatal("archive credential leaked into CLI output")
	}
}
