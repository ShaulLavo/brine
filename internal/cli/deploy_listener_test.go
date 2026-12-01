package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/ops"
	"github.com/ShaulLavo/brine/internal/plan"
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/spec"
	"github.com/ShaulLavo/brine/internal/store"
	"github.com/ShaulLavo/brine/internal/target"
	"github.com/ShaulLavo/brine/internal/transport"
)

type listenerChurnDeployHost struct {
	*firstDeployHost
	input   plan.Input
	inRange bool
	samples int
}

func (h *listenerChurnDeployHost) Call(ctx context.Context, remote transport.Target, request dispatch.Request) (result.Envelope, error) {
	response, err := h.firstDeployHost.Call(ctx, remote, request)
	if err != nil || request.Op != "deploy_state" && request.Op != "deploy_checkpoint" {
		return response, err
	}
	h.samples++
	ports := []target.Port{45006, 55650}
	port := ports[0]
	if h.prepared {
		port = ports[h.samples%len(ports)]
	}
	h.input.Snapshot.UsedPorts = target.Known([]target.Port{port})
	if h.inRange && h.prepared {
		h.input.Snapshot.UsedPorts = target.Known([]target.Port{20000})
	}
	review, err := plan.DeploymentReviewHash(h.input)
	if err != nil {
		return result.Envelope{}, err
	}
	switch value := response.Data.(type) {
	case dispatch.DeploymentState:
		value.ReviewHash = review
		response.Data = value
	case dispatch.DeploymentCheckpoint:
		value.ReviewHash = review
		response.Data = value
	}
	return response, nil
}

func TestCombinedDeployListenerChurnBetweenSteps(t *testing.T) {
	for _, inRange := range []bool{false, true} {
		t.Run(map[bool]string{false: "ephemeral UDP churn", true: "new in-range listener"}[inRange], func(t *testing.T) {
			host, deps, args, _, stderr := deploymentFixture(t)
			raw, err := os.ReadFile(offlineState(t))
			if err != nil {
				t.Fatal(err)
			}
			var state plan.BrineState
			if err = json.Unmarshal(raw, &state); err != nil {
				t.Fatal(err)
			}
			raw, err = os.ReadFile(offlineExamples + "fresh-host.json")
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := target.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			release := state.Releases[0]
			state = plan.BrineState{Target: snapshot.Identity, Generation: *snapshot.Generation.Value, Releases: []plan.CurrentRelease{}}
			client := &listenerChurnDeployHost{firstDeployHost: host, input: plan.Input{Desired: release.Desired, Image: release.Image, Snapshot: snapshot, State: state}, inRange: inRange}
			deps.OperationClient = client
			err = Execute(deps, args)
			if inRange {
				if result.ExitCode(err) != 5 || strings.Join(host.submitted, ",") != "preparation" {
					t.Fatal("listener drift did not stop before credentials", err, host.submitted)
				}
			} else if err != nil || strings.Join(host.submitted, ",") != "preparation,credentials,initialization,release" || client.samples < 4 {
				t.Fatal("UDP churn interrupted combined deploy", err, host.submitted, stderr.String())
			}
		})
	}
}

type udpSecretDeployHost struct {
	*firstDeployHost
	store       *store.Store
	input       plan.Input
	reservation store.DataReservation
	reserved    bool
}

func (h *udpSecretDeployHost) Call(ctx context.Context, remote transport.Target, request dispatch.Request) (result.Envelope, error) {
	wasPrepared := h.prepared
	response, err := h.firstDeployHost.Call(ctx, remote, request)
	if err != nil {
		return response, err
	}
	if !wasPrepared && h.prepared && !h.reserved {
		if _, err := h.store.ReserveDatabase(ctx, h.reservation); err != nil {
			return result.Envelope{}, err
		}
		h.reserved = true
	}
	if request.Op != "deploy_state" && request.Op != "deploy_checkpoint" {
		return response, nil
	}
	state, err := h.store.LoadBrineState(ctx, h.input.Snapshot.Identity, *h.input.Snapshot.Generation.Value)
	if err != nil {
		return result.Envelope{}, err
	}
	in := h.input
	in.State = state
	review, err := plan.DeploymentReviewHash(in)
	if err != nil {
		return result.Envelope{}, err
	}
	switch value := response.Data.(type) {
	case dispatch.DeploymentState:
		value.ReviewHash = review
		response.Data = value
	case dispatch.DeploymentCheckpoint:
		value.ReviewHash = review
		response.Data = value
	}
	return response, nil
}

