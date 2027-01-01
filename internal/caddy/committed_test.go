package caddy

import (
	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
	"slices"
	"testing"
)

func TestCommittedSiteValidatesOnlyRoutingAndCopiesDomains(t *testing.T) {
	d := policy.Desired{Name: "hello", Domains: []spec.Domain{"web.example.com"}}
	site, err := CommittedSite(d, 20000)
	if err != nil {
		t.Fatal(err)
	}
	d.Domains[0] = "mutated.example.com"
	raw, err := Render(site)
	if err != nil || string(raw) != "web.example.com {\n\treverse_proxy 127.0.0.1:20000\n\theader X-Content-Type-Options nosniff\n\theader Referrer-Policy no-referrer\n}\n" {
		t.Fatal(string(raw), err)
	}
	for _, d := range []policy.Desired{{Name: "../hello", Domains: []spec.Domain{"web.example.com"}}, {Name: "hello", Domains: []spec.Domain{"web.example.com {\n import /outside\n}"}}, {Name: "hello"}, {Name: "hello", Domains: []spec.Domain{"web.example.com", "web.example.com"}}} {
		if _, err := CommittedSite(d, 20000); err == nil {
			t.Fatal("unsafe committed route", d)
		}
	}
	for _, port := range []spec.Port{0, 1023} {
		if _, err := CommittedSite(d, port); err == nil {
			t.Fatal("unsafe port", port)
		}
	}
}

func TestDeploymentSiteRetainsOnlyTheCommittedPort(t *testing.T) {
	const outside = spec.Port(30000)
	app, pol := fixtureApp(t), fixturePolicy(t)
	committed := func(name spec.Name, port spec.Port) State {
		site, err := CommittedSite(policy.Desired{Name: name, Domains: []spec.Domain{"old.example.com"}}, port)
		if err != nil {
			t.Fatal(err)
		}
		return State{Sites: map[string]Site{string(name) + ".caddy": site}}
	}

	site, err := DeploymentSite(app, pol, outside, committed(app.Name, outside))
	if err != nil {
		t.Fatal(err)
	}
	wanted, err := NewSite(app, pol, 20001)
	if err != nil {
		t.Fatal(err)
	}
	if site.port != outside || !slices.Equal(site.domains, wanted.domains) {
		t.Fatalf("retained site = %+v, want the requested domains on port %d", site, outside)
	}

	for name, state := range map[string]State{
		"no_committed_route": {},
		"another_port":       committed(app.Name, outside+1),
		"another_app":        committed("other", outside),
		"misfiled_route":     {Sites: map[string]Site{string(app.Name) + ".caddy": committed("other", outside).Sites["other.caddy"]}},
	} {
		if _, err := DeploymentSite(app, pol, outside, state); err == nil {
			t.Errorf("%s: port outside the policy range accepted", name)
		}
	}
	revoked := app
	revoked.Domains = []spec.Domain{"revoked.example.org"}
	if _, err := DeploymentSite(revoked, pol, outside, committed(app.Name, outside)); err == nil {
		t.Error("retained port admitted a revoked domain")
	}
}
