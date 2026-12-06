package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/transport"
)

// swappableHost serves each request through a real dispatcher bound to the
// build the host runs at that moment.
// dropPings makes every later ping lose its connection.
type swappableHost struct {
	source    string
	ops       []string
	factory   []string
	dropPings bool
}

func (h *swappableHost) Call(ctx context.Context, _ transport.Target, r dispatch.Request) (result.Envelope, error) {
	wire, err := dispatch.EncodeRequest(r)
	if err != nil {
		return result.Envelope{}, err
	}
	h.ops = append(h.ops, r.Op)
	if h.dropPings && r.Op == "ping" {
		return result.Envelope{}, result.TransportError(errors.New("connection reset"), result.TransportDiagnostics{})
	}
	source := h.source
	server := dispatch.NewServer("fixture", nil)
	server.Identity = func() (*string, *string) { return &source, nil }
	server.Binding = &dispatch.Binding{Source: &source}
	server.Factory = func(_ context.Context, op string) (*dispatch.Server, error) {
		h.factory = append(h.factory, op)
		if op == "ping" {
			return nil, nil
		}
		return nil, errors.New("fixture factory")
	}
	return server.Handle(ctx, bytes.NewReader(wire))
}

// The client pings build A once and then sends a mutation. The host has
// meanwhile switched to build B, whose dispatcher refuses the mutation before
// its factory runs; the client reports the mismatch with B's source.
func TestHostOfAnotherBuildRefusesAMutationAfterAMatchingPing(t *testing.T) {
	host := &swappableHost{source: clientSource}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "", host)
	target := transport.Target{Name: "box"}
	if _, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "inventory", RequestID: "first", Args: json.RawMessage(`{}`)}); err == nil || errorCode(err) == result.HostVersionMismatch {
		t.Fatal("matching host refused the first request", err)
	}
	other := "fixture+3333333333333333333333333333333333333333"
	host.source = other
	_, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "reconcile", RequestID: "mutation", Args: json.RawMessage(`{"dry_run":false}`)})
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.HostVersionMismatch {
		t.Fatal("swapped host ran the mutation", err)
	}
	details, ok := domain.Details().(*result.VersionDiagnostics)
	if !ok || details.HostSource == nil || *details.HostSource != other || details.Command != "brine upgrade --admin DEST --host-binary PATH --target box" {
		t.Fatalf("details %+v", domain.Details())
	}
	if strings.Join(host.ops, ",") != "ping,inventory,reconcile,ping" || strings.Join(host.factory, ",") != "ping,inventory,ping" {
		t.Fatal("requests", host.ops, "factory", host.factory)
	}
}

// The swapped host refuses the mutation and the connection drops during the
// diagnostic ping. The refusal is known, so it stays the result instead of a
// transport failure that would send the caller to reconcile.
func TestRefusedMutationStaysRefusedWhenTheDiagnosticPingFails(t *testing.T) {
	host := &swappableHost{source: clientSource}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "", host)
	target := transport.Target{Name: "box"}
	if _, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "inventory", RequestID: "first", Args: json.RawMessage(`{}`)}); errorCode(err) == result.HostVersionMismatch {
		t.Fatal("matching host refused the first request", err)
	}
	host.source = "fixture+3333333333333333333333333333333333333333"
	host.dropPings = true
	_, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "reconcile", RequestID: "mutation", Args: json.RawMessage(`{"dry_run":false}`)})
	if errorCode(err) != result.HostVersionMismatch {
		t.Fatal("refusal lost to the failed ping", err)
	}
	if strings.Join(host.ops, ",") != "ping,inventory,reconcile,ping" {
		t.Fatal("requests", host.ops)
	}
}

// A host that rolled back to a pre-binding build (such as v0.1.77) rejects the
// unknown source field with dispatch_invalid_request before anything runs. The
// client runs one diagnostic ping without replaying the request and reports
// host_version_mismatch with the restored version and upgrade remedy.
func TestRolledBackLegacyHostReportsVersionMismatchWithoutReplaying(t *testing.T) {
	host := &rollbackHost{version: "fixture", source: clientSource}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "", host)
	target := transport.Target{Name: "box"}
	if _, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "inventory", RequestID: "first", Args: json.RawMessage(`{}`)}); errorCode(err) == result.HostVersionMismatch {
		t.Fatal("matching host refused the first request", err)
	}
	host.legacy = true
	host.version = "0.1.77"
	_, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "reconcile", RequestID: "mutation", Args: json.RawMessage(`{"dry_run":false}`)})
	var domain *result.Error
	if !errors.As(err, &domain) || domain.Code() != result.HostVersionMismatch {
		t.Fatal("rollback did not report version mismatch:", err)
	}
	details, ok := domain.Details().(*result.VersionDiagnostics)
	if !ok || details.HostSource != nil || details.HostVersion != "0.1.77" || details.Command != "brine upgrade --admin DEST --host-binary PATH --target box" {
		t.Fatalf("details %+v", domain.Details())
	}
	if strings.Join(host.ops, ",") != "ping,inventory,reconcile,ping" {
		t.Fatal("unexpected request sequence (replayed?):", host.ops)
	}
}

