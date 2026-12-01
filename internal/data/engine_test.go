package data

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestEngineOperationsRefuseBeforeFilesystemEffects(t *testing.T) {
	ctx := context.Background()
	for _, target := range []ObservationTarget{{}, {kind: EngineKind("foreign")}} {
		if _, err := ObserveEngine(ctx, target, time.Second); err == nil {
			t.Fatal("unimplemented engine observation admitted")
		}
	}
	for _, target := range []CaptureTarget{{}, {kind: EngineKind("foreign")}} {
		if _, err := CaptureEngine(ctx, target, time.Second); err == nil {
			t.Fatal("unimplemented engine capture admitted")
		}
	}
	if _, err := CaptureEngine(ctx, SQLiteCaptureTarget(SQLiteCaptureRequest{StagingRoot: t.TempDir()}), 0); err == nil {
		t.Fatal("unbounded capture admitted")
	}
}

func TestStartupIdentityRequiresSettledOwnedSQLiteBinding(t *testing.T) {
	p := StartupIdentity{Engine: EngineSQLite, IncarnationID: AppIncarnationID(strings.Repeat("a", 32)), DatabaseID: DatabaseID(strings.Repeat("b", 32)), BindingID: ReplicaBindingID(strings.Repeat("c", 32)), EpochID: ReplicaEpochID(strings.Repeat("d", 32)), Fence: StartupUnfenced, Ownership: DestinationLocal, SourceSettled: true}
	if !p.Allows(EngineSQLite) || p.Allows("foreign") {
		t.Fatal("startup proof did not bind the engine identity")
	}
	for _, mutate := range []func(*StartupIdentity){
		func(p *StartupIdentity) { p.Engine = "unknown" },
		func(p *StartupIdentity) { p.Fence = StartupFenceHeld },
		func(p *StartupIdentity) { p.Fence = "" },
		func(p *StartupIdentity) { p.Ownership = DestinationForeign },
		func(p *StartupIdentity) { p.SourceSettled = false },
		func(p *StartupIdentity) { p.EpochID = "" },
	} {
		bad := p
		mutate(&bad)
		if bad.Allows(EngineSQLite) {
			t.Fatal("unknown startup identity authorized")
		}
	}
}