func TestCombinedDeployUDPWithPreSetSecretAdvancesWithoutReReview(t *testing.T) {
	host, deps, args, _, stderr := deploymentFixture(t)
	raw, err := os.ReadFile(offlineState(t))
	if err != nil {
		t.Fatal(err)
	}
	var state plan.BrineState
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(offlineExamples + "fresh-host.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := target.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.LocalAddresses = target.Known([]string{"192.0.2.10"})
	snapshot.UDPSockets = target.Known([]target.UDPSocket{})
	release := state.Releases[0]
	release.Desired.UDP = &policy.UDPDesired{
		ContainerPort: 4433,
		Exposure:      spec.UDPPublic,
		Grant: policy.UDPGrant{
			App:           string(release.Desired.Name),
			Exposure:      spec.UDPPublic,
			BindAddress:   "192.0.2.10",
			ClientAddress: "relay.example.test",
			HostPorts:     policy.PortRange{Min: 4433, Max: 4435},
		},
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(t.Context(), stateDir); err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenReadWrite(t.Context(), stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, err := st.CreateOperation(t.Context(), ops.Intent{Kind: ops.SecretSet, App: string(release.Desired.Name), SecretRef: "api_key"}, "test-requester", "preset-secret-udp"); err != nil {
		t.Fatal(err)
	}
	before, err := st.LoadBrineState(t.Context(), snapshot.Identity, *snapshot.Generation.Value)
	if err != nil {
		t.Fatal(err)
	}
	if before.UDP == nil || len(before.UDP.Incarnations) != 1 || len(before.DataIncarnations) != 0 {
		t.Fatalf("expected secret-founded incarnation before database reservation: udp=%+v data=%+v", before.UDP, before.DataIncarnations)
	}

	client := &udpSecretDeployHost{
		firstDeployHost: host,
		store:           st,
		input:           plan.Input{Desired: release.Desired, Image: release.Image, Snapshot: snapshot},
		reservation: store.DataReservation{
			App:        string(release.Desired.Name),
			PolicyHash: "sha256:" + strings.Repeat("1", 64),
			Database: data.SQLiteDatabase{
				Name:              "main",
				PersistentRoot:    "/srv/brine/data",
				MountPath:         "/data",
				Filename:          "app.db",
				BackupDestination: "primary",
			},
			Destination: data.Destination{
				Reference:     "primary",
				Endpoint:      "https://storage.example",
				Region:        "region-1",
				Bucket:        "backups",
				BasePrefix:    "brine",
				CredentialRef: "primary",
			},
		},
	}
	deps.OperationClient = client
	if err := Execute(deps, args); err != nil {
		t.Fatalf("combined UDP deploy with pre-set secret failed: %v stderr=%s submitted=%v", err, stderr.String(), host.submitted)
	}
	if !client.reserved || strings.Join(host.submitted, ",") != "preparation,credentials,initialization,release" {
		t.Fatalf("expected full step progression without re-review: reserved=%v submitted=%v", client.reserved, host.submitted)
	}
	after, err := st.LoadBrineState(t.Context(), snapshot.Identity, *snapshot.Generation.Value)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.DataIncarnations) != 1 || after.DataIncarnations[0].ID != before.UDP.Incarnations[0].ID {
		t.Fatalf("expected v38 database reservation to bind same incarnation: before=%+v after=%+v", before.UDP.Incarnations, after.DataIncarnations)
	}
}