// When the host still runs the matching build and returns
// dispatch_invalid_request, the diagnostic ping matches and the client keeps
// the original invalid-request error without replaying.
func TestMatchingHostKeepsInvalidRequestError(t *testing.T) {
	host := &rollbackHost{version: "fixture", source: clientSource, rejectInvalid: true}
	client := checkHostSource(Dependencies{Version: "fixture", BuildSettings: clientBuild}, "", host)
	target := transport.Target{Name: "box"}
	_, err := client.Call(t.Context(), target, dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "reconcile", RequestID: "bad", Args: json.RawMessage(`{"dry_run":false}`)})
	if errorCode(err) != result.DispatchInvalidRequest {
		t.Fatalf("got %v, want dispatch_invalid_request", err)
	}
	if strings.Join(host.ops, ",") != "ping,reconcile,ping" {
		t.Fatal("unexpected request sequence:", host.ops)
	}
}

type rollbackHost struct {
	version       string
	source        string
	legacy        bool
	rejectInvalid bool
	ops           []string
}

func (h *rollbackHost) Call(_ context.Context, _ transport.Target, r dispatch.Request) (result.Envelope, error) {
	h.ops = append(h.ops, r.Op)
	if r.Op == "ping" {
		var src *string
		if !h.legacy {
			s := h.source
			src = &s
		}
		return result.Success("ping", dispatch.PingData{ServerVersion: h.version, Source: src}), nil
	}
	if h.legacy && r.Source != "" {
		err := result.New(result.DispatchInvalidRequest, nil)
		return result.Failure(r.Op, err), err
	}
	if h.rejectInvalid {
		err := result.New(result.DispatchInvalidRequest, nil)
		return result.Failure(r.Op, err), err
	}
	return result.Success(r.Op, nil), nil
}

func errorCode(err error) result.Code {
	var domain *result.Error
	if errors.As(err, &domain) {
		return domain.Code()
	}
	return ""
}

// The production dispatcher binds requests to the binary's own source: a
// request from another build, or one from a host binary that claims no
// source, is refused before it runs.
func TestHostServeBindsRequestsToItsSource(t *testing.T) {
	if response, err := serveBound(t, clientBuild, clientSource); err != nil || !response.OK {
		t.Fatal("matching source refused", response, err)
	}
	for name, settings := range map[string][]debug.BuildSetting{"other build": {{Key: "vcs.revision", Value: "3333333333333333333333333333333333333333"}}, "unstamped host": nil} {
		if _, err := serveBound(t, settings, clientSource); errorCode(err) != result.HostVersionMismatch {
			t.Fatal(name, "ran a request from another build", err)
		}
	}
}

// serveBound sends one diagnose request with source through `brine host
// serve` of a binary built with settings.
func serveBound(t *testing.T, settings []debug.BuildSetting, source string) (*result.Envelope, error) {
	t.Helper()
	raw, err := dispatch.EncodeRequest(dispatch.Request{SchemaVersion: dispatch.SchemaVersion, Op: "diagnose", RequestID: "bound", Args: json.RawMessage(`{"app":""}`), Source: source})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = Execute(Dependencies{Context: context.Background(), Stdin: bytes.NewReader(raw), Stdout: &out, Stderr: &bytes.Buffer{}, Version: "fixture", BuildSettings: settings, HostUID: func() int { return 1000 }, HostDiagnose: diagnosticServer().Diagnose}, []string{"host", "serve"})
	response, decodeErr := dispatch.DecodeResponse(out.Bytes(), "diagnose")
	if decodeErr != nil {
		t.Fatal(out.String(), decodeErr)
	}
	return &response, err
}

// boundRequest stamps this test client's source on every request but ping,
// as the source-checked client does in front of every real transport.
func boundRequest(r dispatch.Request) dispatch.Request {
	if r.Op != "ping" && r.Source == "" {
		r.Source = clientSource
	}
	return r
}
