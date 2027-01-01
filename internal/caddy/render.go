package caddy

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/spec"
)

// Site can only be constructed through the validated deployment or committed-route boundary.
// Its fields are private because spec's branded primitives permit forged casts.
type Site struct {
	name    spec.Name
	domains []spec.Domain
	port    spec.Port
}

func NewSite(app spec.App, p policy.Policy, hostPort spec.Port) (Site, error) {
	d, err := policy.Normalize(app, p)
	if err != nil {
		return Site{}, err
	}
	if hostPort < d.AppPorts.Min || hostPort > d.AppPorts.Max {
		return Site{}, errors.New("caddy: host port outside operator policy")
	}
	return Site{name: d.Name, domains: d.Domains, port: hostPort}, nil
}

// DeploymentSite admits an app under the current policy. A port outside the
// policy range is accepted only when the app's own committed route already uses
// it. Manager.Apply then binds that committed route to its recorded file bytes.
func DeploymentSite(app spec.App, p policy.Policy, hostPort spec.Port, committed State) (Site, error) {
	held, routed := committed.Sites[string(app.Name)+".caddy"]
	if !routed || held.name != app.Name || held.port != hostPort {
		return NewSite(app, p, hostPort)
	}
	d, err := policy.Normalize(app, p)
	if err != nil {
		return Site{}, err
	}
	return CommittedSite(d, hostPort)
}

// CommittedSite reconstructs routing from immutable committed desired input.
// This is not permission to deploy: the caller must bind the rendered bytes to
// the recorded owned route hash. Withdrawal still validates/adapts the complete
// candidate with Caddy; revoking deployment permissions must not block removal.
func CommittedSite(d policy.Desired, hostPort spec.Port) (Site, error) {
	if err := spec.ValidateRouting(d.Name, d.Domains, hostPort); err != nil {
		return Site{}, err
	}
	return Site{name: d.Name, domains: slices.Clone(d.Domains), port: hostPort}, nil
}

func Render(site Site) ([]byte, error) {
	if site.name == "" {
		return nil, errors.New("caddy: site required")
	}
	domains := make([]string, len(site.domains))
	for i, domain := range site.domains {
		domains[i] = string(domain)
	}
	return fmt.Appendf(nil, "%s {\n\treverse_proxy 127.0.0.1:%d\n\theader X-Content-Type-Options nosniff\n\theader Referrer-Policy no-referrer\n}\n", strings.Join(domains, ", "), site.port), nil
}
