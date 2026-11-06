package caddy

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/spec"
)

var errGatewayConfig = errors.New("caddy: gateway namespace, TLS or environment configuration differs")

func expectedGatewayRoutes(g *gatewaySite) []map[string]any {
	return []map[string]any{
		expectedGatewayRoute("brine."+g.namespace.Zone(), g.manage, 16000),
		expectedGatewayRoute("*."+g.namespace.Zone(), g.view, 1000000),
	}
}

func expectedGatewayRoute(host string, port spec.Port, limit float64) map[string]any {
	return map[string]any{
		"match": []any{map[string]any{"host": []any{host}}},
		"handle": []any{map[string]any{"handler": "subroute", "routes": []any{map[string]any{
			"handle": []any{map[string]any{"handler": "request_body", "max_size": limit}, expectedProxy(uint16(port))},
		}}}},
		"terminal": true,
	}
}

func expectedGatewayTLS(g *gatewaySite) map[string]any {
	return map[string]any{
		"subjects": []any{"brine." + g.namespace.Zone(), "*." + g.namespace.Zone()},
		"issuers": []any{map[string]any{
			"module": "acme", "challenges": map[string]any{"dns": map[string]any{"provider": map[string]any{
				"name": "cloudflare", "api_token": gatewayTokenPlaceholder,
			}}},
		}},
	}
}

type gatewayConfigChecker struct {
	gateway  *gatewaySite
	zones    []string
	expected []map[string]any
}

