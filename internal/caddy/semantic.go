package caddy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
)

// Routing expectations come from committed control state, independently of
// both the root lexer and Caddy's adapter. Hashes alone cannot bind routing.
func boundSites(state State, files map[string][]byte) (map[string]Site, error) {
	if len(state.Sites) != len(files) {
		return nil, errors.New("caddy: committed site manifest required")
	}
	for name, site := range state.Sites {
		content, err := Render(site)
		if err != nil || string(site.name)+".caddy" != name || !bytes.Equal(content, files[name]) {
			return nil, errors.New("caddy: committed site manifest differs from files")
		}
	}
	sites := maps.Clone(state.Sites)
	if sites == nil {
		sites = map[string]Site{}
	}
	return sites, nil
}

func expectedRoute(site Site) []map[string]any {
	if site.gateway != nil {
		return expectedGatewayRoutes(site.gateway)
	}
	if site.managed != nil {
		return []map[string]any{expectedManagedRoute(site)}
	}
	return []map[string]any{expectedPlainRoute(site)}
}

func expectedPlainRoute(site Site) map[string]any {
	hosts := make([]any, len(site.domains))
	for i, domain := range site.domains {
		hosts[i] = string(domain)
	}
	return map[string]any{
		"match": []any{map[string]any{"host": hosts}},
		"handle": []any{map[string]any{"handler": "subroute", "routes": []any{map[string]any{
			"handle": []any{
				map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{"X-Content-Type-Options": []any{"nosniff"}}}},
				map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{"Referrer-Policy": []any{"no-referrer"}}}},
				map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]any{"dial": fmt.Sprintf("127.0.0.1:%d", site.port)}}},
			},
		}}}},
		"terminal": true,
	}
}

type adaptedServer struct {
	Routes []json.RawMessage `json:"routes"`
	Errors struct {
		Routes []json.RawMessage `json:"routes"`
	} `json:"errors"`
}
type adaptedConfig struct {
	Apps struct {
		HTTP struct {
			Servers map[string]adaptedServer `json:"servers"`
		} `json:"http"`
	} `json:"apps"`
}
type adaptedHandler struct {
	Handler string          `json:"handler"`
	Routes  json.RawMessage `json:"routes"`
	Errors  json.RawMessage `json:"errors"`
}
type adaptedRoute struct {
	Match  []map[string]json.RawMessage `json:"match"`
	Handle []adaptedHandler             `json:"handle"`
}

var errAdaptedRoutes = errors.New("caddy: adapted routes differ from expected Brine sites")

type routeChecker struct {
	protected      map[string]bool
	owners         map[string]string
	expected       map[string][]map[string]any
	seen           map[string]map[int]bool
	gatewayDomains map[string]bool
	gatewayZones   []string
}

