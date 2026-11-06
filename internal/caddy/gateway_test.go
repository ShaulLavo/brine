package caddy

import (
	"bytes"
	"encoding/json"
	"github.com/ShaulLavo/brine/internal/policy"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ShaulLavo/brine/internal/spec"
)

func gatewayFixture(t testing.TB) Site {
	t.Helper()
	site, err := CommittedGatewaySite(GatewayHead{Zone: spec.Domain("drops.example.net"), ManagePort: 21990, ViewPort: 21991, TLS: DNS01Cloudflare})
	if err != nil {
		t.Fatal(err)
	}
	return site
}

// Gateway goldens were captured with Caddy v2.11.9, commit 0d98caea58f794f88e709b1bef2880996a471bca,
// and caddy-dns/cloudflare v0.2.4, commit a8737d095ad5a48ca031cea6ab704057dbc2d250.
func gatewayGolden(t testing.TB, name string) []byte {
	t.Helper()
	return readGatewayFile(t, "testdata/"+name)
}

func TestGatewayPinnedFirstCandidate(t *testing.T) {
	if err := checkAdapted(gatewayGolden(t, "gateway-first.json"), map[string]Site{"0-brine-gateway.caddy": gatewayFixture(t)}, nil); err != nil {
		t.Fatal("real pinned first gateway candidate refused", err)
	}
}

func TestGatewayCommittedBytes(t *testing.T) {
	files := map[string][]byte{"0-brine-gateway.caddy": gatewayGolden(t, "gateway.caddy")}
	if _, err := boundSites(State{Sites: map[string]Site{"0-brine-gateway.caddy": gatewayFixture(t)}}, files); err != nil {
		t.Fatal("real pinned gateway bytes cannot be bound", err)
	}
}

func TestGatewayPolicyAndUnforgeableVariant(t *testing.T) {
	raw, err := os.ReadFile("../policy/testdata/operator.toml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := policy.Parse(append(raw, []byte("\n[drops]\nenabled=true\nzone=\"drops.example.net\"\n")...))
	if err != nil {
		t.Fatal(err)
	}
	site, err := NewGatewaySite(p)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := Render(site)
	if err != nil || !bytes.Equal(rendered, gatewayGolden(t, "gateway.caddy")) {
		t.Fatal("render differs", err)
	}
	for _, p := range []policy.Policy{{}, fixturePolicy(t)} {
		if _, err := NewGatewaySite(p); err == nil {
			t.Fatal("absent drops enabled gateway")
		}
	}
	if _, err := CommittedSite(policy.Desired{Name: gatewayName, Domains: []spec.Domain{"ordinary.example.net"}}, 20001); err == nil {
		t.Fatal("app forged gateway filename")
	}
	files := map[string][]byte{GatewayFile: rendered}
	if _, err := boundSites(State{Sites: map[string]Site{GatewayFile: fixtureSite(t)}}, files); err == nil {
		t.Fatal("filename alone accepted")
	}
	for _, zone := range []spec.Domain{"", "DROPS.example.net", "drops.example.net.", "*.example.net", "x\nimport /evil"} {
		if _, err := CommittedGatewaySite(GatewayHead{Zone: zone, ManagePort: 21990, ViewPort: 21991, TLS: DNS01Cloudflare}); err == nil {
			t.Fatal("forged zone accepted")
		}
	}
	for _, ports := range [][2]spec.Port{{0, 21991}, {21990, 80}, {21990, 21990}, {2019, 21991}} {
		if _, err := CommittedGatewaySite(GatewayHead{Zone: "drops.example.net", ManagePort: ports[0], ViewPort: ports[1], TLS: DNS01Cloudflare}); err == nil {
			t.Fatal("forged ports accepted")
		}
	}
	if _, err := CommittedGatewaySite(GatewayHead{Zone: "drops.example.net", ManagePort: 21990, ViewPort: 21991, TLS: "on-demand"}); err == nil {
		t.Fatal("unknown TLS mode accepted")
	}
}