func checkGatewayConfig(raw []byte, next, previous map[string]Site) error {
	g := gatewayIn(next)
	old := gatewayIn(previous)
	if g == nil && old == nil {
		return nil
	}
	if validManagedLogJSON(raw) != nil || !gatewaySiteKeys(next) || !gatewaySiteKeys(previous) {
		return errGatewayConfig
	}
	c := gatewayConfigChecker{gateway: g}
	if g != nil {
		c.zones = append(c.zones, g.namespace.Zone())
		c.expected = expectedGatewayRoutes(g)
	}
	if old != nil {
		c.zones = append(c.zones, old.namespace.Zone())
	}
	c.zones = slices.Compact(c.zones)
	if err := c.sites(next); err != nil {
		return err
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil {
		return errGatewayConfig
	}
	apps := gatewayObject(config["apps"])
	if err := c.servers(gatewayObject(gatewayObject(apps["http"])["servers"])); err != nil {
		return err
	}
	if err := c.tls(gatewayObject(apps["tls"])); err != nil {
		return err
	}
	if gatewayContainsEnvironment(config) {
		return errGatewayConfig
	}
	return nil
}

func gatewaySiteKeys(sites map[string]Site) bool {
	for file, site := range sites {
		if site.gateway != nil && file != GatewayFile {
			return false
		}
	}
	return true
}

func (c gatewayConfigChecker) sites(sites map[string]Site) error {
	for _, site := range sites {
		if site.gateway != nil {
			continue
		}
		if slices.ContainsFunc(site.domains, func(domain spec.Domain) bool { return c.overlaps(string(domain)) }) {
			return errGatewayConfig
		}
	}
	return nil
}

func gatewayObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func (c gatewayConfigChecker) servers(servers map[string]any) error {
	for _, value := range servers {
		if err := c.server(gatewayObject(value)); err != nil {
			return err
		}
	}
	return nil
}

func (c gatewayConfigChecker) server(server map[string]any) error {
	routes, _ := server["routes"].([]any)
	matched, last := 0, -1
	for _, route := range routes {
		index := slices.IndexFunc(c.expected, func(expected map[string]any) bool { return reflect.DeepEqual(route, expected) })
		if index < 0 && !c.disjoint(route) {
			return errGatewayConfig
		}
		if index < 0 {
			continue
		}
		if index <= last {
			return errGatewayConfig
		}
		matched, last = matched+1, index
	}
	if matched > 0 && (matched != 2 || !reflect.DeepEqual(server["listen"], []any{":443"}) || !c.accessLoggingOff(server["logs"]) || !c.automationEnabled(server["automatic_https"])) {
		return errGatewayConfig
	}
	if !c.routesDisjoint(gatewayObject(server["errors"])["routes"]) {
		return errGatewayConfig
	}
	for _, route := range gatewayObject(server["named_routes"]) {
		if !c.disjoint(route) {
			return errGatewayConfig
		}
	}
	return nil
}

func (c gatewayConfigChecker) automationEnabled(value any) bool {
	if value == nil {
		return true
	}
	automation, ok := value.(map[string]any)
	if !ok || automation["disable"] == true || automation["disable_certificates"] == true {
		return false
	}
	for _, key := range []string{"skip", "skip_certificates"} {
		if !c.automationExclusions(automation[key]) {
			return false
		}
	}
	return true
}

func (c gatewayConfigChecker) automationExclusions(value any) bool {
	if value == nil {
		return true
	}
	subjects, ok := value.([]any)
	return ok && (len(subjects) == 0 || c.subjectsDisjoint(subjects))
}

// The pinned server checks logger_names before skip_hosts, then falls back to
// !skip_unmapped_hosts. Unrelated named access logs remain unchanged only when
// mappings are disjoint and the wildcard is skipped or unmapped hosts are skipped.
func (c gatewayConfigChecker) accessLoggingOff(value any) bool {
	if value == nil {
		return true
	}
	logs := gatewayObject(value)
	if logs["trace"] == true || logs["should_log_credentials"] == true {
		return false
	}
	for name := range gatewayObject(logs["logger_names"]) {
		if c.overlaps(name) {
			return false
		}
	}
	if logs["skip_unmapped_hosts"] == true {
		return true
	}
	skipped, ok := logs["skip_hosts"].([]any)
	if !ok || c.gateway == nil {
		return false
	}
	return slices.ContainsFunc(skipped, func(value any) bool {
		host, ok := value.(string)
		return ok && strings.EqualFold(host, "*."+c.gateway.namespace.Zone())
	})
}

func (c gatewayConfigChecker) routesDisjoint(value any) bool {
	if value == nil {
		return true
	}
	routes, ok := value.([]any)
	return ok && !slices.ContainsFunc(routes, func(route any) bool { return !c.disjoint(route) })
}

// Each matcher is ORed with its siblings. A positive host constraint within
// every matcher proves disjointness even for nested handlers, not or expression
// constraints. Without it, no other matcher is treated as an exemption.
func (c gatewayConfigChecker) disjoint(value any) bool {
	route := gatewayObject(value)
	matchers, ok := route["match"].([]any)
	if !ok || len(matchers) == 0 {
		return false
	}
	return !slices.ContainsFunc(matchers, func(matcher any) bool { return !c.matcherDisjoint(gatewayObject(matcher)) })
}

func (c gatewayConfigChecker) matcherDisjoint(matcher map[string]any) bool {
	hosts, ok := matcher["host"].([]any)
	if !ok || len(hosts) == 0 {
		return false
	}
	return !slices.ContainsFunc(hosts, func(value any) bool {
		host, ok := value.(string)
		return !ok || c.overlaps(host)
	})
}

func (c gatewayConfigChecker) overlaps(pattern string) bool {
	return slices.ContainsFunc(c.zones, func(zone string) bool { return gatewayHostOverlap(pattern, zone) })
}

// Caddy host wildcards consume one whole DNS label. Unknown or dynamic patterns
// refuse. Case and the DNS root dot cannot turn an alias into a disjoint host.
func gatewayHostOverlap(pattern, zone string) bool {
	pattern = strings.ToLower(strings.TrimSuffix(pattern, "."))
	labels := strings.Split(pattern, ".")
	if pattern == "*" || pattern == "" {
		return true
	}
	for _, label := range labels {
		if label == "*" {
			continue
		}
		if !gatewayDNSLabel(label) {
			return true
		}
	}
	target := strings.Split("*."+zone, ".")
	if len(labels) != len(target) {
		return false
	}
	for index, label := range labels {
		if index > 0 && label != "*" && label != target[index] {
			return false
		}
	}
	return true
}

func gatewayDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, char := range label {
		if char != '-' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func (c gatewayConfigChecker) tls(tls map[string]any) error {
	automation := gatewayObject(tls["automation"])
	policies, _ := automation["policies"].([]any)
	matched := 0
	var expected map[string]any
	if c.gateway != nil {
		expected = expectedGatewayTLS(c.gateway)
	}
	for _, value := range policies {
		policy := gatewayObject(value)
		if expected != nil && reflect.DeepEqual(policy, expected) {
			matched++
			gatewayProvider(policy)["api_token"] = ""
			continue
		}
		if !c.subjectsDisjoint(policy["subjects"]) {
			return errGatewayConfig
		}
	}
	if c.gateway != nil && matched != 1 {
		return errGatewayConfig
	}
	return c.certificates(gatewayObject(tls["certificates"]))
}

func gatewayProvider(policy map[string]any) map[string]any {
	issuers := policy["issuers"].([]any)
	return gatewayObject(gatewayObject(gatewayObject(gatewayObject(issuers[0])["challenges"])["dns"])["provider"])
}

func (c gatewayConfigChecker) subjectsDisjoint(value any) bool {
	subjects, ok := value.([]any)
	if !ok || len(subjects) == 0 {
		return false
	}
	return !slices.ContainsFunc(subjects, func(value any) bool {
		subject, ok := value.(string)
		return !ok || c.overlaps(subject)
	})
}

func (c gatewayConfigChecker) certificates(loaders map[string]any) error {
	for name, value := range loaders {
		// Other certificate loaders do not expose subjects for a disjointness proof.
		if name != "automate" || !c.subjectsDisjoint(value) {
			return errGatewayConfig
		}
	}
	return nil
}

func gatewayContainsEnvironment(value any) bool {
	switch value := value.(type) {
	case string:
		return strings.Contains(value, "{env.") || strings.Contains(value, "{$")
	case []any:
		return slices.ContainsFunc(value, gatewayContainsEnvironment)
	case map[string]any:
		return gatewayEnvironmentMap(value)
	default:
		return false
	}
}

func gatewayEnvironmentMap(object map[string]any) bool {
	for key, value := range object {
		if gatewayContainsEnvironment(key) || gatewayContainsEnvironment(value) {
			return true
		}
	}
	return false
}
