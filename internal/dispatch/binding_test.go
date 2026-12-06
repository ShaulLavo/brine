package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
)

const boundSource = "0.1.78+1111111111111111111111111111111111111111"

func TestPingRequestStaysFrozen(t *testing.T) {
	wire, err := EncodeRequest(Request{SchemaVersion: SchemaVersion, Op: "ping", RequestID: "frozen", Args: json.RawMessage(`{}`)})
	if err != nil || string(wire) != `{"schema_version":1,"op":"ping","request_id":"frozen","args":{}}`+"\n" {
		t.Fatalf("ping request changed: %q %v", wire, err)
	}
	if _, err := DecodeRequest([]byte(`{"schema_version":1,"op":"ping","request_id":"frozen","args":{},"source":"` + boundSource + `"}`)); err == nil {
		t.Fatal("ping accepted a source")
	}
}

func TestRequestsButPingRequireASource(t *testing.T) {
	for name, source := range map[string]string{
		"missing":  ``,
		"empty":    `,"source":""`,
		"space":    `,"source":"0.1.78 +abc"`,
		"control":  `,"source":"0.1.78\u0000"`,
		"number":   `,"source":1`,
		"oversize": `,"source":"` + strings.Repeat("a", maxSourceBytes+1) + `"`,
	} {
		raw := `{"schema_version":1,"op":"inventory","request_id":"bound","args":{}` + source + `}`
		if _, err := DecodeRequest([]byte(raw)); err == nil {
			t.Fatal("accepted a request with source", name)
		}
	}
	request, err := DecodeRequest([]byte(`{"schema_version":1,"op":"inventory","request_id":"bound","args":{},"source":"` + boundSource + `"}`))
	if err != nil || request.Source != boundSource {
		t.Fatal(request, err)
	}
}

// A bound dispatcher refuses a request from another build before the factory
// opens the runtime or takes any lease, and still answers ping.
func TestBindingRefusesAnotherSourceBeforeTheFactory(t *testing.T) {
	own := boundSource
	for name, binding := range map[string]*Binding{"other source": {Source: &own}, "no source": {}} {
		t.Run(name, func(t *testing.T) { assertBindingRefuses(t, binding) })
	}
}

func assertBindingRefuses(t *testing.T, binding *Binding) {
	fake := &inventoryFake{}
	server := NewServer("test", fake)
	server.Binding = binding
	factoryCalls := 0
	server.Factory = func(context.Context, string) (*Server, error) {
		factoryCalls++
		return nil, nil
	}
	wire, err := EncodeRequest(Request{SchemaVersion: SchemaVersion, Op: "inventory", RequestID: "bound", Args: json.RawMessage(`{}`), Source: "0.1.77+2222222222222222222222222222222222222222"})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Handle(context.Background(), strings.NewReader(string(wire)))
	if response.Error == nil || response.Error.Code != result.HostVersionMismatch || result.ExitCode(err) != 3 || fake.calls != 0 || factoryCalls != 0 {
		t.Fatalf("response=%+v err=%v inventory=%d factory=%d", response, err, fake.calls, factoryCalls)
	}
	if response, err := server.Handle(context.Background(), strings.NewReader(`{"schema_version":1,"op":"ping","request_id":"bound","args":{}}`)); err != nil || !response.OK {
		t.Fatal("bound dispatcher refused ping", response, err)
	}
}

func TestBindingRunsTheSameSource(t *testing.T) {
	own := boundSource
	fake := &inventoryFake{}
	server := NewServer("test", fake)
	server.Binding = &Binding{Source: &own}
	wire, err := EncodeRequest(Request{SchemaVersion: SchemaVersion, Op: "inventory", RequestID: "bound", Args: json.RawMessage(`{}`), Source: own})
	if err != nil {
		t.Fatal(err)
	}
	// The fake's empty snapshot fails validation after collection; the
	// request ran.
	if _, err := server.Handle(context.Background(), strings.NewReader(string(wire))); errorCodeOf(err) == result.HostVersionMismatch || fake.calls != 1 {
		t.Fatal(err, fake.calls)
	}
}

// A bound dispatcher checks source before operation lookup or argument
// decoding, so a changed operation name or argument shape across builds
// returns host_version_mismatch instead of invalid_request or refused op.
func TestBindingReportsMismatchBeforeOpLookupOrArgDecode(t *testing.T) {
	own := boundSource
	other := "0.1.77+2222222222222222222222222222222222222222"
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "unknown operation",
			raw:  `{"schema_version":1,"op":"future_operation","request_id":"bound","source":"` + other + `","args":{"new_flag":true}}`,
		},
		{
			name: "changed argument fields",
			raw:  `{"schema_version":1,"op":"apply","request_id":"bound","source":"` + other + `","args":{"renamed_field":true}}`,
		},
		{
			name: "null arguments",
			raw:  `{"schema_version":1,"op":"inventory","request_id":"bound","source":"` + other + `","args":null}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertBindingMismatchBeforeLookup(t, own, tc.raw)
		})
	}
}

func assertBindingMismatchBeforeLookup(t *testing.T, own, raw string) {
	t.Helper()
	fake := &inventoryFake{}
	server := NewServer("test", fake)
	server.Binding = &Binding{Source: &own}
	response, err := server.Handle(context.Background(), strings.NewReader(raw))
	if response.Error == nil || response.Error.Code != result.HostVersionMismatch || result.ExitCode(err) != 3 || fake.calls != 0 {
		t.Fatalf("response=%+v err=%v calls=%d", response, err, fake.calls)
	}
}

func errorCodeOf(err error) result.Code {
	var domain *result.Error
	if errors.As(err, &domain) {
		return domain.Code()
	}
	return ""
}
