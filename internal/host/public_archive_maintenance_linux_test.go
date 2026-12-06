//go:build linux

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/archive"
	"github.com/ShaulLavo/brine/internal/backupcredentials"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
)

func publicArchiveFixture(t *testing.T) (publicArchiveMaintenance, archiveHost, archive.Plan, *Runtime) {
	t.Helper()
	h, p, _, _ := retainedHostFixture(t)
	workflow := newArchiveService(h.service, h.stateRoot, h.home, h.session, h.executor, h.routes, h.units)
	maintenance := archive.MaintenanceService{Journal: h.service.Store, Host: h, Requester: p.Requester, Authorize: workflow.Authorize, Lock: workflow.Lock}
	credentials := backupcredentials.ArchiveService{Journal: h.service.Store, Files: backupcredentials.Files{Root: filepath.Join(h.stateRoot, "credentials")}, Requester: p.Requester, Scope: h.archiveCredentialScope, Lock: workflow.Lock}
	controller := newPublicArchiveMaintenance(maintenance, credentials)
	runtime := &Runtime{Authorize: h.service.Authorize, PublicArchiveMaintenance: controller, close: func() error { return nil }}
	return controller, h, p, runtime
}

func publicArchiveCall(t *testing.T, h archiveHost, runtime *Runtime, operation string, args any) result.Envelope {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	request, err := dispatch.EncodeRequest(dispatch.Request{Source: "fixture+test", SchemaVersion: dispatch.SchemaVersion, Op: operation, RequestID: "archive-boundary", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(request)
	factory := newServerFactory(func(context.Context, string) (*Runtime, error) { return runtime, nil }, nil)
	server := dispatch.NewServer("fixture", nil)
	server.Factory = factory.Build
	response, err := server.Handle(context.Background(), bytes.NewReader(request))
	if err != nil || !response.OK {
		t.Fatal("public archive operation failed", operation, err, response.Error)
	}
	if err = factory.Close(); err != nil {
		t.Fatal(err)
	}
	_ = h
	return response
}

func TestPublicArchiveStatusReportsRetainedAndExpired(t *testing.T) {
	controller, h, p, runtime := publicArchiveFixture(t)
	view := publicArchiveCall(t, h, runtime, "archive_status", dispatch.ArchiveMaintenanceStatusArgs{ArchiveID: p.ArchiveID}).Data.(archive.MaintenanceStatus)
	if view.State != "retained" || view.ArchiveID != p.ArchiveID {
		t.Fatalf("expected retained archive status, got %+v", view)
	}
	controller.maintenance.Now = func() time.Time { return time.Now().UTC().Add(31 * 24 * time.Hour) }
	runtime.PublicArchiveMaintenance = controller
	expired := publicArchiveCall(t, h, runtime, "archive_status", dispatch.ArchiveMaintenanceStatusArgs{ArchiveID: p.ArchiveID}).Data.(archive.MaintenanceStatus)
	if expired.State != "expired" {
		t.Fatalf("expected expired archive status after retention window, got %+v", expired)
	}
}

func TestPublicArchivedRenewalWritesPrivateNamespaceWithoutActivation(t *testing.T) {
	_, h, p, runtime := publicArchiveFixture(t)
	binding := p.Candidate.Databases[0].ArchiveBindings()[0]
	expiry := time.Now().UTC().Add(time.Hour)
	plan := publicArchiveCall(t, h, runtime, "archive_credentials_plan", dispatch.ArchiveCredentialPlanArgs{ArchiveID: string(p.ArchiveID), Binding: string(binding.BindingID), Epoch: string(binding.EpochID), ExpiresAt: &expiry}).Data.(backupcredentials.ArchivePlan)
	wire, err := dispatch.EncodeArchiveCredentialSet(string(p.ArchiveID), string(binding.BindingID), string(binding.EpochID), plan.ID, []byte(`{"access_key_id":"PLANTED_ARCHIVE_ACCESS","secret_access_key":"PLANTED_ARCHIVE_SECRET","expires_at":"`+expiry.Format(time.RFC3339Nano)+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	receipt := publicArchiveCall(t, h, runtime, "archive_credentials_set", wire).Data.(backupcredentials.ArchiveReceipt)
	if !receipt.Valid() || receipt.Plan.ID != plan.ID {
		t.Fatal("archive delivery receipt changed")
	}
	root := backupcredentials.Files{Root: filepath.Join(h.stateRoot, "credentials")}
	packet, err := root.Read(plan.Scope.FileReference(), plan.Version)
	if err != nil {
		t.Fatal("actual archived private file absent", err)
	}
	defer packet.Clear()
	encoded, _ := json.Marshal(receipt)
	if bytes.Contains(encoded, []byte("PLANTED_ARCHIVE")) {
		t.Fatal("archived credentials leaked into receipt")
	}
	permit, err := h.service.Store.ReadReplicaPermit(context.Background(), binding.DatabaseID)
	if err != nil || permit.FenceState != "held" {
		t.Fatal("archived renewal reactivated a replica or released its fence", err)
	}
}

func TestPublicArchiveForeignPrincipalRefuse(t *testing.T) {
	_, h, p, _ := publicArchiveFixture(t)
	h.service.Requester = "deploy:" + strings.Repeat("f", 64)
	binding := p.Candidate.Databases[0].ArchiveBindings()[0]
	if _, err := h.archiveCredentialScope(context.Background(), string(p.ArchiveID), string(binding.BindingID), string(binding.EpochID)); err == nil {
		t.Fatal("foreign principal renewed original archive credentials")
	}
}