func gatewayConfig(t testing.TB) map[string]any {
	t.Helper()
	var config map[string]any
	if err := json.Unmarshal(gatewayGolden(t, "gateway-first.json"), &config); err != nil {
		t.Fatal(err)
	}
	return config
}
func gatewayServer(config map[string]any) map[string]any {
	return config["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["srv0"].(map[string]any)
}
func gatewayPolicy(config map[string]any) map[string]any {
	return config["apps"].(map[string]any)["tls"].(map[string]any)["automation"].(map[string]any)["policies"].([]any)[0].(map[string]any)
}
func gatewayMarshal(t testing.TB, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func gatewayOperatorRoute(matchers ...any) map[string]any {
	route := map[string]any{"handle": []any{map[string]any{"handler": "static_response", "body": "operator"}}}
	if matchers != nil {
		route["match"] = matchers
	}
	return route
}

func TestGatewayNamespaceMatcherControls(t *testing.T) {
	cases := map[string]map[string]any{
		"exact":             gatewayOperatorRoute(map[string]any{"host": []any{"x.drops.example.net"}}),
		"management alias":  gatewayOperatorRoute(map[string]any{"host": []any{"BRINE.DROPS.EXAMPLE.NET."}}),
		"wildcard":          gatewayOperatorRoute(map[string]any{"host": []any{"*.drops.example.net"}}),
		"ancestor wildcard": gatewayOperatorRoute(map[string]any{"host": []any{"*.*.example.net"}}),
		"catch all":         gatewayOperatorRoute(),
		"path only":         gatewayOperatorRoute(map[string]any{"path": []any{"/only"}}),
		"negated":           gatewayOperatorRoute(map[string]any{"not": []any{map[string]any{"host": []any{"elsewhere.example.org"}}}}),
		"expression":        gatewayOperatorRoute(map[string]any{"expression": "true"}),
		"dynamic host":      gatewayOperatorRoute(map[string]any{"host": []any{"{http.request.host}"}}),
		"mixed OR":          gatewayOperatorRoute(map[string]any{"host": []any{"elsewhere.example.org"}}, map[string]any{"path": []any{"/only"}}),
		"mixed hosts":       gatewayOperatorRoute(map[string]any{"host": []any{"elsewhere.example.org", "x.drops.example.net"}}),
		"empty host":        gatewayOperatorRoute(map[string]any{"host": []any{}}),
		"nested":            {"handle": []any{map[string]any{"handler": "subroute", "routes": []any{gatewayOperatorRoute(map[string]any{"host": []any{"x.drops.example.net"}})}}}},
	}
	for name, route := range cases {
		t.Run(name, func(t *testing.T) { gatewayRouteControl(t, route, false) })
	}
	for _, host := range []string{"outside.example.org", "*.example.org", "drops.example.net", "deep.child.drops.example.net", "*.example.net"} {
		t.Run(host, func(t *testing.T) {
			route := gatewayOperatorRoute(map[string]any{"host": []any{host}, "expression": "true"})
			// The positive outer host proves its entire subtree disjoint.
			route["handle"] = []any{map[string]any{"handler": "subroute", "routes": []any{gatewayOperatorRoute()}}}
			gatewayRouteControl(t, route, true)
		})
	}
}

func gatewayRouteControl(t testing.TB, route map[string]any, allow bool) {
	t.Helper()
	config := gatewayConfig(t)
	server := gatewayServer(config)
	server["routes"] = append(server["routes"].([]any), route)
	raw := gatewayMarshal(t, config)
	before := slices.Clone(raw)
	err := checkAdapted(raw, map[string]Site{GatewayFile: gatewayFixture(t)}, nil)
	if (err == nil) != allow {
		t.Fatalf("allowed=%v, error=%v", allow, err)
	}
	if !bytes.Equal(before, raw) {
		t.Fatal("semantic check mutated candidate")
	}
}

func TestGatewayWholeCandidateRefusals(t *testing.T) {
	mutations := map[string]func(map[string]any){
		"error catchall": func(c map[string]any) {
			gatewayServer(c)["errors"] = map[string]any{"routes": []any{gatewayOperatorRoute()}}
		},
		"named catchall": func(c map[string]any) {
			gatewayServer(c)["named_routes"] = map[string]any{"catchall": gatewayOperatorRoute()}
		},
		"other server catchall": func(c map[string]any) {
			c["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["other"] = map[string]any{"routes": []any{gatewayOperatorRoute()}}
		},
		"reordered": func(c map[string]any) {
			routes := gatewayServer(c)["routes"].([]any)
			routes[0], routes[2] = routes[2], routes[0]
		},
		"duplicate": func(c map[string]any) {
			s := gatewayServer(c)
			s["routes"] = append(s["routes"].([]any), s["routes"].([]any)[0])
		},
		"wrong TLS subjects":   func(c map[string]any) { gatewayPolicy(c)["subjects"] = []any{"*.drops.example.net"} },
		"wrong provider":       func(c map[string]any) { gatewayProvider(gatewayPolicy(c))["name"] = "other" },
		"hardcoded dummy":      func(c map[string]any) { gatewayProvider(gatewayPolicy(c))["api_token"] = gatewayValidationToken },
		"wrong env name":       func(c map[string]any) { gatewayProvider(gatewayPolicy(c))["api_token"] = "{env.OTHER}" },
		"early substitution":   func(c map[string]any) { gatewayProvider(gatewayPolicy(c))["api_token"] = "{$BRINE_ACME_DNS_TOKEN}" },
		"extra provider token": func(c map[string]any) { gatewayProvider(gatewayPolicy(c))["zone_token"] = "not-a-credential" },
		"other challenge": func(c map[string]any) {
			gatewayPolicy(c)["issuers"].([]any)[0].(map[string]any)["challenges"].(map[string]any)["http"] = map[string]any{}
		},
		"on demand": func(c map[string]any) { gatewayPolicy(c)["on_demand"] = true },
		"extra CA": func(c map[string]any) {
			gatewayPolicy(c)["issuers"].([]any)[0].(map[string]any)["ca"] = "https://ca.example.org"
		},
		"force automate": func(c map[string]any) {
			c["apps"].(map[string]any)["tls"].(map[string]any)["certificates"] = map[string]any{"automate": []any{"brine.drops.example.net"}}
		},
		"duplicate TLS policy": func(c map[string]any) { gatewayAppendPolicy(c, gatewayPolicy(c)) },
		"additional exact TLS policy": func(c map[string]any) {
			gatewayAppendPolicy(c, map[string]any{"subjects": []any{"x.drops.example.net"}})
		},
		"additional alias TLS policy": func(c map[string]any) {
			gatewayAppendPolicy(c, map[string]any{"subjects": []any{"BRINE.DROPS.EXAMPLE.NET."}})
		},
		"default TLS policy":  func(c map[string]any) { gatewayAppendPolicy(c, map[string]any{}) },
		"foreign env payload": func(c map[string]any) { gatewayServer(c)["tag"] = "{env.BRINE_ACME_DNS_TOKEN}" },
		"foreign env key":     func(c map[string]any) { c["{env.OTHER}"] = "irrelevant" },
		"logging":             func(c map[string]any) { gatewayServer(c)["logs"] = map[string]any{} },
		"wrong listener":      func(c map[string]any) { gatewayServer(c)["listen"] = []any{":8080"} },
	}
	for name, mutate := range mutations {
		t.Run(name, gatewayMutationControl(mutate))
	}
	for _, replacement := range [][2]string{{"127.0.0.1:21991", "127.0.0.1:21992"}, {"1000000", "999999"}, {`"terminal":true`, `"terminal":false`}} {
		raw := bytes.Replace(gatewayGolden(t, "gateway-first.json"), []byte(replacement[0]), []byte(replacement[1]), 1)
		if err := checkAdapted(raw, map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
			t.Fatal("changed gateway route accepted")
		}
	}
}
func gatewayAppendPolicy(c map[string]any, value map[string]any) {
	automation := c["apps"].(map[string]any)["tls"].(map[string]any)["automation"].(map[string]any)
	automation["policies"] = append(automation["policies"].([]any), value)
}

func gatewayOrdinary(t testing.TB) Site {
	t.Helper()
	site, err := CommittedSite(policy.Desired{Name: "ordinary", Domains: []spec.Domain{"app.example.org"}}, 20001)
	if err != nil {
		t.Fatal(err)
	}
	return site
}
func TestGatewayPinnedSubsequentAppAndWithdrawal(t *testing.T) {
	sites := map[string]Site{GatewayFile: gatewayFixture(t), "ordinary.caddy": gatewayOrdinary(t)}
	raw := gatewayGolden(t, "gateway-later-app.json")
	if err := checkAdapted(raw, sites, map[string]Site{GatewayFile: gatewayFixture(t)}); err != nil {
		t.Fatal(err)
	}
	if err := checkAdapted(gatewayGolden(t, "gateway-first.json"), map[string]Site{GatewayFile: gatewayFixture(t)}, sites); err != nil {
		t.Fatal(err)
	}
	if err := checkAdapted(raw, map[string]Site{"ordinary.caddy": gatewayOrdinary(t)}, sites); err == nil {
		t.Fatal("gateway omission accepted")
	}
	for _, host := range []spec.Domain{"x.drops.example.net", "BRINE.DROPS.EXAMPLE.NET.", "*.drops.example.net"} {
		app := gatewayOrdinary(t)
		app.domains = []spec.Domain{host}
		sites["ordinary.caddy"] = app
		if err := checkAdapted(raw, sites, nil); err == nil {
			t.Fatal("namespace app accepted")
		}
	}
}

func TestGatewayJSONAndNoGatewayControls(t *testing.T) {
	raw := gatewayGolden(t, "gateway-first.json")
	for _, unsafe := range [][]byte{append(slices.Clone(raw), []byte("{}")...), bytes.Replace(raw, []byte(`"module":"acme"`), []byte(`"module":"other","module":"acme"`), 1), bytes.Replace(raw, []byte(gatewayTokenPlaceholder), []byte(`{\u0065nv.BRINE_ACME_DNS_TOKEN}`), 1)} {
		err := checkAdapted(unsafe, map[string]Site{GatewayFile: gatewayFixture(t)}, nil)
		// JSON escapes represent the same literal placeholder, so only that control passes.
		escaped := bytes.Contains(unsafe, []byte(`\u0065nv`))
		if (err == nil) != escaped {
			t.Fatal("JSON control differs", err)
		}
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(adaptedGolden), &config); err != nil {
		t.Fatal(err)
	}
	config["operator_metadata"] = "{env.ORDINARY_BEHAVIOR_UNCHANGED}"
	if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{"hello.caddy": fixtureSite(t)}, nil); err != nil {
		t.Fatal("no-gateway behavior changed", err)
	}
}

func gatewayMutationControl(mutate func(map[string]any)) func(*testing.T) {
	return func(t *testing.T) {
		config := gatewayConfig(t)
		mutate(config)
		if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
			t.Fatal("unsafe whole candidate accepted")
		}
	}
}

func readGatewayFile(t testing.TB, path string) []byte {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestGatewayUnrelatedAccessLogsRemainOffForNamespace(t *testing.T) {
	config := gatewayConfig(t)
	server := gatewayServer(config)
	logs := map[string]any{"logger_names": map[string]any{"www.example.com": []any{"log0"}}, "skip_unmapped_hosts": true}
	server["logs"] = logs
	if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err != nil {
		t.Fatal("unrelated access logs refused", err)
	}
	logs["logger_names"].(map[string]any)["*.drops.example.net"] = []any{"log1"}
	if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
		t.Fatal("mapped namespace logger accepted")
	}
}

func TestGatewayAccessLoggingSkipControls(t *testing.T) {
	for _, skipped := range []string{"*.drops.example.net.", "brine.drops.example.net", "*.elsewhere.example.org"} {
		config := gatewayConfig(t)
		gatewayServer(config)["logs"] = map[string]any{"skip_hosts": []any{skipped}}
		if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
			t.Fatal("incomplete logging skip accepted", skipped)
		}
	}
	config := gatewayConfig(t)
	logs := map[string]any{"skip_hosts": []any{"*.drops.example.net"}, "logger_names": map[string]any{"www.example.com": []any{"operator"}}}
	gatewayServer(config)["logs"] = logs
	if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err != nil {
		t.Fatal("pinned adapter logging skip refused", err)
	}
	logs["trace"] = true
	if err := checkAdapted(gatewayMarshal(t, config), map[string]Site{GatewayFile: gatewayFixture(t)}, nil); err == nil {
		t.Fatal("trace enabled despite logging skip")
	}
}
