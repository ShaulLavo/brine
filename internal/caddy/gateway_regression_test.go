package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type gatewayReadbackFailure struct{ *gatewayFixtureValidator }

func (*gatewayReadbackFailure) ReadLoaded(context.Context) ([]byte, error) {
	return nil, errors.New("loaded configuration unavailable")
}

func TestGatewayWithdrawalReadbackFences(t *testing.T) {
	m, root, main, state, v, reloader := gatewayManager(t)
	first, err := m.Apply(t.Context(), main, state, Put(gatewayFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Apply(t.Context(), main, first.Next, Put(gatewayOrdinary(t)))
	if err != nil {
		t.Fatal(err)
	}
	third, err := m.Apply(t.Context(), main, second.Next, Remove("ordinary"))
	if err != nil {
		t.Fatal(err)
	}
	m.validator = &gatewayReadbackFailure{v}
	err = m.SettleWithdrawal(t.Context(), main, second.Next, third.Next, "ordinary")
	var unknown *UnknownOutcomeError
	if !errors.As(err, &unknown) || unknown.Stage != "withdrawal-readback" {
		t.Fatal("readback must be unknown", err)
	}
	if _, err := m.Observe(); err == nil {
		t.Error("unknown readback left manager unfenced")
	}
	m.validator = v
	if _, err := m.Apply(t.Context(), main, third.Next, Put(gatewayOrdinary(t))); err == nil {
		t.Fatal("same manager published before reconciliation")
	}
	fresh, err := NewManager(root, v, reloader)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	if err := fresh.SettleWithdrawal(t.Context(), main, second.Next, third.Next, "ordinary"); err != nil {
		t.Fatal("fresh handle could not reconcile", err)
	}
}

func TestGatewayAutomationControls(t *testing.T) {
	cases := []struct {
		name  string
		value map[string]any
		allow bool
	}{
		{"off", map[string]any{"disable": true}, false},
		{"certificates off", map[string]any{"disable_certificates": true}, false},
		{"management skipped", map[string]any{"skip": []any{"brine.drops.example.net"}}, false},
		{"wildcard certificates skipped", map[string]any{"skip_certificates": []any{"*.drops.example.net"}}, false},
		{"redirects only", map[string]any{"disable_redirects": true}, true},
		{"unrelated skip", map[string]any{"skip": []any{"unrelated.example.org"}}, true},
		{"unrelated certificates", map[string]any{"skip_certificates": []any{"unrelated.example.org"}}, true},
		{"empty skips", map[string]any{"skip": []any{}, "skip_certificates": []any{}}, true},
	}
	for _, test := range cases {
		config := gatewayConfig(t)
		gatewayServer(config)["automatic_https"] = test.value
		err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil)
		if (err == nil) != test.allow {
			t.Errorf("%s allowed=%v, error=%v", test.name, test.allow, err)
		}
	}
}

func gatewayNegationSubtree(host, protected string) map[string]any {
	inner := gatewayOperatorRoute(map[string]any{"not": []any{map[string]any{"host": []any{protected}}}})
	outer := gatewayOperatorRoute(map[string]any{"host": []any{host}})
	outer["handle"] = []any{map[string]any{"handler": "subroute", "routes": []any{inner}}}
	return outer
}

func TestGatewayDisjointOuterHost(t *testing.T) {
	gatewayRouteControl(t, gatewayNegationSubtree("unrelated.example.org", "brine.drops.example.net"), true)
	gatewayRouteControl(t, gatewayNegationSubtree("unrelated.example.org", "*.drops.example.net"), true)
	gatewayRouteControl(t, gatewayNegationSubtree("*.example.org", "brine.drops.example.net"), true)
	gatewayRouteControl(t, gatewayNegationSubtree("x.drops.example.net", "brine.drops.example.net"), false)
}

func TestGatewayDisjointScopePreservesAppChecks(t *testing.T) {
	var config map[string]any
	if err := json.Unmarshal(gatewayGolden(t, "gateway-later-app.json"), &config); err != nil {
		t.Fatal(err)
	}
	server := gatewayServer(config)
	server["routes"] = append(server["routes"].([]any), gatewayNegationSubtree("unrelated.example.org", "app.example.org"))
	sites := map[string]Site{GatewayFile: gatewayFixture(t), "ordinary.caddy": gatewayOrdinary(t)}
	if err := checkAdapted(gatewayMarshal(t, config), sites, nil); err == nil {
		t.Fatal("gateway proof relaxed ordinary app route checks")
	}
}