func newRouteChecker(next, previous map[string]Site) (*routeChecker, error) {
	c := &routeChecker{protected: map[string]bool{}, owners: map[string]string{}, expected: map[string][]map[string]any{}, seen: map[string]map[int]bool{}}
	for _, site := range previous {
		c.addGateway(site)
		for _, domain := range site.domains {
			c.protected[string(domain)] = true
		}
	}
	for file, site := range next {
		if err := c.addSite(file, site); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *routeChecker) addSite(file string, site Site) error {
	if site.name == "" {
		return errAdaptedRoutes
	}
	c.addGateway(site)
	c.expected[file] = expectedRoute(site)
	c.seen[file] = map[int]bool{}
	for _, domain := range site.domains {
		host := string(domain)
		if _, exists := c.owners[host]; exists {
			return errAdaptedRoutes
		}
		c.owners[host], c.protected[host] = file, true
	}
	return nil
}

func (c *routeChecker) addGateway(site Site) {
	if site.gateway == nil {
		return
	}
	c.gatewayZones = append(c.gatewayZones, site.gateway.namespace.Zone())
	if c.gatewayDomains == nil {
		c.gatewayDomains = map[string]bool{}
	}
	for _, domain := range site.domains {
		c.gatewayDomains[string(domain)] = true
	}
}

// The gateway checker has already proved this subtree cannot receive gateway
// requests. Keep ordinary app checks while carrying that ancestor proof down.
func (c *routeChecker) gatewayScope(raw json.RawMessage) *routeChecker {
	if len(c.gatewayDomains) == 0 {
		return c
	}
	var value any
	checker := gatewayConfigChecker{zones: c.gatewayZones}
	if json.Unmarshal(raw, &value) != nil || !checker.disjoint(value) {
		return c
	}
	scoped := *c
	scoped.protected = maps.Clone(c.protected)
	for domain := range c.gatewayDomains {
		delete(scoped.protected, domain)
	}
	scoped.gatewayDomains, scoped.gatewayZones = nil, nil
	return &scoped
}

// Checks complete pinned-adapter routes, not host strings in arbitrary payloads.
func checkAdapted(data []byte, next, previous map[string]Site) error {
	if err := verifyManagedSitesLogging(data, next); err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxSetBytes || len(bytes.TrimSpace(data)) == 0 || bytes.TrimSpace(data)[0] != '{' {
		return errAdaptedRoutes
	}
	if err := checkGatewayConfig(data, next, previous); err != nil {
		return err
	}
	var config adaptedConfig
	if json.Unmarshal(data, &config) != nil {
		return errAdaptedRoutes
	}
	c, err := newRouteChecker(next, previous)
	if err != nil {
		return err
	}
	for _, server := range config.Apps.HTTP.Servers {
		if err := c.routes(server.Routes, true); err != nil {
			return err
		}
		if err := c.routes(server.Errors.Routes, false); err != nil {
			return err
		}
	}
	for file, routes := range c.expected {
		if len(c.seen[file]) != len(routes) {
			return errAdaptedRoutes
		}
	}
	return nil
}

func (c *routeChecker) routes(routes []json.RawMessage, top bool) error {
	for _, raw := range routes {
		if err := c.route(raw, top); err != nil {
			return err
		}
	}
	return nil
}

func (c *routeChecker) route(raw json.RawMessage, top bool) error {
	var route adaptedRoute
	if json.Unmarshal(raw, &route) != nil {
		return errAdaptedRoutes
	}
	c = c.gatewayScope(raw)
	file := ""
	for _, matcher := range route.Match {
		if err := c.matcher(matcher, top, &file); err != nil {
			return err
		}
	}
	if file != "" {
		if err := c.expectedMatch(raw, file); err != nil {
			return err
		}
	}
	for _, handler := range route.Handle {
		if err := c.handler(handler); err != nil {
			return err
		}
	}
	return nil
}

func (c *routeChecker) matcher(matcher map[string]json.RawMessage, top bool, file *string) error {
	if hostsRaw, ok := matcher["host"]; ok {
		if err := c.hosts(hostsRaw, top, file); err != nil {
			return err
		}
	}
	negatedRaw, ok := matcher["not"]
	if !ok {
		return nil
	}
	var negated []map[string]json.RawMessage
	if json.Unmarshal(negatedRaw, &negated) != nil {
		return errAdaptedRoutes
	}
	for _, nested := range negated {
		if err := c.matcher(nested, top, file); err != nil {
			return err
		}
	}
	return nil
}

func (c *routeChecker) hosts(raw json.RawMessage, top bool, file *string) error {
	var hosts []string
	if json.Unmarshal(raw, &hosts) != nil {
		return errAdaptedRoutes
	}
	for _, value := range hosts {
		if err := c.host(value, top, file); err != nil {
			return err
		}
	}
	return nil
}

func (c *routeChecker) host(value string, top bool, file *string) error {
	host := strings.ToLower(strings.TrimSuffix(value, "."))
	if !c.protected[host] {
		return nil
	}
	owner, present := c.owners[host]
	if !present || !top || (*file != "" && *file != owner) {
		return errAdaptedRoutes
	}
	*file = owner
	return nil
}

func (c *routeChecker) expectedMatch(raw json.RawMessage, file string) error {
	var actual map[string]any
	if json.Unmarshal(raw, &actual) != nil {
		return errAdaptedRoutes
	}
	canonicalRouteGroups(actual)
	for index, expected := range c.expected[file] {
		if !reflect.DeepEqual(actual, expected) {
			continue
		}
		if c.seen[file][index] {
			return errAdaptedRoutes
		}
		c.seen[file][index] = true
		return nil
	}
	return errAdaptedRoutes
}

func (c *routeChecker) handler(handler adaptedHandler) error {
	if handler.Handler != "subroute" {
		return nil
	}
	var routes []json.RawMessage
	if len(handler.Routes) > 0 && json.Unmarshal(handler.Routes, &routes) != nil {
		return errAdaptedRoutes
	}
	if err := c.routes(routes, false); err != nil {
		return err
	}
	if len(handler.Errors) == 0 {
		return nil
	}
	var errorRoutes struct {
		Routes []json.RawMessage `json:"routes"`
	}
	if json.Unmarshal(handler.Errors, &errorRoutes) != nil {
		return errAdaptedRoutes
	}
	return c.routes(errorRoutes.Routes, false)
}
